//go:build integration
// +build integration

/*
2026 © Postgres.ai
*/

package logicalcdc

import (
	"context"
	"strconv"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/internal/masking"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const keylessRows = "select v::text from loose order by v"

// slotState identifies a slot instance: a slot dropped and created again has another position.
func slotState(db *cdcDB, slot string) []string {
	db.t.Helper()

	return db.list("select restart_lsn::text || ' ' || confirmed_flush_lsn::text from pg_replication_slots " +
		"where slot_name = '" + slot + "'")
}

// startAndClose runs one start up to the end of Prepare and closes its connections.
func startAndClose(ctx context.Context, t *testing.T, cfg ConsumerConfig) error {
	t.Helper()

	consumer, err := prepareCDC(ctx, t, cfg)
	consumer.closeConnections(ctx)

	return err
}

func newKeylessPair(ctx context.Context, t *testing.T, cluster cdcCluster, name string) (*cdcDB, *cdcDB) {
	t.Helper()

	src := cluster.createDB(ctx, t, name+"_src")
	dst := cluster.createDB(ctx, t, name+"_dst")
	src.exec("create table loose (v int)", "alter table loose replica identity full", "insert into loose values (1), (2)")

	return src, dst
}

func TestStartNeverDropsAnUnrecordedSlot_Integration(t *testing.T) {
	ctx := context.Background()
	cluster := startCDCPostgres(ctx, t)
	src, dst := newKeylessPair(ctx, t, cluster, "foreign")

	src.exec("select pg_create_logical_replication_slot('consumer_slot', 'pgoutput')", "insert into loose values (3)")
	before := slotState(src, "consumer_slot")

	cases := []struct {
		name                     string
		forceResync, initialCopy bool
	}{
		{name: "initial copy", initialCopy: true},
		{name: "force_resync with a copy", forceResync: true, initialCopy: true},
		{name: "force_resync without a copy", forceResync: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := cdcTestConfig(src, dst, "consumer_slot")
			cfg.ForceResync, cfg.RunInitialCopy = tc.forceResync, tc.initialCopy

			consumer, err := prepareCDC(ctx, t, cfg)
			consumer.closeConnections(ctx)

			require.ErrorIs(t, err, ErrSlotNotRecorded)
			assert.Contains(t, err.Error(), "consumer_slot")
			assert.True(t, isPermanentError(err))
			assert.Equal(t, before, slotState(src, "consumer_slot"))
			assert.Error(t, consumer.Teardown(ctx, TeardownOptions{DropSlot: true}), "a stop does not drop it either")
			assert.Equal(t, before, slotState(src, "consumer_slot"))
		})
	}
}

func TestStartNeedsForceResyncOverExistingState_Integration(t *testing.T) {
	ctx := context.Background()
	cluster := startCDCPostgres(ctx, t)
	src, dst := newKeylessPair(ctx, t, cluster, "moved")

	require.NoError(t, startAndClose(ctx, t, cdcTestConfig(src, dst, "first_slot")))
	require.Equal(t, []string{"1", "2"}, dst.list(keylessRows))
	src.exec("delete from loose where v = 1")

	t.Run("a new slot name with a copy is refused and creates nothing", func(t *testing.T) {
		err := startAndClose(ctx, t, cdcTestConfig(src, dst, "second_slot"))

		require.ErrorIs(t, err, ErrTargetFollowsAnotherSlot)
		assert.Contains(t, err.Error(), "first_slot")
		assert.True(t, isPermanentError(err))
		assert.Equal(t, []string{"1", "2"}, dst.list(keylessRows), "nothing is copied over the target")
		assert.Empty(t, slotState(src, "second_slot"))
		assert.Equal(t, "0", dst.scalar("select count(*)::text from _dblab_cdc.copy_pending"))
	})

	t.Run("a new slot name without a copy is refused instead of skipping changes", func(t *testing.T) {
		cfg := cdcTestConfig(src, dst, "second_slot")
		cfg.RunInitialCopy = false

		require.ErrorIs(t, startAndClose(ctx, t, cfg), ErrTargetFollowsAnotherSlot)
		assert.Empty(t, slotState(src, "second_slot"))
	})

	t.Run("force_resync moves the target to the new slot", func(t *testing.T) {
		cfg := cdcTestConfig(src, dst, "second_slot")
		cfg.ForceResync = true

		require.NoError(t, startAndClose(ctx, t, cfg))
		assert.Equal(t, []string{"2"}, dst.list(keylessRows))
		require.NoError(t, startAndClose(ctx, t, cdcTestConfig(src, dst, "second_slot")), "and it resumes there")
	})

	t.Run("going back to the earlier slot is refused", func(t *testing.T) {
		before := slotState(src, "first_slot")

		err := startAndClose(ctx, t, cdcTestConfig(src, dst, "first_slot"))

		require.ErrorIs(t, err, ErrTargetFollowsAnotherSlot)
		assert.Contains(t, err.Error(), "second_slot")
		assert.Equal(t, before, slotState(src, "first_slot"))
	})

	t.Run("force_resync returns to the earlier slot", func(t *testing.T) {
		cfg := cdcTestConfig(src, dst, "first_slot")
		cfg.ForceResync = true

		require.NoError(t, startAndClose(ctx, t, cfg))
		assert.Equal(t, []string{"2"}, dst.list(keylessRows))
	})
}

