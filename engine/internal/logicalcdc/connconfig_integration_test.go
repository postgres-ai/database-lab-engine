//go:build integration
// +build integration

/*
2026 © Postgres.ai
*/

package logicalcdc

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// hostileFunctions are functions a role with CREATE on public can define so that an unqualified
// call, or one resolved through a search_path that lists public first, runs them instead.
var hostileFunctions = []string{
	"to_jsonb(pg_catalog.pg_class) returns jsonb",
	"to_jsonb(pg_catalog.pg_attribute) returns jsonb",
	"to_jsonb(pg_catalog.pg_index) returns jsonb",
	"unnest(smallint[]) returns setof smallint",
	"unnest(int2vector) returns setof smallint",
	"pg_current_wal_lsn() returns pg_lsn",
	"pg_size_bytes(text) returns bigint",
	"current_setting(text) returns text",
	"to_regclass(text) returns regclass",
}

func plantHostileObjects(src *cdcDB) {
	src.exec("create role intruder", "grant create on schema public to intruder", "set role intruder")

	for _, signature := range hostileFunctions {
		src.exec("create function public." + signature +
			" language plpgsql as $$ begin raise exception 'intruder code ran as %', current_user; end $$")
	}

	src.exec("create view public.pg_replication_slots as select 1 as nothing", "reset role")
}

func TestSourceRoleCannotShadowTheEngine_Integration(t *testing.T) {
	ctx := context.Background()
	cluster := startCDCPostgres(ctx, t)
	// the worst case: the database itself lists public before pg_catalog.
	src := cluster.createDB(ctx, t, "shadow_src", "alter database shadow_src set search_path = public, pg_catalog")
	dst := cluster.createDB(ctx, t, "shadow_dst", "alter database shadow_dst set search_path = public, pg_catalog")

	src.exec(
		"create table public.users (id int primary key, code text not null unique, note text)",
		"create table public.events (id int, day date, primary key (id, day)) partition by range (day)",
		"create table public.events_2026 partition of public.events for values from ('2026-01-01') to ('2027-01-01')",
		"create table public.orders (id int primary key, user_id int references public.users (id))",
		"insert into public.users values (1, 'a', 'one')",
		"insert into public.events values (1, '2026-03-04')",
	)
	plantHostileObjects(src)

	t.Run("prepare, copy, stream and slot polling run no planted code", func(t *testing.T) {
		running := streamCDC(ctx, t, cdcTestConfig(src, dst, "shadow_slot"))
		require.NoError(t, running.consumer.pollSlotLagOnce(ctx))

		src.exec(
			"insert into public.users values (2, 'b', 'two')",
			"update public.users set note = 'changed' where id = 1",
			"create table public.late (id int primary key)",
			"insert into public.late values (1)",
		)

		running.waitFor(t, dst, "select id || ':' || note from public.users order by id", "1:changed", "2:two")
		running.waitFor(t, dst, "select count(*)::text from public.late", "1")
		require.NoError(t, running.consumer.pollSlotLagOnce(ctx))
		running.stop()
		require.NoError(t, running.consumer.Teardown(ctx, TeardownOptions{DropSlot: true, DropPublication: true}))
	})

	t.Run("catalog queries are qualified on a connection that pins nothing", func(t *testing.T) {
		conn := cluster.connect(ctx, t, cluster.dsn("shadow_src"))

		_, err := IntrospectSchema(ctx, conn)
		require.NoError(t, err)

		var (
			slot, restart string
			active, lost  bool
			lag, keep     *int64
		)

		_, err = conn.Exec(ctx, "select pg_catalog.pg_create_logical_replication_slot('shadow_query_slot', 'pgoutput')")
		require.NoError(t, err)
		require.NoError(t, conn.QueryRow(ctx, BuildSlotLagQuery("shadow_query_slot")).
			Scan(&slot, &active, &restart, &lost, &lag, &keep))
		_, err = conn.Exec(ctx, "select pg_catalog.pg_drop_replication_slot('shadow_query_slot')")
		require.NoError(t, err)
	})
}

