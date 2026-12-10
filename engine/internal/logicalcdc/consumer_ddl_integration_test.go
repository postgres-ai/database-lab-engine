//go:build integration
// +build integration

/*
2026 © Postgres.ai
*/

package logicalcdc

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

func TestInsertsAfterAnInStreamTypeChange_Integration(t *testing.T) {
	ctx := context.Background()
	cluster := startCDCPostgres(ctx, t)

	for _, mode := range []string{"trigger", "diff"} {
		t.Run(mode, func(t *testing.T) {
			src, dst := newPair(ctx, t, cluster, "retyped_"+mode, "create table t (id int primary key, v int)")
			cfg := cdcTestConfig(src, dst, "retyped_"+mode)

			if mode == "diff" {
				cfg = inCatalogDiff(cfg)
			}

			running := streamCDC(ctx, t, cfg)
			src.exec("insert into t values (1, 10)")
			running.waitFor(t, dst, "select id || ':' || v from t order by id", "1:10")

			src.exec("alter table t alter column v type text", "insert into t values (2, 'twenty')",
				"update t set v = 'ten' where id = 1")

			running.waitFor(t, dst, "select id || ':' || v from t order by id", "1:ten", "2:twenty")
		})
	}
}

const primaryKeyOf = "select coalesce((select pg_get_constraintdef(oid) from pg_constraint " +
	"where conrelid = 't'::regclass and contype = 'p'), '')"

func TestPrimaryKeyChangesReachTheTarget_Integration(t *testing.T) {
	ctx := context.Background()
	cluster := startCDCPostgres(ctx, t)

	keyless := []string{"create table t (id int not null, v text)", "alter table t replica identity full",
		"insert into t values (1, 'copied')"}

	cases := []struct {
		name, key string
		setup     []string
		change    []string
	}{
		{name: "added", key: "PRIMARY KEY (id)", setup: keyless, change: []string{"alter table t add primary key (id)"}},
		{name: "added_catalog_diff", key: "PRIMARY KEY (id)", setup: keyless, change: []string{"alter table t add primary key (id)"}},
		{name: "replaced", key: "PRIMARY KEY (id, v)",
			setup:  []string{"create table t (id int primary key, v text not null)", "insert into t values (1, 'copied')"},
			change: []string{"alter table t drop constraint t_pkey, add primary key (id, v)"}},
		{name: "column_of_the_key_dropped", key: "PRIMARY KEY (id)",
			setup:  []string{"create table t (id int, part int, v text, primary key (id, part))", "insert into t values (1, 1, 'copied')"},
			change: []string{"alter table t drop column part", "alter table t add primary key (id)"}},
		{name: "dropped", key: "",
			setup:  []string{"create table t (id int primary key, v text)", "insert into t values (1, 'copied')"},
			change: []string{"alter table t replica identity full, drop constraint t_pkey"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src, dst := newPair(ctx, t, cluster, "pk_"+tc.name, tc.setup...)
			cfg := cdcTestConfig(src, dst, "pk_"+tc.name)

			if tc.name == "added_catalog_diff" {
				cfg = inCatalogDiff(cfg)
			}

			running := streamCDC(ctx, t, cfg)
			src.exec(tc.change...)
			src.exec("insert into t values (2, 'streamed')", "update t set v = 'changed' where id = 1")

			running.waitFor(t, dst, "select id || ':' || v from t order by id", "1:changed", "2:streamed")
			assert.Equal(t, tc.key, dst.scalar(primaryKeyOf))
		})
	}
}

func TestKeysOfTheTargetAreBroughtUpOnStart_Integration(t *testing.T) {
	ctx := context.Background()
	cluster := startCDCPostgres(ctx, t)
	keyless := []string{"create table t (id int not null, v text)", "alter table t replica identity full",
		"insert into t values (1, 'copied')"}

	t.Run("a key added while CDC was down", func(t *testing.T) {
		src, dst := newPair(ctx, t, cluster, "pk_offline", keyless...)
		cfg := cdcTestConfig(src, dst, "pk_offline")

		streamCDC(ctx, t, cfg).stop()
		src.exec("alter table t add primary key (id)")

		streamCDC(ctx, t, cfg)

		assert.Equal(t, "PRIMARY KEY (id)", dst.scalar(primaryKeyOf))
	})

	t.Run("a key the target table lacks before a copy over old rows", func(t *testing.T) {
		src, dst := newPair(ctx, t, cluster, "pk_copy", "create table t (id int primary key, v text)",
			"insert into t values (1, 'copied')")
		dst.exec("create table t (id int, v text)", "insert into t values (1, 'old'), (1, 'old again')")
		cfg := cdcTestConfig(src, dst, "pk_copy")
		cfg.ForceResync = true

		_, err := prepareCDC(ctx, t, cfg)

		require.NoError(t, err)
		assert.Equal(t, "PRIMARY KEY (id)", dst.scalar(primaryKeyOf))
		assert.Equal(t, []string{"copied"}, dst.list("select v from t"))
	})
}

