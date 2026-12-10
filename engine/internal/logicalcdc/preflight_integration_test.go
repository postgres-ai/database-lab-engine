//go:build integration
// +build integration

/*
2026 © Postgres.ai
*/

package logicalcdc

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const preflightTestPassword = "preflight-test-pw"

func startPreflightPostgres(ctx context.Context, t *testing.T) string {
	logStrategy := wait.NewLogStrategy("database system is ready to accept connections")
	logStrategy.Occurrence = 2

	pg, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        "postgres:17",
			ExposedPorts: []string{"5432/tcp"},
			Cmd:          []string{"postgres", "-c", "wal_level=logical"},
			Env:          map[string]string{"POSTGRES_PASSWORD": preflightTestPassword},
			WaitingFor:   logStrategy.WithStartupTimeout(time.Minute),
		},
		Started: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = pg.Terminate(context.Background()) })

	host, err := pg.Host(ctx)
	require.NoError(t, err)

	port, err := pg.MappedPort(ctx, "5432/tcp")
	require.NoError(t, err)

	return fmt.Sprintf("host=%s port=%s dbname=postgres sslmode=disable password=%s", host, port.Port(), preflightTestPassword)
}

func TestPreflightSourceChecks_Integration(t *testing.T) {
	ctx := context.Background()
	dsn := startPreflightPostgres(ctx, t)

	conn, err := pgx.Connect(ctx, dsn+" user=postgres")
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close(context.Background()) })

	exec := func(sql string) {
		_, err := conn.Exec(ctx, sql)
		require.NoError(t, err, sql)
	}

	check := func(user, name string, createPublication bool) PreflightCheck {
		userConn, err := pgx.Connect(ctx, dsn+" user="+user)
		require.NoError(t, err)

		defer func() { _ = userConn.Close(context.Background()) }()

		cfg := ConsumerConfig{SlotName: "preflight_slot", PublicationName: "preflight_pub", CreatePublication: createPublication}
		report := &PreflightReport{OK: true}

		checkSourceSlotsAndRole(ctx, userConn, cfg, report)
		checkSourceReplicaIdentity(ctx, userConn, cfg, report)

		for _, chk := range report.Checks {
			if chk.Name == name {
				return chk
			}
		}

		return PreflightCheck{}
	}

	exec("create table keyed (id int primary key)")
	exec("create table keyless (v int)")
	exec("create table parted (id int) partition by range (id)")
	exec("create table parted_leaf partition of parted for values from (0) to (10)")

	t.Run("a publication to be created covers every table and leaf partition", func(t *testing.T) {
		got := check("postgres", "source_replica_identity", true)

		assert.Equal(t, preflightFail, got.Status)
		assert.Contains(t, got.Detail, "2 published table(s)")
		assert.Contains(t, got.Detail, "public.keyless")
		assert.Contains(t, got.Detail, "public.parted_leaf")
		assert.NotContains(t, got.Detail, "public.keyed")
	})

	t.Run("nothing is reported when no publication will exist", func(t *testing.T) {
		assert.Empty(t, check("postgres", "source_replica_identity", false).Status)
	})

	t.Run("an existing publication is checked for its own tables only", func(t *testing.T) {
		exec("create publication preflight_pub for table keyed")
		defer exec("drop publication preflight_pub")

		assert.Equal(t, preflightPass, check("postgres", "source_replica_identity", false).Status)
	})

	t.Run("a published partitioned root is checked through its leaves", func(t *testing.T) {
		exec("create publication preflight_pub for table parted with (publish_via_partition_root = true)")
		defer exec("drop publication preflight_pub")

		got := check("postgres", "source_replica_identity", false)

		assert.Equal(t, preflightFail, got.Status)
		assert.Contains(t, got.Detail, "public.parted_leaf")
		assert.NotContains(t, got.Detail, "public.keyless")
	})

	t.Run("an insert-only publication breaks no writes", func(t *testing.T) {
		exec("create publication preflight_pub for all tables with (publish = 'insert')")
		defer exec("drop publication preflight_pub")

		assert.Equal(t, preflightPass, check("postgres", "source_replica_identity", false).Status)
	})

	t.Run("a deferrable primary key identifies no row", func(t *testing.T) {
		exec("create table deferred (id int primary key deferrable)")
		defer exec("drop table deferred")

		exec("create publication preflight_pub for table deferred")
		defer exec("drop publication preflight_pub")

		exec("insert into deferred values (1)")

		_, err := conn.Exec(ctx, "update deferred set id = 2")
		require.ErrorContains(t, err, "does not have a replica identity", "the source rejects the write")

		got := check("postgres", "source_replica_identity", false)

		assert.Equal(t, preflightFail, got.Status)
		assert.Contains(t, got.Detail, "public.deferred")
	})

	t.Run("replica identity full satisfies the check", func(t *testing.T) {
		exec("alter table keyless replica identity full")
		exec("alter table parted_leaf replica identity full")

		assert.Equal(t, preflightPass, check("postgres", "source_replica_identity", true).Status)
	})

	t.Run("membership in rds_replication grants replication", func(t *testing.T) {
		exec("create role rds_replication")
		exec(fmt.Sprintf("create role rds_user login password '%s' in role rds_replication", preflightTestPassword))
		exec(fmt.Sprintf("create role plain_user login password '%s'", preflightTestPassword))

		assert.Equal(t, preflightPass, check("rds_user", "source_role", true).Status)
		assert.Equal(t, preflightFail, check("plain_user", "source_role", true).Status)
	})
}