// storedAlgorithm is the masking algorithm version the masking state of the target records.
func storedAlgorithm(db *cdcDB) string {
	db.t.Helper()

	return db.scalar("select coalesce(state_json->>'masking_algorithm', '') from _dblab_cdc.masking_state")
}

func TestStartRefusesATargetOfAnotherMaskingAlgorithm_Integration(t *testing.T) {
	ctx := context.Background()
	cluster := startCDCPostgres(ctx, t)
	src, dst := newKeylessPair(ctx, t, cluster, "algo")
	current := strconv.Itoa(masking.AlgorithmVersion)

	require.NoError(t, startAndClose(ctx, t, cdcTestConfig(src, dst, "algo_slot")))
	require.Equal(t, current, storedAlgorithm(dst))

	// what an earlier build wrote, then changes the target does not have yet.
	dst.exec("update _dblab_cdc.masking_state set state_json = state_json - 'masking_algorithm'")
	src.exec("insert into loose values (3)", "alter table loose rename to renamed")

	t.Run("a resume is refused and changes neither the slot nor the target", func(t *testing.T) {
		before := slotState(src, "algo_slot")
		savedState := dst.scalar("select state_json::text from _dblab_cdc.masking_state")

		err := startAndClose(ctx, t, cdcTestConfig(src, dst, "algo_slot"))

		require.ErrorIs(t, err, ErrMaskingAlgorithmChanged)
		assert.True(t, isPermanentError(err))
		assert.Contains(t, err.Error(), "force_resync and run_initial_copy")
		assert.Equal(t, before, slotState(src, "algo_slot"))
		assert.Equal(t, []string{"loose"}, dst.list(publicTables), "the rename is not followed")
		assert.Equal(t, []string{"1", "2"}, dst.list(keylessRows))
		assert.Equal(t, savedState, dst.scalar("select state_json::text from _dblab_cdc.masking_state"))
	})

	t.Run("preflight refuses what the start refuses", func(t *testing.T) {
		srcCfg, err := pgx.ParseConfig(src.dsn)
		require.NoError(t, err)
		dstCfg, err := pgx.ParseConfig(dst.dsn)
		require.NoError(t, err)

		startPosition := func(cfg ConsumerConfig) PreflightCheck {
			report := &PreflightReport{OK: true}
			checkStartPreflight(ctx, cfg, srcCfg, dstCfg, report)

			for _, chk := range report.Checks {
				if chk.Name == "start_position" {
					return chk
				}
			}

			return PreflightCheck{}
		}

		got := startPosition(cdcTestConfig(src, dst, "algo_slot"))
		assert.Equal(t, preflightFail, got.Status)
		assert.Contains(t, got.Detail, ErrMaskingAlgorithmChanged.Error())

		cfg := cdcTestConfig(src, dst, "algo_slot")
		cfg.ForceResync = true
		assert.Equal(t, preflightPass, startPosition(cfg).Status)
	})

	t.Run("a failed force_resync copy is redone without force_resync", func(t *testing.T) {
		dst.exec(
			"create function refuse() returns trigger language plpgsql as $$ begin raise exception 'refused'; end $$",
			"create trigger refuse before insert on loose for each row execute function public.refuse()",
			"alter table loose enable always trigger refuse",
		)

		cfg := cdcTestConfig(src, dst, "algo_slot")
		cfg.ForceResync = true
		require.ErrorContains(t, startAndClose(ctx, t, cfg), "refused")
		assert.Empty(t, storedAlgorithm(dst))

		dst.exec("drop trigger refuse on renamed")
		cfg.ForceResync = false
		require.NoError(t, startAndClose(ctx, t, cfg))
		assert.Equal(t, []string{"1", "2", "3"}, dst.list("select v::text from renamed order by v"))
		assert.Equal(t, current, storedAlgorithm(dst))
	})

	t.Run("the copied target resumes", func(t *testing.T) {
		require.NoError(t, startAndClose(ctx, t, cdcTestConfig(src, dst, "algo_slot")))
	})
}

