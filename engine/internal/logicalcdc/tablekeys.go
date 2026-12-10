/*
2026 © Postgres.ai
*/

package logicalcdc

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

// ErrMissingTargetType is returned when the engine creates a table or a column whose type the target
// does not have in the schema the source has it in; retrying cannot fix it.
var ErrMissingTargetType = errors.New("a source column type does not exist on the target")

// ErrKeyNotUnique is returned when an UPDATE or DELETE that finds its row by an exact key matches
// more than one target row; the transaction is rolled back and retrying cannot fix it.
var ErrKeyNotUnique = errors.New("a row key matched more than one target row")

const (
	sqlStateUndefinedObject   = "42704"
	sqlStateInvalidSchemaName = "3F000"
	sqlStateUniqueViolation   = "23505"
)

// keyIndexStateQuery tells whether an index name is free in the table's schema ('free'), already an
// index of that table ('present'), or taken by another relation ('taken').
const keyIndexStateQuery = `
select case
    when pg_catalog.to_regclass($1) is null then 'free'
    when exists (
        select 1 from pg_catalog.pg_index i
        where i.indexrelid = pg_catalog.to_regclass($1) and i.indrelid = pg_catalog.to_regclass($2)
    ) then 'present'
    else 'taken'
end
`

// tableKeyIndexes returns the unique indexes of tbl that the apply relies on and that a table the
// engine creates must have: without a primary key, the first one, which refuses rows that collide
// after masking, and the one whose columns find the row of an UPDATE or DELETE (buildTableMeta).
// Only their key columns are used. A partition gets them from its partitioned table.
func tableKeyIndexes(tbl models.TableSchema) []models.UniqueConstraint {
	if len(tbl.PrimaryKey) > 0 || tbl.IsPartition {
		return nil
	}

	meta := buildTableMeta(tbl)

	var out []models.UniqueConstraint

	for _, cols := range [][]string{meta.UniqueCols, meta.KeyCols} {
		if len(cols) == 0 {
			continue
		}

		idx := slices.IndexFunc(tbl.UniqueConstraints, func(uc models.UniqueConstraint) bool { return slices.Equal(uc.Columns, cols) })
		if idx < 0 || slices.ContainsFunc(out, func(uc models.UniqueConstraint) bool { return slices.Equal(uc.Columns, cols) }) {
			continue
		}

		out = append(out, tbl.UniqueConstraints[idx])
	}

	return out
}

// createKeyIndexes creates, in the same transaction as the table, the unique indexes the apply
// relies on (tableKeyIndexes). An index keeps its source name when that name is free in the schema;
// when another relation has it, PostgreSQL picks a free one. An index of that name already on the
// table is left as it is.
const constraintExistsQuery = `
select exists (
    select 1 from pg_catalog.pg_constraint
    where conrelid = pg_catalog.to_regclass($1) and conname = $2
)
`

func (c *Consumer) createKeyIndexes(ctx context.Context, tx pgx.Tx, tbl models.TableSchema) error {
	exec := c.targetExec(tx)
	table := quoteQualifiedTable(tbl.Schema, tbl.Name)

	for _, uc := range tableKeyIndexes(tbl) {
		state, err := keyIndexState(ctx, exec, quoteQualifiedTable(tbl.Schema, uc.Name), table)
		if err != nil {
			return fmt.Errorf("look up index name %s for %s: %w", uc.Name, tbl.QualifiedName(), err)
		}

		if state == "present" {
			continue
		}

		if err := c.execTarget(ctx, tx, buildKeyIndexSQL(tbl, uc, state == "free")); err != nil {
			return fmt.Errorf("create unique index %s on target %s: %w", uc.Name, tbl.QualifiedName(), err)
		}
	}

	return nil
}