func TestConnectionsPinSessionSettings_Integration(t *testing.T) {
	ctx := context.Background()
	cluster := startCDCPostgres(ctx, t)
	cluster.createDB(ctx, t, "pin",
		"alter database pin set search_path = public",
		"alter database pin set datestyle = 'German'",
		"alter database pin set intervalstyle = 'sql_standard'",
		"alter database pin set extra_float_digits = -15",
	)

	// the connection string asks for other values in every spelling libpq has.
	dsn := cluster.dsn("pin") +
		" Search_Path=public DateStyle=SQL options='-c search_path=public -c intervalstyle=sql_standard'"

	// datestyle keeps the day and month order of the server, which ISO output does not use.
	sourceSettings := map[string]string{
		"search_path": "pg_catalog, pg_temp", "datestyle": "ISO, MDY", "intervalstyle": "postgres", "extra_float_digits": "3",
	}

	for _, side := range []string{connSideSource, connSideTarget} {
		cfg, err := resolveConnConfig(side, dsn, connRefs{})
		require.NoError(t, err)

		conn, err := pgx.ConnectConfig(ctx, cfg)
		require.NoError(t, err)

		var searchPath string

		require.NoError(t, conn.QueryRow(ctx, "show search_path").Scan(&searchPath))
		assert.Equal(t, "pg_catalog, pg_temp", searchPath, side)
		require.NoError(t, conn.Close(ctx))
	}

	cfg, err := resolveConnConfig(connSideSource, dsn, connRefs{})
	require.NoError(t, err)

	replication, err := pgconn.ConnectConfig(ctx, replicationConfig(cfg))
	require.NoError(t, err)
	t.Cleanup(func() { _ = replication.Close(context.Background()) })

	control, err := pgx.ConnectConfig(ctx, cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = control.Close(context.Background()) })

	for name, want := range sourceSettings {
		results, err := replication.Exec(ctx, "show "+name).ReadAll()
		require.NoError(t, err)
		require.Len(t, results[0].Rows, 1)
		assert.Equal(t, want, string(results[0].Rows[0][0]), "replication connection %s", name)

		var got string

		require.NoError(t, control.QueryRow(ctx, "show "+name).Scan(&got))
		assert.Equal(t, want, got, "control connection %s", name)
	}
}

func rowValues(row string, id int) string {
	return fmt.Sprintf(row, id)
}

func TestSourceOutputSettingsDoNotChangeValues_Integration(t *testing.T) {
	ctx := context.Background()
	cluster := startCDCPostgres(ctx, t)
	src := cluster.createDB(ctx, t, "fmt_src",
		"alter database fmt_src set datestyle = 'German'",
		"alter database fmt_src set intervalstyle = 'sql_standard'",
		"alter database fmt_src set extra_float_digits = -15",
	)
	dst := cluster.createDB(ctx, t, "fmt_dst")

	const (
		ddl = "create table samples (id int primary key, d date, ts timestamptz, i interval, f float8, r real)"
		row = "(%d, date '2026-03-04', timestamptz '2026-03-04 05:06:07.123456+00', " +
			"interval '-3 days -04:05:06', 0.1::float8 + 0.2::float8, 1.2345678::real)"
		read = "select concat_ws('|', id, to_char(d, 'YYYY-MM-DD'), extract(epoch from ts), " +
			"extract(epoch from i), f, r) from samples order by id"
	)

	src.exec(ddl, "insert into samples values "+rowValues(row, 1))
	src.exec("set datestyle = 'ISO'", "set intervalstyle = 'postgres'", "set extra_float_digits = 1")

	running := streamCDC(ctx, t, cdcTestConfig(src, dst, "fmt_slot"))
	src.exec("insert into samples values " + rowValues(row, 2))

	running.waitFor(t, dst, "select count(*)::text from samples", "2")
	assert.Equal(t, src.list(read), dst.list(read), "row 1 is copied, row 2 is streamed")
}

// userObjects are the types and functions source tables use, all outside pg_catalog. The engine
// never creates them, so source and target both have them.
var userObjects = []string{
	"create extension citext",
	"create extension ltree",
	"create type public.mood as enum ('sad', 'ok')",
	"create domain public.code as public.citext check (length(value) < 20)",
	"create type public.pair as (a int, b text)",
	"create function public.bucket(v int) returns int immutable language sql return v / 10",
	"create schema app",
	"create type app.kind as enum ('x', 'y')",
}

const partitionLayout = `
select c.oid::regclass::text || ' ' || coalesce(pg_get_partkeydef(c.oid), '') || ' ' ||
    coalesce(pg_get_expr(c.relpartbound, c.oid), '')
from pg_class c join pg_namespace n on n.oid = c.relnamespace
where c.relkind in ('r', 'p') and n.nspname in ('public', 'app')
order by 1`

const columnTypes = `
select a.attrelid::regclass::text || '.' || a.attname || ' ' || format_type(a.atttypid, a.atttypmod)
from pg_attribute a join pg_class c on c.oid = a.attrelid join pg_namespace n on n.oid = c.relnamespace
where c.relkind in ('r', 'p') and n.nspname in ('public', 'app') and a.attnum > 0 and not a.attisdropped
order by 1`

