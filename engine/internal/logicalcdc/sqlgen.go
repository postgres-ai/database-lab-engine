/*
2026 © Postgres.ai
*/

package logicalcdc

import (
	"fmt"
	"sort"
	"strings"

	"github.com/jackc/pglogrepl"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const (
	relationColFlagKey   = 1
	replicaIdentByteFull = uint8('f')
	identityAlwaysCode   = "a"
	truncateOptCascade   = pglogrepl.TruncateOptionCascade
	truncateOptRestart   = uint8(2)
)

// tableMeta holds introspected structural hints needed by pgoutput SQL builders.
// UniqueCols are the primary key, or the first unique index: a target table the engine creates
// enforces them, so that rows which collide after masking are refused. KeyCols is a key that identifies exactly one
// row: the primary key, otherwise the first unique index (in index-name order, the order
// introspection returns them) whose key columns are all NOT NULL. Partial and expression indexes
// never reach UniqueConstraints, so they are never a key.
type tableMeta struct {
	UniqueCols         []string
	KeyCols            []string
	GeneratedCols      map[string]bool
	AlwaysIdentityCols map[string]bool
	NonComparableCols  map[string]bool
}

func buildTableMeta(tbl models.TableSchema) tableMeta {
	meta := tableMeta{
		GeneratedCols:      make(map[string]bool),
		AlwaysIdentityCols: make(map[string]bool),
		NonComparableCols:  make(map[string]bool),
	}

	if len(tbl.PrimaryKey) > 0 {
		meta.UniqueCols = append([]string(nil), tbl.PrimaryKey...)
		meta.KeyCols = append([]string(nil), tbl.PrimaryKey...)
	}

	if len(meta.UniqueCols) == 0 && len(tbl.UniqueConstraints) > 0 {
		meta.UniqueCols = append([]string(nil), tbl.UniqueConstraints[0].Columns...)
	}

	if len(meta.KeyCols) == 0 {
		meta.KeyCols = firstNotNullUniqueKey(tbl)
	}

	for _, col := range tbl.Columns {
		colLower := strings.ToLower(strings.TrimSpace(col.Name))

		if col.Generated {
			meta.GeneratedCols[colLower] = true
		}

		if strings.EqualFold(strings.TrimSpace(col.Identity), identityAlwaysCode) {
			meta.AlwaysIdentityCols[colLower] = true
		}

		if col.SupportsEquality != nil && !*col.SupportsEquality {
			meta.NonComparableCols[colLower] = true
		}
	}

	return meta
}

// firstNotNullUniqueKey returns the columns of the first unique index whose key columns are all
// NOT NULL. A unique index admits any number of NULL keys, so a nullable one cannot identify a row.
func firstNotNullUniqueKey(tbl models.TableSchema) []string {
	nullable := make(map[string]bool, len(tbl.Columns))
	for _, col := range tbl.Columns {
		nullable[strings.ToLower(strings.TrimSpace(col.Name))] = col.Nullable
	}

	for _, uc := range tbl.UniqueConstraints {
		usable := len(uc.Columns) > 0

		for _, col := range uc.Columns {
			isNullable, known := nullable[strings.ToLower(strings.TrimSpace(col))]
			usable = usable && known && !isNullable
		}

		if usable {
			return append([]string(nil), uc.Columns...)
		}
	}

	return nil
}

// relationInfo caches pgoutput RelationMessage metadata for a relation OID.
// IdentityColumns are the columns that find the target row of an UPDATE or DELETE; with
// SingleRow they are a whole-row match of which one tuple is changed, otherwise an exact key.
type relationInfo struct {
	RelationID         uint32
	Schema             string
	Table              string
	QualifiedName      string
	ReplicaIdentity    uint8
	Columns            []relationColumn
	IdentityColumns    []string
	SingleRow          bool
	GeneratedCols      map[string]bool
	AlwaysIdentityCols map[string]bool
	NonComparableCols  map[string]bool
	// TargetColumns is the cache of Consumer.targetColumns, nil until looked up.
	TargetColumns map[string]targetColumn
	// wire is the RelationMessage this was built from, as the source sent it.
	wire *pglogrepl.RelationMessage
	// Stale marks a relation id the live source no longer has: its changes were written before the
	// table was dropped, or dropped and created again, and are skipped (Consumer.skipStaleChange).
	Stale bool
	// Recreated marks a stale relation whose name the live source has under another oid.
	Recreated bool
}

type relationColumn struct {
	Name     string
	DataType uint32
	IsKey    bool
}

func buildRelationInfo(msg *pglogrepl.RelationMessage, meta tableMeta) *relationInfo {
	schema := strings.TrimSpace(msg.Namespace)
	if schema == "" {
		schema = "public"
	}

	qn := models.NormalizeTableName(schema, msg.RelationName)
	cols := make([]relationColumn, 0, len(msg.Columns))

	var flaggedCols []string

	for _, c := range msg.Columns {
		isKey := (c.Flags & relationColFlagKey) != 0
		cols = append(cols, relationColumn{
			Name:     c.Name,
			DataType: c.DataType,
			IsKey:    isKey,
		})

		if isKey {
			flaggedCols = append(flaggedCols, c.Name)
		}
	}

	identityCols, singleRow := resolveRowIdentity(msg.ReplicaIdentity, flaggedCols, meta)

	return &relationInfo{
		RelationID:         msg.RelationID,
		Schema:             schema,
		Table:              msg.RelationName,
		QualifiedName:      qn,
		ReplicaIdentity:    msg.ReplicaIdentity,
		Columns:            cols,
		IdentityColumns:    identityCols,
		SingleRow:          singleRow,
		GeneratedCols:      meta.GeneratedCols,
		AlwaysIdentityCols: meta.AlwaysIdentityCols,
		NonComparableCols:  meta.NonComparableCols,
	}
}

// resolveRowIdentity picks the columns that find the target row of an UPDATE or DELETE from what
// the source sends as the key: the columns the RelationMessage flags as replica identity.
//   - DEFAULT and USING INDEX flag the primary key or the index columns. The old key tuple carries
//     only those columns, and without an old tuple the new tuple's key columns find the row, so the
//     flagged columns are the exact key.
//   - FULL flags every column and sends the whole old row. A usable key of the table (KeyCols) is
//     part of it and is the exact key; without one every column is matched and one tuple is changed
//     (singleRow).
//   - NOTHING flags nothing: no identity, and an UPDATE or DELETE fails with ErrNoRowIdentity.
func resolveRowIdentity(replicaIdentity uint8, flagged []string, meta tableMeta) ([]string, bool) {
	if replicaIdentity != replicaIdentByteFull {
		return append([]string(nil), flagged...), false
	}

	if len(meta.KeyCols) > 0 && containsAllFold(flagged, meta.KeyCols) {
		return append([]string(nil), meta.KeyCols...), false
	}

	return append([]string(nil), flagged...), true
}

func containsAllFold(set, items []string) bool {
	for _, item := range items {
		found := false

		for _, s := range set {
			found = found || strings.EqualFold(s, item)
		}

		if !found {
			return false
		}
	}

	return true
}

// decodedTuple holds column values decoded from a pgoutput TupleData message,
// separating unchanged TOAST columns ('u') so UPDATE statements preserve existing target values.
type decodedTuple struct {
	Values         map[string]any
	UnchangedToast map[string]bool
}

func decodeTupleData(rel *relationInfo, tuple *pglogrepl.TupleData) (*decodedTuple, error) {
	if rel == nil {
		return nil, fmt.Errorf("relation metadata is nil")
	}

	if tuple == nil {
		return &decodedTuple{
			Values:         map[string]any{},
			UnchangedToast: map[string]bool{},
		}, nil
	}

	if len(tuple.Columns) > len(rel.Columns) {
		return nil, fmt.Errorf(
			"tuple for %s has %d columns, exceeding relation definition (%d)",
			rel.QualifiedName, len(tuple.Columns), len(rel.Columns),
		)
	}

	out := &decodedTuple{
		Values:         make(map[string]any, len(tuple.Columns)),
		UnchangedToast: make(map[string]bool),
	}

	for i, col := range tuple.Columns {
		colName := rel.Columns[i].Name

		switch col.DataType {
		case pglogrepl.TupleDataTypeNull:
			out.Values[colName] = nil
		case pglogrepl.TupleDataTypeToast:
			out.UnchangedToast[colName] = true
		case pglogrepl.TupleDataTypeText:
			out.Values[colName] = string(col.Data)
		case pglogrepl.TupleDataTypeBinary:
			cp := make([]byte, len(col.Data))
			copy(cp, col.Data)
			out.Values[colName] = cp
		default:
			out.Values[colName] = string(col.Data)
		}
	}

	return out, nil
}

// quoteIdent quotes a PostgreSQL identifier safely using double quotes.
func quoteIdent(ident string) string {
	return `"` + strings.ReplaceAll(ident, `"`, `""`) + `"`
}

// quoteQualifiedTable returns a safely quoted "schema"."table" identifier.
func quoteQualifiedTable(schema, table string) string {
	if strings.TrimSpace(schema) == "" {
		schema = "public"
	}

	return quoteIdent(schema) + "." + quoteIdent(table)
}

// buildInsertSQL builds a parameterized INSERT for a masked row. It has no ON CONFLICT clause: a
// row whose masked key another source row already has must fail rather than overwrite that row. A
// replay cannot insert a row twice, because the checkpoint commits with the rows it covers.
// Generated columns are omitted, and GENERATED ALWAYS identity columns emit OVERRIDING SYSTEM VALUE.
func buildInsertSQL(
	schema, table string,
	row map[string]any,
	generatedCols map[string]bool,
	alwaysIdentityCols map[string]bool,
) (string, []any, error) {
	cols := make([]string, 0, len(row))

	for _, col := range sortedKeys(row) {
		if generatedCols != nil && generatedCols[strings.ToLower(col)] {
			continue
		}

		cols = append(cols, col)
	}

	if len(cols) == 0 {
		return "", nil, fmt.Errorf("cannot build insert for %s.%s with empty row", schema, table)
	}

	quotedCols := make([]string, len(cols))
	placeholders := make([]string, len(cols))
	args := make([]any, len(cols))
	hasAlwaysIdentity := false

	for i, col := range cols {
		quotedCols[i] = quoteIdent(col)
		placeholders[i] = fmt.Sprintf("$%d", i+1)
		args[i] = row[col]

		if alwaysIdentityCols != nil && alwaysIdentityCols[strings.ToLower(col)] {
			hasAlwaysIdentity = true
		}
	}

	overrideClause := ""
	if hasAlwaysIdentity {
		overrideClause = " overriding system value"
	}

	return fmt.Sprintf(
		"insert into %s (%s)%s values (%s)",
		quoteQualifiedTable(schema, table),
		strings.Join(quotedCols, ", "),
		overrideClause,
		strings.Join(placeholders, ", "),
	), args, nil
}

// buildUpdateSQL builds a parameterized UPDATE statement whose WHERE matches identityCols in
// oldRow (the old tuple the source sent when the key changed or under REPLICA IDENTITY FULL) or,
// without an old tuple, in newRow. SET skips unchanged TOAST, generated, and GENERATED ALWAYS
// identity columns. When singleRow is true (REPLICA IDENTITY FULL without a usable key), the
// update changes one of the rows that store the whole old row (buildSingleRowWhere), as the
// PostgreSQL apply worker changes one tuple. A row identity that cannot find one row fails with
// ErrNoRowIdentity. targetColumns describes the target columns (Consumer.targetColumns).
func buildUpdateSQL(
	schema, table string,
	newRow map[string]any,
	oldRow map[string]any,
	identityCols []string,
	unchangedToast map[string]bool,
	generatedCols map[string]bool,
	alwaysIdentityCols map[string]bool,
	nonComparableCols map[string]bool,
	targetColumns map[string]targetColumn,
	singleRow bool,
) (string, []any, error) {
	setCols := make([]string, 0, len(newRow))

	for _, col := range sortedKeys(newRow) {
		colLower := strings.ToLower(col)

		if unchangedToast != nil && unchangedToast[col] {
			continue
		}

		if generatedCols != nil && generatedCols[colLower] {
			continue
		}

		if alwaysIdentityCols != nil && alwaysIdentityCols[colLower] {
			continue
		}

		setCols = append(setCols, col)
	}

	if len(setCols) == 0 {
		return "", nil, nil
	}

	whereSource := oldRow
	if len(whereSource) == 0 {
		whereSource = newRow
	}

	whereCols, err := resolveWhereColumns(identityCols, whereSource, singleRow)
	if err != nil {
		return "", nil, fmt.Errorf("build update for %s.%s: %w", schema, table, err)
	}

	args := make([]any, 0, len(setCols)+len(whereCols))
	setParts := make([]string, 0, len(setCols))

	for _, col := range setCols {
		args = append(args, newRow[col])
		setParts = append(setParts, fmt.Sprintf("%s = $%d", quoteIdent(col), len(args)))
	}

	target := quoteQualifiedTable(schema, table)

	if singleRow {
		where, err := buildSingleRowWhere(whereCols, whereSource, nonComparableCols, targetColumns, &args)
		if err != nil {
			return "", nil, fmt.Errorf("build update for %s.%s: %w", schema, table, err)
		}

		query := fmt.Sprintf(
			"%s update %s as dblab_row set %s from dblab_match where %s",
			singleRowMatch(target, where), target, strings.Join(setParts, ", "), singleRowJoin,
		)

		return query, args, nil
	}

	whereParts := buildWhereParts(whereCols, whereSource, targetColumns, &args)

	query := fmt.Sprintf(
		"update %s set %s where %s",
		target,
		strings.Join(setParts, ", "),
		strings.Join(whereParts, " and "),
	)

	return query, args, nil
}

// buildDeleteSQL builds a parameterized DELETE statement matching identityCols in the old tuple.
// When singleRow is true (REPLICA IDENTITY FULL without a usable key), it deletes one of the rows
// that store the whole old row (buildSingleRowWhere). A row identity that cannot find one row fails
// with ErrNoRowIdentity.
func buildDeleteSQL(
	schema, table string,
	oldRow map[string]any,
	identityCols []string,
	nonComparableCols map[string]bool,
	targetColumns map[string]targetColumn,
	singleRow bool,
) (string, []any, error) {
	whereCols, err := resolveWhereColumns(identityCols, oldRow, singleRow)
	if err != nil {
		return "", nil, fmt.Errorf("build delete for %s.%s: %w", schema, table, err)
	}

	args := make([]any, 0, len(whereCols))
	target := quoteQualifiedTable(schema, table)

	if singleRow {
		where, err := buildSingleRowWhere(whereCols, oldRow, nonComparableCols, targetColumns, &args)
		if err != nil {
			return "", nil, fmt.Errorf("build delete for %s.%s: %w", schema, table, err)
		}

		query := fmt.Sprintf("%s delete from %s as dblab_row using dblab_match where %s",
			singleRowMatch(target, where), target, singleRowJoin)

		return query, args, nil
	}

	whereParts := buildWhereParts(whereCols, oldRow, targetColumns, &args)

	query := fmt.Sprintf(
		"delete from %s where %s",
		target,
		strings.Join(whereParts, " and "),
	)

	return query, args, nil
}

// singleRowJoin finds the one row singleRowMatch picked. A ctid alone is not unique across the
// partitions of a table.
const singleRowJoin = "dblab_row.tableoid = dblab_match.tableoid and dblab_row.ctid = dblab_match.ctid"

func singleRowMatch(target, where string) string {
	return fmt.Sprintf("with dblab_match as (select tableoid, ctid from %s where %s limit 1)", target, where)
}

// buildSingleRowWhere matches the rows that store exactly the old row: record_image_eq compares the
// stored bytes of every column, after each value is read as the type of its column, so neither a
// missing or lossy equality operator nor a collation lets a different row match. The = of the columns
// that have one is added so that an index can be used. Rows that match are alike in every column.
func buildSingleRowWhere(
	whereCols []string,
	row map[string]any,
	nonComparableCols map[string]bool,
	targetColumns map[string]targetColumn,
	args *[]any,
) (string, error) {
	parts := buildWhereParts(filterComparableCols(whereCols, nonComparableCols), row, targetColumns, args)
	stored := make([]string, 0, len(whereCols))
	sent := make([]string, 0, len(whereCols))

	for _, col := range whereCols {
		column, ok := targetColumns[col]
		if !ok {
			return "", fmt.Errorf("the target has no column %s", col)
		}

		stored = append(stored, quoteIdent(col))

		if row[col] == nil {
			sent = append(sent, "null::"+column.DataType)
			continue
		}

		*args = append(*args, row[col])
		sent = append(sent, fmt.Sprintf("$%d::%s", len(*args), column.DataType))
	}

	parts = append(parts, fmt.Sprintf("pg_catalog.record_image_eq(row(%s), row(%s))",
		strings.Join(stored, ", "), strings.Join(sent, ", ")))

	return strings.Join(parts, " and "), nil
}

func buildTruncateSQL(tables []truncateTarget, option uint8) string {
	quoted := make([]string, 0, len(tables))

	for _, t := range tables {
		name := quoteQualifiedTable(t.schema, t.name)
		if t.only {
			name = "only " + name
		}

		quoted = append(quoted, name)
	}

	query := "truncate table " + strings.Join(quoted, ", ")
	if (option & truncateOptRestart) != 0 {
		query += " restart identity"
	}

	if (option & truncateOptCascade) != 0 {
		query += " cascade"
	}

	return query
}

func buildCreateSchemaSQL(schema string) string {
	s := strings.TrimSpace(schema)
	if s == "" || strings.EqualFold(s, "public") {
		return ""
	}

	return fmt.Sprintf("create schema if not exists %s", quoteIdent(s))
}

func buildCreateTableSQL(tbl models.TableSchema, droppedCols map[string]bool) string {
	return buildCreateTableSQLWithExtras(tbl, droppedCols, nil)
}

func buildCreateTableSQLWithExtras(
	tbl models.TableSchema,
	droppedCols map[string]bool,
	colDefaults map[string]string,
) string {
	return buildCreateTableSQLForTarget(tbl, droppedCols, colDefaults, nil, nil)
}

func buildCreateTableSQLForTarget(
	tbl models.TableSchema,
	droppedCols map[string]bool,
	colDefaults map[string]string,
	skipCheckCols map[string]bool,
	nullifyCols map[string]bool,
) string {
	if tbl.IsPartition &&
		strings.TrimSpace(tbl.ImmediateParentTable) != "" &&
		strings.TrimSpace(tbl.PartitionBound) != "" {
		stmt := fmt.Sprintf(
			"create table if not exists %s partition of %s %s",
			quoteQualifiedTable(tbl.Schema, tbl.Name),
			quoteQualifiedTable(tbl.ImmediateParentSchema, tbl.ImmediateParentTable),
			strings.TrimSpace(tbl.PartitionBound),
		)

		if tbl.IsPartitioned && strings.TrimSpace(tbl.PartitionKey) != "" {
			stmt += " partition by " + strings.TrimSpace(tbl.PartitionKey)
		}

		return stmt
	}

	var colDefs []string

	for _, col := range tbl.Columns {
		if col.Generated {
			continue
		}

		colLower := strings.ToLower(strings.TrimSpace(col.Name))
		if droppedCols != nil && droppedCols[colLower] {
			continue
		}

		def := fmt.Sprintf("%s %s", quoteIdent(col.Name), col.DataType)
		if !col.Nullable && !(nullifyCols != nil && nullifyCols[colLower]) {
			def += " not null"
		}

		if colDefaults != nil && !nullifyCols[colLower] {
			if expr := strings.TrimSpace(colDefaults[colLower]); expr != "" {
				def += " default " + expr
			}
		}

		colDefs = append(colDefs, def)
	}

	if len(tbl.PrimaryKey) > 0 {
		pkParts := make([]string, len(tbl.PrimaryKey))
		for i, c := range tbl.PrimaryKey {
			pkParts[i] = quoteIdent(c)
		}

		colDefs = append(colDefs, fmt.Sprintf("primary key (%s)", strings.Join(pkParts, ", ")))
	}

	for _, chk := range tbl.CheckConstraints {
		if chk.NotValid || chk.Unsafe || checkConstraintSkipped(chk, droppedCols) || checkConstraintSkipped(chk, skipCheckCols) {
			continue
		}

		colDefs = append(colDefs, formatCheckConstraintClause(chk))
	}

	stmt := fmt.Sprintf(
		"create table if not exists %s (%s)",
		quoteQualifiedTable(tbl.Schema, tbl.Name),
		strings.Join(colDefs, ", "),
	)

	if tbl.IsPartitioned && strings.TrimSpace(tbl.PartitionKey) != "" {
		stmt += " partition by " + strings.TrimSpace(tbl.PartitionKey)
	}

	return stmt
}

func checkConstraintSkipped(chk models.CheckConstraint, droppedCols map[string]bool) bool {
	if strings.TrimSpace(chk.Expression) == "" {
		return true
	}

	if len(droppedCols) == 0 {
		return false
	}

	for _, col := range chk.Columns {
		if droppedCols[strings.ToLower(strings.TrimSpace(col))] {
			return true
		}
	}

	return false
}

func formatCheckConstraintClause(chk models.CheckConstraint) string {
	expr := strings.TrimSpace(chk.Expression)
	if !strings.HasPrefix(strings.ToLower(expr), "check") {
		expr = "check (" + expr + ")"
	}

	if chk.NotValid && !strings.HasSuffix(strings.ToLower(expr), " not valid") {
		expr += " not valid"
	}

	name := strings.TrimSpace(chk.Name)
	if name == "" {
		return expr
	}

	return fmt.Sprintf("constraint %s %s", quoteIdent(name), expr)
}

func buildAddColumnSQL(schema, table string, col models.ColumnSchema) string {
	return buildAddColumnSQLWithDefault(schema, table, col, "")
}

func buildAddColumnSQLWithDefault(schema, table string, col models.ColumnSchema, defaultExpr string) string {
	stmt := fmt.Sprintf(
		"alter table %s add column if not exists %s %s",
		quoteQualifiedTable(schema, table),
		quoteIdent(col.Name),
		col.DataType,
	)

	if strings.TrimSpace(defaultExpr) != "" {
		if !col.Nullable {
			stmt += " not null"
		}

		stmt += " default " + strings.TrimSpace(defaultExpr)
	}

	return stmt
}

func buildAlterColumnNullSQL(schema, table, column string, nullable bool) string {
	action := "set not null"
	if nullable {
		action = "drop not null"
	}

	return fmt.Sprintf(
		"alter table %s alter column %s %s",
		quoteQualifiedTable(schema, table),
		quoteIdent(column),
		action,
	)
}

func buildAlterColumnDefaultSQL(schema, table, column, defaultExpr string) string {
	trimmed := strings.TrimSpace(defaultExpr)
	if trimmed == "" {
		return fmt.Sprintf(
			"alter table %s alter column %s drop default",
			quoteQualifiedTable(schema, table),
			quoteIdent(column),
		)
	}

	return fmt.Sprintf(
		"alter table %s alter column %s set default %s",
		quoteQualifiedTable(schema, table),
		quoteIdent(column),
		trimmed,
	)
}

func buildAttachPartitionSQL(parentSchema, parentTable, childSchema, childTable, bound string) string {
	return fmt.Sprintf(
		"alter table %s attach partition %s %s",
		quoteQualifiedTable(parentSchema, parentTable),
		quoteQualifiedTable(childSchema, childTable),
		strings.TrimSpace(bound),
	)
}

func buildDetachPartitionSQL(parentSchema, parentTable, childSchema, childTable string) string {
	return fmt.Sprintf(
		"alter table %s detach partition %s",
		quoteQualifiedTable(parentSchema, parentTable),
		quoteQualifiedTable(childSchema, childTable),
	)
}

func buildAddForeignKeySQL(tbl models.TableSchema, fk models.ForeignKey, fkDef string) string {
	target := quoteQualifiedTable(tbl.Schema, tbl.Name)
	conName := quoteIdent(fk.Name)

	if strings.TrimSpace(fkDef) != "" {
		return fmt.Sprintf("alter table %s add constraint %s %s", target, conName, strings.TrimSpace(fkDef))
	}

	cols := make([]string, len(fk.Columns))
	for i, col := range fk.Columns {
		cols[i] = quoteIdent(col)
	}

	refCols := make([]string, len(fk.ReferencedColumns))
	for i, col := range fk.ReferencedColumns {
		refCols[i] = quoteIdent(col)
	}

	return fmt.Sprintf(
		"alter table %s add constraint %s foreign key (%s) references %s (%s)",
		target,
		conName,
		strings.Join(cols, ", "),
		quoteQualifiedTable(fk.ReferencedSchema, fk.ReferencedTable),
		strings.Join(refCols, ", "),
	)
}

// buildSecondaryIndexSQL turns a pg_get_indexdef statement into an idempotent CREATE [UNIQUE] INDEX
// IF NOT EXISTS statement.
func buildSecondaryIndexSQL(idx SecondaryIndex) string {
	def := strings.TrimSpace(idx.Definition)
	if def == "" {
		return ""
	}

	upper := strings.ToUpper(def)
	if strings.Contains(upper, "IF NOT EXISTS") {
		return def
	}

	const (
		prefixUnique = "CREATE UNIQUE INDEX "
		prefixPlain  = "CREATE INDEX "
	)

	switch {
	case strings.HasPrefix(upper, prefixUnique):
		return def[:len(prefixUnique)] + "IF NOT EXISTS " + def[len(prefixUnique):]
	case strings.HasPrefix(upper, prefixPlain):
		return def[:len(prefixPlain)] + "IF NOT EXISTS " + def[len(prefixPlain):]
	default:
		return def
	}
}

func buildDropColumnSQL(schema, table, column string) string {
	return fmt.Sprintf(
		"alter table %s drop column if exists %s",
		quoteQualifiedTable(schema, table),
		quoteIdent(column),
	)
}

func buildAlterColumnTypeSQL(schema, table, column, dataType string) string {
	qCol := quoteIdent(column)

	return fmt.Sprintf(
		"alter table %s alter column %s type %s using %s::%s",
		quoteQualifiedTable(schema, table),
		qCol,
		dataType,
		qCol,
		dataType,
	)
}

func buildDropTableSQL(schema, table string) string {
	return fmt.Sprintf("drop table if exists %s", quoteQualifiedTable(schema, table))
}

// resolveWhereColumns returns the columns of row that find the target row. An exact key
// (singleRow false) must be complete in row and free of NULLs: a key column dropped by the
// masking policy, left out as unchanged TOAST, or nullified would make the WHERE match the wrong
// rows. A whole-row match (singleRow true) uses every identity column present in row and needs at
// least one.
func resolveWhereColumns(identityCols []string, row map[string]any, singleRow bool) ([]string, error) {
	if len(identityCols) == 0 {
		return nil, fmt.Errorf("%w: the source sends no key columns (replica identity nothing, or default without a primary key)",
			ErrNoRowIdentity)
	}

	present := filterPresentCols(identityCols, row)

	if singleRow {
		if len(present) == 0 {
			return nil, fmt.Errorf("%w: the old row has none of the columns", ErrNoRowIdentity)
		}

		return present, nil
	}

	if len(present) < len(identityCols) {
		return nil, fmt.Errorf("%w: key columns (%s) are not all in the row", ErrNoRowIdentity, strings.Join(identityCols, ", "))
	}

	for _, col := range present {
		if row[col] == nil {
			return nil, fmt.Errorf("%w: key column %s is null", ErrNoRowIdentity, col)
		}
	}

	return present, nil
}

func filterComparableCols(cols []string, nonComparableCols map[string]bool) []string {
	if len(cols) == 0 || len(nonComparableCols) == 0 {
		return cols
	}

	out := make([]string, 0, len(cols))

	for _, c := range cols {
		if nonComparableCols[strings.ToLower(c)] {
			continue
		}

		out = append(out, c)
	}

	return out
}

func buildWhereParts(whereCols []string, row map[string]any, columns map[string]targetColumn, args *[]any) []string {
	parts := make([]string, 0, len(whereCols))

	for _, col := range whereCols {
		val := row[col]
		if val == nil {
			parts = append(parts, fmt.Sprintf("%s is null", quoteIdent(col)))

			continue
		}

		*args = append(*args, val)
		parts = append(parts, fmt.Sprintf("%s %s $%d", quoteIdent(col), equalsOperator(columns[col].OperatorSchema), len(*args)))
	}

	return parts
}

func filterPresentCols(cols []string, row map[string]any) []string {
	if len(cols) == 0 || len(row) == 0 {
		return nil
	}

	rowByLower := make(map[string]string, len(row))
	for k := range row {
		rowByLower[strings.ToLower(k)] = k
	}

	var out []string

	for _, col := range cols {
		if actual, ok := rowByLower[strings.ToLower(col)]; ok {
			out = append(out, actual)
		}
	}

	return out
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}

	sort.Strings(keys)

	return keys
}