// createSecondaryIndexes creates introspected non-primary secondary indexes on a newly created
// table, skipping partitions (which inherit indexes), key indexes already created by
// createKeyIndexes, indexes referencing dropped columns, and indexes whose name is already taken
// by another relation.
func (c *Consumer) createSecondaryIndexes(ctx context.Context, tx pgx.Tx, tbl models.TableSchema) error {
	if tbl.IsPartition {
		return nil
	}

	qn := tbl.QualifiedName()
	indexes := c.tableSecondaryIndexes(qn)

	if len(indexes) == 0 {
		return nil
	}

	keyNames := make(map[string]bool)
	for _, uc := range tableKeyIndexes(tbl) {
		keyNames[strings.ToLower(strings.TrimSpace(uc.Name))] = true
	}

	droppedCols := c.targetDroppedColumns(qn, tbl)
	nonUniqueCols := c.nonUniquePreservingColumns(qn, tbl)
	exec := c.targetExec(tx)
	table := quoteQualifiedTable(tbl.Schema, tbl.Name)

	for _, idx := range indexes {
		if keyNames[strings.ToLower(strings.TrimSpace(idx.Name))] {
			continue
		}

		if indexUsesAnyColumn(idx, droppedCols) {
			continue
		}

		if idx.Unique && indexUsesAnyColumn(idx, nonUniqueCols) {
			continue
		}

		stmt := buildSecondaryIndexSQL(idx)
		if stmt == "" {
			continue
		}

		state, err := keyIndexState(ctx, exec, quoteQualifiedTable(tbl.Schema, idx.Name), table)
		if err != nil {
			return fmt.Errorf("look up secondary index %s for %s: %w", idx.Name, qn, err)
		}

		if state != "free" {
			continue
		}

		if err := c.execTarget(ctx, tx, stmt); err != nil {
			return fmt.Errorf("create secondary index %s on target %s: %w", idx.Name, qn, err)
		}
	}

	return nil
}

func indexUsesDroppedColumn(idx SecondaryIndex, droppedCols map[string]bool) bool {
	return indexUsesAnyColumn(idx, droppedCols)
}

func indexUsesAnyColumn(idx SecondaryIndex, targetCols map[string]bool) bool {
	if len(targetCols) == 0 {
		return false
	}

	for _, col := range idx.Columns {
		if targetCols[strings.ToLower(strings.TrimSpace(col))] {
			return true
		}
	}

	// Defense-in-depth for expression/partial indexes when caller did not populate pg_depend columns.
	if open := strings.IndexByte(idx.Definition, '('); open >= 0 {
		for _, ident := range extractSQLIdentifiers(idx.Definition[open:]) {
			if targetCols[ident] {
				return true
			}
		}
	}

	return false
}

// extractSQLIdentifiers extracts lowercased SQL identifiers (both unquoted and double-quoted)
// from an index expression/predicate fragment while skipping single-quoted string literals.
func extractSQLIdentifiers(expr string) []string {
	var idents []string

	for i := 0; i < len(expr); {
		ch := expr[i]

		// skip single-quoted string literals ('...')
		if ch == '\'' {
			i++
			for i < len(expr) {
				if expr[i] == '\'' {
					i++
					if i < len(expr) && expr[i] == '\'' {
						i++
						continue
					}

					break
				}

				i++
			}

			continue
		}

		// double-quoted identifier ("...")
		if ch == '"' {
			i++

			var b strings.Builder

			for i < len(expr) {
				if expr[i] == '"' {
					i++
					if i < len(expr) && expr[i] == '"' {
						b.WriteByte('"')

						i++

						continue
					}

					break
				}

				b.WriteByte(expr[i])

				i++
			}

			if b.Len() > 0 {
				idents = append(idents, strings.ToLower(b.String()))
			}

			continue
		}

		// unquoted identifier
		if isIdentStart(ch) {
			start := i
			i++

			for i < len(expr) && isIdentPart(expr[i]) {
				i++
			}

			idents = append(idents, strings.ToLower(expr[start:i]))

			continue
		}

		i++
	}

	return idents
}

func isIdentStart(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_'
}

func isIdentPart(b byte) bool {
	return isIdentStart(b) || (b >= '0' && b <= '9') || b == '$'
}

