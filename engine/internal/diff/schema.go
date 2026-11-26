/*
2026 © Postgres.ai
*/

// Package diff compares the schema and the data volume of two clones and turns the
// difference into migration SQL and PostgREST compatibility warnings.
package diff

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

// Querier runs catalog queries; *pgx.Conn and pgx.Tx satisfy it.
type Querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// DefaultExcludedSchemas are the system schemas never compared.
var DefaultExcludedSchemas = []string{"pg_catalog", "information_schema", "pg_toast"}

// ObjectKey identifies a schema-qualified object.
type ObjectKey struct {
	Schema string
	Name   string
}

func (k ObjectKey) compare(o ObjectKey) int {
	return cmp.Or(cmp.Compare(k.Schema, o.Schema), cmp.Compare(k.Name, o.Name))
}

// SchemaSnapshot is the catalog state of one database restricted to the compared schemas.
type SchemaSnapshot struct {
	Schemas   map[string]struct{}
	Tables    map[ObjectKey]*Table
	Views     map[ObjectKey]*View
	Functions map[ObjectKey]*Function
	Enums     map[ObjectKey]*Enum
}

// NewSchemaSnapshot returns an empty snapshot.
func NewSchemaSnapshot() *SchemaSnapshot {
	return &SchemaSnapshot{
		Schemas:   map[string]struct{}{},
		Tables:    map[ObjectKey]*Table{},
		Views:     map[ObjectKey]*View{},
		Functions: map[ObjectKey]*Function{},
		Enums:     map[ObjectKey]*Enum{},
	}
}

// Table is a regular or partitioned table.
type Table struct {
	Schema            string
	Name              string
	RLSEnabled        bool
	RLSForced         bool
	PartitionBy       string
	PartitionOfSchema string
	PartitionOfName   string
	PartitionBound    string
	Columns           []Column
	Indexes           map[string]Index
	Constraints       map[string]Constraint
	Policies          map[string]Policy
}

func (t *Table) partitionSpec() *models.PartitionSpec {
	if t.PartitionBy == "" && t.PartitionOfName == "" && t.PartitionBound == "" {
		return nil
	}

	return &models.PartitionSpec{
		PartitionBy:       t.PartitionBy,
		PartitionOfSchema: t.PartitionOfSchema,
		PartitionOfName:   t.PartitionOfName,
		PartitionBound:    t.PartitionBound,
	}
}

// NewTable returns a table with initialized collections.
func NewTable(schema, name string) *Table {
	return &Table{
		Schema: schema, Name: name,
		Indexes: map[string]Index{}, Constraints: map[string]Constraint{}, Policies: map[string]Policy{},
	}
}

// Column is a table or view column in attribute order.
type Column struct {
	Name string
	models.ColumnSpec
}

// Index is an index that does not back a primary key, unique or exclusion constraint.
type Index struct {
	Name string
	Def  string
}

// Constraint is a table constraint with its pg_get_constraintdef definition.
type Constraint struct {
	Name string
	Type string
	Def  string
}

// Policy is a row level security policy.
type Policy struct {
	Name string
	models.PolicySpec
}

// View is a view or a materialized view.
type View struct {
	Schema       string
	Name         string
	Def          string
	Materialized bool
	Options      []string
	Columns      []Column
}

// Function is a function or procedure; Key uses the argument types only (without parameter names)
// to match PostgreSQL overload identity.
type Function struct {
	Schema            string
	Name              string
	Arguments         string
	IdentityArguments string
	Result            string
	Kind              string
	Def               string
}

// IdentityArgs returns the types-only argument list used to identify the overload.
func (f *Function) IdentityArgs() string {
	if f.IdentityArguments != "" {
		return f.IdentityArguments
	}

	return identityArgTypes(f.Arguments)
}

// Key returns the snapshot key of the function, keyed by schema, name, and argument types only.
func (f *Function) Key() ObjectKey {
	return ObjectKey{Schema: f.Schema, Name: f.Name + "(" + f.IdentityArgs() + ")"}
}

var multiWordTypes = []string{
	"character varying", "double precision", "timestamp with time zone", "timestamp without time zone",
	"time with time zone", "time without time zone", "bit varying",
}

// identityArgTypes extracts the comma-separated input argument types from a
// pg_get_function_identity_arguments string when oidvectortypes was not loaded directly.
func identityArgTypes(args string) string {
	if strings.TrimSpace(args) == "" {
		return ""
	}

	parts := splitTopLevelComma(args)
	types := make([]string, 0, len(parts))

	for _, part := range parts {
		if typ, ok := extractArgType(part); ok {
			types = append(types, typ)
		}
	}

	return strings.Join(types, ", ")
}

