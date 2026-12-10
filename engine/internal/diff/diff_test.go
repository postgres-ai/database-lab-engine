/*
2026 © Postgres.ai
*/

package diff

import (
	"context"
	"errors"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

type fakeRows struct {
	data [][]any
	pos  int
}

func (r *fakeRows) Close()                                       {}
func (r *fakeRows) Err() error                                   { return nil }
func (r *fakeRows) CommandTag() pgconn.CommandTag                { return pgconn.CommandTag{} }
func (r *fakeRows) FieldDescriptions() []pgconn.FieldDescription { return nil }
func (r *fakeRows) Values() ([]any, error)                       { return r.data[r.pos-1], nil }
func (r *fakeRows) RawValues() [][]byte                          { return nil }
func (r *fakeRows) Conn() *pgx.Conn                              { return nil }
func (r *fakeRows) TypeMap() *pgtype.Map                         { return nil }

func (r *fakeRows) Next() bool {
	r.pos++
	return r.pos <= len(r.data)
}

func (r *fakeRows) Scan(dest ...any) error {
	row := r.data[r.pos-1]
	if len(row) != len(dest) {
		return errors.New("column count mismatch")
	}

	for i, d := range dest {
		reflect.ValueOf(d).Elem().Set(reflect.ValueOf(row[i]))
	}

	return nil
}

type fakeQuerier struct {
	results map[string][][]any
	fail    string
	queries []string
}

func (q *fakeQuerier) Query(_ context.Context, sql string, _ ...any) (pgx.Rows, error) {
	q.queries = append(q.queries, sql)

	if q.fail != "" && strings.Contains(sql, q.fail) {
		return nil, errors.New("boom")
	}

	return &fakeRows{data: q.results[sql]}, nil
}

func col(name, typ string) Column {
	return Column{Name: name, ColumnSpec: models.ColumnSpec{Type: typ}}
}

func table(schema, name string, cols ...Column) *Table {
	t := NewTable(schema, name)
	t.Columns = cols

	return t
}

func snapshot(tables ...*Table) *SchemaSnapshot {
	s := NewSchemaSnapshot()
	s.Schemas["public"] = struct{}{}

	for _, t := range tables {
		s.Tables[ObjectKey{Schema: t.Schema, Name: t.Name}] = t
		s.Schemas[t.Schema] = struct{}{}
	}

	return s
}

func addFunction(s *SchemaSnapshot, f *Function) {
	s.Functions[f.Key()] = f
}

func addView(s *SchemaSnapshot, v *View) {
	s.Views[ObjectKey{Schema: v.Schema, Name: v.Name}] = v
}

func TestDiffIntrospect_LoadsSnapshot(t *testing.T) {
	q := &fakeQuerier{results: map[string][][]any{
		schemasQuery: {{"public"}, {"app"}},
		tablesQuery: {
			{"public", "users", true, false, "", "", "", ""},
			{"public", "events", false, false, "RANGE (created_at)", "", "", ""},
			{"public", "events_2026", false, false, "", "public", "events", "FOR VALUES FROM ('2026-01-01') TO ('2027-01-01')"},
		},
		viewsQuery: {{"public", "v_users", " SELECT id FROM public.users;", false, []string{"security_invoker=true", "security_barrier=true"}}},
		columnsQuery: {
			{"public", "users", "id", "bigint", true, "", "always", ""},
			{"public", "users", "email", "text", false, "'x'::text", "", ""},
			{"public", "v_users", "id", "bigint", false, "", "", ""},
			{"public", "orphan", "id", "bigint", false, "", "", ""},
		},
		indexesQuery:     {{"public", "users", "users_email_idx", "CREATE INDEX users_email_idx ON public.users USING btree (email)"}},
		constraintsQuery: {{"public", "users", "users_pkey", "p", "PRIMARY KEY (id)"}},
		policiesQuery:    {{"public", "users", "p_read", "select", true, []string{"public"}, "true", ""}},
		functionsQuery:   {{"public", "f", "a integer", "integer", "integer", "f", "CREATE OR REPLACE FUNCTION public.f(a integer)"}},
		enumsQuery:       {{"public", "mood", []string{"sad", "happy"}}},
	}}

	snap, err := Introspect(context.Background(), q, nil)
	require.NoError(t, err)

	assert.Equal(t, emptySearchPath, q.queries[0])
	assert.Len(t, snap.Schemas, 2)

	users := snap.Tables[ObjectKey{Schema: "public", Name: "users"}]
	require.NotNil(t, users)
	assert.True(t, users.RLSEnabled)
	assert.Equal(t, []Column{
		{Name: "id", ColumnSpec: models.ColumnSpec{Type: "bigint", NotNull: true, Identity: "always"}},
		{Name: "email", ColumnSpec: models.ColumnSpec{Type: "text", Default: "'x'::text"}},
	}, users.Columns)
	assert.Equal(t, ConstraintPrimaryKey, users.Constraints["users_pkey"].Type)
	assert.Contains(t, users.Indexes, "users_email_idx")
	assert.Equal(t, []string{"public"}, users.Policies["p_read"].Roles)

	events := snap.Tables[ObjectKey{Schema: "public", Name: "events"}]
	require.NotNil(t, events)
	assert.Equal(t, "RANGE (created_at)", events.PartitionBy)

	eventsPart := snap.Tables[ObjectKey{Schema: "public", Name: "events_2026"}]
	require.NotNil(t, eventsPart)
	assert.Equal(t, "public", eventsPart.PartitionOfSchema)
	assert.Equal(t, "events", eventsPart.PartitionOfName)
	assert.Equal(t, "FOR VALUES FROM ('2026-01-01') TO ('2027-01-01')", eventsPart.PartitionBound)

	view := snap.Views[ObjectKey{Schema: "public", Name: "v_users"}]
	require.NotNil(t, view)
	assert.Len(t, view.Columns, 1)
	assert.Equal(t, []string{"security_barrier=true", "security_invoker=true"}, view.Options)

	fn := snap.Functions[ObjectKey{Schema: "public", Name: "f(integer)"}]
	require.NotNil(t, fn)
	assert.Equal(t, KindFunction, fn.Kind)
	assert.Equal(t, "a integer", fn.Arguments)
	assert.Equal(t, "integer", fn.IdentityArguments)
	assert.Equal(t, []string{"sad", "happy"}, snap.Enums[ObjectKey{Schema: "public", Name: "mood"}].Labels)
}

func TestDiffIntrospect_ReportsFailingQuery(t *testing.T) {
	testCases := []struct {
		fail string
		want string
	}{
		{fail: "set_config", want: "search_path"},
		{fail: "from pg_namespace n\nwhere", want: "schemas"},
		{fail: "from pg_policy", want: "policies"},
		{fail: "pg_enum", want: "enums"},
	}

	for _, tc := range testCases {
		t.Run(tc.want, func(t *testing.T) {
			_, err := Introspect(context.Background(), &fakeQuerier{fail: tc.fail}, nil)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

func TestDiffSchemas_NoChanges(t *testing.T) {
	build := func() *SchemaSnapshot { return snapshot(table("public", "users", col("id", "bigint"))) }

	d := DiffSchemas(build(), build())
	assert.True(t, d.IsEmpty())
	assert.Empty(t, GenerateMigrationSQL(d))
}

func TestDiffSchemas_SchemasAndTables(t *testing.T) {
	src := snapshot(table("public", "keep", col("id", "int")), table("public", "gone", col("id", "int")), table("old", "x"))
	dst := snapshot(table("public", "keep", col("id", "int")), table("public", "fresh", col("id", "int")), table("app", "y"))

	d := DiffSchemas(src, dst)

	assert.Equal(t, []models.SchemaObjectDiff{{Name: "app", Change: models.DiffAdded}, {Name: "old", Change: models.DiffDropped}}, d.Schemas)

	got := make([]string, 0, len(d.Tables))
	for _, td := range d.Tables {
		got = append(got, td.Schema+"."+td.Name+":"+string(td.Change))
	}

	assert.Equal(t, []string{"app.y:added", "old.x:dropped", "public.fresh:added", "public.gone:dropped"}, got)
	assert.Len(t, d.Tables[2].Columns, 1)
	assert.Equal(t, models.DiffAdded, d.Tables[2].Columns[0].Change)
	assert.Empty(t, d.Tables[3].Columns)
}

func TestDiffSchemas_Columns(t *testing.T) {
	spec := func(typ string, notNull bool, def string) models.ColumnSpec {
		return models.ColumnSpec{Type: typ, NotNull: notNull, Default: def}
	}

	testCases := []struct {
		name    string
		src     models.ColumnSpec
		dst     models.ColumnSpec
		changed []string
	}{
		{name: "type", src: spec("integer", false, ""), dst: spec("bigint", false, ""), changed: []string{models.ColumnTypeChanged}},
		{name: "nullability", src: spec("text", false, ""), dst: spec("text", true, ""), changed: []string{models.ColumnNullableChanged}},
		{name: "default", src: spec("text", false, ""), dst: spec("text", false, "'a'"), changed: []string{models.ColumnDefaultChanged}},
		{name: "all", src: spec("int", false, "1"), dst: spec("text", true, ""), changed: []string{"type", "nullability", "default"}},
		{name: "identity", src: spec("int", true, ""), dst: models.ColumnSpec{Type: "int", NotNull: true, Identity: "always"},
			changed: []string{models.ColumnIdentityChanged}},
		{name: "unchanged", src: spec("text", true, "'x'"), dst: spec("text", true, "'x'")},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			src := snapshot(table("public", "t", Column{Name: "c", ColumnSpec: tc.src}))
			dst := snapshot(table("public", "t", Column{Name: "c", ColumnSpec: tc.dst}))

			d := DiffSchemas(src, dst)
			if tc.changed == nil {
				assert.True(t, d.IsEmpty())
				return
			}

			require.Len(t, d.Tables, 1)
			require.Len(t, d.Tables[0].Columns, 1)
			assert.Equal(t, models.DiffModified, d.Tables[0].Columns[0].Change)
			assert.Equal(t, tc.changed, d.Tables[0].Columns[0].Changed)
			assert.Equal(t, tc.src, *d.Tables[0].Columns[0].Source)
			assert.Equal(t, tc.dst, *d.Tables[0].Columns[0].Target)
		})
	}
}

func TestDiffSchemas_ColumnOrder(t *testing.T) {
	src := snapshot(table("public", "t", col("a", "int"), col("b", "int"), col("c", "int")))
	dst := snapshot(table("public", "t", col("z", "int"), col("a", "text"), col("c", "int")))

	cols := DiffSchemas(src, dst).Tables[0].Columns

	got := make([]string, len(cols))
	for i, c := range cols {
		got[i] = c.Name + ":" + string(c.Change)
	}

	assert.Equal(t, []string{"z:added", "a:modified", "b:dropped"}, got)
}

func TestDiffSchemas_IndexesConstraintsPolicies(t *testing.T) {
	src := snapshot(table("public", "t", col("id", "int")))
	srcT := src.Tables[ObjectKey{Schema: "public", Name: "t"}]
	srcT.Indexes["i_same"] = Index{Name: "i_same", Def: "CREATE INDEX i_same ON public.t USING btree (id)"}
	srcT.Indexes["i_gone"] = Index{Name: "i_gone", Def: "CREATE INDEX i_gone ON public.t USING btree (id)"}
	srcT.Indexes["i_mod"] = Index{Name: "i_mod", Def: "CREATE INDEX i_mod ON public.t USING btree (id)"}
	srcT.Constraints["c_mod"] = Constraint{Name: "c_mod", Type: ConstraintCheck, Def: "CHECK ((id > 0))"}
	srcT.Constraints["c_gone"] = Constraint{Name: "c_gone", Type: ConstraintUnique, Def: "UNIQUE (id)"}
	srcT.Policies["p_mod"] = Policy{Name: "p_mod", PolicySpec: models.PolicySpec{Command: "select", Permissive: true, Roles: []string{"a"}}}

	dst := snapshot(table("public", "t", col("id", "int")))
	dstT := dst.Tables[ObjectKey{Schema: "public", Name: "t"}]
	dstT.Indexes["i_same"] = srcT.Indexes["i_same"]
	dstT.Indexes["i_new"] = Index{Name: "i_new", Def: "CREATE INDEX i_new ON public.t USING btree (id)"}
	dstT.Indexes["i_mod"] = Index{Name: "i_mod", Def: "CREATE INDEX i_mod ON public.t USING hash (id)"}
	dstT.Constraints["c_mod"] = Constraint{Name: "c_mod", Type: ConstraintCheck, Def: "CHECK ((id > 1))"}
	dstT.Constraints["c_new"] = Constraint{Name: "c_new", Type: ConstraintPrimaryKey, Def: "PRIMARY KEY (id)"}
	dstT.Policies["p_mod"] = Policy{Name: "p_mod", PolicySpec: models.PolicySpec{Command: "select", Permissive: true, Roles: []string{"b"}}}
	dstT.Policies["p_new"] = Policy{Name: "p_new", PolicySpec: models.PolicySpec{Command: "all", Permissive: true, Roles: []string{"public"}}}

	td := DiffSchemas(src, dst).Tables[0]

	assert.Equal(t, []models.IndexDiff{
		{Name: "i_gone", Change: models.DiffDropped, SourceDef: srcT.Indexes["i_gone"].Def},
		{Name: "i_mod", Change: models.DiffModified, SourceDef: srcT.Indexes["i_mod"].Def, TargetDef: dstT.Indexes["i_mod"].Def},
		{Name: "i_new", Change: models.DiffAdded, TargetDef: dstT.Indexes["i_new"].Def},
	}, td.Indexes)

	assert.Equal(t, []models.ConstraintDiff{
		{Name: "c_gone", Change: models.DiffDropped, Type: ConstraintUnique, SourceDef: "UNIQUE (id)"},
		{Name: "c_mod", Change: models.DiffModified, Type: ConstraintCheck, SourceDef: "CHECK ((id > 0))", TargetDef: "CHECK ((id > 1))"},
		{Name: "c_new", Change: models.DiffAdded, Type: ConstraintPrimaryKey, TargetDef: "PRIMARY KEY (id)"},
	}, td.Constraints)

	require.Len(t, td.Policies, 2)
	assert.Equal(t, models.DiffModified, td.Policies[0].Change)
	assert.Equal(t, []string{"a"}, td.Policies[0].Source.Roles)
	assert.Equal(t, []string{"b"}, td.Policies[0].Target.Roles)
	assert.Equal(t, models.DiffAdded, td.Policies[1].Change)
	assert.Nil(t, td.Policies[1].Source)
}

func TestDiffSchemas_RLS(t *testing.T) {
	src := snapshot(table("public", "t", col("id", "int")))
	dst := snapshot(table("public", "t", col("id", "int")))
	dst.Tables[ObjectKey{Schema: "public", Name: "t"}].RLSEnabled = true

	d := DiffSchemas(src, dst)
	require.Len(t, d.Tables, 1)
	assert.Equal(t, &models.RLSChange{TargetEnabled: true}, d.Tables[0].RLS)

	added := DiffSchemas(snapshot(), dst)
	assert.Equal(t, &models.RLSChange{TargetEnabled: true}, added.Tables[0].RLS)
}

func TestDiffSchemas_ViewsFunctionsEnums(t *testing.T) {
	src, dst := snapshot(), snapshot()

	addView(src, &View{Schema: "public", Name: "v_same", Def: "SELECT 1"})
	addView(dst, &View{Schema: "public", Name: "v_same", Def: "SELECT 1"})
	addView(src, &View{Schema: "public", Name: "v_mod", Def: "SELECT 1 AS a, 2 AS b", Columns: []Column{col("a", "int"), col("b", "int")}})
	addView(dst, &View{Schema: "public", Name: "v_mod", Def: "SELECT 1 AS a", Columns: []Column{col("a", "int")}})
	addView(src, &View{Schema: "public", Name: "v_gone", Def: "SELECT 1", Materialized: true})

	addFunction(src, &Function{Schema: "public", Name: "f", Arguments: "a integer", Result: "integer", Kind: KindFunction, Def: "x"})
	addFunction(dst, &Function{Schema: "public", Name: "f", Arguments: "a integer", Result: "bigint", Kind: KindFunction, Def: "y"})
	addFunction(dst, &Function{Schema: "public", Name: "g", Arguments: "", Result: "void", Kind: KindFunction, Def: "z"})

	src.Enums[ObjectKey{Schema: "public", Name: "mood"}] = &Enum{Schema: "public", Name: "mood", Labels: []string{"sad", "ok"}}
	dst.Enums[ObjectKey{Schema: "public", Name: "mood"}] = &Enum{Schema: "public", Name: "mood", Labels: []string{"sad", "happy"}}
	dst.Enums[ObjectKey{Schema: "public", Name: "color"}] = &Enum{Schema: "public", Name: "color", Labels: []string{"red"}}

	d := DiffSchemas(src, dst)

	require.Len(t, d.Views, 2)
	assert.Equal(t, "v_gone", d.Views[0].Name)
	assert.Equal(t, models.DiffDropped, d.Views[0].Change)
	assert.True(t, d.Views[0].Materialized)
	assert.Equal(t, "v_mod", d.Views[1].Name)
	assert.Equal(t, []models.ColumnDiff{{Name: "b", Change: models.DiffDropped, Source: &models.ColumnSpec{Type: "int"}}}, d.Views[1].Columns)

	require.Len(t, d.Functions, 2)
	assert.Equal(t, models.DiffModified, d.Functions[0].Change)
	assert.Equal(t, "integer", d.Functions[0].SourceResult)
	assert.Equal(t, "bigint", d.Functions[0].TargetResult)
	assert.Equal(t, models.DiffAdded, d.Functions[1].Change)

	require.Len(t, d.Enums, 2)
	assert.Equal(t, models.EnumDiff{Schema: "public", Name: "color", Change: models.DiffAdded, TargetLabels: []string{"red"}}, d.Enums[0])
	assert.Equal(t, []string{"happy"}, d.Enums[1].AddedLabels)
	assert.Equal(t, []string{"ok"}, d.Enums[1].RemovedLabels)
}

func TestDiffSchemas_Deterministic(t *testing.T) {
	build := func(names ...string) *SchemaSnapshot {
		s := snapshot()
		for _, n := range names {
			s.Tables[ObjectKey{Schema: "public", Name: n}] = table("public", n, col("id", "int"))
		}

		return s
	}

	first := DiffSchemas(build("a", "b"), build("c", "d", "e"))

	for range 20 {
		next := DiffSchemas(build("a", "b"), build("c", "d", "e"))
		assert.Equal(t, first, next)
		assert.Equal(t, GenerateMigrationSQL(first), GenerateMigrationSQL(next))
	}
}

// idempotentStatement matches every statement form the generator may emit.
var idempotentStatement = regexp.MustCompile(`^(create schema if not exists|create table if not exists|create sequence if not exists|` +
	`alter sequence .* owned by|alter table .* add column if not exists|alter table .* drop column if exists|` +
	`alter table .* drop constraint if exists|alter table .* alter column|alter table .* (enable|disable|force|no force) row level security|` +
	`create (unique )?index (concurrently )?if not exists|drop index (concurrently )?if exists|drop policy if exists|create policy|` +
	`create or replace (view|function|procedure)|create materialized view if not exists|drop (materialized view|view) if exists|` +
	`drop (function|procedure) if exists|drop table if exists|drop type if exists|drop schema if exists|` +
	`alter type .* add value if not exists|do \$dblab(?:_\d+)?\$ begin)`)

func sqlStatements(sql string) []string {
	var stmts []string

	for _, line := range strings.Split(sql, "\n") {
		if line == "" || strings.HasPrefix(line, "--") || strings.HasPrefix(line, " ") {
			continue
		}

		stmts = append(stmts, line)
	}

	return stmts
}

func richDiff() models.SchemaDiff {
	src := snapshot(table("public", "users", col("id", "bigint"), col("legacy", "text"), col("age", "integer")),
		table("public", "old", col("id", "int")))
	srcUsers := src.Tables[ObjectKey{Schema: "public", Name: "users"}]
	srcUsers.Indexes["users_age_idx"] = Index{Name: "users_age_idx", Def: "CREATE INDEX users_age_idx ON public.users USING btree (age)"}
	srcUsers.Policies["p_gone"] = Policy{Name: "p_gone", PolicySpec: models.PolicySpec{Command: "select", Permissive: true, Roles: []string{"web"}}}
	srcUsers.Constraints["users_age_check"] = Constraint{Name: "users_age_check", Type: ConstraintCheck, Def: "CHECK ((age > 0))"}
	addView(src, &View{Schema: "public", Name: "v", Def: " SELECT 1 AS a, 2 AS b;", Columns: []Column{col("a", "int"), col("b", "int")}})
	addFunction(src, &Function{Schema: "public", Name: "f", Arguments: "x integer", Result: "integer", Kind: KindFunction, Def: "old"})
	src.Enums[ObjectKey{Schema: "public", Name: "mood"}] = &Enum{Schema: "public", Name: "mood", Labels: []string{"sad", "ok"}}

	dst := snapshot(
		table("public", "users", col("id", "bigint"),
			Column{Name: "email", ColumnSpec: models.ColumnSpec{Type: "character varying(50)", NotNull: true}},
			Column{Name: "age", ColumnSpec: models.ColumnSpec{Type: "bigint", NotNull: true, Default: "18"}}),
		table("app", "orders", Column{Name: "id", ColumnSpec: models.ColumnSpec{Type: "integer", NotNull: true,
			Default: "nextval('app.orders_id_seq'::regclass)"}}, col("user_id", "bigint")),
	)
	dstUsers := dst.Tables[ObjectKey{Schema: "public", Name: "users"}]
	dstUsers.RLSEnabled = true
	dstUsers.Indexes["users_email_idx"] = Index{Name: "users_email_idx",
		Def: "CREATE UNIQUE INDEX users_email_idx ON public.users USING btree (email) WHERE (age > 0)"}
	dstUsers.Policies["p_new"] = Policy{Name: "p_new", PolicySpec: models.PolicySpec{Command: "select", Permissive: true,
		Roles: []string{"public", "web"}, Using: "(id > 0)"}}
	dstUsers.Constraints["users_pkey"] = Constraint{Name: "users_pkey", Type: ConstraintPrimaryKey, Def: "PRIMARY KEY (id)"}
	dstOrders := dst.Tables[ObjectKey{Schema: "app", Name: "orders"}]
	dstOrders.Constraints["orders_user_fk"] = Constraint{Name: "orders_user_fk", Type: ConstraintForeignKey,
		Def: "FOREIGN KEY (user_id) REFERENCES public.users(id) ON DELETE CASCADE"}
	addView(dst, &View{Schema: "public", Name: "v", Def: " SELECT 1 AS a;", Columns: []Column{col("a", "int")}})
	addView(dst, &View{Schema: "public", Name: "mv", Def: " SELECT 1 AS a;", Materialized: true})
	addFunction(dst, &Function{Schema: "public", Name: "f", Arguments: "x integer", Result: "bigint", Kind: KindFunction,
		Def: "CREATE OR REPLACE FUNCTION public.f(x integer)\n RETURNS bigint\n LANGUAGE sql\n IMMUTABLE\n SET search_path TO 'public'\nAS $function$ SELECT 1 $function$\n"})
	dst.Enums[ObjectKey{Schema: "public", Name: "mood"}] = &Enum{Schema: "public", Name: "mood", Labels: []string{"meh", "sad", "happy"}}
	dst.Enums[ObjectKey{Schema: "public", Name: "color"}] = &Enum{Schema: "public", Name: "color", Labels: []string{"red", "it's"}}

	return DiffSchemas(src, dst)
}

func TestSQLGen_EveryStatementIsIdempotent(t *testing.T) {
	sql := GenerateMigrationSQL(richDiff())

	stmts := sqlStatements(sql)
	require.NotEmpty(t, stmts)

	for _, stmt := range stmts {
		if strings.HasPrefix(stmt, "end $dblab") || stmt == ");" || strings.HasPrefix(stmt, "SELECT") || strings.HasPrefix(stmt, "as $function$") {
			continue
		}

		assert.Regexp(t, idempotentStatement, stmt)
	}
}

func TestSQLGen_Deterministic(t *testing.T) {
	assert.Equal(t, GenerateMigrationSQL(richDiff()), GenerateMigrationSQL(richDiff()))
}

func TestSQLGen_Statements(t *testing.T) {
	sql := GenerateMigrationSQL(richDiff())

	expected := []string{
		`create schema if not exists "app";`,
		`do $dblab$ begin create type "public"."color" as enum ('red', 'it''s'); exception when duplicate_object then null; end $dblab$;`,
		`alter type "public"."mood" add value if not exists 'meh' before 'sad';`,
		`alter type "public"."mood" add value if not exists 'happy' after 'sad';`,
		`drop view if exists "public"."v";`,
		`drop policy if exists "p_gone" on "public"."users";`,
		`alter table "public"."users" drop constraint if exists "users_age_check";`,
		`drop index concurrently if exists "public"."users_age_idx";`,
		`create sequence if not exists app.orders_id_seq;`,
		"create table if not exists \"app\".\"orders\" (\n  \"id\" integer not null default nextval('app.orders_id_seq'::regclass),\n" +
			"  \"user_id\" bigint\n);",
		`alter sequence app.orders_id_seq owned by "app"."orders"."id";`,
		`-- warning: "public"."users"."email" is not null without a default; this fails on a non-empty table`,
		`alter table "public"."users" add column if not exists "email" character varying(50) not null;`,
		`alter table "public"."users" alter column "age" type bigint using "age"::bigint;`,
		`alter table "public"."users" alter column "age" set not null;`,
		`alter table "public"."users" alter column "age" set default 18;`,
		`alter table "public"."users" add constraint "users_pkey" primary key (id);`,
		`alter table "app"."orders" add constraint "orders_user_fk" foreign key (user_id) references public.users(id) on delete cascade;`,
		`create unique index concurrently if not exists users_email_idx on public.users using btree (email) where (age > 0);`,
		`drop function if exists "public"."f"(integer);`,
		"create or replace function public.f(x integer)\n returns bigint\n language sql\n immutable\n set search_path to 'public'\n" +
			"as $function$ SELECT 1 $function$;",
		`alter table "public"."users" enable row level security;`,
		`drop policy if exists "p_new" on "public"."users";`,
		`create policy "p_new" on "public"."users" as permissive for select to public, "web" using ((id > 0));`,
		"create materialized view if not exists \"public\".\"mv\" as\nSELECT 1 AS a;",
		"create or replace view \"public\".\"v\" as\nSELECT 1 AS a;",
		`-- warning: labels 'ok' were removed`,
		`-- warning: destructive, drops column "public"."users"."legacy" and its data`,
		`alter table "public"."users" drop column if exists "legacy";`,
		`-- warning: destructive, drops table "public"."old" and all its rows`,
		`drop table if exists "public"."old";`,
	}

	for _, want := range expected {
		assert.Contains(t, sql, want)
	}

	assert.NotContains(t, sql, "ok' after", "a removed label must not be re-added")
	assert.True(t, strings.HasPrefix(sql, "-- migration generated by dblab schema diff"))
	assertOrder(t, sql, `create or replace function public.f`, `create table if not exists "app"."orders"`)
	assertOrder(t, sql, `create table if not exists "app"."orders"`, `add constraint "orders_user_fk"`)
	assertOrder(t, sql, `add constraint "users_pkey"`, `add constraint "orders_user_fk"`)
	assertOrder(t, sql, `drop view if exists "public"."v"`, `alter column "age" type bigint`)
	assertOrder(t, sql, `alter column "age" type bigint`, `create or replace view "public"."v"`)
	assertOrder(t, sql, `create or replace view`, `drop table if exists "public"."old"`)
}

func assertOrder(t *testing.T, sql, first, second string) {
	t.Helper()

	i, j := strings.Index(sql, first), strings.Index(sql, second)
	require.GreaterOrEqual(t, i, 0, first)
	require.GreaterOrEqual(t, j, 0, second)
	assert.Less(t, i, j, "%q must come before %q", first, second)
}

func TestSQLGen_Indexes(t *testing.T) {
	testCases := []struct {
		name string
		def  string
		want string
	}{
		{name: "plain", def: "CREATE INDEX i ON public.t USING btree (a)", want: "create index concurrently if not exists i on public.t using btree (a);"},
		{name: "unique include", def: "CREATE UNIQUE INDEX i ON public.t USING btree (a) INCLUDE (b)",
			want: "create unique index concurrently if not exists i on public.t using btree (a) include (b);"},
		{name: "partitioned", def: "CREATE INDEX i ON ONLY public.p USING btree (a)", want: "create index if not exists i on only public.p using btree (a);"},
		{name: "quoted name", def: `CREATE INDEX "Odd Name" ON public.t USING gin (doc)`,
			want: `create index concurrently if not exists "Odd Name" on public.t using gin (doc);`},
		{name: "unknown form", def: "something else", want: "something else;"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, createIndexSQL(tc.def))
		})
	}
}

func TestSQLGen_ConstraintDefinition(t *testing.T) {
	testCases := []struct {
		kind string
		def  string
		want string
	}{
		{kind: ConstraintCheck, def: "CHECK ((status <> 'REFERENCES '::text)) NOT VALID", want: "check ((status <> 'REFERENCES '::text)) not valid"},
		{kind: ConstraintForeignKey, def: "FOREIGN KEY (a) REFERENCES public.t(id) ON UPDATE SET NULL DEFERRABLE INITIALLY DEFERRED",
			want: "foreign key (a) references public.t(id) on update set null deferrable initially deferred"},
		{kind: ConstraintExclusion, def: "EXCLUDE USING gist (r WITH &&)", want: "exclude using gist (r WITH &&)"},
		{kind: ConstraintUnique, def: "UNIQUE NULLS NOT DISTINCT (a)", want: "unique nulls not distinct (a)"},
	}

	for _, tc := range testCases {
		t.Run(tc.kind, func(t *testing.T) {
			assert.Equal(t, tc.want, constraintDefinition(tc.kind, tc.def))
		})
	}
}

func TestSQLGen_Views(t *testing.T) {
	testCases := []struct {
		name     string
		view     models.ViewDiff
		wantDrop []string
		create   string
	}{
		{name: "added view", view: models.ViewDiff{Schema: "s", Name: "v", Change: models.DiffAdded, TargetDef: " SELECT 1;"},
			create: "create or replace view \"s\".\"v\" as\nSELECT 1;"},
		{name: "modified view keeps columns", view: models.ViewDiff{Schema: "s", Name: "v", Change: models.DiffModified, TargetDef: "SELECT 2"},
			create: "create or replace view \"s\".\"v\" as\nSELECT 2;"},
		{name: "modified view drops a column", view: models.ViewDiff{Schema: "s", Name: "v", Change: models.DiffModified, TargetDef: "SELECT 2",
			Columns: []models.ColumnDiff{{Name: "b", Change: models.DiffDropped}}},
			wantDrop: []string{`drop view if exists "s"."v";`}, create: "create or replace view \"s\".\"v\" as\nSELECT 2;"},
		{name: "modified materialized view", view: models.ViewDiff{Schema: "s", Name: "m", Change: models.DiffModified, Materialized: true,
			TargetDef: "SELECT 2"}, wantDrop: []string{`drop materialized view if exists "s"."m";`},
			create: "create materialized view if not exists \"s\".\"m\" as\nSELECT 2;"},
		{name: "dropped view", view: models.ViewDiff{Schema: "s", Name: "v", Change: models.DiffDropped},
			wantDrop: []string{`drop view if exists "s"."v";`}},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.wantDrop, dropViewStatements(tc.view))

			created := createViewStatements(tc.view)
			if tc.create == "" {
				assert.Empty(t, created)
				return
			}

			assert.Equal(t, []string{tc.create}, created)
		})
	}
}