// isNonUniquePreservingRule treats transforms as potentially lossy unless they
// permute the full set of values of the PostgreSQL type, or use deterministic_fk_hash
// on uuid where the full 122-bit HMAC output is preserved. Text input is canonicalized,
// so distinct values can collide even when the HMAC output is never truncated.
func isNonUniquePreservingRule(rule models.MaskingRule, dataType string) bool {
	dt := strings.ToLower(strings.TrimSpace(dataType))

	switch rule.Transform {
	case "":
		return false
	case models.TransformDeterministicFKHash:
		switch dt {
		case "smallint", "integer", "bigint", "int2", "int4", "int8", "uuid":
			return false
		}
	case models.TransformUniqueGenerator, models.TransformAutoObfuscate:
		switch dt {
		case "smallint", "integer", "bigint", "int2", "int4", "int8":
			return false
		}
	}

	return true
}

func (c *Consumer) targetMaskingRule(table, column string) (models.MaskingRule, bool) {
	if rule, ok := c.engine.RuleFor(table, column); ok {
		return rule, true
	}

	return c.dynamicMaskingRule(table, column)
}

func (c *Consumer) dynamicMaskingRule(table, column string) (models.MaskingRule, bool) {
	if c.pipeline == nil {
		return models.MaskingRule{}, false
	}

	tableKey := c.engine.ResolveRootTable(table)
	c.pipeline.mu.RLock()
	defer c.pipeline.mu.RUnlock()

	rule, ok := c.pipeline.dynamicRules[tableKey][strings.ToLower(strings.TrimSpace(column))]

	return rule, ok
}

// isNonCheckPreservingTransform reports whether transform can produce values that violate
// arbitrary source CHECK constraints with SQLSTATE 23514.
func isNonCheckPreservingTransform(transform string) bool {
	switch transform {
	case "", models.TransformCheckPreserving:
		return false
	default:
		return true
	}
}

func (c *Consumer) nonUniquePreservingColumns(qn string, tbl models.TableSchema) map[string]bool {
	var out map[string]bool

	for _, col := range tbl.Columns {
		rule, ok := c.targetMaskingRule(qn, col.Name)
		if !ok || !isNonUniquePreservingRule(rule, col.DataType) {
			continue
		}

		if out == nil {
			out = make(map[string]bool)
		}

		out[strings.ToLower(strings.TrimSpace(col.Name))] = true
	}

	return out
}

func (c *Consumer) targetDroppedColumns(qn string, tbl models.TableSchema) map[string]bool {
	dropped := c.engine.DroppedColumns(qn)

	for _, col := range tbl.Columns {
		if rule, ok := c.targetMaskingRule(qn, col.Name); ok && rule.Transform == models.TransformDropColumn {
			dropped[strings.ToLower(strings.TrimSpace(col.Name))] = true
		}
	}

	return dropped
}

func (c *Consumer) targetCreateTableMaskingHints(qn string, tbl models.TableSchema) (skipCheckCols, nullifyCols map[string]bool) {
	for _, col := range tbl.Columns {
		rule, ok := c.targetMaskingRule(qn, col.Name)
		if !ok {
			continue
		}

		colLower := strings.ToLower(strings.TrimSpace(col.Name))

		if isNonCheckPreservingTransform(rule.Transform) {
			if skipCheckCols == nil {
				skipCheckCols = make(map[string]bool)
			}

			skipCheckCols[colLower] = true
		}

		if rule.Transform == models.TransformNullify {
			if nullifyCols == nil {
				nullifyCols = make(map[string]bool)
			}

			nullifyCols[colLower] = true
		}
	}

	return skipCheckCols, nullifyCols
}