func splitTopLevelComma(s string) []string {
	var parts []string

	depth := 0
	inQuotes := false
	start := 0

	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '"':
			inQuotes = !inQuotes
		case '(':
			if !inQuotes {
				depth++
			}
		case ')':
			if !inQuotes && depth > 0 {
				depth--
			}
		case ',':
			if !inQuotes && depth == 0 {
				parts = append(parts, s[start:i])
				start = i + 1
			}
		}
	}

	parts = append(parts, s[start:])

	return parts
}

func extractArgType(arg string) (string, bool) {
	s := strings.TrimSpace(arg)
	if s == "" {
		return "", false
	}

	upper := strings.ToUpper(s)

	switch {
	case strings.HasPrefix(upper, "OUT "):
		return "", false
	case strings.HasPrefix(upper, "INOUT "):
		s = strings.TrimSpace(s[len("INOUT "):])
	case strings.HasPrefix(upper, "IN "):
		s = strings.TrimSpace(s[len("IN "):])
	case strings.HasPrefix(upper, "VARIADIC "):
		s = strings.TrimSpace(s[len("VARIADIC "):])
	}

	if strings.HasPrefix(s, `"`) {
		if rest, ok := skipQuotedIdent(s); ok {
			return rest, true
		}

		return s, true
	}

	lower := strings.ToLower(s)
	for _, mw := range multiWordTypes {
		if strings.HasPrefix(lower, mw) {
			return s, true
		}
	}

	if _, rest, ok := strings.Cut(s, " "); ok {
		return strings.TrimSpace(rest), true
	}

	return s, true
}

func skipQuotedIdent(s string) (string, bool) {
	for i := 1; i < len(s); i++ {
		if s[i] != '"' {
			continue
		}

		if i+1 < len(s) && s[i+1] == '"' {
			i++
			continue
		}

		rest := strings.TrimSpace(s[i+1:])
		if rest != "" && !strings.HasPrefix(rest, ".") && !strings.HasPrefix(rest, "[") {
			return rest, true
		}

		return "", false
	}

	return "", false
}

// Enum is an enum type with labels in sort order.
type Enum struct {
	Schema string
	Name   string
	Labels []string
}

const notExtensionMember = `not exists (select 1 from pg_depend d where d.classid = '%s'::regclass and d.objid = %s and d.deptype = 'e')`

var notExtensionClass = fmt.Sprintf(notExtensionMember, "pg_class", "c.oid")

const emptySearchPath = `select pg_catalog.set_config('search_path', '', false)`