func TestPreflightStartChecks_Integration(t *testing.T) {
	ctx := context.Background()
	dsn := startPreflightPostgres(ctx, t) + " user=postgres"

	conn, err := pgx.Connect(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close(context.Background()) })

	connCfg, err := pgx.ParseConfig(dsn)
	require.NoError(t, err)

	exec := func(sql string) {
		_, err := conn.Exec(ctx, sql)
		require.NoError(t, err, sql)
	}

	config := func(slot, ruledTable string) ConsumerConfig {
		rule := models.MaskingRule{Table: ruledTable, Column: "email", Transform: models.TransformFormatPreservingEmail}

		return ConsumerConfig{SlotName: slot, PublicationName: "preflight_pub", CreatePublication: true, CreateSlot: true,
			MaskingSalt:   "preflight-salt",
			MaskingConfig: &models.MaskingConfig{Version: "1", SaltEnv: "UNUSED", Rules: []models.MaskingRule{rule}}}
	}

	check := func(cfg ConsumerConfig, name string) PreflightCheck {
		report := &PreflightReport{OK: true}
		checkStartPreflight(ctx, cfg, connCfg, connCfg, report)

		for _, chk := range report.Checks {
			if chk.Name == name {
				return chk
			}
		}

		return PreflightCheck{}
	}

	exec("create table events (id int, day int, email text) partition by range (day)")
	exec("create table events_first partition of events for values from (0) to (10)")

	t.Run("a rule on a partition published through its root is refused", func(t *testing.T) {
		got := check(config("fresh_slot", "public.events_first"), "source_masking_hierarchy")

		assert.Equal(t, preflightFail, got.Status)
		assert.Contains(t, got.Detail, "public.events_first")
		assert.Equal(t, preflightPass, check(config("fresh_slot", "public.events"), "source_masking_hierarchy").Status)
	})

	t.Run("a target without CDC state passes and is left without it", func(t *testing.T) {
		assert.Equal(t, preflightPass, check(config("fresh_slot", "public.events"), "start_position").Status)
		assert.Equal(t, preflightPass, check(config("fresh_slot", "public.events"), "target_masking_state").Status)

		var exists bool
		require.NoError(t, conn.QueryRow(ctx, "select to_regnamespace('_dblab_cdc') is not null").Scan(&exists))
		assert.False(t, exists)
	})

	heldDay := `{"baseline_columns": {"public.events": {"id": true, "email": true}}, "held_promotion": true, ` +
		`"held_columns": {"public.events": {"day": true}}}`

	t.Run("a hold stored before masking_state existed fails and nothing is created", func(t *testing.T) {
		exec("create schema _dblab_cdc")
		defer exec("drop schema _dblab_cdc cascade")

		exec("create table _dblab_cdc.pipeline_state (slot_name text primary key, state_json jsonb not null, " +
			"updated_at timestamptz not null default now())")
		exec("insert into _dblab_cdc.pipeline_state (slot_name, state_json) values ('old_slot', '" + heldDay + "')")

		got := check(config("fresh_slot", "public.events"), "target_masking_state")

		assert.Equal(t, preflightFail, got.Status)
		assert.Contains(t, got.Detail, "public.events.day")

		var exists bool
		require.NoError(t, conn.QueryRow(ctx, "select to_regclass('_dblab_cdc.masking_state') is not null").Scan(&exists))
		assert.False(t, exists)
	})

	exec("select pg_create_logical_replication_slot('taken_slot', 'pgoutput')")

	t.Run("an existing slot the target has no record of is refused", func(t *testing.T) {
		got := check(config("taken_slot", "public.events"), "start_position")

		assert.Equal(t, preflightFail, got.Status)
		assert.Contains(t, got.Detail, ErrSlotNotRecorded.Error())
	})

	require.NoError(t, ensureTargetStateTables(ctx, conn))
	require.NoError(t, upsertCheckpoint(ctx, conn, "followed_slot", 1))

	t.Run("a target that follows another slot needs force_resync", func(t *testing.T) {
		cfg := config("new_slot", "public.events")
		got := check(cfg, "start_position")

		assert.Equal(t, preflightFail, got.Status)
		assert.Contains(t, got.Detail, "followed_slot")

		cfg.ForceResync = true
		assert.Equal(t, preflightPass, check(cfg, "start_position").Status)
	})

	t.Run("a stored hold fails until a rule covers the held column", func(t *testing.T) {
		exec("insert into _dblab_cdc.masking_state (state_json) values ('" + heldDay + "')")
		defer exec("delete from _dblab_cdc.masking_state")

		cfg := config("followed_slot", "public.events")
		got := check(cfg, "target_masking_state")

		assert.Equal(t, preflightFail, got.Status)
		assert.Contains(t, got.Detail, "1 held column(s): public.events.day")

		cfg.MaskingConfig.Rules = append(cfg.MaskingConfig.Rules, models.MaskingRule{Table: "public.events", Column: "day",
			Transform: models.TransformNullify})
		assert.Equal(t, preflightPass, check(cfg, "target_masking_state").Status)
	})

	t.Run("the report of a whole preflight carries both start checks", func(t *testing.T) {
		cfg := config("new_slot", "public.events_first")
		cfg.SourceDSN, cfg.TargetDSN = dsn, dsn

		report, err := CheckPreflight(ctx, cfg)
		require.NoError(t, err)

		statuses := make(map[string]string)
		for _, chk := range report.Checks {
			statuses[chk.Name] = chk.Status
		}

		assert.False(t, report.OK)
		assert.Equal(t, preflightFail, statuses["source_masking_hierarchy"])
		assert.Equal(t, preflightFail, statuses["start_position"])
	})

	slotCheck := func(conn *pgx.Conn, slot string) PreflightCheck {
		report := &PreflightReport{OK: true}
		checkSourceSlotsAndRole(ctx, conn, config(slot, "public.events"), report)

		for _, chk := range report.Checks {
			if chk.Name == "source_slot" {
				return chk
			}
		}

		return PreflightCheck{}
	}

	t.Run("a missing slot cannot be created when every slot is in use", func(t *testing.T) {
		assert.Equal(t, preflightPass, slotCheck(conn, "missing_slot").Status)

		exec("select pg_create_physical_replication_slot('filler_' || n) from generate_series(1, " +
			"current_setting('max_replication_slots')::int - (select count(*) from pg_replication_slots)::int) as n")

		got := slotCheck(conn, "missing_slot")
		assert.Equal(t, preflightFail, got.Status)
		assert.Contains(t, got.Detail, "in use")
		assert.Equal(t, preflightPass, slotCheck(conn, "taken_slot").Status)
	})

	t.Run("a slot that cannot be read is not reported as absent", func(t *testing.T) {
		closed, err := pgx.Connect(ctx, dsn)
		require.NoError(t, err)
		require.NoError(t, closed.Close(ctx))

		got := slotCheck(closed, "missing_slot")
		assert.Equal(t, preflightFail, got.Status)
		assert.Contains(t, got.Detail, "could not be checked")
	})
}