// applyForeignKeys adds foreign key constraints for tables in tableNames after all referenced
// tables (and, during initial copy, copied rows and primary keys) exist on the target.
func (c *Consumer) applyForeignKeys(ctx context.Context, tx pgx.Tx, tableNames map[string]bool) error {
	if len(tableNames) == 0 {
		return nil
	}

	sorted := make([]string, 0, len(tableNames))
	for qn := range tableNames {
		sorted = append(sorted, qn)
	}

	slices.Sort(sorted)

	exec := c.targetExec(tx)

	for _, qn := range sorted {
		if c.engine.IsTableExcluded(qn) {
			continue
		}

		tbl, ok := c.getTableSchema(qn)
		if !ok || tbl.IsPartition || len(tbl.ForeignKeys) == 0 {
			continue
		}

		droppedCols := c.targetDroppedColumns(qn, tbl)
		table := quoteQualifiedTable(tbl.Schema, tbl.Name)

		for _, fk := range tbl.ForeignKeys {
			if c.foreignKeySkipped(fk, droppedCols) {
				continue
			}

			if c.foreignKeyHasDynamicMasking(qn, fk) {
				c.recordWarning(fmt.Sprintf("skipping foreign key %s on %s: dynamic masking can change reference values", fk.Name, qn))
				continue
			}

			if c.foreignKeyReferencedUniqueSkipped(fk) {
				c.recordWarning(fmt.Sprintf(
					"skipping foreign key %s on %s: referenced unique index on %s was skipped",
					fk.Name, qn, fk.ReferencedQualifiedName(),
				))

				continue
			}

			exists, err := constraintExists(ctx, exec, table, fk.Name)
			if err != nil {
				return fmt.Errorf("check foreign key %s on %s: %w", fk.Name, qn, err)
			}

			if exists {
				continue
			}

			stmt := buildAddForeignKeySQL(tbl, fk, c.foreignKeyDef(qn, fk.Name))
			if err := c.execTarget(ctx, tx, stmt); err != nil {
				return targetDDLError(err, "apply foreign key "+fk.Name, qn)
			}
		}
	}

	return nil
}

func (c *Consumer) foreignKeyHasDynamicMasking(table string, fk models.ForeignKey) bool {
	for _, column := range fk.Columns {
		if _, ok := c.dynamicMaskingRule(table, column); ok {
			return true
		}
	}

	for _, column := range fk.ReferencedColumns {
		if _, ok := c.dynamicMaskingRule(fk.ReferencedQualifiedName(), column); ok {
			return true
		}
	}

	return false
}

// foreignKeyReferencedUniqueSkipped reports whether fk references non-PK/non-key columns on its
// parent table whose secondary unique index was skipped for a lossy masking rule (which would
// otherwise make add constraint fail with sqlstate 42830).
func (c *Consumer) foreignKeyReferencedUniqueSkipped(fk models.ForeignKey) bool {
	refQN := fk.ReferencedQualifiedName()

	refTbl, ok := c.getTableSchema(refQN)
	if !ok {
		return false
	}

	if len(refTbl.PrimaryKey) > 0 && equalColumnSets(fk.ReferencedColumns, refTbl.PrimaryKey) {
		return false
	}

	for _, uc := range tableKeyIndexes(refTbl) {
		if equalColumnSets(fk.ReferencedColumns, uc.Columns) {
			return false
		}
	}

	nonUniqueCols := c.nonUniquePreservingColumns(refQN, refTbl)
	if len(nonUniqueCols) == 0 {
		return false
	}

	for _, col := range fk.ReferencedColumns {
		if nonUniqueCols[strings.ToLower(strings.TrimSpace(col))] {
			return true
		}
	}

	return false
}

func equalColumnSets(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}

	counts := make(map[string]int, len(a))
	for _, col := range a {
		counts[strings.ToLower(strings.TrimSpace(col))]++
	}

	for _, col := range b {
		key := strings.ToLower(strings.TrimSpace(col))
		if counts[key] == 0 {
			return false
		}

		counts[key]--
	}

	return true
}

func (c *Consumer) foreignKeySkipped(fk models.ForeignKey, droppedCols map[string]bool) bool {
	if strings.TrimSpace(fk.Name) == "" || len(fk.Columns) == 0 || len(fk.ReferencedColumns) == 0 {
		return true
	}

	refQN := fk.ReferencedQualifiedName()
	if c.engine.IsTableExcluded(refQN) {
		return true
	}

	if len(droppedCols) > 0 {
		for _, col := range fk.Columns {
			if droppedCols[strings.ToLower(strings.TrimSpace(col))] {
				return true
			}
		}
	}

	refTable, _ := c.getTableSchema(refQN)
	refDropped := c.targetDroppedColumns(refQN, refTable)

	if len(refDropped) > 0 {
		for _, col := range fk.ReferencedColumns {
			if refDropped[strings.ToLower(strings.TrimSpace(col))] {
				return true
			}
		}
	}

	return false
}