var (
	schemasQuery = `select n.nspname from pg_namespace n
where n.nspname <> all($1) and n.nspname not like 'pg\_temp\_%' and n.nspname not like 'pg\_toast\_temp\_%'
  and (cardinality($2::text[]) = 0 or n.nspname = any($2))
  and ` + fmt.Sprintf(notExtensionMember, "pg_namespace", "n.oid") + `
order by 1`

	tablesQuery = `select n.nspname, c.relname, c.relrowsecurity, c.relforcerowsecurity,
  case when c.relkind = 'p' then coalesce(pg_get_partkeydef(c.oid), '') else '' end,
  coalesce(pn.nspname, ''), coalesce(pc.relname, ''),
  case when c.relispartition then coalesce(pg_get_expr(c.relpartbound, c.oid), '') else '' end
from pg_class c
join pg_namespace n on n.oid = c.relnamespace
left join pg_inherits inh on inh.inhrelid = c.oid and c.relispartition
left join pg_class pc on pc.oid = inh.inhparent
left join pg_namespace pn on pn.oid = pc.relnamespace
where c.relkind in ('r', 'p') and n.nspname = any($1) and ` + notExtensionClass

	viewsQuery = `select v.schemaname, v.viewname, v.definition, false, coalesce(c.reloptions, array[]::text[])
from pg_views v join pg_namespace n on n.nspname = v.schemaname join pg_class c on c.relnamespace = n.oid and c.relname = v.viewname
where v.schemaname = any($1) and ` + notExtensionClass + `
union all
select v.schemaname, v.matviewname, v.definition, true, coalesce(c.reloptions, array[]::text[])
from pg_matviews v join pg_namespace n on n.nspname = v.schemaname join pg_class c on c.relnamespace = n.oid and c.relname = v.matviewname
where v.schemaname = any($1) and ` + notExtensionClass

	// attidentity (10+) and attgenerated (12+) are read through to_jsonb to keep older servers working.
	columnsQuery = `select n.nspname, c.relname, a.attname, format_type(a.atttypid, a.atttypmod), a.attnotnull,
  case when coalesce(to_jsonb(a) ->> 'attgenerated', '') = 's' then '' else coalesce(pg_get_expr(ad.adbin, ad.adrelid), '') end,
  case coalesce(to_jsonb(a) ->> 'attidentity', '') when 'a' then 'always' when 'd' then 'by default' else '' end,
  case when coalesce(to_jsonb(a) ->> 'attgenerated', '') = 's' then coalesce(pg_get_expr(ad.adbin, ad.adrelid), '') else '' end
from pg_attribute a
join pg_class c on c.oid = a.attrelid
join pg_namespace n on n.oid = c.relnamespace
left join pg_attrdef ad on ad.adrelid = a.attrelid and ad.adnum = a.attnum
where c.relkind in ('r', 'p', 'v', 'm') and a.attnum > 0 and not a.attisdropped and n.nspname = any($1)
order by n.nspname, c.relname, a.attnum`

	indexesQuery = `select n.nspname, t.relname, i.relname, pg_get_indexdef(i.oid)
from pg_index x
join pg_class i on i.oid = x.indexrelid
join pg_class t on t.oid = x.indrelid
join pg_namespace n on n.oid = t.relnamespace
where t.relkind in ('r', 'p') and n.nspname = any($1)
  and not exists (select 1 from pg_constraint k
    where k.conindid = x.indexrelid and k.conrelid = x.indrelid and k.contype in ('p', 'u', 'x'))`

	constraintsQuery = `select n.nspname, t.relname, k.conname, k.contype::text, pg_get_constraintdef(k.oid)
from pg_constraint k
join pg_class t on t.oid = k.conrelid
join pg_namespace n on n.oid = t.relnamespace
where t.relkind in ('r', 'p') and k.contype in ('p', 'u', 'f', 'c', 'x') and n.nspname = any($1)`

	policiesQuery = `select n.nspname, c.relname, p.polname,
  case p.polcmd when 'r' then 'select' when 'a' then 'insert' when 'w' then 'update' when 'd' then 'delete' else 'all' end,
  p.polpermissive,
  case when p.polroles = '{0}'::oid[] then array['public']::text[]
    else array(select r.rolname::text from pg_roles r where r.oid = any(p.polroles) order by 1) end,
  coalesce(pg_get_expr(p.polqual, p.polrelid), ''), coalesce(pg_get_expr(p.polwithcheck, p.polrelid), '')
from pg_policy p
join pg_class c on c.oid = p.polrelid
join pg_namespace n on n.oid = c.relnamespace
where n.nspname = any($1)`

	// prokind (11+) and proisagg (before 11) are read through to_jsonb for the same reason.
	functionsQuery = `select n.nspname, p.proname, pg_get_function_identity_arguments(p.oid), oidvectortypes(p.proargtypes),
  coalesce(pg_get_function_result(p.oid), ''), coalesce(to_jsonb(p) ->> 'prokind', 'f'), pg_get_functiondef(p.oid)
from pg_proc p join pg_namespace n on n.oid = p.pronamespace
where coalesce(to_jsonb(p) ->> 'prokind', 'f') in ('f', 'p') and coalesce((to_jsonb(p) ->> 'proisagg')::bool, false) = false
  and n.nspname = any($1) and ` + fmt.Sprintf(notExtensionMember, "pg_proc", "p.oid")

	enumsQuery = `select n.nspname, t.typname, array_agg(e.enumlabel::text order by e.enumsortorder)
from pg_type t
join pg_enum e on e.enumtypid = t.oid
join pg_namespace n on n.oid = t.typnamespace
where n.nspname = any($1) and ` + fmt.Sprintf(notExtensionMember, "pg_type", "t.oid") + `
group by n.nspname, t.typname`
)

