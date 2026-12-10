//go:build integration
// +build integration

/*
2026 © Postgres.ai
*/

package logicalcdc

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

func maskRule(table, column, transform string) models.MaskingRule {
	return models.MaskingRule{Table: table, Column: column, Transform: transform}
}

func TestAMaskedKeyCollisionIsAnError_Integration(t *testing.T) {
	ctx := context.Background()
	cluster := startCDCPostgres(ctx, t)

	// format_preserving_name has 256 outputs, so 300 keys cannot all stay distinct.
	const manyUsers = "insert into users select 'user-' || g, g from generate_series(1, 300) g"

	rules := []models.MaskingRule{maskRule("public.users", "name", models.TransformFormatPreservingName)}

	t.Run("in the initial copy", func(t *testing.T) {
		src, dst := newPair(ctx, t, cluster, "collide_copy", "create table users (name text primary key, v int)", manyUsers)
		cfg := cdcTestConfig(src, dst, "collide_copy")
		cfg.MaskingConfig.Rules = rules

		_, err := prepareCDC(ctx, t, cfg)

		require.Error(t, err)
		assert.True(t, isPermanentError(err))
		assert.Contains(t, err.Error(), "public.users")
		assert.Empty(t, dst.list(publicTables), "the copy commits nothing, the table it created included")
	})

	t.Run("in the stream", func(t *testing.T) {
		src, dst := newPair(ctx, t, cluster, "collide_stream", "create table users (name text primary key, v int)")
		cfg := cdcTestConfig(src, dst, "collide_stream")
		cfg.MaskingConfig.Rules = rules

		running := streamCDC(ctx, t, cfg)
		src.exec(manyUsers)

		err := running.ended(t)

		require.Error(t, err)
		assert.True(t, isPermanentError(err))
		assert.Contains(t, err.Error(), "public.users")
		assert.Equal(t, "0", dst.scalar("select count(*)::text from users"), "the transaction is rolled back")
	})
}

func TestIntegerKeysOfEveryWidthStayDistinctAndJoined_Integration(t *testing.T) {
	ctx := context.Background()
	cluster := startCDCPostgres(ctx, t)

	// an earlier build hashed smallint keys into 32,767 values: a few hundred rows already collided.
	src, dst := newPair(ctx, t, cluster, "intkeys",
		"create table accounts (id bigint primary key)",
		"create table tags (id smallint primary key, account_id int not null references accounts (id))",
		"insert into accounts select g from generate_series(-2000, 2000) g",
		"insert into tags select g, g from generate_series(-2000, 2000) g")

	fkRule := func(table, column, group string) models.MaskingRule {
		return models.MaskingRule{Table: table, Column: column, Transform: models.TransformDeterministicFKHash, FKGroup: group}
	}

	cfg := cdcTestConfig(src, dst, "intkeys")
	cfg.MaskingConfig.Rules = []models.MaskingRule{
		fkRule("public.accounts", "id", "account"), fkRule("public.tags", "account_id", "account"), fkRule("public.tags", "id", "tag"),
	}

	const joined = "select count(*)::text from tags join accounts on accounts.id = tags.account_id"

	running := streamCDC(ctx, t, cfg)
	assert.Equal(t, "4001", dst.scalar(joined))
	assert.Equal(t, "0", dst.scalar("select count(*)::text from tags where (id < 0) <> (account_id < 0)"))

	src.exec("insert into accounts values (40000)", "update tags set account_id = 40000 where id = 0")
	running.waitFor(t, dst, "select count(*)::text from tags where account_id = 0", "0")
	assert.Equal(t, "4001", dst.scalar(joined), "a key above smallint joins its bigint parent and its integer child")
}