func TestSQLGen_FunctionsAndProcedures(t *testing.T) {
	testCases := []struct {
		name string
		fn   models.FunctionDiff
		want []string
	}{
		{name: "dropped procedure", fn: models.FunctionDiff{Schema: "s", Name: "p", Arguments: "a integer", Kind: KindProcedure,
			Change: models.DiffDropped}, want: []string{`drop procedure if exists "s"."p"(a integer);`}},
		{name: "body change only", fn: models.FunctionDiff{Schema: "s", Name: "f", Kind: KindFunction, Change: models.DiffModified,
			SourceResult: "int", TargetResult: "int", TargetDef: "CREATE OR REPLACE FUNCTION s.f()\n RETURNS integer\nAS $f$ x $f$"},
			want: []string{"create or replace function s.f()\n returns integer\nas $f$ x $f$;"}},
		{name: "sql standard body", fn: models.FunctionDiff{Schema: "s", Name: "f", Kind: KindFunction, Change: models.DiffAdded,
			TargetDef: "CREATE OR REPLACE FUNCTION s.f()\n RETURNS integer\n LANGUAGE sql\nBEGIN ATOMIC\n SELECT 1;\nEND"},
			want: []string{"create or replace function s.f()\n returns integer\n language sql\nbegin atomic\n SELECT 1;\nEND;"}},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, functionStatements(tc.fn))
		})
	}
}