func TestAKeyOfANewColumnKeepsTheStreamRunning_Integration(t *testing.T) {
	ctx := context.Background()
	cluster := startCDCPostgres(ctx, t)
	src, dst := newPair(ctx, t, cluster, "serialkey", "create table t (v text)", "alter table t replica identity full",
		"insert into t values ('copied')")

	running := streamCDC(ctx, t, cdcTestConfig(src, dst, "serialkey"))
	// the source numbers its rows in a rewrite, which no row change reports.
	src.exec("alter table t add column id bigserial primary key", "insert into t (v) values ('streamed')")

	running.waitFor(t, dst, "select v from t order by v", "copied", "streamed")
	assert.Contains(t, running.consumer.Status().PendingResyncTables, "public.t")

	src.exec("update t set v = 'changed' where v = 'streamed'")

	running.waitFor(t, dst, "select v from t order by v", "changed", "copied")
}

func TestAutoObfuscatedIntegerKeysStayDistinct_Integration(t *testing.T) {
	ctx := context.Background()
	cluster := startCDCPostgres(ctx, t)

	// an earlier build hashed a new smallint column into 32,767 positive values: a few hundred keys already collided.
	const (
		manyRows = "insert into codes select g, g from generate_series(-2000, 2000) g"
		signs    = "select count(*) filter (where code < 0) || ':' || count(*) filter (where code = 0) from codes"
		allCodes = "select string_agg(code::text, ',' order by code) from codes"
		hasCode  = "select count(*)::text from information_schema.columns where table_name = 'codes' and column_name = 'code'"
	)

	t.Run("the primary key of a table created mid-stream", func(t *testing.T) {
		src, dst := newPair(ctx, t, cluster, "obfkey_table", "create table anchor (id int primary key)")

		running := streamCDC(ctx, t, cdcTestConfig(src, dst, "obfkey_table"))
		src.exec("create table codes (code smallint primary key, n int not null)", manyRows)

		running.waitFor(t, dst, "select count(*)::text from codes", "4001")
		assert.Equal(t, "2000:1", dst.scalar(signs), "a value keeps its sign")
		assert.NotEqual(t, src.scalar(allCodes), dst.scalar(allCodes))
	})

	t.Run("a unique column added mid-stream", func(t *testing.T) {
		src, dst := newPair(ctx, t, cluster, "obfkey_column", "create table codes (id int primary key)")

		running := streamCDC(ctx, t, cdcTestConfig(src, dst, "obfkey_column"))
		src.exec("alter table codes add column code smallint unique")
		running.waitFor(t, dst, hasCode, "1")
		// the unique index of an added column is not created on the target; this one makes a collision fail the insert.
		dst.exec("create unique index on codes (code)")

		src.exec(manyRows)

		running.waitFor(t, dst, "select count(distinct code)::text from codes", "4001")
		assert.Equal(t, "2000:1", dst.scalar(signs), "a value keeps its sign")
		assert.NotEqual(t, src.scalar(allCodes), dst.scalar(allCodes))
	})
}

var typedColumns = []string{
	"create type mood as enum ('low', 'high')",
	"create domain shortcode as varchar(4)",
	"create domain level as mood",
}

const typedTable = "create table typed (id int primary key, m mood not null, n numeric[] not null, s shortcode not null, " +
	"l level not null, iv interval not null, b bit(3) not null, x xml not null, p point not null, r int4range not null, " +
	"amount money not null, tags text[] not null, stamps timestamptz[] not null, c \"char\" not null, " +
	"nums numeric(6,2)[] not null, vc varbit not null, ln line not null, bx box not null, mr int4multirange not null)"