// textForms has, per source column type, a value whose output function text differs from a cast to text, or might.
var textForms = []struct{ column, columnType, value string }{
	{column: "c", columnType: "char(8)", value: "ab"},
	{column: "i", columnType: "inet", value: "10.0.0.1"},
	{column: "b", columnType: "boolean", value: "true"},
	{column: "f", columnType: "float8", value: "0.1"},
	{column: "y", columnType: "bytea", value: `\xdeadbeef`},
	{column: "ts", columnType: "timestamptz", value: "2026-03-04 05:06:07.5+03"},
	{column: "d", columnType: "date", value: "2026-03-04"},
	{column: "iv", columnType: "interval", value: "1 year -2 days 03:00:00"},
	{column: "n", columnType: "numeric(12,4)", value: "3.1"},
	{column: "a", columnType: "char(4)[]", value: "{x,y}"},
	{column: "ba", columnType: "boolean[]", value: "{true,false}"},
	{column: "u", columnType: "uuid", value: "11111111-1111-1111-1111-111111111111"},
	{column: "j", columnType: "jsonb", value: `{"b": 2, "a": 1}`},
	{column: "x", columnType: "xml", value: "<a>1</a>"},
	{column: "bits", columnType: "bit(5)", value: "10100"},
	{column: "r", columnType: "tstzrange", value: "[2026-01-01,2026-02-01)"},
	{column: "m", columnType: "money", value: "12.5"},
	{column: "nm", columnType: "name", value: "who"},
	{column: "qc", columnType: `"char"`, value: "q"},
	{column: "p", columnType: "point", value: "(1.5,2)"},
}

func TestCopyAndStreamMaskTheSameText_Integration(t *testing.T) {
	ctx := context.Background()
	cluster := startCDCPostgres(ctx, t)

	source := []string{"id int primary key"}
	target := []string{"id int primary key"}
	names := make([]string, 0, len(textForms))
	values := make([]string, 0, len(textForms))

	var rules []models.MaskingRule

	for _, form := range textForms {
		source = append(source, form.column+" "+form.columnType, "raw_"+form.column+" "+form.columnType)
		target = append(target, form.column+" text", "raw_"+form.column+" "+form.columnType)
		names = append(names, form.column, "raw_"+form.column)
		values = append(values, "'"+form.value+"'", "'"+form.value+"'")
		rules = append(rules, maskRule("public.t", form.column, models.TransformSaltedHash))
	}

	insert := func(id string) string {
		return "insert into t (id, " + strings.Join(names, ", ") + ") values (" + id + ", " + strings.Join(values, ", ") + ")"
	}

	src, dst := newPair(ctx, t, cluster, "textforms", "create table t ("+strings.Join(source, ", ")+")", insert("1"))
	dst.exec("create table t (" + strings.Join(target, ", ") + ")")

	cfg := cdcTestConfig(src, dst, "textforms")
	cfg.MaskingConfig.Rules = rules

	running := streamCDC(ctx, t, cfg)
	src.exec(insert("2"))
	running.waitFor(t, dst, "select count(*)::text from t", "2")

	for _, form := range textForms {
		t.Run(form.columnType, func(t *testing.T) {
			masked := dst.list("select " + form.column + " from t order by id")
			assert.Equal(t, masked[0], masked[1], "the copied and the streamed value are masked alike")

			raw := dst.list("select raw_" + form.column + "::text from t order by id")
			assert.Equal(t, raw[0], raw[1])
		})
	}
}

func TestAKeyMaskedFromItsTextFindsTheCopiedRow_Integration(t *testing.T) {
	ctx := context.Background()
	cluster := startCDCPostgres(ctx, t)
	src, dst := newPair(ctx, t, cluster, "charkey", "create table t (code char(8) primary key, note text)",
		"insert into t values ('ab', 'copied'), ('cd', 'copied')")
	dst.exec("create table t (code text primary key, note text)")

	cfg := cdcTestConfig(src, dst, "charkey")
	cfg.MaskingConfig.Rules = []models.MaskingRule{maskRule("public.t", "code", models.TransformSaltedHash)}

	running := streamCDC(ctx, t, cfg)
	src.exec("delete from t where code = 'cd'", "update t set note = 'changed' where code = 'ab'")

	running.waitFor(t, dst, "select note from t", "changed")
	assert.Zero(t, running.consumer.Status().RowsNotFound)
}