func TestSQLGen_RLSAndPolicies(t *testing.T) {
	td := models.TableDiff{Schema: "s", Name: "t", Change: models.DiffModified,
		RLS: &models.RLSChange{SourceEnabled: true, TargetEnabled: false, SourceForced: false, TargetForced: true},
		Policies: []models.PolicyDiff{
			{Name: "gone", Change: models.DiffDropped, Source: &models.PolicySpec{}},
			{Name: "strict", Change: models.DiffAdded, Target: &models.PolicySpec{Command: "insert", Roles: []string{"Web"}, WithCheck: "(a > 0)"}},
		}}

	assert.Equal(t, []string{
		`alter table "s"."t" disable row level security;`,
		`alter table "s"."t" force row level security;`,
		`drop policy if exists "strict" on "s"."t";`,
		`create policy "strict" on "s"."t" as restrictive for insert to "Web" with check ((a > 0));`,
	}, rlsStatements(td))
}

func TestSQLGen_ModifyColumnReviewComments(t *testing.T) {
	c := models.ColumnDiff{Name: "id", Change: models.DiffModified, Changed: []string{models.ColumnIdentityChanged, models.ColumnDefaultChanged},
		Source: &models.ColumnSpec{Type: "int", Default: "1"}, Target: &models.ColumnSpec{Type: "int", Identity: "always"}}

	assert.Equal(t, []string{
		`-- review: identity of "s"."t"."id" changed from "" to "always"; apply it manually`,
		`alter table "s"."t" alter column "id" drop default;`,
	}, modifyColumnStatements(`"s"."t"`, `"id"`, c))
}