// Introspect reads the catalog of the database behind q. An empty schemas list compares every
// schema except DefaultExcludedSchemas, temporary schemas and schemas owned by extensions.
// Objects that belong to extensions are skipped. It empties search_path for the session (or the
// transaction q runs in) so that every deparsed definition is schema-qualified.
func Introspect(ctx context.Context, q Querier, schemas []string) (*SchemaSnapshot, error) {
	snap := NewSchemaSnapshot()
	names := []string{}

	if err := queryRows(ctx, q, emptySearchPath, nil, func(pgx.Rows) error { return nil }); err != nil {
		return nil, fmt.Errorf("failed to reset search_path: %w", err)
	}

	err := queryRows(ctx, q, schemasQuery, []any{DefaultExcludedSchemas, nonNil(schemas)}, func(rows pgx.Rows) error {
		var name string
		if err := rows.Scan(&name); err != nil {
			return err
		}

		names = append(names, name)
		snap.Schemas[name] = struct{}{}

		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("failed to list schemas: %w", err)
	}

	loaders := []struct {
		what  string
		query string
		load  func(pgx.Rows) error
	}{
		{what: "tables", query: tablesQuery, load: snap.loadTable},
		{what: "views", query: viewsQuery, load: snap.loadView},
		{what: "columns", query: columnsQuery, load: snap.loadColumn},
		{what: "indexes", query: indexesQuery, load: snap.loadIndex},
		{what: "constraints", query: constraintsQuery, load: snap.loadConstraint},
		{what: "policies", query: policiesQuery, load: snap.loadPolicy},
		{what: "functions", query: functionsQuery, load: snap.loadFunction},
		{what: "enums", query: enumsQuery, load: snap.loadEnum},
	}

	for _, l := range loaders {
		if err := queryRows(ctx, q, l.query, []any{names}, l.load); err != nil {
			return nil, fmt.Errorf("failed to load %s: %w", l.what, err)
		}
	}

	return snap, nil
}

func nonNil(list []string) []string {
	if list == nil {
		return []string{}
	}

	return list
}

func queryRows(ctx context.Context, q Querier, sql string, args []any, fn func(pgx.Rows) error) error {
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return err
	}

	defer rows.Close()

	for rows.Next() {
		if err := fn(rows); err != nil {
			return err
		}
	}

	return rows.Err()
}

func (s *SchemaSnapshot) loadTable(rows pgx.Rows) error {
	var schema, name, partBy, partOfSchema, partOfName, partBound string

	var enabled, forced bool

	if err := rows.Scan(&schema, &name, &enabled, &forced, &partBy, &partOfSchema, &partOfName, &partBound); err != nil {
		return err
	}

	t := NewTable(schema, name)
	t.RLSEnabled, t.RLSForced = enabled, forced
	t.PartitionBy, t.PartitionOfSchema, t.PartitionOfName, t.PartitionBound = partBy, partOfSchema, partOfName, partBound
	s.Tables[ObjectKey{Schema: schema, Name: name}] = t

	return nil
}

func (s *SchemaSnapshot) loadView(rows pgx.Rows) error {
	v := &View{}
	if err := rows.Scan(&v.Schema, &v.Name, &v.Def, &v.Materialized, &v.Options); err != nil {
		return err
	}

	if len(v.Options) == 0 {
		v.Options = nil
	}

	slices.Sort(v.Options)

	s.Views[ObjectKey{Schema: v.Schema, Name: v.Name}] = v

	return nil
}

func (s *SchemaSnapshot) loadColumn(rows pgx.Rows) error {
	var schema, rel string

	var col Column

	if err := rows.Scan(&schema, &rel, &col.Name, &col.Type, &col.NotNull, &col.Default, &col.Identity, &col.Generated); err != nil {
		return err
	}

	key := ObjectKey{Schema: schema, Name: rel}

	if t, ok := s.Tables[key]; ok {
		t.Columns = append(t.Columns, col)
		return nil
	}

	if v, ok := s.Views[key]; ok {
		v.Columns = append(v.Columns, col)
	}

	return nil
}

func (s *SchemaSnapshot) loadIndex(rows pgx.Rows) error {
	var schema, rel string

	var idx Index

	if err := rows.Scan(&schema, &rel, &idx.Name, &idx.Def); err != nil {
		return err
	}

	if t, ok := s.Tables[ObjectKey{Schema: schema, Name: rel}]; ok {
		t.Indexes[idx.Name] = idx
	}

	return nil
}

func (s *SchemaSnapshot) loadConstraint(rows pgx.Rows) error {
	var schema, rel, kind string

	var con Constraint

	if err := rows.Scan(&schema, &rel, &con.Name, &kind, &con.Def); err != nil {
		return err
	}

	con.Type = constraintTypes[kind]

	if t, ok := s.Tables[ObjectKey{Schema: schema, Name: rel}]; ok {
		t.Constraints[con.Name] = con
	}

	return nil
}

var constraintTypes = map[string]string{
	"p": ConstraintPrimaryKey, "u": ConstraintUnique, "f": ConstraintForeignKey, "c": ConstraintCheck, "x": ConstraintExclusion,
}

