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

		var exists bool
		require.NoError(t, conn.QueryRow(ctx, "select to_regnamespace('_dblab_cdc') is not null").Scan(&exists))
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
