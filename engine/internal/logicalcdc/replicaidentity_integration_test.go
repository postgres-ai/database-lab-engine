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
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const (
	publicationCount     = "select count(*)::text from pg_publication"
	identityPollInterval = 200 * time.Millisecond
	otherClientSessions  = "select count(*)::text from pg_stat_activity " +
		"where datname = current_database() and backend_type = 'client backend' and pid <> pg_backend_pid()"
)

// noticeLog collects the messages of the notices and warnings a session receives.
type noticeLog struct {
	mu       sync.Mutex
	messages []string
	hints    []string
}

func (l *noticeLog) add(_ *pgconn.PgConn, n *pgconn.Notice) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.messages = append(l.messages, n.Severity+": "+n.Message)
	l.hints = append(l.hints, n.Hint)
}

// take returns the messages and hints received since the last call.
func (l *noticeLog) take() ([]string, []string) {
	l.mu.Lock()
	defer l.mu.Unlock()

	messages, hints := l.messages, l.hints
	l.messages, l.hints = nil, nil

	return messages, hints
}

// noticedSession connects to dsn and collects what the session is told in log.
func noticedSession(ctx context.Context, t *testing.T, cluster cdcCluster, dsn string, log *noticeLog) *pgx.Conn {
	t.Helper()

	cfg, err := pgx.ParseConfig(dsn)
	require.NoError(t, err)

	cfg.OnNotice = log.add

	return cluster.connectConfig(ctx, t, cfg)
}

func alerted(status func() models.CDCStatus, table string) func() bool {
	return func() bool { return strings.Contains(strings.Join(status().Alerts, "\n"), table) }
}