// Constraint types reported in Constraint.Type.
const (
	ConstraintPrimaryKey = "primary key"
	ConstraintUnique     = "unique"
	ConstraintForeignKey = "foreign key"
	ConstraintCheck      = "check"
	ConstraintExclusion  = "exclusion"
)

func (s *SchemaSnapshot) loadPolicy(rows pgx.Rows) error {
	var schema, rel string

	var p Policy

	if err := rows.Scan(&schema, &rel, &p.Name, &p.Command, &p.Permissive, &p.Roles, &p.Using, &p.WithCheck); err != nil {
		return err
	}

	if t, ok := s.Tables[ObjectKey{Schema: schema, Name: rel}]; ok {
		t.Policies[p.Name] = p
	}

	return nil
}

func (s *SchemaSnapshot) loadFunction(rows pgx.Rows) error {
	var kind string

	f := &Function{}
	if err := rows.Scan(&f.Schema, &f.Name, &f.Arguments, &f.IdentityArguments, &f.Result, &kind, &f.Def); err != nil {
		return err
	}

	f.Kind = functionKinds[kind]
	s.Functions[f.Key()] = f

	return nil
}

// Function kinds reported in Function.Kind.
const (
	KindFunction  = "function"
	KindProcedure = "procedure"
)

var functionKinds = map[string]string{"f": KindFunction, "p": KindProcedure}

func (s *SchemaSnapshot) loadEnum(rows pgx.Rows) error {
	e := &Enum{}
	if err := rows.Scan(&e.Schema, &e.Name, &e.Labels); err != nil {
		return err
	}

	s.Enums[ObjectKey{Schema: e.Schema, Name: e.Name}] = e

	return nil
}

// DiffSchemas compares two snapshots; src is the baseline and dst the changed side.
// The result is sorted by schema and name, so equal inputs give equal outputs.
func DiffSchemas(src, dst *SchemaSnapshot) models.SchemaDiff {
	d := models.SchemaDiff{
		Schemas:   []models.SchemaObjectDiff{},
		Tables:    []models.TableDiff{},
		Views:     []models.ViewDiff{},
		Functions: []models.FunctionDiff{},
		Enums:     []models.EnumDiff{},
	}

	for _, name := range unionNames(src.Schemas, dst.Schemas) {
		_, inSrc := src.Schemas[name]
		_, inDst := dst.Schemas[name]

		if change, ok := presence(inSrc, inDst); ok {
			d.Schemas = append(d.Schemas, models.SchemaObjectDiff{Name: name, Change: change})
		}
	}

	for _, key := range unionKeys(src.Tables, dst.Tables) {
		if td, ok := diffTable(src.Tables[key], dst.Tables[key]); ok {
			d.Tables = append(d.Tables, td)
		}
	}

	for _, key := range unionKeys(src.Views, dst.Views) {
		if vd, ok := diffView(src.Views[key], dst.Views[key]); ok {
			d.Views = append(d.Views, vd)
		}
	}

	for _, key := range unionKeys(src.Functions, dst.Functions) {
		if fd, ok := diffFunction(src.Functions[key], dst.Functions[key]); ok {
			d.Functions = append(d.Functions, fd)
		}
	}

	for _, key := range unionKeys(src.Enums, dst.Enums) {
		if ed, ok := diffEnum(src.Enums[key], dst.Enums[key]); ok {
			d.Enums = append(d.Enums, ed)
		}
	}

	return d
}

// presence classifies an object found on one side only; ok is false when it exists on both.
func presence(inSrc, inDst bool) (models.DiffChange, bool) {
	switch {
	case inSrc && !inDst:
		return models.DiffDropped, true
	case !inSrc && inDst:
		return models.DiffAdded, true
	default:
		return "", false
	}
}

func unionKeys[V any](a, b map[ObjectKey]V) []ObjectKey {
	keys := make([]ObjectKey, 0, len(a)+len(b))

	for k := range a {
		keys = append(keys, k)
	}

	for k := range b {
		if _, ok := a[k]; !ok {
			keys = append(keys, k)
		}
	}

	slices.SortFunc(keys, ObjectKey.compare)

	return keys
}

func unionNames[V any](a, b map[string]V) []string {
	names := make([]string, 0, len(a)+len(b))

	for k := range a {
		names = append(names, k)
	}

	for k := range b {
		if _, ok := a[k]; !ok {
			names = append(names, k)
		}
	}

	slices.Sort(names)

	return names
}