func TestStartKeepsFirstStartsAndCrashedCopiesWorking_Integration(t *testing.T) {
	ctx := context.Background()
	cluster := startCDCPostgres(ctx, t)

	t.Run("a copy that never committed is redone over the slot it left", func(t *testing.T) {
		src, dst := newKeylessPair(ctx, t, cluster, "crashed")
		conn := cluster.connect(ctx, t, dst.dsn)

		require.NoError(t, ensureTargetStateTables(ctx, conn))
		require.NoError(t, markCopyPending(ctx, conn, "crashed_slot", false))
		src.exec("select pg_create_logical_replication_slot('crashed_slot', 'pgoutput')")

		require.NoError(t, startAndClose(ctx, t, cdcTestConfig(src, dst, "crashed_slot")))
		assert.Equal(t, []string{"1", "2"}, dst.list(keylessRows))
	})

	t.Run("a failed force_resync copy onto a new slot is redone without force_resync", func(t *testing.T) {
		src, dst := newKeylessPair(ctx, t, cluster, "redo")
		require.NoError(t, startAndClose(ctx, t, cdcTestConfig(src, dst, "redo_old")))
		dst.exec(
			"create function refuse() returns trigger language plpgsql as $$ begin raise exception 'refused'; end $$",
			"create trigger refuse before insert on loose for each row execute function public.refuse()",
			"alter table loose enable always trigger refuse",
		)

		cfg := cdcTestConfig(src, dst, "redo_new")
		cfg.ForceResync = true
		require.ErrorContains(t, startAndClose(ctx, t, cfg), "refused")

		dst.exec("drop trigger refuse on loose")
		cfg.ForceResync = false
		require.NoError(t, startAndClose(ctx, t, cfg))
		assert.Equal(t, []string{"1", "2"}, dst.list(keylessRows), "the redone copy still truncates")
	})

	t.Run("a start without a copy restarts before its first commit and skips nothing", func(t *testing.T) {
		src, dst := newKeylessPair(ctx, t, cluster, "nocopy")
		dst.exec("create table loose (v int)")

		cfg := cdcTestConfig(src, dst, "nocopy_slot")
		cfg.RunInitialCopy = false

		require.NoError(t, startAndClose(ctx, t, cfg))
		src.exec("insert into loose values (3)")

		running := streamCDC(ctx, t, cfg)
		running.waitFor(t, dst, keylessRows, "3")
	})

	t.Run("a start that fails after creating its slot leaves no record and can be repeated", func(t *testing.T) {
		src, dst := newKeylessPair(ctx, t, cluster, "failed")
		require.NoError(t, ensureTargetStateTables(ctx, cluster.connect(ctx, t, dst.dsn)))
		dst.exec(
			"create function refuse() returns trigger language plpgsql as $$ begin raise exception 'refused'; end $$",
			"create trigger refuse before insert on _dblab_cdc.masking_state for each row execute function public.refuse()",
			"alter table _dblab_cdc.masking_state enable always trigger refuse",
		)

		cfg := cdcTestConfig(src, dst, "failed_slot")
		cfg.RunInitialCopy = false

		require.ErrorContains(t, startAndClose(ctx, t, cfg), "refused")
		assert.Empty(t, slotState(src, "failed_slot"))
		assert.Equal(t, "0", dst.scalar("select count(*)::text from _dblab_cdc.checkpoint"))

		dst.exec("drop trigger refuse on _dblab_cdc.masking_state")
		require.NoError(t, startAndClose(ctx, t, cfg))
		assert.Equal(t, "1", dst.scalar("select count(*)::text from _dblab_cdc.checkpoint where slot_name = 'failed_slot'"))
	})

	t.Run("a pre-created slot is used as it is without create_slot", func(t *testing.T) {
		src, dst := newKeylessPair(ctx, t, cluster, "adopt")
		dst.exec("create table loose (v int)")
		src.exec(
			"create publication adopt_slot_pub for all tables",
			"select pg_create_logical_replication_slot('adopt_slot', 'pgoutput')",
			"insert into loose values (3)",
		)

		cfg := cdcTestConfig(src, dst, "adopt_slot")
		cfg.CreateSlot, cfg.RunInitialCopy = false, false

		running := streamCDC(ctx, t, cfg)
		running.waitFor(t, dst, keylessRows, "3")
	})

	t.Run("force_resync without a copy on a new slot restarts before its first commit", func(t *testing.T) {
		src, dst := newKeylessPair(ctx, t, cluster, "switch")
		require.NoError(t, startAndClose(ctx, t, cdcTestConfig(src, dst, "switch_old")))

		cfg := cdcTestConfig(src, dst, "switch_new")
		cfg.ForceResync, cfg.RunInitialCopy = true, false
		require.NoError(t, startAndClose(ctx, t, cfg))
		src.exec("insert into loose values (3)")

		cfg.ForceResync = false
		running := streamCDC(ctx, t, cfg)
		running.waitFor(t, dst, keylessRows, "1", "2", "3")
	})

	t.Run("force_resync without a copy adds what the source gained while away", func(t *testing.T) {
		src, dst := newKeylessPair(ctx, t, cluster, "gained")
		require.NoError(t, startAndClose(ctx, t, cdcTestConfig(src, dst, "gained_old")))
		src.exec("alter table loose add column w int", "create table extra (id int primary key)")

		cfg := cdcTestConfig(src, dst, "gained_new")
		cfg.ForceResync, cfg.RunInitialCopy = true, false
		running := streamCDC(ctx, t, cfg)
		src.exec("insert into extra values (1)", "insert into loose (v) values (3)")

		running.waitFor(t, dst, "select count(*)::text from extra", "1")
		running.waitFor(t, dst, keylessRows, "1", "2", "3")
	})
}