func TestPreflightGradesTheStoredMaskingState_Integration(t *testing.T) {
	ctx := context.Background()
	cluster := startCDCPostgres(ctx, t)

	preflight := func(t *testing.T, cfg ConsumerConfig) (*PreflightReport, map[string]PreflightCheck) {
		t.Helper()

		report, err := CheckPreflight(ctx, cfg)
		require.NoError(t, err)

		checks := make(map[string]PreflightCheck, len(report.Checks))
		for _, chk := range report.Checks {
			checks[chk.Name] = chk
		}

		return report, checks
	}

	t.Run("an offline rename no rule covers fails until a rule names the new identifiers", func(t *testing.T) {
		src, dst := newPair(ctx, t, cluster, "pre_rename", usersSetup...)
		cfg := cdcTestConfig(src, dst, "pre_rename")
		cfg.MaskingConfig.Rules = []models.MaskingRule{maskRule("public.users", "email", models.TransformSaltedHash)}

		streamCDC(ctx, t, cfg).stop()
		src.exec("alter table users rename to accounts", "alter table accounts rename column email to contact",
			"insert into accounts values (3, 'c@corp.io', 'third')")

		report, checks := preflight(t, cfg)

		assert.False(t, report.OK)
		assert.Equal(t, preflightFail, checks[renamesCheck].Status)
		assert.Contains(t, checks[renamesCheck].Detail, "the rule of public.users.email is not on public.accounts.contact")
		assert.Equal(t, []string{"users"}, dst.list(publicTables), "the check renames nothing")

		updated := cdcTestConfig(src, dst, "pre_rename")
		updated.MaskingConfig.Rules = []models.MaskingRule{maskRule("public.accounts", "contact", models.TransformSaltedHash)}

		report, checks = preflight(t, updated)

		assert.True(t, report.OK, "%+v", report.Checks)
		assert.Equal(t, preflightPass, checks[renamesCheck].Status)
		assert.Contains(t, checks[renamesCheck].Detail, "public.accounts")
		assert.Equal(t, preflightPass, checks[maskingStateCheck].Status)

		streamCDC(ctx, t, updated).waitFor(t, dst, "select id::text from accounts order by id", "1", "2", "3")
	})

	t.Run("a rename onto a relation the target has fails", func(t *testing.T) {
		src, dst := newPair(ctx, t, cluster, "pre_taken", usersSetup...)
		cfg := cdcTestConfig(src, dst, "pre_taken")

		streamCDC(ctx, t, cfg).stop()
		dst.exec("create table accounts (id int)")
		src.exec("alter table users rename to accounts")

		report, checks := preflight(t, cfg)

		assert.False(t, report.OK)
		assert.Equal(t, preflightFail, checks[renamesCheck].Status)
		assert.Contains(t, checks[renamesCheck].Detail, "the target has another relation named public.accounts")

		_, err := prepareCDC(ctx, t, cfg)
		require.ErrorIs(t, err, ErrRenameNotApplicable, "a start refuses it too")
	})

	t.Run("a column held while streaming fails until a rule covers it", func(t *testing.T) {
		src, dst := newPair(ctx, t, cluster, "pre_held", usersSetup...)
		cfg := cdcTestConfig(src, dst, "pre_held")
		cfg.MaskingConfig.NewColumnPolicy = models.NewColumnPolicyFailClosed

		running := streamCDC(ctx, t, cfg)
		src.exec("alter table users add column secret text", "insert into users values (3, 'c', 'third', 'raw')")
		require.ErrorIs(t, running.ended(t), ErrSnapshotPromotionHeld)

		report, checks := preflight(t, cfg)

		assert.False(t, report.OK)
		assert.Equal(t, preflightFail, checks[maskingStateCheck].Status)
		assert.Contains(t, checks[maskingStateCheck].Detail, "public.users.secret")

		ruled := cdcTestConfig(src, dst, "pre_held")
		ruled.MaskingConfig.NewColumnPolicy = models.NewColumnPolicyFailClosed
		ruled.MaskingConfig.Rules = []models.MaskingRule{maskRule("public.users", "secret", models.TransformRedact)}

		report, checks = preflight(t, ruled)

		assert.True(t, report.OK, "%+v", report.Checks)
		assert.Equal(t, preflightPass, checks[maskingStateCheck].Status)

		masked := "select count(*)::text from users where secret is not null and secret <> 'raw'"
		streamCDC(ctx, t, ruled).waitFor(t, dst, masked, "1")
	})

	t.Run("a column the target follows without a rule warns under fail_closed", func(t *testing.T) {
		src, dst := newPair(ctx, t, cluster, "pre_unknown", usersSetup...)
		cfg := cdcTestConfig(src, dst, "pre_unknown")
		cfg.MaskingConfig.NewColumnPolicy = models.NewColumnPolicyFailClosed

		streamCDC(ctx, t, cfg).stop()
		src.exec("alter table users add column extra text")
		dst.exec("alter table users add column extra text")

		report, checks := preflight(t, cfg)

		assert.True(t, report.OK, "%+v", report.Checks)
		assert.Equal(t, preflightWarn, checks[maskingStateCheck].Status)
		assert.Contains(t, checks[maskingStateCheck].Detail, "public.users.extra")

		running := streamCDC(ctx, t, cfg)
		src.exec("insert into users values (3, 'c', 'third', 'raw')")

		require.ErrorIs(t, running.ended(t), ErrSnapshotPromotionHeld, "the first row holds")
	})

	t.Run("a column the target follows without a rule fails a start that copies under fail_closed", func(t *testing.T) {
		src, dst := newPair(ctx, t, cluster, "pre_copy", usersSetup...)
		cfg := cdcTestConfig(src, dst, "pre_copy")
		cfg.MaskingConfig.NewColumnPolicy = models.NewColumnPolicyFailClosed

		streamCDC(ctx, t, cfg).stop()
		src.exec("alter table users add column extra text", "insert into users values (3, 'c', 'third', 'raw')")
		dst.exec("alter table users add column extra text")

		report, checks := preflight(t, cfg)

		assert.True(t, report.OK, "%+v", report.Checks)
		assert.Equal(t, preflightWarn, checks[maskingStateCheck].Status, "a start that streams only warns")

		cfg.ForceResync = true
		report, checks = preflight(t, cfg)

		assert.False(t, report.OK)
		assert.Equal(t, preflightPass, checks["start_position"].Status)
		assert.Equal(t, preflightFail, checks[maskingStateCheck].Status)
		assert.Contains(t, checks[maskingStateCheck].Detail, "the initial copy it runs (recreate_and_copy) holds")
		assert.Contains(t, checks[maskingStateCheck].Detail, "public.users.extra")

		consumer, err := prepareCDC(ctx, t, cfg)

		require.ErrorIs(t, err, ErrSnapshotPromotionHeld, "the copy holds at its first row")
		assert.Equal(t, cdcStateHeld, consumer.Status().State)
		assert.Equal(t, []string{"1", "2"}, dst.list("select id::text from users order by id"), "the copy commits nothing")
	})

	t.Run("an unreviewed empty table warns instead of failing a start that copies under fail_closed", func(t *testing.T) {
		src, dst := newPair(ctx, t, cluster, "pre_empty_copy", usersSetup...)
		cfg := cdcTestConfig(src, dst, "pre_empty_copy")
		cfg.MaskingConfig.NewColumnPolicy = models.NewColumnPolicyFailClosed

		streamCDC(ctx, t, cfg).stop()
		src.exec("create table audit_empty (id int primary key, note text)")
		dst.exec("create table audit_empty (id int primary key, note text)")

		cfg.ForceResync = true
		report, checks := preflight(t, cfg)

		assert.True(t, report.OK, "%+v", report.Checks)
		assert.Equal(t, preflightPass, checks["start_position"].Status)
		assert.Equal(t, preflightWarn, checks[maskingStateCheck].Status)
		assert.Contains(t, checks[maskingStateCheck].Detail, "no rows to copy")
		assert.Contains(t, checks[maskingStateCheck].Detail, "public.audit_empty")

		running := streamCDC(ctx, t, cfg)
		src.exec("insert into audit_empty values (1, 'first-row')")

		require.ErrorIs(t, running.ended(t), ErrSnapshotPromotionHeld, "the first streamed row into the empty table holds")
	})

	t.Run("unreviewed partitioned table handles zero, excluded, and non-empty partitions", func(t *testing.T) {
		src, dst := newPair(ctx, t, cluster, "pre_empty_part", usersSetup...)
		cfg := cdcTestConfig(src, dst, "pre_empty_part")
		cfg.MaskingConfig.NewColumnPolicy = models.NewColumnPolicyFailClosed

		streamCDC(ctx, t, cfg).stop()

		ddl := []string{
			"create table events (id int not null, bucket int not null, primary key (id, bucket)) partition by list (bucket)",
		}
		src.exec(ddl...)
		dst.exec(ddl...)

		cfg.ForceResync = true

		// a partitioned table with zero partitions has no rows to copy -> warns.
		report, checks := preflight(t, cfg)
		assert.True(t, report.OK, "%+v", report.Checks)
		assert.Equal(t, preflightWarn, checks[maskingStateCheck].Status)
		assert.Contains(t, checks[maskingStateCheck].Detail, "no rows to copy")

		// with publish_via_partition_root = false, add an excluded partition with rows and an empty partition -> warns.
		partDDL := []string{
			"create table events_p1 partition of events for values in (1)",
			"create table events_p2 partition of events for values in (2)",
		}
		src.exec(partDDL...)
		src.exec("alter publication pre_empty_part_pub set (publish_via_partition_root = false)")
		dst.exec(partDDL...)
		src.exec("insert into events_p1 values (1, 1)")

		cfg.MaskingConfig.Rules = []models.MaskingRule{
			{Table: "public.events_p1", Transform: models.TransformExcludeTable},
		}

		report, checks = preflight(t, cfg)
		assert.True(t, report.OK, "%+v", report.Checks)
		assert.Equal(t, preflightWarn, checks[maskingStateCheck].Status)

		// a row in the non-excluded partition -> fails closed.
		src.exec("insert into events_p2 values (2, 2)")

		report, checks = preflight(t, cfg)
		assert.False(t, report.OK, "%+v", report.Checks)
		assert.Equal(t, preflightFail, checks[maskingStateCheck].Status)
		assert.Contains(t, checks[maskingStateCheck].Detail, "public.events")
	})

	t.Run("an unreviewed partition tree wider than a probe batch warns until its last partition has a row", func(t *testing.T) {
		src, dst := newPair(ctx, t, cluster, "pre_empty_wide", usersSetup...)
		cfg := cdcTestConfig(src, dst, "pre_empty_wide")
		cfg.MaskingConfig.NewColumnPolicy = models.NewColumnPolicyFailClosed

		streamCDC(ctx, t, cfg).stop()

		partitions := 2*emptyProbeBatch + 1
		ddl := []string{"create table wide (id int not null, bucket int not null, primary key (id, bucket)) partition by list (bucket)"}

		for i := 1; i <= partitions; i++ {
			ddl = append(ddl, fmt.Sprintf("create table wide_p%03d partition of wide for values in (%d)", i, i))
		}

		src.exec(ddl...)
		dst.exec(ddl...)

		cfg.ForceResync = true

		report, checks := preflight(t, cfg)
		assert.True(t, report.OK, "%+v", report.Checks)
		assert.Equal(t, preflightWarn, checks[maskingStateCheck].Status)

		src.exec(fmt.Sprintf("insert into wide values (1, %d)", partitions))

		report, checks = preflight(t, cfg)
		assert.False(t, report.OK, "%+v", report.Checks)
		assert.Equal(t, preflightFail, checks[maskingStateCheck].Status)
		assert.Contains(t, checks[maskingStateCheck].Detail, "add masking rules for them: public.wide")
	})

	t.Run("a probe error on one unreviewed table leaves the next one probed", func(t *testing.T) {
		src, dst := newPair(ctx, t, cluster, "pre_empty_lock", usersSetup...)
		cfg := cdcTestConfig(src, dst, "pre_empty_lock")
		cfg.MaskingConfig.NewColumnPolicy = models.NewColumnPolicyFailClosed

		streamCDC(ctx, t, cfg).stop()

		ddl := []string{"create table aaa_locked (id int primary key)", "create table zzz_rows (id int primary key)"}
		src.exec(ddl...)
		dst.exec(ddl...)
		src.exec("insert into zzz_rows values (1)")

		locker, err := cluster.connect(ctx, t, src.dsn).Begin(ctx)
		require.NoError(t, err)
		t.Cleanup(func() { _ = locker.Rollback(context.Background()) })

		_, err = locker.Exec(ctx, "lock table aaa_locked in access exclusive mode")
		require.NoError(t, err)

		cfg.ForceResync = true
		report, checks := preflight(t, cfg)

		assert.False(t, report.OK, "%+v", report.Checks)
		assert.Equal(t, preflightFail, checks[maskingStateCheck].Status)
		assert.Contains(t, checks[maskingStateCheck].Detail, "add masking rules for them: public.zzz_rows")
		assert.NotContains(t, checks[maskingStateCheck].Detail, "public.aaa_locked")
	})

	t.Run("a column ruled at the first start warns under fail_closed once its rule is removed", func(t *testing.T) {
		src, dst := newPair(ctx, t, cluster, "pre_unruled", usersSetup...)
		cfg := cdcTestConfig(src, dst, "pre_unruled")
		cfg.MaskingConfig.NewColumnPolicy = models.NewColumnPolicyFailClosed
		cfg.MaskingConfig.Rules = []models.MaskingRule{maskRule("public.users", "email", models.TransformRedact)}

		streamCDC(ctx, t, cfg).stop()

		_, checks := preflight(t, cfg)
		assert.Equal(t, preflightPass, checks[maskingStateCheck].Status, "%+v", checks[maskingStateCheck])

		cfg.MaskingConfig.Rules = nil
		report, checks := preflight(t, cfg)

		assert.True(t, report.OK, "%+v", report.Checks)
		assert.Equal(t, preflightWarn, checks[maskingStateCheck].Status)
		assert.Contains(t, checks[maskingStateCheck].Detail, "public.users.email")
	})

	t.Run("a stored state the target role cannot read fails", func(t *testing.T) {
		src, dst := newPair(ctx, t, cluster, "pre_denied", usersSetup...)
		cfg := cdcTestConfig(src, dst, "pre_denied")

		streamCDC(ctx, t, cfg).stop()
		dst.exec(
			"create role pre_denied login password '"+cdcTestPassword+"'",
			"grant set on parameter session_replication_role to pre_denied",
		)
		cfg.TargetDSN = fmt.Sprintf("host=%s port=%s user=pre_denied password=%s dbname=pre_denied_dst sslmode=disable",
			cluster.host, cluster.port, cdcTestPassword)

		report, checks := preflight(t, cfg)

		assert.False(t, report.OK)
		assert.Equal(t, preflightFail, checks[maskingStateCheck].Status)
		assert.Contains(t, checks[maskingStateCheck].Detail, "permission denied")
	})
}