func TestPublicationNeedsReplicaIdentity_Integration(t *testing.T) {
	ctx := context.Background()
	cluster := startCDCPostgres(ctx, t)

	t.Run("a table without a usable replica identity refuses the publication and stays writable", func(t *testing.T) {
		src := cluster.createDB(ctx, t, "ri_src")
		dst := cluster.createDB(ctx, t, "ri_dst")

		src.exec(
			"create table keyed (id int primary key)",
			"create table keyless (v int)",
			"create table nothing_identity (id int primary key)",
			"alter table nothing_identity replica identity nothing",
			"create table deferred (id int primary key deferrable)",
			"create table parted (id int, v int) partition by range (id)",
			"create table parted_leaf partition of parted for values from (0) to (10)",
			"create table dropped_index (id int not null)",
			"create unique index dropped_index_key on dropped_index (id)",
			"alter table dropped_index replica identity using index dropped_index_key",
			"drop index dropped_index_key",
			"insert into keyless values (1)",
		)

		_, err := prepareCDC(ctx, t, cdcTestConfig(src, dst, "ri_slot"))
		require.Error(t, err)

		for _, table := range []string{"keyless", "nothing_identity", "deferred", "parted_leaf", "dropped_index"} {
			assert.Contains(t, err.Error(), "public."+table)
		}

		assert.NotContains(t, err.Error(), "public.keyed")
		require.ErrorIs(t, err, ErrNoReplicaIdentity)
		assert.True(t, isPermanentError(err), "retrying cannot add a replica identity")
		assert.Equal(t, "0", src.scalar(publicationCount))
		assert.Equal(t, "0", src.scalar("select count(*)::text from pg_replication_slots where slot_name = 'ri_slot'"))
		src.exec("update keyless set v = 2", "delete from keyless")
	})

	t.Run("an identity on every table lets the publication be created", func(t *testing.T) {
		src := cluster.createDB(ctx, t, "riok_src")
		dst := cluster.createDB(ctx, t, "riok_dst")

		src.exec(
			"create table keyed (id int primary key)",
			"create table whole (v int)",
			"alter table whole replica identity full",
			"create unlogged table scratch (v int)",
			"create table parted (id int primary key) partition by range (id)",
			"create table parted_leaf partition of parted for values from (0) to (10)",
		)

		_, err := prepareCDC(ctx, t, cdcTestConfig(src, dst, "riok_slot"))
		require.NoError(t, err)
		assert.Equal(t, "1", src.scalar(publicationCount+" where pubname = 'riok_slot_pub'"))
	})

	t.Run("a keyless table created after the publication is reported in alerts", func(t *testing.T) {
		src := cluster.createDB(ctx, t, "rilate_src")
		dst := cluster.createDB(ctx, t, "rilate_dst")

		src.exec("create table keyed (id int primary key)")

		running := streamCDC(ctx, t, cdcTestConfig(src, dst, "rilate_slot"))
		src.exec("create table late_keyless (v int)")

		reported := func() bool {
			return strings.Contains(strings.Join(running.consumer.Status().Alerts, "\n"), "public.late_keyless")
		}

		require.Eventually(t, reported, cdcTestWait, cdcTestTick, "alerts: %q", running.consumer.Status().Alerts)

		src.exec("alter table late_keyless add primary key (v)")

		require.Eventually(t, func() bool { return !reported() }, cdcTestWait, cdcTestTick,
			"alerts: %q", running.consumer.Status().Alerts)
	})

	t.Run("a keyless table is reported before the stream replays its DDL", func(t *testing.T) {
		src := cluster.createDB(ctx, t, "ripoll_src")
		dst := cluster.createDB(ctx, t, "ripoll_dst")

		src.exec("create table keyed (id int primary key)")

		cfg := cdcTestConfig(src, dst, "ripoll_slot")
		cfg.CatalogPollInterval = identityPollInterval
		running := streamCDC(ctx, t, cfg)

		lock, err := dst.conn.Begin(ctx)
		require.NoError(t, err)
		t.Cleanup(func() { _ = lock.Rollback(context.Background()) })

		_, err = lock.Exec(ctx, "lock table keyed in access exclusive mode")
		require.NoError(t, err)

		ddlEventsSeen := running.consumer.Status().DDLEventsSeen

		// the stream waits for the lock at the insert, so it does not reach the DDL message after it.
		src.exec("insert into keyed values (1)", "create table late_keyless (v int)")

		require.Eventually(t, alerted(running.consumer.Status, "public.late_keyless"), cdcTestWait, cdcTestTick,
			"alerts: %q", running.consumer.Status().Alerts)
		assert.Equal(t, ddlEventsSeen, running.consumer.Status().DDLEventsSeen, "the DDL message is not replayed yet")

		require.NoError(t, lock.Rollback(ctx))
		running.waitFor(t, dst, "select count(*)::text from keyed", "1")
	})

	t.Run("a held pipeline keeps reporting keyless tables on one connection", func(t *testing.T) {
		src := cluster.createDB(ctx, t, "riheld_src")
		dst := cluster.createDB(ctx, t, "riheld_dst")

		src.exec("create table keyed (id int primary key)")

		cfg := cdcTestConfig(src, dst, "riheld_slot")
		cfg.CatalogPollInterval = identityPollInterval
		cfg.MaskingConfig.NewColumnPolicy = models.NewColumnPolicyFailClosed

		runner := NewRunner(nil)
		_, err := runner.Start(cfg)
		require.NoError(t, err)
		t.Cleanup(func() { _, _ = runner.Stop(context.Background(), TeardownOptions{}) })

		inState := func(state string) func() bool { return func() bool { return runner.Status().State == state } }
		require.Eventually(t, inState(cdcStateStreaming), cdcTestWait, cdcTestTick, "status: %+v", runner.Status())

		src.exec("alter table keyed add column secret text", "insert into keyed values (1, 'raw')")
		require.Eventually(t, inState(cdcStateHeld), cdcTestWait, cdcTestTick, "status: %+v", runner.Status())

		src.exec("create table held_keyless (v int)")
		require.Eventually(t, alerted(runner.Status, "public.held_keyless"), cdcTestWait, cdcTestTick,
			"alerts: %q", runner.Status().Alerts)
		require.Eventually(t, func() bool { return src.scalar(otherClientSessions) == "1" }, cdcTestWait, cdcTestTick)

		_, err = runner.Stop(ctx, TeardownOptions{})
		require.NoError(t, err)
		require.Eventually(t, func() bool { return src.scalar(otherClientSessions) == "0" }, cdcTestWait, cdcTestTick)
	})

	t.Run("the session that leaves a published table without a replica identity is warned", func(t *testing.T) {
		src, dst := newPair(ctx, t, cluster, "riwarn", "create table seed (id int primary key)")

		_, err := prepareCDC(ctx, t, cdcTestConfig(src, dst, "riwarn_slot"))
		require.NoError(t, err)

		log := &noticeLog{}
		session := noticedSession(ctx, t, cluster, src.dsn, log)
		warning := "WARNING: update and delete on table %s fail: it has no replica identity and is published by riwarn_slot_pub"
		hint := "Add a primary key, or set the replica identity: alter table %s replica identity full."

		cases := []struct{ ddl, warned string }{
			{ddl: "create table keyless (v int)", warned: "public.keyless"},
			{ddl: "create table keyed (id int primary key)"},
			{ddl: "create table whole (v int)", warned: "public.whole"},
			{ddl: "alter table whole replica identity full"},
			{ddl: "create temp table scratch (v int)"},
			{ddl: "create unlogged table unlogged (v int)"},
			{ddl: "alter table unlogged set logged", warned: "public.unlogged"},
			{ddl: "alter table keyed drop constraint keyed_pkey", warned: "public.keyed"},
			{ddl: "create table deferred (id int primary key deferrable)", warned: "public.deferred"},
			{ddl: "create table parted (id int primary key) partition by range (id)"},
			{ddl: "create table parted_leaf partition of parted for values from (0) to (10)"},
			{ddl: "create table loose (id int) partition by range (id)"},
			{ddl: "create table loose_leaf partition of loose for values from (0) to (10)", warned: "public.loose_leaf"},
			{ddl: "create table copied as select 1 as v", warned: "public.copied"},
			{ddl: "create materialized view summary as select 1 as v"},
		}

		for _, tc := range cases {
			_, err := session.Exec(ctx, tc.ddl)
			require.NoError(t, err, tc.ddl)

			var wantMessages, wantHints []string
			if tc.warned != "" {
				wantMessages, wantHints = []string{fmt.Sprintf(warning, tc.warned)}, []string{fmt.Sprintf(hint, tc.warned)}
			}

			messages, hints := log.take()
			assert.Equal(t, wantMessages, messages, tc.ddl)
			assert.Equal(t, wantHints, hints, tc.ddl)
		}
	})

	t.Run("a check that fails never fails the DDL", func(t *testing.T) {
		src, dst := newPair(ctx, t, cluster, "rifail", "create table seed (id int primary key)")

		_, err := prepareCDC(ctx, t, cdcTestConfig(src, dst, "rifail_slot"))
		require.NoError(t, err)

		src.exec("create role rifail_user login password 'rifail-pw'", "grant create on schema public to rifail_user",
			"revoke select on pg_catalog.pg_publication from public")

		log := &noticeLog{}
		dsn := fmt.Sprintf("host=%s port=%s user=rifail_user password=rifail-pw dbname=rifail_src sslmode=disable",
			cluster.host, cluster.port)
		session := noticedSession(ctx, t, cluster, dsn, log)

		_, err = session.Exec(ctx, "create table keyless (v int)")
		require.NoError(t, err)

		messages, _ := log.take()
		assert.Empty(t, messages)
		assert.Equal(t, "1", src.scalar("select count(*)::text from pg_class where relname = 'keyless'"))
	})

	t.Run("a capture function an earlier build installed is reported until install_ddl_trigger replaces it", func(t *testing.T) {
		src, dst := newPair(ctx, t, cluster, "rifn", "create table seed (id int primary key)")

		cfg := cdcTestConfig(src, dst, "rifn_slot")
		_, err := prepareCDC(ctx, t, cfg)
		require.NoError(t, err)

		src.exec("create or replace function _dblab_cdc.emit_ddl_message() returns event_trigger language plpgsql " +
			"set search_path = pg_catalog, pg_temp as $$ begin end; $$")

		cases := []struct{ install, reported bool }{
			{install: false, reported: true}, {install: true, reported: false}, {install: false, reported: false},
		}

		for _, tc := range cases {
			cfg.InstallDDLEventTrigger = tc.install

			consumer, err := prepareCDC(ctx, t, cfg)
			require.NoError(t, err)

			st := consumer.Status()
			outdated := strings.Contains(strings.Join(st.Alerts, "\n"), "differs from the one this engine installs")
			assert.Equal(t, DDLCaptureModeEventTrigger, st.DDLCaptureMode)
			assert.Equal(t, tc.reported, outdated, "install_ddl_trigger %v: %q", tc.install, st.Alerts)
		}
	})

	t.Run("a start on an existing publication reports the tables it breaks", func(t *testing.T) {
		src := cluster.createDB(ctx, t, "riold_src")
		dst := cluster.createDB(ctx, t, "riold_dst")

		src.exec("create table keyless (v int)", "create publication riold_slot_pub for all tables")

		consumer, err := prepareCDC(ctx, t, cdcTestConfig(src, dst, "riold_slot"))
		require.NoError(t, err, "nothing is created, so the start is not refused")
		assert.Contains(t, strings.Join(consumer.Status().Alerts, "\n"), "public.keyless")
	})
}
