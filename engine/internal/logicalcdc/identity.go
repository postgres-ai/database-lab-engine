/*
2026 © Postgres.ai
*/

package logicalcdc

import (
	"maps"
	"slices"
	"strings"

	"gitlab.com/postgres-ai/database-lab/v3/internal/masking"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

// TableIdentity is the catalog identity of a table whose masking state is kept, and of the columns
// that state names: pg_class.oid and pg_attribute.attnum. A rename or a type change in place keeps
// both; a drop and re-add under the same name does not, so a recreated table or column is new even
// when no diff of names and types can see it. Identities are kept for the tables that key the
// masking state: a plain table, an inheritance child, or the top of a partition tree (the relation
// pgoutput reports with publish_via_partition_root). Partitions have none of their own.
type TableIdentity struct {
	OID     uint32         `json:"oid,omitempty"`
	Columns map[string]int `json:"columns,omitempty"`
	// Parents lists every table an inheritance child was below, whose rules covered it.
	Parents []string `json:"parents,omitempty"`
}

// stateKeyOf returns the masking-state key of tbl and whether tbl is that key itself.
func (p *Pipeline) stateKeyOf(tbl models.TableSchema) (string, bool) {
	key := tbl.QualifiedName()

	return key, p.engine.ResolveRootTable(key) == key && !p.engine.IsTableExcluded(key)
}

// renewChangedIdentitiesLocked compares the recorded identities with schema. A table whose oid
// differs, or a column whose attnum differs, was dropped and created again under the same name: its
// baseline entry, dynamic rule and hold are forgotten, the table is recorded as recreated (the
// target still holds rows of the old object; the record is part of the masking state, saved with the
// new identities, and lists the table in pending_resync_tables until a copy of it commits), and the
// columns are returned so the caller runs new_column_policy on them. A child that is no longer below
// a table with rules or an exclusion is treated as new the same way, and listed in
// pending_resync_tables without being recorded. Entries without a recorded identity are left as
// they are.
func (p *Pipeline) renewChangedIdentitiesLocked(schema *models.DatabaseSchema) []NewColumnChange {
	if schema == nil {
		return nil
	}

	var renewed []NewColumnChange

	for _, tbl := range schema.Tables {
		key, isKey := p.stateKeyOf(tbl)
		rec, recorded := p.identities[key]

		if !isKey || !recorded {
			continue
		}

		if rec.OID != 0 && tbl.OID != 0 && rec.OID != tbl.OID {
			p.forgetTableLocked(key)
			delete(p.identities, key)
			p.recreated[key] = true

			renewed = append(renewed, newColumnChangesOf(tbl)...)

			continue
		}

		if p.leftRuledParentLocked(rec, key) {
			p.forgetTableLocked(key)
			delete(p.identities, key)
			p.pendingResync[key] = true

			renewed = append(renewed, newColumnChangesOf(tbl)...)

			continue
		}

		for _, col := range tbl.Columns {
			name := strings.ToLower(strings.TrimSpace(col.Name))

			if at, had := rec.Columns[name]; had && at != 0 && col.AttNum != 0 && at != col.AttNum {
				p.forgetColumnLocked(key, name)
				delete(rec.Columns, name)

				p.recreated[key] = true

				renewed = append(renewed, newColumnChangeOf(tbl, col))
			}
		}
	}

	return renewed
}

// leftRuledParentLocked reports whether table is no longer below a recorded parent that has rules.
func (p *Pipeline) leftRuledParentLocked(rec TableIdentity, table string) bool {
	above := p.engine.Ancestors(table)

	return slices.ContainsFunc(rec.Parents, func(parent string) bool {
		return !slices.Contains(above, parent) && p.engine.HasOwnRules(parent)
	})
}

// recordIdentitiesLocked records, from schema, the identity of every table and column the masking
// state names, and of every column of those tables a configured rule covers: such a column is not in
// the baseline, yet a drop and re-add of it leaves rows of the dropped column on the target.
// Callers run renewChangedIdentitiesLocked first, so a recorded identity is replaced only when it
// still matches. An entry without one (state written before identities existed, or a column whose
// state was added from a row) adopts the live identity: that changes nothing about how it is masked,
// which stays exactly what its stored state says.
func (p *Pipeline) recordIdentitiesLocked(schema *models.DatabaseSchema) {
	if schema == nil {
		return
	}

	stateCols := p.stateColumnsLocked()

	for _, tbl := range schema.Tables {
		key, isKey := p.stateKeyOf(tbl)
		cols, named := stateCols[key]

		if !isKey || !named {
			continue
		}

		id := p.identities[key]
		if tbl.OID != 0 {
			id.OID = tbl.OID
		}

		next := make(map[string]int, len(cols))

		for col := range cols {
			if at, had := id.Columns[col]; had {
				next[col] = at
			}
		}

		for _, col := range tbl.Columns {
			name := strings.ToLower(strings.TrimSpace(col.Name))
			_, ruled := p.engine.RuleFor(key, name)

			if (cols[name] || ruled) && col.AttNum != 0 {
				next[name] = col.AttNum
			}
		}

		id.Columns = next
		id.Parents = p.engine.Ancestors(key)

		if id.OID == 0 && len(next) == 0 && len(id.Parents) == 0 {
			delete(p.identities, key)

			continue
		}

		p.identities[key] = id
	}

	for key := range p.identities {
		if _, named := stateCols[key]; !named {
			delete(p.identities, key)
		}
	}
}

// reinferChangedTypesLocked derives again the dynamic rule of every column whose type changed in
// place: the rule was inferred from the old type and could produce values the new type rejects.
// The column stays obfuscated; baseline entries, configured rules and holds are kept as they are.
func (p *Pipeline) reinferChangedTypesLocked(changes []DDLChange, schema *models.DatabaseSchema) {
	for _, ch := range changes {
		if ch.Kind != ddlKindAlterColumnType || p.engine.IsTableExcluded(ch.Table) {
			continue
		}

		key := p.engine.ResolveRootTable(ch.Table)
		col := strings.ToLower(strings.TrimSpace(ch.Column))

		if _, dynamic := p.dynamicRules[key][col]; !dynamic {
			continue
		}

		current, ok := columnOf(schema, ch.Table, col)
		if !ok {
			continue
		}

		if drift := masking.HandleNewColumn(p.cfg, key, current); drift.AppliedRule != nil {
			p.dynamicRules[key][col] = *drift.AppliedRule
		}
	}
}

func columnOf(schema *models.DatabaseSchema, table, col string) (models.ColumnSchema, bool) {
	if schema == nil {
		return models.ColumnSchema{}, false
	}

	for _, tbl := range schema.Tables {
		if tbl.QualifiedName() != table {
			continue
		}

		for _, c := range tbl.Columns {
			if strings.EqualFold(strings.TrimSpace(c.Name), col) {
				return c, true
			}
		}
	}

	return models.ColumnSchema{}, false
}

func newColumnChangeOf(tbl models.TableSchema, col models.ColumnSchema) NewColumnChange {
	return NewColumnChange{Table: tbl.QualifiedName(), OriginalSchema: tbl.Schema, OriginalTable: tbl.Name, Column: col}
}

func newColumnChangesOf(tbl models.TableSchema) []NewColumnChange {
	out := make([]NewColumnChange, 0, len(tbl.Columns))
	for _, col := range tbl.Columns {
		out = append(out, newColumnChangeOf(tbl, col))
	}

	return out
}

func copyIdentities(src map[string]TableIdentity, key func(string) string) map[string]TableIdentity {
	out := make(map[string]TableIdentity, len(src))

	for tbl, id := range src {
		cols := make(map[string]int, len(id.Columns))
		for col, at := range id.Columns {
			cols[strings.ToLower(strings.TrimSpace(col))] = at
		}

		out[key(tbl)] = TableIdentity{OID: id.OID, Columns: cols, Parents: slices.Clone(id.Parents)}
	}

	return out
}

func sortedSet(m map[string]bool) []string {
	if len(m) == 0 {
		return nil
	}

	return slices.Sorted(maps.Keys(m))
}
