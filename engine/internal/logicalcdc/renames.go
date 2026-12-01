/*
2026 © Postgres.ai
*/

package logicalcdc

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"gitlab.com/postgres-ai/database-lab/v3/internal/masking"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

// ErrRenameNotApplicable is returned when a renamed source table, column or schema cannot be
// followed: a masking rule names the old identifier only, the target has another object under the
// new name, or changes written before the rename cannot be matched to columns. Retrying cannot fix it.
var ErrRenameNotApplicable = errors.New("a renamed source object cannot be followed")

// SourceTable is the source table a target table follows, by the names CDC uses for it. The masking
// state keeps one per source table oid, so a rename is told apart from a drop and a new object.
type SourceTable struct {
	Schema string `json:"schema"`
	Name   string `json:"name"`
	// Columns names every column by attnum.
	Columns map[int]string `json:"columns,omitempty"`
	// Former lists, by lowercase earlier name, the attnums of renamed and dropped columns.
	Former map[string][]int `json:"former,omitempty"`
	// Ruled lists the attnums a masking rule covered.
	Ruled    []int `json:"ruled,omitempty"`
	Excluded bool  `json:"excluded,omitempty"`
	// FoldedNames marks names taken from a state that kept them lowercased.
	FoldedNames bool `json:"folded_names,omitempty"`
}

func (t SourceTable) sameName(recorded, live string) bool {
	if t.FoldedNames {
		return strings.EqualFold(recorded, live)
	}

	return recorded == live
}

type columnRename struct {
	attNum   int
	from, to string
}

// tableRename is a source table that is now named differently, or has columns that are.
type tableRename struct {
	oid                  uint32
	fromSchema, fromName string
	toSchema, toName     string
	partition            bool
	columns              []columnRename
}

func (r tableRename) from() string { return models.NormalizeTableName(r.fromSchema, r.fromName) }

func (r tableRename) to() string { return models.NormalizeTableName(r.toSchema, r.toName) }

func (r tableRename) moved() bool { return r.fromSchema != r.toSchema || r.fromName != r.toName }

// columnTo returns the new lowercase name of the column formerly named col.
func (r tableRename) columnTo(col string) string {
	for _, c := range r.columns {
		if strings.EqualFold(c.from, col) {
			return strings.ToLower(c.to)
		}
	}

	return col
}

// columnFrom returns the former name of the column with attNum, name when it kept it.
func (r tableRename) columnFrom(attNum int, name string) string {
	for _, c := range r.columns {
		if c.attNum == attNum {
			return c.from
		}
	}

	return name
}

// detectRenames compares the recorded source tables with schema by table oid and column attnum,
// which a rename keeps and a drop and re-add does not.
func detectRenames(recorded map[uint32]SourceTable, schema *models.DatabaseSchema) []tableRename {
	if schema == nil {
		return nil
	}

	var out []tableRename

	for _, tbl := range schema.Tables {
		rec, ok := recorded[tbl.OID]
		if !ok {
			continue
		}

		r := tableRename{oid: tbl.OID, partition: tbl.IsPartition,
			fromSchema: rec.Schema, fromName: rec.Name, toSchema: tbl.Schema, toName: tbl.Name}
		if rec.sameName(rec.Schema, tbl.Schema) && rec.sameName(rec.Name, tbl.Name) {
			r.fromSchema, r.fromName = tbl.Schema, tbl.Name
		}

		for _, col := range tbl.Columns {
			if old, had := rec.Columns[col.AttNum]; had && !rec.sameName(old, col.Name) {
				r.columns = append(r.columns, columnRename{attNum: col.AttNum, from: old, to: col.Name})
			}
		}

		if r.moved() || len(r.columns) > 0 {
			out = append(out, r)
		}
	}

	return out
}

// checkRenames fails when a rule or exclude_table that applied to an old identifier, or that the
// config still writes for it, does not cover the new one: following the rename would then stream
// the values raw. A table below a renamed one is checked too, for it takes the rules written there.
func checkRenames(
	engine *masking.Engine,
	cfg *models.MaskingConfig,
	recorded map[uint32]SourceTable,
	schema *models.DatabaseSchema,
	renames []tableRename,
) error {
	rules := indexConfiguredRules(cfg)
	byOID := make(map[uint32]tableRename, len(renames))
	formerName := make(map[string]string, len(renames))

	for _, r := range renames {
		byOID[r.oid] = r

		if r.from() != r.to() {
			formerName[r.to()] = r.from()
		}
	}

	var lost []string

	for _, tbl := range schema.Tables {
		qn := tbl.QualifiedName()
		r, renamed := byOID[tbl.OID]

		var above []string

		for _, ancestor := range engine.Ancestors(qn) {
			if former, ok := formerName[ancestor]; ok {
				above = append(above, former)
			}
		}

		if (!renamed && len(above) == 0) || engine.IsTableExcluded(qn) {
			continue
		}

		rec, before := recorded[tbl.OID], qn
		if renamed {
			before = r.from()
		}

		names := append([]string{before}, above...)

		if rec.Excluded || slices.ContainsFunc(names, func(name string) bool { return rules.excluded[name] }) {
			lost = append(lost, fmt.Sprintf("exclude_table of %s is not on %s", before, qn))
			continue
		}

		for _, col := range tbl.Columns {
			old := col.Name
			if renamed {
				old = r.columnFrom(col.AttNum, col.Name)
			}

			// a column of a table that keeps its name, under parents that keep theirs, is checked when it is renamed.
			if before == qn && len(above) == 0 && old == col.Name {
				continue
			}

			_, covered := engine.RuleFor(qn, col.Name)
			applied := slices.Contains(rec.Ruled, col.AttNum) || rules.names(names, old)

			if applied && !covered {
				lost = append(lost, fmt.Sprintf("the rule of %s.%s is not on %s.%s",
					before, strings.ToLower(old), qn, strings.ToLower(col.Name)))
			}
		}
	}

	if len(lost) == 0 {
		return nil
	}

	return fmt.Errorf("%w: the source renamed objects that masking rules apply to: %s; write the rules for the new "+
		"identifiers in the masking config, then start again (to stop masking a renamed column, remove its rule in a "+
		"later start)", ErrRenameNotApplicable, namedTables(lost))
}

// configuredRules indexes what the config names: tables it excludes and columns it has rules for.
type configuredRules struct {
	excluded map[string]bool
	columns  map[string]bool
}

func indexConfiguredRules(cfg *models.MaskingConfig) configuredRules {
	out := configuredRules{excluded: make(map[string]bool), columns: make(map[string]bool)}

	for _, rule := range cfg.Rules {
		table := models.NormalizeTableName("", rule.Table)

		if rule.Transform == models.TransformExcludeTable {
			out.excluded[table] = true
			continue
		}

		out.columns[table+"."+strings.ToLower(strings.TrimSpace(rule.Column))] = true
	}

	return out
}

// names reports whether the config has a rule for column of one of tables.
func (c configuredRules) names(tables []string, column string) bool {
	return slices.ContainsFunc(tables, func(table string) bool { return c.columns[table+"."+strings.ToLower(column)] })
}
