/*
2026 © Postgres.ai
*/

package logicalcdc

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"gitlab.com/postgres-ai/database-lab/v3/internal/masking"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

// appliedRenames is what applyRenames moved, and what an operator should know of it.
type appliedRenames struct {
	renames  []tableRename
	warnings []string
}

// applyRenames moves the masking state to the names the source renamed tables and columns to. It
// fails, moving nothing, when planRenames does.
func (p *Pipeline) applyRenames(schema *models.DatabaseSchema) (appliedRenames, error) {
	renames, err := p.planRenames(schema)
	if err != nil || len(renames) == 0 {
		return appliedRenames{}, err
	}

	return appliedRenames{renames: renames, warnings: p.moveRenamed(schema, renames)}, nil
}

// planRenames compares schema with the source tables the state follows and returns what the source
// renamed. It changes no state, and fails when checkRenames does.
func (p *Pipeline) planRenames(schema *models.DatabaseSchema) ([]tableRename, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	renames := detectRenames(p.sourceTables, schema)
	if len(renames) == 0 {
		return nil, nil
	}

	p.engine.SetSchema(schema)

	if err := checkRenames(p.engine, p.cfg, p.sourceTables, schema, renames); err != nil {
		return nil, err
	}

	return renames, nil
}

// moveRenamed moves the masking state to the names of renames, which planRenames returned for
// schema, and returns what an operator should know. The deterministic values of a renamed column stay
// keyed on its former name, so it masks a value as it did before.
func (p *Pipeline) moveRenamed(schema *models.DatabaseSchema, renames []tableRename) []string {
	p.mu.Lock()
	defer p.mu.Unlock()

	warnings := p.newlyRuledLocked(schema, renames)
	hadHeld := len(p.heldColumns) > 0

	p.moveStateLocked(renames)
	p.addHashScopesLocked(schema, renames)
	p.preferConfiguredRulesLocked()
	p.releaseEmptyHoldLocked(hadHeld)

	p.knownSchema = renameSchema(p.knownSchema, renames)
	p.recordSourceTablesLocked(schema)
	p.engine.SetHashScopes(p.hashScopes)

	return warnings
}

// newlyRuledLocked lists for a resync the renamed tables whose columns take a rule or an exclusion
// under their new name that they did not have: the target keeps the values written before.
func (p *Pipeline) newlyRuledLocked(schema *models.DatabaseSchema, renames []tableRename) []string {
	var warnings []string

	for _, tbl := range schema.Tables {
		idx := slices.IndexFunc(renames, func(r tableRename) bool { return r.oid == tbl.OID })
		if idx < 0 {
			continue
		}

		r, rec := renames[idx], p.sourceTables[tbl.OID]

		newly := !rec.Excluded && p.engine.IsTableExcluded(r.to())

		for _, col := range tbl.Columns {
			_, covered := p.engine.RuleFor(r.to(), col.Name)
			newly = newly || (covered && !slices.Contains(rec.Ruled, col.AttNum))
		}

		if !newly {
			continue
		}

		p.pendingResync[r.from()] = true

		warnings = append(warnings, fmt.Sprintf("source %s is renamed to %s, where the masking config has rules it "+
			"did not have before; the target keeps the values written before, resync the table", r.from(), r.to()))
	}

	return warnings
}

// moveStateLocked rekeys the baseline, dynamic rules, holds, identities and resync marks. Partitions
// have no entries of their own, so only the columns and names of other tables move.
func (p *Pipeline) moveStateLocked(renames []tableRename) {
	moves := make(map[string]tableRename, len(renames))
	claimed := make(map[string]bool, len(renames))

	for _, r := range renames {
		if r.partition {
			continue
		}

		moves[r.from()] = r
		claimed[r.to()] = true
	}

	// what is left under a name a rename takes over belongs to an object the source no longer has.
	for table := range claimed {
		if _, moving := moves[table]; !moving {
			p.forgetTableLocked(table)
			delete(p.identities, table)
			delete(p.recreated, table)
			delete(p.pendingResync, table)
		}
	}

	for table, r := range moves {
		for _, c := range r.columns {
			taken := strings.ToLower(c.to)
			if !slices.ContainsFunc(r.columns, func(o columnRename) bool { return strings.EqualFold(o.from, taken) }) {
				p.forgetColumnLocked(table, taken)
			}
		}
	}

	move := func(table, col string) (string, string) {
		r, ok := moves[table]
		if !ok {
			return table, col
		}

		return r.to(), r.columnTo(col)
	}
	moveTable := func(table string) string {
		to, _ := move(table, "")

		return to
	}

	p.knownColumns = moveEntries(p.knownColumns, move)
	p.heldColumns = moveEntries(p.heldColumns, move)
	p.hashScopes = moveEntries(p.hashScopes, move)
	p.dynamicRules = moveEntries(p.dynamicRules, move)

	for table, rules := range p.dynamicRules {
		for col, rule := range rules {
			rule.Table, rule.Column = table, col
			rules[col] = rule
		}
	}

	identities := make(map[string]TableIdentity, len(p.identities))

	for table, id := range p.identities {
		columns := make(map[string]int, len(id.Columns))

		for col, at := range id.Columns {
			_, to := move(table, col)
			columns[to] = at
		}

		for i, parent := range id.Parents {
			id.Parents[i] = moveTable(parent)
		}

		id.Columns = columns
		identities[moveTable(table)] = id
	}

	p.identities = identities
	p.recreated = moveKeys(p.recreated, moveTable)
	p.pendingResync = moveKeys(p.pendingResync, moveTable)
}