func constraintExists(ctx context.Context, exec targetExecutor, table, conName string) (bool, error) {
	rows, err := exec.Query(ctx, constraintExistsQuery, table, conName)
	if err != nil {
		return false, err
	}

	exists := false

	if _, err := pgx.ForEachRow(rows, []any{&exists}, func() error { return nil }); err != nil {
		return false, err
	}

	return exists, nil
}

func keyIndexState(ctx context.Context, exec targetExecutor, index, table string) (string, error) {
	rows, err := exec.Query(ctx, keyIndexStateQuery, index, table)
	if err != nil {
		return "", err
	}

	state := "taken"

	if _, err := pgx.ForEachRow(rows, []any{&state}, func() error { return nil }); err != nil {
		return "", err
	}

	return state, nil
}

func buildKeyIndexSQL(tbl models.TableSchema, uc models.UniqueConstraint, named bool) string {
	cols := make([]string, len(uc.Columns))
	for i, col := range uc.Columns {
		cols[i] = quoteIdent(col)
	}

	name := ""
	if named {
		name = "if not exists " + quoteIdent(uc.Name) + " "
	}

	return fmt.Sprintf("create unique index %son %s (%s)", name, quoteQualifiedTable(tbl.Schema, tbl.Name), strings.Join(cols, ", "))
}

func isUndefinedObject(err error) bool {
	var pgErr *pgconn.PgError

	return errors.As(err, &pgErr) && pgErr.Code == sqlStateUndefinedObject
}

// targetDDLError wraps an error of DDL the engine runs on the target for table. A type the target
// does not have (SQLSTATE 42704), or a type whose schema it does not have (3F000), is permanent and
// named.
func targetDDLError(err error, what, table string) error {
	var pgErr *pgconn.PgError

	columnTypeDDL := what == "apply create table" || strings.HasPrefix(what, "apply add column ") ||
		strings.HasPrefix(what, "apply alter column type ")
	if columnTypeDDL && errors.As(err, &pgErr) &&
		(pgErr.Code == sqlStateInvalidSchemaName || (pgErr.Code == sqlStateUndefinedObject && strings.HasPrefix(pgErr.Message, "type "))) {
		return fmt.Errorf("%w: %s on target %s failed: %s; create the type (or install the extension that provides "+
			"it) on the target, in the same schema as on the source, then start again",
			ErrMissingTargetType, what, table, pgErr.Message)
	}

	return fmt.Errorf("%s on target %s: %w", what, table, err)
}

// rowWriteError wraps an error of writing a masked row into table. A unique violation is a collision:
// nothing is merged into the row the target has, and the operator has to resolve it.
func rowWriteError(err error, what, table string) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == sqlStateUniqueViolation {
		return fmt.Errorf("%w: %s on %s: %w; a masking rule on a key or unique column gives different source values "+
			"the same masked value, or the target already had the row. Give the column a transform that keeps values "+
			"distinct, then resync with force_resync and run_initial_copy", ErrKeyCollision, what, table, err)
	}

	return fmt.Errorf("%s on %s: %w", what, table, err)
}

// keyNotUniqueError reports an exact-key UPDATE or DELETE that matched more than one target row.
// Masking cannot tell reliably whether a rule on a key column maps distinct values to distinct
// values, so the apply checks what the statement did instead of refusing rules up front.
func keyNotUniqueError(op, table string, keyCols []string, affected int64) error {
	return fmt.Errorf("%w: masked %s on %s matched %d target rows by its key (%s); the transaction is rolled back. "+
		"The key is not unique on the target: give the table a unique index on those columns, or a masking rule on a "+
		"key column maps different source values to one; fix it and resync the table",
		ErrKeyNotUnique, op, table, affected, strings.Join(keyCols, ", "))
}