func TestCopyRunsNoCastOfTheTypeOwner_Integration(t *testing.T) {
	ctx := context.Background()
	cluster := startCDCPostgres(ctx, t)
	src, dst := newPair(ctx, t, cluster, "castowner",
		"create role cast_owner",
		"grant create, usage on schema public to cast_owner",
		"set role cast_owner",
		"create type pair as (who text)",
		// the cast runs as whoever reads the column as text.
		"create function pair_text(pair) returns text language sql as $$ select '(cast ran as ' || current_user || ')' $$",
		"create cast (pair as text) with function pair_text(pair)",
		"reset role",
		"create table t (id int primary key, p pair)",
		"insert into t values (1, row('stored'))",
	)
	dst.exec("create type pair as (who text)")

	_, err := prepareCDC(ctx, t, cdcTestConfig(src, dst, "castowner"))

	require.NoError(t, err)
	assert.Equal(t, "stored", dst.scalar("select (p).who from t"))
}

func TestRowLevelSecurityFailsTheCopy_Integration(t *testing.T) {
	ctx := context.Background()
	cluster := startCDCPostgres(ctx, t)
	src, dst := newPair(ctx, t, cluster, "rls",
		"create role rls_reader login replication password '"+cdcTestPassword+"'",
		"create table t (id int primary key)",
		"insert into t values (1), (2), (3)",
		"create function first_only(int) returns boolean language sql as $$ select $1 = 1 $$",
		"alter table t enable row level security",
		"create policy p on t using (first_only(id))",
		"grant select on t to rls_reader",
		"create publication rls_pub for all tables",
	)

	cfg := cdcTestConfig(src, dst, "rls")
	cfg.SourceDSN = strings.Replace(src.dsn, "user=postgres", "user=rls_reader", 1)
	cfg.CreatePublication, cfg.InstallDDLEventTrigger, cfg.DDLCaptureMode = false, false, DDLCaptureModeCatalogDiff

	_, err := prepareCDC(ctx, t, cfg)

	require.Error(t, err)
	assert.True(t, isPermanentError(err), err.Error())
	assert.Contains(t, err.Error(), "row-level security")
	assert.Contains(t, err.Error(), "public.t")
	assert.Empty(t, dst.list(publicTables))

	src.exec("alter role rls_reader bypassrls")

	_, err = prepareCDC(ctx, t, cfg)

	require.NoError(t, err)
	assert.Equal(t, []string{"1", "2", "3"}, dst.list("select id::text from t order by id"))
}

// queryHook runs a function once, when the first statement containing match starts or ends on the traced connection.
type queryHook struct {
	match string
	atEnd bool
	run   func()

	fired   bool
	pending bool
}

func (h *queryHook) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if h.fired || !strings.Contains(data.SQL, h.match) {
		return ctx
	}

	h.fired, h.pending = true, h.atEnd
	if !h.atEnd {
		h.run()
	}

	return ctx
}

func (h *queryHook) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {
	if !h.pending {
		return
	}

	h.pending = false
	h.run()
}

// hookedConsumer is a consumer whose source control connection runs hook.
func hookedConsumer(t *testing.T, cfg ConsumerConfig, hook *queryHook) *Consumer {
	t.Helper()

	consumer, err := NewConsumer(cfg, nil)
	require.NoError(t, err)
	t.Cleanup(func() { consumer.closeConnections(context.Background()) })

	consumer.sourceConnCfg.Tracer = hook

	return consumer
}