func moveEntries[V any](entries map[string]map[string]V, move func(string, string) (string, string)) map[string]map[string]V {
	out := make(map[string]map[string]V, len(entries))

	add := func(table string) map[string]V {
		if out[table] == nil {
			out[table] = make(map[string]V)
		}

		return out[table]
	}

	for table, columns := range entries {
		// a table keeps its entry when it has no columns: it is what makes the table known.
		to, _ := move(table, "")
		add(to)

		for col, value := range columns {
			toTable, toColumn := move(table, col)
			add(toTable)[toColumn] = value
		}
	}

	return out
}

func moveKeys(m map[string]bool, move func(string) string) map[string]bool {
	out := make(map[string]bool, len(m))
	for k, v := range m {
		out[move(k)] = v
	}

	return out
}

// addHashScopesLocked keys the values of every column whose qualified name changed on the name the
// column was first masked under.
func (p *Pipeline) addHashScopesLocked(schema *models.DatabaseSchema, renames []tableRename) {
	previous := make(map[string]map[string]masking.ColumnScope, len(p.hashScopes))
	for table, columns := range p.hashScopes {
		previous[table] = maps.Clone(columns)
	}

	for _, tbl := range schema.Tables {
		idx := slices.IndexFunc(renames, func(r tableRename) bool { return r.oid == tbl.OID })
		if idx < 0 {
			continue
		}

		r := renames[idx]

		for _, col := range tbl.Columns {
			name := strings.ToLower(col.Name)
			original := masking.ColumnScope{Table: r.from(), Column: strings.ToLower(r.columnFrom(col.AttNum, col.Name))}

			// moveStateLocked has already moved a scope the column had; partitions are moved here.
			scope, scoped := previous[r.to()][name]
			if r.partition {
				scope, scoped = previous[r.from()][original.Column]
			}

			if !scoped {
				scope = original
			}

			if p.hashScopes[r.to()] == nil {
				p.hashScopes[r.to()] = make(map[string]masking.ColumnScope)
			}

			p.hashScopes[r.to()][name] = scope

			if scope.Table == r.to() && scope.Column == name {
				delete(p.hashScopes[r.to()], name)
			}
		}
	}

	maps.DeleteFunc(p.hashScopes, func(_ string, columns map[string]masking.ColumnScope) bool { return len(columns) == 0 })
}

// preferConfiguredRulesLocked drops the dynamic rules and releases the holds of columns a configured
// rule covers under the name they now have. Neither puts the column into the baseline: once the rule
// is removed the column goes through new_column_policy again.
func (p *Pipeline) preferConfiguredRulesLocked() {
	for table, rules := range p.dynamicRules {
		for col := range rules {
			if _, configured := p.engine.RuleFor(table, col); configured {
				delete(rules, col)
				p.keepTableKnownLocked(table)
			}
		}

		if len(rules) == 0 {
			delete(p.dynamicRules, table)
		}
	}

	for table, columns := range p.heldColumns {
		for col := range columns {
			if _, configured := p.engine.RuleFor(table, col); !configured {
				continue
			}

			delete(columns, col)
			p.keepTableKnownLocked(table)
		}

		if len(columns) == 0 {
			delete(p.heldColumns, table)
		}
	}
}

// recordSourceTablesLocked records the names of schema, keeping what the columns were called before.
// It runs after the renames are moved, which compares the record with the schema it is about to replace.
func (p *Pipeline) recordSourceTablesLocked(schema *models.DatabaseSchema) {
	if schema == nil {
		return
	}

	next := make(map[uint32]SourceTable, len(schema.Tables))

	for _, tbl := range schema.Tables {
		if tbl.OID == 0 {
			continue
		}

		qn := tbl.QualifiedName()
		previous := p.sourceTables[tbl.OID]
		entry := SourceTable{Schema: tbl.Schema, Name: tbl.Name, Columns: make(map[int]string, len(tbl.Columns)),
			Former: cloneFormer(previous.Former), Excluded: p.engine.IsTableExcluded(qn)}

		for _, col := range tbl.Columns {
			if col.AttNum == 0 {
				continue
			}

			entry.Columns[col.AttNum] = col.Name

			if _, ruled := p.engine.RuleFor(qn, col.Name); ruled {
				entry.Ruled = append(entry.Ruled, col.AttNum)
			}
		}

		for at, name := range previous.Columns {
			former := strings.ToLower(name)
			if !strings.EqualFold(entry.Columns[at], name) && !slices.Contains(entry.Former[former], at) {
				entry.Former[former] = append(entry.Former[former], at)
			}
		}

		next[tbl.OID] = entry
	}

	p.sourceTables = next
}