const typedRow = "insert into typed values (1, 'high', '{1.5}', 'ab', 'low', '1 day', '101', '<a/>', '(1,2)', '[1,5)', " +
	"'12.5', '{x}', '{2026-01-01}', 'q', '{1.25}', '11', '{1,2,3}', '(1,1),(0,0)', '{[1,2)}')"

func TestGeneratedValuesFitTheColumnType_Integration(t *testing.T) {
	ctx := context.Background()
	cluster := startCDCPostgres(ctx, t)

	t.Run("columns of a table created mid-stream", func(t *testing.T) {
		src, dst := newPair(ctx, t, cluster, "typed_new", append(typedColumns, "create table anchor (id int primary key)")...)
		dst.exec(typedColumns...)

		running := streamCDC(ctx, t, cdcTestConfig(src, dst, "typed_new"))
		src.exec(typedTable, typedRow)

		running.waitFor(t, dst, "select count(*)::text from typed", "1")
		assert.NotEqual(t, "{1.5}", dst.scalar("select n::text from typed"))
	})

	t.Run("an auto_obfuscate rule in the copy", func(t *testing.T) {
		src, dst := newPair(ctx, t, cluster, "typed_copy", typedColumns...)
		dst.exec(typedColumns...)
		src.exec(typedTable, typedRow)

		cfg := cdcTestConfig(src, dst, "typed_copy")
		for _, column := range []string{"m", "n", "s", "l", "iv", "b", "x", "p", "r", "amount", "tags", "stamps", "c", "nums",
			"vc", "ln", "bx", "mr"} {
			cfg.MaskingConfig.Rules = append(cfg.MaskingConfig.Rules, maskRule("public.typed", column, models.TransformAutoObfuscate))
		}

		_, err := prepareCDC(ctx, t, cfg)

		require.NoError(t, err)
		assert.Equal(t, "1", dst.scalar("select count(*)::text from typed"))
	})

	t.Run("unique_generator on integer, uuid and numeric keys", func(t *testing.T) {
		src, dst := newPair(ctx, t, cluster, "typed_unique",
			"create table t (big bigint primary key, small smallint not null, i int not null, u uuid not null, n numeric(9,0) not null)",
			"insert into t values (1, 1, 1, '11111111-1111-1111-1111-111111111111', 1)")

		cfg := cdcTestConfig(src, dst, "typed_unique")
		for _, column := range []string{"big", "small", "i", "u", "n"} {
			cfg.MaskingConfig.Rules = append(cfg.MaskingConfig.Rules, maskRule("public.t", column, models.TransformUniqueGenerator))
		}

		running := streamCDC(ctx, t, cfg)
		src.exec("insert into t values (2, 2, 2, '22222222-2222-2222-2222-222222222222', 2)")

		running.waitFor(t, dst, "select count(*)::text from t", "2")
		assert.Equal(t, "0", dst.scalar("select count(*)::text from t where big in (1, 2)"))
	})
}