func TestATableRewrittenDuringTheCopyKeepsItsRows_Integration(t *testing.T) {
	ctx := context.Background()
	cluster := startCDCPostgres(ctx, t)

	setup := []string{
		"create table a_first (id int primary key)",
		"create table b_second (id int primary key, v int)",
		"insert into a_first values (1)",
		"insert into b_second values (1, 10), (2, 20)",
	}
	rewrite := "alter table b_second alter column v type text"

	t.Run("an alter waits for the copy", func(t *testing.T) {
		src, dst := newPair(ctx, t, cluster, "rewrite_wait", setup...)
		altered := make(chan error, 1)
		ddl := cluster.connect(ctx, t, src.dsn)

		hook := &queryHook{match: `"id" from only "public"."a_first"`, run: func() {
			go func() {
				_, err := ddl.Exec(context.Background(), rewrite)
				altered <- err
			}()

			// long enough for an alter nothing blocks to commit before the next table is read.
			select {
			case err := <-altered:
				altered <- err
			case <-time.After(2 * time.Second):
			}
		}}

		consumer := hookedConsumer(t, cdcTestConfig(src, dst, "rewrite_wait"), hook)

		require.NoError(t, consumer.Prepare(ctx))
		require.True(t, hook.fired)
		assert.Equal(t, []string{"1:10", "2:20"}, dst.list("select id || ':' || v from b_second order by id"))
		require.NoError(t, <-altered)
	})

	t.Run("an alter before the tables are locked fails the copy, which is retried", func(t *testing.T) {
		src, dst := newPair(ctx, t, cluster, "rewrite_early", setup...)
		ddl := cluster.connect(ctx, t, src.dsn)

		hook := &queryHook{match: "set transaction snapshot", atEnd: true, run: func() {
			_, err := ddl.Exec(context.Background(), rewrite)
			assert.NoError(t, err)
		}}

		cfg := cdcTestConfig(src, dst, "rewrite_early")
		err := hookedConsumer(t, cfg, hook).Prepare(ctx)

		require.Error(t, err)
		require.True(t, hook.fired)
		assert.False(t, isPermanentError(err), err.Error())
		assert.Contains(t, err.Error(), "public.b_second")

		_, err = prepareCDC(ctx, t, cfg)

		require.NoError(t, err)
		assert.Equal(t, []string{"1:10", "2:20"}, dst.list("select id || ':' || v from b_second order by id"))
	})
}

func TestInitialCopyBatchedCopyFromHighThroughput_Integration(t *testing.T) {
	ctx := context.Background()
	cluster := startCDCPostgres(ctx, t)

	src, dst := newPair(ctx, t, cluster, "copy_10k",
		"create table customers (id int generated always as identity primary key, email text not null, note text)",
		`insert into customers (email, note)
		 select 'user_' || g || '@prod.example.com',
		        case when g % 5 = 0 then null else E'line1\tline2\n\\slash_' || g end
		 from generate_series(1, 10000) g`,
	)

	cfg := cdcTestConfig(src, dst, "copy_10k")
	cfg.MaskingConfig.Rules = []models.MaskingRule{
		{Table: "public.customers", Column: "email", Transform: models.TransformFormatPreservingEmail, Domain: "masked.invalid"},
	}

	started := time.Now()
	consumer, err := prepareCDC(ctx, t, cfg)
	elapsed := time.Since(started)

	require.NoError(t, err)
	assert.Equal(t, int64(10000), consumer.Status().InitialRowsApplied)
	assert.True(t, consumer.Status().InitialCopyCompleted)
	assert.Equal(t, "10000", dst.scalar("select count(*)::text from customers"))
	assert.Equal(t, "10000", dst.scalar("select count(*)::text from customers where email like '%@masked.invalid'"))
	assert.Equal(t, "2000", dst.scalar("select count(*)::text from customers where note is null"))
	assert.Equal(t, "line1\tline2\n\\slash_1", dst.scalar("select note from customers where id = 1"))
	assert.Less(t, elapsed, 2*time.Second, "10k masked rows via batched COPY FROM STDIN must complete fast (took %s)", elapsed)
	t.Logf("copied and masked 10,000 rows via batched COPY FROM STDIN in %s", elapsed)
}