// formerColumns returns the earlier column names of the source table with oid.
func (p *Pipeline) formerColumns(oid uint32) map[string][]int {
	p.mu.RLock()
	defer p.mu.RUnlock()

	return cloneFormer(p.sourceTables[oid].Former)
}

func cloneFormer(former map[string][]int) map[string][]int {
	out := make(map[string][]int, len(former))
	for name, attNums := range former {
		out[name] = slices.Clone(attNums)
	}

	return out
}

func cloneSourceTables(tables map[uint32]SourceTable) map[uint32]SourceTable {
	out := make(map[uint32]SourceTable, len(tables))

	for oid, t := range tables {
		t.Columns = maps.Clone(t.Columns)
		t.Former = cloneFormer(t.Former)
		t.Ruled = slices.Clone(t.Ruled)
		out[oid] = t
	}

	return out
}

// sourceTablesFromIdentities rebuilds the record of a state written before it existed from the
// identities the state keeps.
func sourceTablesFromIdentities(identities map[string]TableIdentity) map[uint32]SourceTable {
	out := make(map[uint32]SourceTable, len(identities))

	for table, id := range identities {
		if id.OID == 0 {
			continue
		}

		schema, name := models.SplitTableName(table)
		entry := SourceTable{Schema: schema, Name: name, Columns: make(map[int]string, len(id.Columns)), FoldedNames: true}

		for col, at := range id.Columns {
			entry.Columns[at] = col
		}

		out[id.OID] = entry
	}

	return out
}

// namedBefore reports whether tbl still has the names r renames away from.
func (r tableRename) namedBefore(tbl models.TableSchema) bool {
	if tbl.OID != r.oid || tbl.Schema != r.fromSchema || tbl.Name != r.fromName {
		return false
	}

	return !slices.ContainsFunc(r.columns, func(c columnRename) bool {
		return !slices.ContainsFunc(tbl.Columns, func(col models.ColumnSchema) bool {
			return col.AttNum == c.attNum && col.Name == c.from
		})
	})
}

// renameSchema returns a copy of schema with the names renames gives, so that comparing it with the
// renamed schema shows only what else changed. A schema read after the renames is returned as it is.
func renameSchema(schema *models.DatabaseSchema, renames []tableRename) *models.DatabaseSchema {
	if schema == nil {
		return nil
	}

	byOID := make(map[uint32]tableRename, len(renames))
	names := make(map[string]tableRename, len(renames))

	for _, r := range renames {
		if !slices.ContainsFunc(schema.Tables, r.namedBefore) {
			continue
		}

		byOID[r.oid] = r
		names[r.from()] = r
	}

	renamed := func(table string) string {
		if r, ok := names[table]; ok {
			return r.to()
		}

		return table
	}

	out := &models.DatabaseSchema{Tables: make([]models.TableSchema, len(schema.Tables))}

	for i, tbl := range schema.Tables {
		if tbl.ParentTable != "" {
			tbl.ParentTable = renamed(tbl.ParentTable)
		}

		if tbl.ImmediateParentTable != "" {
			parent := models.NormalizeTableName(tbl.ImmediateParentSchema, tbl.ImmediateParentTable)
			if r, ok := names[parent]; ok {
				tbl.ImmediateParentSchema, tbl.ImmediateParentTable = r.toSchema, r.toName
			}
		}

		tbl.InheritsFrom = slices.Clone(tbl.InheritsFrom)
		for j, parent := range tbl.InheritsFrom {
			tbl.InheritsFrom[j] = renamed(parent)
		}

		if r, ok := byOID[tbl.OID]; ok {
			tbl = renameColumns(tbl, r)
			tbl.Schema, tbl.Name = r.toSchema, r.toName
		}

		out.Tables[i] = tbl
	}

	return out
}

func renameColumns(tbl models.TableSchema, r tableRename) models.TableSchema {
	newName := func(col string) string {
		for _, c := range r.columns {
			if strings.EqualFold(c.from, col) {
				return c.to
			}
		}

		return col
	}
	newNames := func(cols []string) []string {
		out := slices.Clone(cols)
		for i, col := range out {
			out[i] = newName(col)
		}

		return out
	}

	tbl.Columns = slices.Clone(tbl.Columns)
	for i := range tbl.Columns {
		tbl.Columns[i].Name = newName(tbl.Columns[i].Name)
	}

	tbl.PrimaryKey = newNames(tbl.PrimaryKey)

	tbl.UniqueConstraints = slices.Clone(tbl.UniqueConstraints)
	for i := range tbl.UniqueConstraints {
		tbl.UniqueConstraints[i].Columns = newNames(tbl.UniqueConstraints[i].Columns)
	}

	return tbl
}