func TestSQLGen_DestructiveSchemaAndEnum(t *testing.T) {
	sql := GenerateMigrationSQL(models.SchemaDiff{
		Schemas: []models.SchemaObjectDiff{{Name: "old", Change: models.DiffDropped}},
		Enums:   []models.EnumDiff{{Schema: "old", Name: "e", Change: models.DiffDropped}},
	})

	assertOrder(t, sql, `drop type if exists "old"."e";`, `drop schema if exists "old";`)
	assert.Contains(t, sql, "-- warning: destructive, drops schema \"old\"")
	assert.Contains(t, sql, "-- warning: destructive, drops type \"old\".\"e\"")
	assert.NotContains(t, sql, "cascade")
}

func TestSQLGen_QuotesIdentifiers(t *testing.T) {
	assert.Equal(t, `"we""ird"."Name"`, quoteName(`we"ird`, "Name"))
	assert.Equal(t, `'it''s'`, quoteLiteral("it's"))
}

func TestSQLGen_CommentInjectionSanitized(t *testing.T) {
	payload := "foo\nDROP TABLE users;--"
	crPayload := "bar\r\nDROP TABLE secrets;\x00--"

	assert.Equal(t, "foo DROP TABLE users;--", sanitizeComment(payload))
	assert.Equal(t, "bar  DROP TABLE secrets; --", sanitizeComment(crPayload))

	src := snapshot(
		table("public", payload, col("id", "int")),
		table("public", "items", col("id", "int"), col(crPayload, "text"), col("gen", "int")),
	)
	src.Schemas[payload] = struct{}{}
	src.Enums[ObjectKey{Schema: "public", Name: payload}] = &Enum{Schema: "public", Name: payload, Labels: []string{"a"}}
	src.Enums[ObjectKey{Schema: "public", Name: "mood"}] = &Enum{Schema: "public", Name: "mood", Labels: []string{"ok", payload}}
	src.Tables[ObjectKey{Schema: "public", Name: "items"}].PartitionBy = "RANGE (id)"

	dst := snapshot(
		table("public", "items",
			col("id", "int"),
			Column{Name: payload, ColumnSpec: models.ColumnSpec{Type: "text", NotNull: true}},
			Column{Name: "gen", ColumnSpec: models.ColumnSpec{Type: "int", Identity: "always"}},
		),
	)
	dst.Enums[ObjectKey{Schema: "public", Name: "mood"}] = &Enum{Schema: "public", Name: "mood", Labels: []string{"ok"}}
	dst.Tables[ObjectKey{Schema: "public", Name: "items"}].PartitionBy = "HASH (id)"

	sql := GenerateMigrationSQL(DiffSchemas(src, dst))

	// strip single-line comments, single-quoted literals, and double-quoted identifiers:
	// zero injected sql may escape into executable unquoted sql.
	unquoted := stripCommentsAndQuotes(sql)
	assert.NotContains(t, unquoted, "DROP TABLE users")
	assert.NotContains(t, unquoted, "DROP TABLE secrets")

	for _, line := range strings.Split(sql, "\n") {
		if strings.HasPrefix(line, "--") {
			assert.NotContains(t, line, "\r")
			assert.NotContains(t, line, "\x00")
		}
	}

	assert.Contains(t, sql, `-- warning: destructive, drops table "public"."foo DROP TABLE users;--" and all its rows`)
	assert.Contains(t, sql, `-- warning: destructive, drops column "public"."items"."bar  DROP TABLE secrets; --" and its data`)
	assert.Contains(t, sql, `-- warning: "public"."items"."foo DROP TABLE users;--" is not null without a default`)
	assert.Contains(t, sql, `-- warning: labels 'foo DROP TABLE users;--' were removed from "public"."mood"`)
	assert.Contains(t, sql, `-- warning: destructive, drops type "public"."foo DROP TABLE users;--"`)
	assert.Contains(t, sql, `-- warning: destructive, drops schema "foo DROP TABLE users;--"`)
	assert.Contains(t, sql, `-- review: partitioning of "public"."items" changed`)
}

