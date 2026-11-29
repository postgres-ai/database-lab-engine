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
// ConflictCols is the ON CONFLICT target of inserts. KeyCols is a key that identifies exactly one
// row: the primary key, otherwise the first unique index (in index-name order, the order
// introspection returns them) whose key columns are all NOT NULL. Partial and expression indexes
// never reach UniqueConstraints, so they are never a key.
type tableMeta struct {
	ConflictCols       []string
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
		meta.ConflictCols = append([]string(nil), tbl.PrimaryKey...)
		meta.KeyCols = append([]string(nil), tbl.PrimaryKey...)
	}

	if len(meta.ConflictCols) == 0 && len(tbl.UniqueConstraints) > 0 {
		meta.ConflictCols = append([]string(nil), tbl.UniqueConstraints[0].Columns...)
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
// SingleRow they are a whole-row match bounded to one tuple, otherwise an exact key.
type relationInfo struct {
	RelationID         uint32
	Schema             string
	Table              string
	QualifiedName      string
	ReplicaIdentity    uint8
	Columns            []relationColumn
	ConflictColumns    []string
	IdentityColumns    []string
	SingleRow          bool
	GeneratedCols      map[string]bool
	AlwaysIdentityCols map[string]bool
	NonComparableCols  map[string]bool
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

	// ConflictColumns come strictly from introspected PK/unique indexes (never all columns under
	// REPLICA IDENTITY FULL, which would fail with SQLSTATE 42P10).
	conflictCols := append([]string(nil), meta.ConflictCols...)

	if len(conflictCols) == 0 && msg.ReplicaIdentity != replicaIdentByteFull && len(flaggedCols) > 0 {
		conflictCols = append(conflictCols, flaggedCols...)
	}

	identityCols, singleRow := resolveRowIdentity(msg.ReplicaIdentity, flaggedCols, meta)

	return &relationInfo{
		RelationID:         msg.RelationID,
		Schema:             schema,
		Table:              msg.RelationName,
		QualifiedName:      qn,
		ReplicaIdentity:    msg.ReplicaIdentity,
		Columns:            cols,
		ConflictColumns:    conflictCols,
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
//     part of it and is the exact key; without one every comparable column is matched and the
//     statement is bounded to one tuple (singleRow).
//   - NOTHING flags nothing: no identity, and an UPDATE or DELETE fails with ErrNoRowIdentity.
func resolveRowIdentity(replicaIdentity uint8, flagged []string, meta tableMeta) ([]string, bool) {
	if replicaIdentity != replicaIdentByteFull {
		return append([]string(nil), flagged...), false
	}

	if len(meta.KeyCols) > 0 && containsAllFold(flagged, meta.KeyCols) {
		return append([]string(nil), meta.KeyCols...), false
	}

	return filterComparableCols(flagged, meta.NonComparableCols), true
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

// buildUpsertSQL builds a parameterized INSERT ... ON CONFLICT DO UPDATE (or plain INSERT
// when no primary/unique constraint exists) for a masked row. Generated columns are omitted,
// and GENERATED ALWAYS identity columns emit OVERRIDING SYSTEM VALUE.
func buildUpsertSQL(
	schema, table string,
	row map[string]any,
	conflictCols []string,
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

	base := fmt.Sprintf(
		"insert into %s (%s)%s values (%s)",
		quoteQualifiedTable(schema, table),
		strings.Join(quotedCols, ", "),
		overrideClause,
		strings.Join(placeholders, ", "),
	)

	presentKeys := filterPresentCols(conflictCols, row)
	if len(presentKeys) == 0 {
		return base, args, nil
	}

	keySet := make(map[string]bool, len(presentKeys))
	quotedKeys := make([]string, len(presentKeys))

	for i, k := range presentKeys {
		keySet[strings.ToLower(k)] = true
		quotedKeys[i] = quoteIdent(k)
	}

	var updates []string

	for _, col := range cols {
		colLower := strings.ToLower(col)
		if keySet[colLower] {
			continue
		}

		if alwaysIdentityCols != nil && alwaysIdentityCols[colLower] {
			continue
		}

		q := quoteIdent(col)
		updates = append(updates, fmt.Sprintf("%s = excluded.%s", q, q))
	}

	if len(updates) == 0 {
		return fmt.Sprintf("%s on conflict (%s) do nothing", base, strings.Join(quotedKeys, ", ")), args, nil
	}

	return fmt.Sprintf(
		"%s on conflict (%s) do update set %s",
		base,
		strings.Join(quotedKeys, ", "),
		strings.Join(updates, ", "),
	), args, nil
}

// buildUpdateSQL builds a parameterized UPDATE statement whose WHERE matches identityCols in
// oldRow (the old tuple the source sent when the key changed or under REPLICA IDENTITY FULL) or,
// without an old tuple, in newRow. SET skips unchanged TOAST, generated, and GENERATED ALWAYS
// identity columns. When singleRow is true (REPLICA IDENTITY FULL without a usable key), the
// update is bounded via ctid limit 1 to match PostgreSQL native single-tuple logical replication
// semantics. A row identity that cannot find one row fails with ErrNoRowIdentity.
func buildUpdateSQL(
	schema, table string,
	newRow map[string]any,
	oldRow map[string]any,
	identityCols []string,
	unchangedToast map[string]bool,
	generatedCols map[string]bool,
	alwaysIdentityCols map[string]bool,
	nonComparableCols map[string]bool,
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

	whereCols, err := resolveWhereColumns(identityCols, whereSource, nonComparableCols, singleRow)
	if err != nil {
		return "", nil, fmt.Errorf("build update for %s.%s: %w", schema, table, err)
	}

	args := make([]any, 0, len(setCols)+len(whereCols))
	setParts := make([]string, 0, len(setCols))

	for _, col := range setCols {
		args = append(args, newRow[col])
		setParts = append(setParts, fmt.Sprintf("%s = $%d", quoteIdent(col), len(args)))
	}

	whereParts := buildWhereParts(whereCols, whereSource, &args)
	target := quoteQualifiedTable(schema, table)

	if singleRow {
		query := fmt.Sprintf(
			"update %s set %s where ctid in (select ctid from %s where %s limit 1)",
			target,
			strings.Join(setParts, ", "),
			target,
			strings.Join(whereParts, " and "),
		)

		return query, args, nil
	}

	query := fmt.Sprintf(
		"update %s set %s where %s",
		target,
		strings.Join(setParts, ", "),
		strings.Join(whereParts, " and "),
	)

	return query, args, nil
}

// buildDeleteSQL builds a parameterized DELETE statement matching identityCols in the old tuple.
// When singleRow is true (REPLICA IDENTITY FULL without a usable key), bounds deletion to one
// matching tuple. A row identity that cannot find one row fails with ErrNoRowIdentity.
func buildDeleteSQL(
	schema, table string,
	oldRow map[string]any,
	identityCols []string,
	nonComparableCols map[string]bool,
	singleRow bool,
) (string, []any, error) {
	whereCols, err := resolveWhereColumns(identityCols, oldRow, nonComparableCols, singleRow)
	if err != nil {
		return "", nil, fmt.Errorf("build delete for %s.%s: %w", schema, table, err)
	}

	args := make([]any, 0, len(whereCols))
	whereParts := buildWhereParts(whereCols, oldRow, &args)
	target := quoteQualifiedTable(schema, table)

	if singleRow {
		query := fmt.Sprintf(
			"delete from %s where ctid in (select ctid from %s where %s limit 1)",
			target,
			target,
			strings.Join(whereParts, " and "),
		)

		return query, args, nil
	}

	query := fmt.Sprintf(
		"delete from %s where %s",
		target,
		strings.Join(whereParts, " and "),
	)

	return query, args, nil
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

		if droppedCols != nil && droppedCols[strings.ToLower(strings.TrimSpace(col.Name))] {
			continue
		}

		def := fmt.Sprintf("%s %s", quoteIdent(col.Name), col.DataType)
		if !col.Nullable {
			def += " not null"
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

func buildAddColumnSQL(schema, table string, col models.ColumnSchema) string {
	return fmt.Sprintf(
		"alter table %s add column if not exists %s %s",
		quoteQualifiedTable(schema, table),
		quoteIdent(col.Name),
		col.DataType,
	)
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
// rows. A whole-row match (singleRow true) uses every identity column present in row that
// supports equality and needs at least one.
func resolveWhereColumns(
	identityCols []string,
	row map[string]any,
	nonComparableCols map[string]bool,
	singleRow bool,
) ([]string, error) {
	if len(identityCols) == 0 {
		return nil, fmt.Errorf("%w: the source sends no key columns (replica identity nothing, or default without a primary key)",
			ErrNoRowIdentity)
	}

	present := filterPresentCols(identityCols, row)

	if singleRow {
		cols := filterComparableCols(present, nonComparableCols)
		if len(cols) == 0 {
			return nil, fmt.Errorf("%w: the old row has no column that supports equality", ErrNoRowIdentity)
		}

		return cols, nil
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

func buildWhereParts(whereCols []string, row map[string]any, args *[]any) []string {
	parts := make([]string, 0, len(whereCols))

	for _, col := range whereCols {
		val := row[col]
		if val == nil {
			parts = append(parts, fmt.Sprintf("%s is null", quoteIdent(col)))

			continue
		}

		*args = append(*args, val)
		parts = append(parts, fmt.Sprintf("%s = $%d", quoteIdent(col), len(*args)))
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