func TestAConfiguredRuleReplacesTheStoredDynamicRule_Integration(t *testing.T) {
	ctx := context.Background()
	cluster := startCDCPostgres(ctx, t)
	src, dst := newPair(ctx, t, cluster, "refine", "create table t (id int primary key)")
	const storedRules = "select coalesce(state_json->'dynamic_rules'->'public.t', '{}')::text from _dblab_cdc.masking_state"

	cfg := cdcTestConfig(src, dst, "refine_slot")
	running := streamCDC(ctx, t, cfg)
	src.exec("alter table t add column ssn text", "insert into t values (1, '123-45-6789')")
	running.waitFor(t, dst, "select count(*)::text from t", "1")
	running.stop()
	require.NotEqual(t, []string{"{}"}, dst.list(storedRules))

	cfg.RunInitialCopy = false
	cfg.MaskingConfig.Rules = []models.MaskingRule{{Table: "public.t", Column: "ssn", Transform: models.TransformDropColumn}}
	require.NoError(t, startAndClose(ctx, t, cfg))
	assert.Equal(t, []string{"{}"}, dst.list(storedRules), "the start alone removes the stored rule")

	running = streamCDC(ctx, t, cfg)
	src.exec("insert into t values (2, '123-45-6789')")
	running.waitFor(t, dst, "select coalesce(ssn, 'null') from t where id = 2", "null")
	running.stop()
	assert.Equal(t, []string{"{}"}, dst.list(storedRules))

	cfg.MaskingConfig.Rules = nil
	running = streamCDC(ctx, t, cfg)
	src.exec("insert into t values (3, '123-45-6789')")
	running.waitFor(t, dst, "select (ssn is distinct from '123-45-6789')::text from t where id = 3", "true")
}