// stripCommentsAndQuotes removes SQL line comments and quoted strings/identifiers so tests can
// verify no payload escaped into executable unquoted SQL.
func stripCommentsAndQuotes(sql string) string {
	var out strings.Builder

	for i := 0; i < len(sql); i++ {
		switch {
		case sql[i] == '-' && i+1 < len(sql) && sql[i+1] == '-':
			for i < len(sql) && sql[i] != '\n' {
				i++
			}

			out.WriteByte('\n')
		case sql[i] == '"', sql[i] == '\'':
			q := sql[i]
			for i++; i < len(sql); i++ {
				if sql[i] == q {
					if i+1 < len(sql) && sql[i+1] == q {
						i++
						continue
					}

					break
				}
			}
		default:
			out.WriteByte(sql[i])
		}
	}

	return out.String()
}

func TestSQLGen_DollarQuoteBreakout(t *testing.T) {
	payload := "$dblab$; DROP TABLE x; $dblab$"

	assert.Equal(t, "$dblab$plain$dblab$", dollarQuote("plain"))
	assert.Equal(t, "$dblab_1$has $dblab$ inside$dblab_1$", dollarQuote("has $dblab$ inside"))
	assert.Equal(t, "$dblab_2$has $dblab$ and $dblab_1$$dblab_2$", dollarQuote("has $dblab$ and $dblab_1$"))

	src := snapshot(table("public", "t", col("note", "text")))
	dst := snapshot(table("public", "t", col("note", "text")))
	dst.Enums[ObjectKey{Schema: "public", Name: "evil_enum"}] = &Enum{Schema: "public", Name: "evil_enum", Labels: []string{"ok", payload}}
	dst.Tables[ObjectKey{Schema: "public", Name: "t"}].Constraints["t_note_check"] = Constraint{
		Name: "t_note_check",
		Type: ConstraintCheck,
		Def:  "CHECK ((note <> '" + payload + "'::text))",
	}

	sql := GenerateMigrationSQL(DiffSchemas(src, dst))

	assert.Contains(t, sql, `do $dblab_1$ begin create type "public"."evil_enum" as enum ('ok', '$dblab$; DROP TABLE x; $dblab$');`)
	assert.Contains(t, sql, "end $dblab_1$;")
	assert.Contains(t, sql, "do $dblab_1$ begin\n  if not exists (select 1 from pg_constraint where conname = 't_note_check'")
	assert.NotContains(t, sql, "do $dblab$ begin")
}