func TestUserTypesWorkWithThePinnedSearchPath_Integration(t *testing.T) {
	ctx := context.Background()
	cluster := startCDCPostgres(ctx, t)
	src := cluster.createDB(ctx, t, "types_src", "alter database types_src set datestyle = 'German'")
	dst := cluster.createDB(ctx, t, "types_dst")

	src.exec(userObjects...)
	dst.exec(userObjects...)
	src.exec(
		"set datestyle = 'ISO, MDY'",
		"create table accounts (login citext primary key, note text)",
		"create table codes (code public.code primary key, n int)",
		"create table nodes (path ltree primary key, n int)",
		"create table loose (tag citext, n int)",
		"alter table loose replica identity full",
		"create table typed (id int primary key, m mood, p pair, ms mood[], tags citext[])",
		"create table app.items (id int primary key, k app.kind)",
		"create table by_mood (id int, m mood, primary key (id, m)) partition by list (m)",
		"create table by_mood_ok partition of by_mood for values in ('ok')",
		"create table by_time (id int, at timestamptz, primary key (id, at)) partition by range (at)",
		"create table by_time_march partition of by_time for values from ('2026-03-04') to ('2026-04-03')",
		"create table by_bucket (id int) partition by range (public.bucket(id))",
		"create table by_bucket_low partition of by_bucket for values from (0) to (10)",
		"alter table by_bucket_low replica identity full",
		"alter table by_bucket replica identity full",
		"insert into accounts values ('Alice', 'a'), ('Bob', 'b')",
		"insert into codes values ('c1', 1), ('c2', 1)",
		"insert into nodes values ('a.b', 1), ('a.c', 1)",
		"insert into loose values ('keep', 1), ('drop', 1)",
		"insert into typed values (1, 'sad', row(1, 'x'), '{sad,ok}', '{A,b}')",
		"insert into app.items values (1, 'x')",
		"insert into by_mood values (1, 'ok')",
		"insert into by_time values (1, '2026-03-05 00:00:00+00')",
		"insert into by_bucket values (5)",
	)

	running := streamCDC(ctx, t, cdcTestConfig(src, dst, "types_slot"))
	assert.Equal(t, src.list(partitionLayout), dst.list(partitionLayout), "partition clauses created by the copy")
	assert.Equal(t, src.list(columnTypes), dst.list(columnTypes), "column types created by the copy")

	src.exec(
		"update accounts set note = 'changed' where login = 'Alice'",
		"delete from accounts where login = 'Bob'",
		"update codes set n = 2 where code = 'c1'",
		"delete from codes where code = 'c2'",
		"update nodes set n = 2 where path = 'a.b'",
		"delete from nodes where path = 'a.c'",
		"update loose set n = 9 where tag = 'keep'",
		"delete from loose where tag = 'drop'",
		"update typed set m = 'ok', ms = '{ok}' where id = 1",
		"update app.items set k = 'y' where id = 1",
		"delete from by_bucket where id = 5",
		"create table app.later (id int primary key, k app.kind, c citext) partition by range (id)",
		"create table app.later_1 partition of app.later for values from (0) to (10)",
		"alter table typed add column extra mood",
		"alter table accounts add column alias citext",
		"insert into accounts values ('Carol', 'c', 'raw-alias')",
	)

	running.waitFor(t, dst, "select login || ':' || note from accounts order by login", "Alice:changed", "Carol:c")
	running.waitFor(t, dst, "select code || ':' || n from codes order by code", "c1:2")
	running.waitFor(t, dst, "select path::text || ':' || n from nodes order by path", "a.b:2")
	running.waitFor(t, dst, "select tag || ':' || n from loose order by tag", "keep:9")
	running.waitFor(t, dst, "select m::text || ms::text from typed", "ok{ok}")
	running.waitFor(t, dst, "select k::text from app.items", "y")
	running.waitFor(t, dst, "select count(*)::text from by_bucket", "0")
	running.waitFor(t, dst, "select (alias is not null and alias <> 'raw-alias')::text from accounts where login = 'Carol'", "true")
	assert.Equal(t, src.list(partitionLayout), dst.list(partitionLayout), "partition clauses created from the stream")
	assert.Equal(t, src.list(columnTypes), dst.list(columnTypes), "column types created from the stream")
	assert.Zero(t, running.consumer.Status().RowsNotFound)

	src.exec(
		"create table uniq (code citext not null unique, k app.kind)",
		"alter table uniq replica identity using index uniq_code_key",
		"insert into uniq values ('u1', 'x'), ('u2', 'x')",
		"delete from uniq where code = 'u2'",
		"alter table loose alter column tag type public.code",
		"alter table typed drop column extra",
		"truncate app.items",
	)

	running.waitFor(t, dst, "select count(*)::text from uniq", "1")
	running.waitFor(t, dst, "select count(*)::text from app.items", "0")

	// dropped last and alone: a schema read concurrent with a drop is not atomic.
	src.exec("drop table app.later", "insert into app.items values (2, 'x')")
	running.waitFor(t, dst, "select count(*)::text from app.items", "1")
	running.waitFor(t, dst, "select (to_regclass('app.later') is null)::text", "true")
	assert.Equal(t, src.list(partitionLayout), dst.list(partitionLayout), "partitioned tables after drops")
	assert.Equal(t, src.list(columnTypes), dst.list(columnTypes), "column types after type changes and drops")
	running.stop()

	resume := cdcTestConfig(src, dst, "types_slot")
	resumed := streamCDC(ctx, t, resume)
	assert.NotContains(t, strings.Join(resumed.consumer.Status().Alerts, "\n"), "different type")
}