func TestARuleRemovedAfterTheFirstStartHoldsItsColumn_Integration(t *testing.T) {
	ctx := context.Background()
	cluster := startCDCPostgres(ctx, t)
	src, dst := newPair(ctx, t, cluster, "unruled", usersSetup...)
	const storedBaseline = "select jsonb_object_keys(state_json->'baseline_columns'->'public.users') " +
		"from _dblab_cdc.masking_state order by 1"
	const rawEmails = "select count(*)::text from users where email like '%@corp.io'"

	cfg := cdcTestConfig(src, dst, "unruled")
	cfg.MaskingConfig.NewColumnPolicy = models.NewColumnPolicyFailClosed
	cfg.MaskingConfig.Rules = []models.MaskingRule{maskRule("public.users", "email", models.TransformRedact)}

	running := streamCDC(ctx, t, cfg)
	running.waitFor(t, dst, "select email from users order by id", "[REDACTED]", "[REDACTED]")
	running.stop()
	assert.Equal(t, []string{"id", "note"}, dst.list(storedBaseline), "the ruled column is not baseline")

	cfg.RunInitialCopy = false
	cfg.MaskingConfig.Rules = nil

	resumed := streamCDC(ctx, t, cfg)
	src.exec("insert into users values (3, 'c@corp.io', 'third')", "update users set email = 'a2@corp.io' where id = 1")

	require.ErrorIs(t, resumed.ended(t), ErrSnapshotPromotionHeld)
	assert.Equal(t, "2", dst.scalar("select count(*)::text from users"))
	assert.Equal(t, "0", dst.scalar(rawEmails))

	held, err := prepareCDC(ctx, t, cfg)

	require.NoError(t, err)
	assert.Equal(t, "held", held.Status().State, "the next start comes up held")
	assert.Equal(t, "true", dst.scalar("select (state_json->'held_columns'->'public.users' ? 'email')::text "+
		"from _dblab_cdc.masking_state"))
	assert.Equal(t, "0", dst.scalar(rawEmails))
}

func TestAnExclusionRemovedAfterTheFirstStartHoldsTheTable_Integration(t *testing.T) {
	ctx := context.Background()
	cluster := startCDCPostgres(ctx, t)
	setup := append(append([]string{}, usersSetup...), "create table audit (id int primary key, secret text)",
		"insert into audit values (1, 'raw-secret')")
	src, dst := newPair(ctx, t, cluster, "unexcluded", setup...)

	cfg := cdcTestConfig(src, dst, "unexcluded")
	cfg.MaskingConfig.NewColumnPolicy = models.NewColumnPolicyFailClosed
	cfg.MaskingConfig.Rules = []models.MaskingRule{excludeRule("public.audit")}

	streamCDC(ctx, t, cfg).stop()
	assert.Equal(t, []string{"users"}, dst.list(publicTables))

	cfg.RunInitialCopy = false
	cfg.MaskingConfig.Rules = nil

	held, err := prepareCDC(ctx, t, cfg)

	require.NoError(t, err)
	assert.Equal(t, "held", held.Status().State, "the table is new")
	assert.Equal(t, []string{"users"}, dst.list(publicTables), "the hold comes before the table is created")
}