func TestSQLGen_ViewOptions(t *testing.T) {
	src, dst := snapshot(), snapshot()

	addView(src, &View{Schema: "public", Name: "v_opt_added", Def: "SELECT 1"})
	addView(dst, &View{Schema: "public", Name: "v_opt_added", Def: "SELECT 1", Options: []string{"security_invoker=true"}})

	addView(src, &View{Schema: "public", Name: "v_opt_removed", Def: "SELECT 1", Options: []string{"security_invoker=true"}})
	addView(dst, &View{Schema: "public", Name: "v_opt_removed", Def: "SELECT 1"})

	addView(dst, &View{Schema: "public", Name: "v_multi", Def: "SELECT 1",
		Options: []string{"security_invoker=true", "security_barrier=true", "check_option=local"}})
	addView(dst, &View{Schema: "public", Name: "mv_opt", Def: "SELECT 1", Materialized: true, Options: []string{"fillfactor=70"}})

	d := DiffSchemas(src, dst)
	require.Len(t, d.Views, 4)

	sql := GenerateMigrationSQL(d)
	assert.Contains(t, sql, "create or replace view \"public\".\"v_opt_added\" with (security_invoker = true) as\nSELECT 1;")
	assert.Contains(t, sql, "create or replace view \"public\".\"v_opt_removed\" as\nSELECT 1;")
	assert.Contains(t, sql, "create or replace view \"public\".\"v_multi\" with (check_option = local, security_barrier = true, security_invoker = true) as\nSELECT 1;")
	assert.Contains(t, sql, "create materialized view if not exists \"public\".\"mv_opt\" with (fillfactor = 70) as\nSELECT 1;")
}

func TestSQLGen_PartitionedTables(t *testing.T) {
	// child partition name sorts alphabetically before parent to verify topological ordering.
	srcParent := table("public", "legacy_events", col("id", "bigint"))
	srcParent.PartitionBy = "RANGE (id)"
	srcChild := table("public", "z_legacy_p1", col("id", "bigint"))
	srcChild.PartitionOfSchema, srcChild.PartitionOfName, srcChild.PartitionBound = "public", "legacy_events", "FOR VALUES FROM (0) TO (100)"

	dstParent := table("public", "events", col("id", "bigint"), col("created_at", "timestamptz"), col("region", "text"))
	dstParent.PartitionBy = "RANGE (created_at)"
	dstSub := table("public", "a_events_2026", col("id", "bigint"), col("created_at", "timestamptz"), col("region", "text"))
	dstSub.PartitionOfSchema, dstSub.PartitionOfName = "public", "events"
	dstSub.PartitionBound = "FOR VALUES FROM ('2026-01-01') TO ('2027-01-01')"
	dstSub.PartitionBy = "LIST (region)"
	dstLeaf := table("public", "a_events_2026_us", col("id", "bigint"), col("created_at", "timestamptz"), col("region", "text"))
	dstLeaf.PartitionOfSchema, dstLeaf.PartitionOfName = "public", "a_events_2026"
	dstLeaf.PartitionBound = "FOR VALUES IN ('us')"
	dstDefault := table("public", "a_events_default", col("id", "bigint"), col("created_at", "timestamptz"), col("region", "text"))
	dstDefault.PartitionOfSchema, dstDefault.PartitionOfName = "public", "events"
	dstDefault.PartitionBound = "DEFAULT"

	d := DiffSchemas(snapshot(srcParent, srcChild), snapshot(dstParent, dstSub, dstLeaf, dstDefault))
	sql := GenerateMigrationSQL(d)

	assert.Contains(t, sql, "create table if not exists \"public\".\"events\" (\n  \"id\" bigint,\n  \"created_at\" timestamptz,\n  \"region\" text\n) partition by range (created_at);")
	assert.Contains(t, sql, `create table if not exists "public"."a_events_2026" partition of "public"."events" for values from ('2026-01-01') TO ('2027-01-01') partition by list (region);`)
	assert.Contains(t, sql, `create table if not exists "public"."a_events_2026_us" partition of "public"."a_events_2026" for values in ('us');`)
	assert.Contains(t, sql, `create table if not exists "public"."a_events_default" partition of "public"."events" default;`)

	assertOrder(t, sql, `create table if not exists "public"."events"`, `create table if not exists "public"."a_events_2026"`)
	assertOrder(t, sql, `create table if not exists "public"."a_events_2026"`, `create table if not exists "public"."a_events_2026_us"`)
	assertOrder(t, sql, `drop table if exists "public"."z_legacy_p1";`, `drop table if exists "public"."legacy_events";`)
}

func TestSQLGen_FunctionIdentityAndOrdering(t *testing.T) {
	src, dst := snapshot(), snapshot()

	// reverse-alphabetical parameter rename (z -> a) must produce one modified diff with drop-before-create.
	addFunction(src, &Function{
		Schema: "public", Name: "norm", Arguments: "z text", IdentityArguments: "text", Result: "text", Kind: KindFunction,
		Def: "CREATE OR REPLACE FUNCTION public.norm(z text)\n RETURNS text\n LANGUAGE sql\n IMMUTABLE\nAS $function$ SELECT lower(z) $function$",
	})
	addFunction(dst, &Function{
		Schema: "public", Name: "norm", Arguments: "a text", IdentityArguments: "text", Result: "text", Kind: KindFunction,
		Def: "CREATE OR REPLACE FUNCTION public.norm(a text)\n RETURNS text\n LANGUAGE sql\n IMMUTABLE\nAS $function$ SELECT lower(a) $function$",
	})

	// new table with default, check constraint, and functional index referencing public.norm.
	newTable := table("public", "docs", Column{Name: "slug", ColumnSpec: models.ColumnSpec{Type: "text", Default: "public.norm('x')"}})
	newTable.Constraints["docs_slug_chk"] = Constraint{Name: "docs_slug_chk", Type: ConstraintCheck, Def: "CHECK ((public.norm(slug) = slug))"}
	newTable.Indexes["docs_slug_idx"] = Index{Name: "docs_slug_idx", Def: "CREATE INDEX docs_slug_idx ON public.docs USING btree (public.norm(slug))"}
	dst.Tables[ObjectKey{Schema: "public", Name: "docs"}] = newTable

	d := DiffSchemas(src, dst)
	require.Len(t, d.Functions, 1)
	assert.Equal(t, models.DiffModified, d.Functions[0].Change)
	assert.Equal(t, "z text", d.Functions[0].SourceArguments)
	assert.Equal(t, "a text", d.Functions[0].Arguments)
	assert.Equal(t, "text", d.Functions[0].IdentityArguments)

	sql := GenerateMigrationSQL(d)
	assertOrder(t, sql, `drop function if exists "public"."norm"(text);`, `create or replace function public.norm(a text)`)
	assertOrder(t, sql, `create or replace function public.norm(a text)`, `create table if not exists "public"."docs"`)
	assertOrder(t, sql, `create or replace function public.norm(a text)`, `add constraint "docs_slug_chk"`)
	assertOrder(t, sql, `create or replace function public.norm(a text)`, `create index concurrently if not exists docs_slug_idx`)

	// postgrest must flag parameter renames as breaking rpc signature changes.
	warnings := DetectPostgRESTBreaking(d, dst, nil)
	assert.Contains(t, postgrestCodes(warnings), "breaking:rpc_signature_changed:public.norm(a text)")
}