func TestUpgradedDDLPreservation_Integration(t *testing.T) {
	ctx := context.Background()
	cluster := startCDCPostgres(ctx, t)

	src, dst := newPair(ctx, t, cluster, "ddl_preserve",
		"create table accounts (id int primary key, name text not null default 'unnamed', balance int not null default 0 check (balance >= 0))",
		"create index idx_accounts_name on accounts (name)",
		"create table orders (id int primary key, account_id int not null references accounts (id) on delete cascade, amount int not null check (amount > 0))",
		"create index idx_orders_account_id on orders (account_id)",
		"create table events (id int primary key, bucket int not null) partition by range (id)",
		"create table events_p1 partition of events for values from (0) to (100)",
		"create table events_p2 (id int primary key, bucket int not null)",
		"insert into accounts (id, name, balance) values (1, 'acme', 50)",
		"insert into orders (id, account_id, amount) values (10, 1, 25)",
	)

	running := streamCDC(ctx, t, cdcTestConfig(src, dst, "ddl_preserve"))

	// Initial copy preserved DEFAULT, CHECK, secondary indexes, and FOREIGN KEY on target.
	assert.Contains(t, dst.scalar("select pg_get_expr(adbin, adrelid) from pg_attrdef where adrelid = 'accounts'::regclass and adnum = (select attnum from pg_attribute where attrelid = 'accounts'::regclass and attname = 'name')"), "unnamed")
	assert.NotEmpty(t, dst.scalar("select conname from pg_constraint where conrelid = 'accounts'::regclass and contype = 'c'"))
	assert.NotEmpty(t, dst.scalar("select conname from pg_constraint where conrelid = 'orders'::regclass and contype = 'f'"))
	assert.Contains(t, dst.list("select indexname::text from pg_indexes where tablename = 'accounts' order by 1"), "idx_accounts_name")
	assert.Contains(t, dst.list("select indexname::text from pg_indexes where tablename = 'orders' order by 1"), "idx_orders_account_id")

	// ADD COLUMN NOT NULL DEFAULT fills existing target rows without silent NULL divergence.
	src.exec(
		"alter table accounts add column status text not null default 'active'",
		"insert into accounts (id, name, balance) values (2, 'beta', 100)",
	)
	running.waitFor(t, dst, "select count(*)::text from accounts", "2")
	assert.Equal(t, "active", dst.scalar("select status from accounts where id = 1"), "existing row must receive DEFAULT value")
	assert.NotEmpty(t, dst.scalar("select status from accounts where id = 2"))
	assert.Equal(t, "true", dst.scalar("select attnotnull::text from pg_attribute where attrelid = 'accounts'::regclass and attname = 'status'"))

	// ALTER COLUMN SET/DROP DEFAULT and DROP/SET NOT NULL propagate to target.
	src.exec(
		"alter table accounts alter column status set default 'pending'",
		"alter table accounts alter column status drop not null",
		"insert into accounts (id, name, balance, status) values (3, 'gamma', 10, null)",
	)
	running.waitFor(t, dst, "select count(*)::text from accounts where status is null", "1")
	assert.Equal(t, "false", dst.scalar("select attnotnull::text from pg_attribute where attrelid = 'accounts'::regclass and attname = 'status'"))
	assert.Contains(t, dst.scalar("select pg_get_expr(adbin, adrelid) from pg_attrdef where adrelid = 'accounts'::regclass and adnum = (select attnum from pg_attribute where attrelid = 'accounts'::regclass and attname = 'status')"), "pending")

	src.exec(
		"update accounts set status = 'active' where status is null",
		"alter table accounts alter column status set not null",
		"alter table accounts alter column status drop default",
		"insert into accounts (id, name, balance, status) values (4, 'delta', 20, 'ok')",
	)
	running.waitFor(t, dst, "select count(*)::text from accounts", "4")
	assert.Equal(t, "true", dst.scalar("select attnotnull::text from pg_attribute where attrelid = 'accounts'::regclass and attname = 'status'"))
	assert.Equal(t, "0", dst.scalar("select count(*)::text from pg_attrdef where adrelid = 'accounts'::regclass and adnum = (select attnum from pg_attribute where attrelid = 'accounts'::regclass and attname = 'status')"))

	// ATTACH PARTITION and DETACH PARTITION propagate to target.
	src.exec(
		"alter table events attach partition events_p2 for values from (100) to (200)",
		"alter table events detach partition events_p1",
		"insert into events (id, bucket) values (150, 2)",
	)
	running.waitFor(t, dst, "select id || ':' || bucket from events order by id", "150:2")
	assert.Equal(t, "true", dst.scalar("select relispartition::text from pg_class where relname = 'events_p2'"))
	assert.Equal(t, "false", dst.scalar("select relispartition::text from pg_class where relname = 'events_p1'"))
}

// Exercise source cascades and row order inside a valid self-referencing INSERT.
func TestForeignKeyActionsDoNotRepeatDuringCDC_Integration(t *testing.T) {
	ctx := context.Background()
	cluster := startCDCPostgres(ctx, t)
	src, dst := newPair(ctx, t, cluster, "fk_apply",
		"create table parent (id int primary key)",
		"create table child (id int primary key, parent_id int references parent on delete cascade)",
		"create table tree (id int primary key, parent_id int references tree)",
		"insert into parent values (1)",
		"insert into child values (1, 1)",
	)

	running := streamCDC(ctx, t, cdcTestConfig(src, dst, "fk_apply"))
	require.NotEmpty(t, dst.scalar("select conname from pg_constraint where conrelid = 'child'::regclass and contype = 'f'"))
	src.exec("delete from parent where id = 1", "insert into tree values (2, 1), (1, null)")

	running.waitFor(t, dst, "select count(*)::text from child", "0")
	running.waitFor(t, dst, "select count(*)::text from tree", "2")
	assert.Empty(t, running.consumer.pipeline.Status().PendingResyncTables)
}