func TestIdentityArgTypes(t *testing.T) {
	testCases := []struct {
		in   string
		want string
	}{
		{in: "", want: ""},
		{in: "a integer", want: "integer"},
		{in: "a integer, b text", want: "integer, text"},
		{in: "integer, character varying", want: "integer, character varying"},
		{in: "x timestamp with time zone, y double precision", want: "timestamp with time zone, double precision"},
		{in: "IN a integer, OUT b text, INOUT c bigint", want: "integer, bigint"},
		{in: `VARIADIC "my vals" integer[]`, want: "integer[]"},
	}

	for _, tc := range testCases {
		t.Run(tc.in, func(t *testing.T) {
			assert.Equal(t, tc.want, identityArgTypes(tc.in))
		})
	}
}

func postgrestCodes(warnings []models.PostgRESTWarning) []string {
	codes := make([]string, len(warnings))
	for i, w := range warnings {
		codes[i] = string(w.Severity) + ":" + w.Code + ":" + w.Object
	}

	return codes
}

func TestPostgREST_TablesViewsColumns(t *testing.T) {
	src := snapshot(
		table("public", "users", col("id", "bigint"), col("email", "character varying(100)"), col("age", "integer"),
			col("score", "integer"), col("note", "text"), col("flag", "boolean")),
		table("public", "gone"), table("private", "hidden"),
	)
	src.Tables[ObjectKey{Schema: "public", Name: "users"}].RLSEnabled = true
	addView(src, &View{Schema: "public", Name: "v_gone", Def: "a"})
	addView(src, &View{Schema: "public", Name: "v_mod", Def: "a", Columns: []Column{col("a", "int"), col("b", "int")}})

	dst := snapshot(table("public", "users", col("id", "bigint"), col("email", "character varying(50)"), col("age", "bigint"),
		col("score", "text"), Column{Name: "note", ColumnSpec: models.ColumnSpec{Type: "text", NotNull: true}},
		Column{Name: "required", ColumnSpec: models.ColumnSpec{Type: "text", NotNull: true}},
		Column{Name: "defaulted", ColumnSpec: models.ColumnSpec{Type: "text", NotNull: true, Default: "''"}}))
	dst.Tables[ObjectKey{Schema: "public", Name: "users"}].RLSEnabled = true
	addView(dst, &View{Schema: "public", Name: "v_mod", Def: "b", Columns: []Column{col("a", "int")}})

	warnings := DetectPostgRESTBreaking(DiffSchemas(src, dst), dst, nil)

	assert.Equal(t, []string{
		"breaking:table_dropped:public.gone",
		"breaking:column_type_narrowed:public.users.email",
		"breaking:column_dropped:public.users.flag",
		"breaking:column_type_changed:public.users.score",
		"breaking:view_dropped:public.v_gone",
		"breaking:column_dropped:public.v_mod.b",
		"warning:column_not_null:public.users.note",
		"warning:column_required_added:public.users.required",
	}, postgrestCodes(warnings))
}

func TestPostgREST_Functions(t *testing.T) {
	src, dst := snapshot(), snapshot()

	addFunction(src, &Function{Schema: "public", Name: "gone", Arguments: "", Result: "int", Kind: KindFunction})
	addFunction(src, &Function{Schema: "public", Name: "sig", Arguments: "a integer", Result: "int", Kind: KindFunction})
	addFunction(dst, &Function{Schema: "public", Name: "sig", Arguments: "a bigint", Result: "int", Kind: KindFunction})
	addFunction(src, &Function{Schema: "public", Name: "ret", Arguments: "", Result: "int", Kind: KindFunction, Def: "a"})
	addFunction(dst, &Function{Schema: "public", Name: "ret", Arguments: "", Result: "SETOF int", Kind: KindFunction, Def: "b"})
	addFunction(src, &Function{Schema: "public", Name: "body", Arguments: "", Result: "int", Kind: KindFunction, Def: "a"})
	addFunction(dst, &Function{Schema: "public", Name: "body", Arguments: "", Result: "int", Kind: KindFunction, Def: "b"})
	addFunction(src, &Function{Schema: "public", Name: "proc", Arguments: "", Kind: KindProcedure})
	addFunction(src, &Function{Schema: "private", Name: "hidden", Arguments: "", Kind: KindFunction})

	warnings := DetectPostgRESTBreaking(DiffSchemas(src, dst), dst, nil)

	assert.Equal(t, []string{
		"breaking:rpc_dropped:public.gone()",
		"breaking:rpc_return_type_changed:public.ret()",
		"breaking:rpc_signature_changed:public.sig(a integer)",
	}, postgrestCodes(warnings))
}

func TestPostgREST_Policies(t *testing.T) {
	permissive := func(roles ...string) Policy {
		return Policy{PolicySpec: models.PolicySpec{Command: "select", Permissive: true, Roles: roles, Using: "true"}}
	}

	src := snapshot(table("public", "t", col("id", "int")))
	srcT := src.Tables[ObjectKey{Schema: "public", Name: "t"}]
	srcT.RLSEnabled = true
	srcT.Policies["removed"] = permissive("web")
	srcT.Policies["restrictive_gone"] = Policy{PolicySpec: models.PolicySpec{Command: "all", Roles: []string{"web"}}}
	srcT.Policies["roles_cut"] = permissive("web", "anon")
	srcT.Policies["expr"] = permissive("web")
	srcT.Policies["widened"] = permissive("web")

	dst := snapshot(table("public", "t", col("id", "int")))
	dstT := dst.Tables[ObjectKey{Schema: "public", Name: "t"}]
	dstT.RLSEnabled = true
	dstT.Policies["roles_cut"] = permissive("web")
	dstT.Policies["expr"] = Policy{PolicySpec: models.PolicySpec{Command: "select", Permissive: true, Roles: []string{"web"}, Using: "id > 0"}}
	dstT.Policies["widened"] = permissive("public")
	dstT.Policies["new_restrictive"] = Policy{PolicySpec: models.PolicySpec{Command: "select", Roles: []string{"web"}}}

	warnings := DetectPostgRESTBreaking(DiffSchemas(src, dst), dst, nil)

	assert.Equal(t, []string{
		"breaking:policy_tightened:public.t:new_restrictive",
		"breaking:policy_removed:public.t:removed",
		"breaking:policy_tightened:public.t:roles_cut",
		"warning:policy_expression_changed:public.t:expr",
		"warning:restrictive_policy_removed:public.t:restrictive_gone",
		"warning:policy_expression_changed:public.t:widened",
	}, postgrestCodes(warnings))
}

func TestPostgREST_PolicyTightened(t *testing.T) {
	spec := func(cmd string, permissive bool, roles ...string) models.PolicySpec {
		return models.PolicySpec{Command: cmd, Permissive: permissive, Roles: roles}
	}

	testCases := []struct {
		name string
		src  models.PolicySpec
		dst  models.PolicySpec
		want bool
	}{
		{name: "permissive to restrictive", src: spec("all", true, "a"), dst: spec("all", false, "a"), want: true},
		{name: "command narrowed", src: spec("all", true, "a"), dst: spec("select", true, "a"), want: true},
		{name: "command widened", src: spec("select", true, "a"), dst: spec("all", true, "a")},
		{name: "role removed", src: spec("all", true, "a", "b"), dst: spec("all", true, "a"), want: true},
		{name: "public covers all roles", src: spec("all", true, "a", "b"), dst: spec("all", true, "public")},
		{name: "role added", src: spec("all", true, "a"), dst: spec("all", true, "a", "b")},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, policyTightened(tc.src, tc.dst))
		})
	}
}

func TestPostgREST_RLS(t *testing.T) {
	src := snapshot(table("public", "locked"), table("public", "opened"), table("public", "always_open"), table("public", "with_policy"))
	src.Tables[ObjectKey{Schema: "public", Name: "opened"}].RLSEnabled = true

	dst := snapshot(table("public", "locked"), table("public", "opened"), table("public", "always_open"), table("public", "with_policy"),
		table("api", "elsewhere"))
	dst.Tables[ObjectKey{Schema: "public", Name: "locked"}].RLSEnabled = true
	withPolicy := dst.Tables[ObjectKey{Schema: "public", Name: "with_policy"}]
	withPolicy.RLSEnabled = true
	withPolicy.Policies["p"] = Policy{Name: "p", PolicySpec: models.PolicySpec{Command: "all", Permissive: true, Roles: []string{"public"}}}

	warnings := DetectPostgRESTBreaking(DiffSchemas(src, dst), dst, nil)

	assert.Equal(t, []string{
		"breaking:rls_enabled_without_policies:public.locked",
		"warning:rls_disabled:public.always_open",
		"warning:rls_disabled:public.opened",
	}, postgrestCodes(warnings))
	assert.Contains(t, warnings[2].Message, "was disabled")
	assert.Contains(t, warnings[1].Message, "is disabled")
}

func TestPostgREST_ExposedSchemas(t *testing.T) {
	src := snapshot(table("public", "a"), table("api", "b"))
	dst := snapshot()
	dst.Schemas["api"] = struct{}{}

	warnings := DetectPostgRESTBreaking(DiffSchemas(src, dst), dst, []string{"api"})
	assert.Equal(t, []string{"breaking:table_dropped:api.b"}, postgrestCodes(warnings))

	dropped := DetectPostgRESTBreaking(DiffSchemas(src, snapshot()), snapshot(), []string{"api"})
	assert.Equal(t, []string{"breaking:schema_dropped:api", "breaking:table_dropped:api.b"}, postgrestCodes(dropped))
}

func TestPostgREST_TypeCapacity(t *testing.T) {
	testCases := []struct {
		from       string
		to         string
		widened    bool
		comparable bool
	}{
		{from: "integer", to: "bigint", widened: true, comparable: true},
		{from: "bigint", to: "integer", comparable: true},
		{from: "integer", to: "numeric", widened: true, comparable: true},
		{from: "numeric(10,2)", to: "numeric(12,2)", widened: true, comparable: true},
		{from: "numeric(10,2)", to: "numeric(10,4)", comparable: true},
		{from: "numeric(12,2)", to: "integer", comparable: true},
		{from: "character varying(10)", to: "text", widened: true, comparable: true},
		{from: "text", to: "character varying(10)", comparable: true},
		{from: "character(5)", to: "character varying(5)", widened: true, comparable: true},
		{from: "real", to: "double precision", widened: true, comparable: true},
		{from: "double precision", to: "real", comparable: true},
		{from: "integer", to: "text"},
		{from: "timestamp without time zone", to: "timestamp with time zone"},
	}

	for _, tc := range testCases {
		t.Run(tc.from+" to "+tc.to, func(t *testing.T) {
			widened, comparable := compareTypeCapacity(tc.from, tc.to)
			assert.Equal(t, tc.widened, widened)
			assert.Equal(t, tc.comparable, comparable)
		})
	}
}

func TestDiffDataDeltas(t *testing.T) {
	src := []TableStats{
		{Schema: "public", Table: "users", Rows: 10, Bytes: 8192, Exact: true},
		{Schema: "public", Table: "gone", Rows: 5, Bytes: 100},
	}
	dst := []TableStats{
		{Schema: "public", Table: "users", Rows: 25, Bytes: 16384, Exact: true},
		{Schema: "app", Table: "fresh", Rows: 3, Bytes: 50, Exact: true},
	}

	assert.Equal(t, []models.TableDataDelta{
		{Schema: "app", Table: "fresh", TargetRows: 3, RowDelta: 3, TargetBytes: 50, ByteDelta: 50, Exact: true},
		{Schema: "public", Table: "gone", SourceRows: 5, RowDelta: -5, SourceBytes: 100, ByteDelta: -100},
		{Schema: "public", Table: "users", SourceRows: 10, TargetRows: 25, RowDelta: 15, SourceBytes: 8192, TargetBytes: 16384,
			ByteDelta: 8192, Exact: true},
	}, ComputeDataDeltas(src, dst))
}

func TestDiffCollectTableStats(t *testing.T) {
	q := &fakeQuerier{results: map[string][][]any{
		tableStatsQuery: {{"public", "big", int64(50000), int64(1 << 20)}, {"public", "small", int64(7), int64(8192)},
			{"public", "tiny", int64(0), int64(0)}},
		`select count(*) from "public"."small"`: {{int64(9)}},
		`select count(*) from "public"."tiny"`:  {{int64(1)}},
	}}

	stats, err := CollectTableStats(context.Background(), q, []string{"public"}, StatsOptions{ExactCountThreshold: 100, MaxExactCounts: 1})
	require.NoError(t, err)

	assert.Equal(t, []TableStats{
		{Schema: "public", Table: "big", Rows: 50000, Bytes: 1 << 20},
		{Schema: "public", Table: "small", Rows: 9, Bytes: 8192, Exact: true},
		{Schema: "public", Table: "tiny", Rows: 0, Bytes: 0},
	}, stats)

	disabled, err := CollectTableStats(context.Background(), q, []string{"public"}, StatsOptions{})
	require.NoError(t, err)
	assert.False(t, disabled[1].Exact)

	_, err = CollectTableStats(context.Background(), &fakeQuerier{fail: "count(*)", results: q.results}, nil, DefaultStatsOptions())
	require.Error(t, err)
	assert.Contains(t, err.Error(), `public.small`)
}

func TestDiffInspectSchemas(t *testing.T) {
	testCases := []struct {
		name string
		req  models.DiffRequest
		want []string
	}{
		{name: "all schemas", req: models.DiffRequest{IncludePostgREST: true}},
		{name: "explicit", req: models.DiffRequest{Schemas: []string{"b", "a"}}, want: []string{"a", "b"}},
		{name: "adds default exposed", req: models.DiffRequest{Schemas: []string{"app"}, IncludePostgREST: true}, want: []string{"app", "public"}},
		{name: "adds custom exposed", req: models.DiffRequest{Schemas: []string{"api"}, IncludePostgREST: true, PostgRESTSchemas: []string{"api", "x"}},
			want: []string{"api", "x"}},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, InspectSchemas(tc.req))
		})
	}
}

func TestDiffBuildResponse(t *testing.T) {
	src := &Inspection{Schema: snapshot(table("public", "a"), table("public", "b")),
		Tables: []TableStats{{Schema: "public", Table: "a", Rows: 1, Bytes: 10}, {Schema: "public", Table: "b", Rows: 2, Bytes: 20}}}
	dst := &Inspection{Schema: snapshot(table("public", "b", col("x", "int")), table("public", "c")),
		Tables: []TableStats{{Schema: "public", Table: "b", Rows: 2, Bytes: 20}, {Schema: "public", Table: "c", Rows: 4, Bytes: 40}}}

	req := models.DiffRequest{SourceCloneID: "s", TargetCloneID: "t", IncludeData: true, IncludePostgREST: true}
	resp := BuildResponse(req, src, dst)

	assert.Equal(t, "s", resp.SourceCloneID)
	assert.Equal(t, "t", resp.TargetCloneID)
	assert.True(t, resp.HasSchemaChanges)
	assert.True(t, resp.HasBreakingPostgREST)
	assert.NotEmpty(t, resp.MigrationSQL)
	assert.Equal(t, models.DiffSummary{
		TablesAdded: 1, TablesDropped: 1, TablesModified: 1, PostgRESTBreaking: 1, PostgRESTWarnings: 2,
		TablesWithDataDiff: 2, TotalRowDelta: 3, TotalByteDelta: 30,
	}, resp.Summary)

	plain := BuildResponse(models.DiffRequest{}, src, src)
	assert.False(t, plain.HasSchemaChanges)
	assert.Empty(t, plain.MigrationSQL)
	assert.Nil(t, plain.PostgRESTWarnings)
	assert.Nil(t, plain.DataDeltas)
}
