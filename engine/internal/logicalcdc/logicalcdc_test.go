/*
2026 © Postgres.ai
*/

package logicalcdc

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/internal/masking"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

func TestDDL_EventTriggerSQLAndParser(t *testing.T) {
	sql := BuildDDLEventTriggerSQL()

	// Must be pure-SQL with zero C extensions and zero shared_preload_libraries requirements.
	assert.Contains(t, sql, "create event trigger dblab_ddl_capture")
	assert.Contains(t, sql, "on ddl_command_end")
	assert.Contains(t, sql, "pg_logical_emit_message")
	assert.Contains(t, sql, "'dblab_ddl'")
	assert.Contains(t, sql, "jsonb_build_object")
	assert.NotContains(t, strings.ToLower(sql), "shared_preload_libraries")
	assert.NotContains(t, strings.ToLower(sql), "create extension")

	// Parse valid DDL WAL marker.
	payload := `{"command_tag":"ALTER TABLE","object_type":"table","schema_name":"public","object_identity":"public.users","in_extension":false}`
	ev, err := ParseDDLMessage(DDLMessagePrefix, payload)
	require.NoError(t, err)
	assert.Equal(t, "ALTER TABLE", ev.CommandTag)
	assert.Equal(t, "public.users", ev.ObjectIdentity)
	assert.Equal(t, DDLClassBreaking, ev.Classification)
	assert.True(t, ev.RequiresResync)

	// Safe DDL marker (CREATE INDEX).
	idxPayload := `{"command_tag":"CREATE INDEX","object_type":"index","schema_name":"public","object_identity":"public.users_email_idx","in_extension":false}`
	idxEv, err := ParseDDLMessage(DDLMessagePrefix, idxPayload)
	require.NoError(t, err)
	assert.Equal(t, DDLClassSafe, idxEv.Classification)
	assert.False(t, idxEv.RequiresResync)

	// Reject wrong prefix.
	_, err = ParseDDLMessage("other_prefix", payload)
	require.Error(t, err)
}

func TestDDL_CatalogDiffFallbackAndResyncClassification(t *testing.T) {
	prev := &models.DatabaseSchema{
		Tables: []models.TableSchema{
			{
				Schema:          "public",
				Name:            "users",
				PrimaryKey:      []string{"id"},
				ReplicaIdentity: "full",
				Columns: []models.ColumnSchema{
					{Name: "id", DataType: "bigint", Nullable: false},
					{Name: "email", DataType: "varchar(255)", Nullable: false},
					{Name: "legacy_code", DataType: "text", Nullable: true},
				},
			},
			{
				Schema:          "public",
				Name:            "orders",
				PrimaryKey:      []string{"id"},
				ReplicaIdentity: "default",
				Columns: []models.ColumnSchema{
					{Name: "id", DataType: "bigint", Nullable: false},
					{Name: "amount", DataType: "integer", Nullable: false},
				},
			},
		},
	}

	curr := &models.DatabaseSchema{
		Tables: []models.TableSchema{
			{
				Schema:          "public",
				Name:            "users",
				PrimaryKey:      []string{"id"},
				ReplicaIdentity: "full",
				Columns: []models.ColumnSchema{
					{Name: "id", DataType: "bigint", Nullable: false},
					{Name: "email", DataType: "varchar(255)", Nullable: false},
					// legacy_code dropped -> breaking!
					// phone added nullable -> safe, surfaced in NewColumns for C6!
					{Name: "phone", DataType: "text", Nullable: true},
				},
			},
			{
				Schema:          "public",
				Name:            "orders",
				PrimaryKey:      []string{"id"},
				ReplicaIdentity: "default",
				Columns: []models.ColumnSchema{
					{Name: "id", DataType: "bigint", Nullable: false},
					// amount type changed integer -> numeric -> breaking!
					{Name: "amount", DataType: "numeric(12,2)", Nullable: false},
				},
			},
			{
				Schema:     "public",
				Name:       "invoices",
				PrimaryKey: []string{"id"},
				Columns: []models.ColumnSchema{
					{Name: "id", DataType: "bigint", Nullable: false},
				},
			},
		},
	}

	diff := CatalogDiffFallback(prev, curr)
	assert.ElementsMatch(t, []string{"public.orders", "public.users"}, diff.ResyncTables)

	var foundPhone bool
	for _, nc := range diff.NewColumns {
		if nc.Table == "public.users" && nc.Column.Name == "phone" {
			foundPhone = true
		}
	}
	assert.True(t, foundPhone, "newly added column public.users.phone must be reported for C6 drift handling")

	kinds := make(map[string]DDLClassification)
	for _, ch := range diff.Changes {
		kinds[ch.Table+":"+ch.Kind] = ch.Classification
	}
	assert.Equal(t, DDLClassBreaking, kinds["public.users:drop_column"])
	assert.Equal(t, DDLClassSafe, kinds["public.users:add_column"])
	assert.Equal(t, DDLClassBreaking, kinds["public.orders:alter_column_type"])
	assert.Equal(t, DDLClassSafe, kinds["public.invoices:add_table"])
}

func TestSlotGuard_LockTimeoutRetryAndReplicaIdentity(t *testing.T) {
	t.Run("lock_timeout retry succeeds with exponential backoff", func(t *testing.T) {
		var sleeps []time.Duration
		calls := 0

		attempts, err := RunWithLockTimeoutRetry(context.Background(), LockTimeoutRetryConfig{
			LockTimeout:    500 * time.Millisecond,
			MaxAttempts:    4,
			InitialBackoff: 50 * time.Millisecond,
			MaxBackoff:     300 * time.Millisecond,
			BackoffFactor:  2.0,
			Sleep: func(_ context.Context, d time.Duration) error {
				sleeps = append(sleeps, d)
				return nil
			},
		}, func(_ context.Context, lockTimeout time.Duration) error {
			assert.Equal(t, 500*time.Millisecond, lockTimeout)
			calls++
			if calls < 3 {
				return &pgconn.PgError{Code: "55P03", Message: "canceling statement due to lock timeout"}
			}
			return nil
		})

		require.NoError(t, err)
		assert.Equal(t, 3, attempts)
		assert.Equal(t, []time.Duration{50 * time.Millisecond, 100 * time.Millisecond}, sleeps)
	})

	t.Run("non-lock-timeout error fails immediately without retry", func(t *testing.T) {
		calls := 0
		attempts, err := RunWithLockTimeoutRetry(context.Background(), LockTimeoutRetryConfig{
			MaxAttempts: 5,
			Sleep:       func(_ context.Context, _ time.Duration) error { return nil },
		}, func(_ context.Context, _ time.Duration) error {
			calls++
			return errors.New("permission denied")
		})

		require.Error(t, err)
		assert.Equal(t, 1, attempts)
		assert.Equal(t, 1, calls)
	})

	t.Run("replica identity checker flags TOASTable columns under default", func(t *testing.T) {
		schema := &models.DatabaseSchema{
			Tables: []models.TableSchema{
				{
					Schema:          "public",
					Name:            "users",
					ReplicaIdentity: "default",
					Columns: []models.ColumnSchema{
						{Name: "id", DataType: "bigint"},
						{Name: "bio", DataType: "text", IsTOASTable: true},
					},
				},
				{
					Schema:          "public",
					Name:            "safe_table",
					ReplicaIdentity: "full",
					Columns: []models.ColumnSchema{
						{Name: "id", DataType: "bigint"},
						{Name: "payload", DataType: "jsonb"},
					},
				},
			},
		}

		issues := CheckReplicaIdentity(schema, map[string][]string{"public.users": {"bio"}})
		require.Len(t, issues, 1)
		assert.Equal(t, "public.users", issues[0].Table)
		assert.Equal(t, "error", issues[0].Severity)
		assert.Contains(t, issues[0].TOASTColumns, "bio")
		assert.Equal(t, `alter table "public"."users" replica identity full;`, issues[0].RemediationSQL)
	})

	t.Run("slot guard warns and auto-pauses before disk fills", func(t *testing.T) {
		guard := NewSlotGuard(SlotGuardConfig{
			SlotName: "dblab_v5_slot",
			WarnPct:  60,
			PausePct: 80,
		})

		const limit = int64(10 * 1024 * 1024 * 1024) // 10 GiB

		// 30% -> OK
		d1 := guard.Evaluate(SlotLagSnapshot{SlotName: "dblab_v5_slot", Active: true, LagBytes: 3 * limit / 10, MaxSlotWALKeepBytes: limit})
		assert.Equal(t, SlotActionOK, d1.Action)
		assert.False(t, d1.Paused)

		// 65% -> Warn
		d2 := guard.Evaluate(SlotLagSnapshot{SlotName: "dblab_v5_slot", Active: true, LagBytes: 65 * limit / 100, MaxSlotWALKeepBytes: limit})
		assert.Equal(t, SlotActionWarn, d2.Action)
		assert.False(t, d2.Paused)
		assert.NotEmpty(t, d2.Alert)

		// 85% -> Auto-Pause!
		d3 := guard.Evaluate(SlotLagSnapshot{SlotName: "dblab_v5_slot", Active: true, LagBytes: 85 * limit / 100, MaxSlotWALKeepBytes: limit})
		assert.Equal(t, SlotActionPause, d3.Action)
		assert.True(t, d3.Paused)
		assert.Contains(t, d3.Alert, "paused to protect source disk")

		// Hysteresis: dropping to 70% stays paused until below 60%.
		d4 := guard.Evaluate(SlotLagSnapshot{SlotName: "dblab_v5_slot", Active: true, LagBytes: 70 * limit / 100, MaxSlotWALKeepBytes: limit})
		assert.True(t, d4.Paused)

		// Dropping to 40% clears pause.
		d5 := guard.Evaluate(SlotLagSnapshot{SlotName: "dblab_v5_slot", Active: true, LagBytes: 40 * limit / 100, MaxSlotWALKeepBytes: limit})
		assert.False(t, d5.Paused)
		assert.Equal(t, SlotActionOK, d5.Action)

		// Verify slot lag SQL query uses lowercase SQL.
		q := BuildSlotLagQuery("dblab_v5_slot")
		assert.Contains(t, q, "pg_replication_slots")
		assert.Contains(t, q, "max_slot_wal_keep_size")
	})
}

func TestPipeline_InitialAndCDCMaskingConsistencyAndDrift(t *testing.T) {
	schema := &models.DatabaseSchema{
		Tables: []models.TableSchema{
			{
				Schema:     "public",
				Name:       "users",
				PrimaryKey: []string{"id"},
				Columns: []models.ColumnSchema{
					{Name: "id", DataType: "bigint", Nullable: false},
					{Name: "email", DataType: "text", Nullable: false},
				},
			},
			{
				Schema:     "public",
				Name:       "orders",
				PrimaryKey: []string{"id"},
				Columns: []models.ColumnSchema{
					{Name: "id", DataType: "bigint", Nullable: false},
					{Name: "user_id", DataType: "bigint", Nullable: false},
				},
			},
		},
	}

	baseRules := []models.MaskingRule{
		{Table: "public.users", Column: "id", Transform: models.TransformDeterministicFKHash, FKGroup: "uid"},
		{Table: "public.orders", Column: "user_id", Transform: models.TransformDeterministicFKHash, FKGroup: "uid"},
		{Table: "public.users", Column: "email", Transform: models.TransformFormatPreservingEmail},
	}

	t.Run("initial copy and CDC events produce identical deterministic masked keys and auto-obfuscate new columns", func(t *testing.T) {
		cfg := &models.MaskingConfig{
			Version:         "1",
			SaltEnv:         "DBLAB_SALT",
			GitSHA:          "cafebabe",
			NewColumnPolicy: models.NewColumnPolicyAutoObfuscate,
			Rules:           baseRules,
		}
		eng, err := masking.NewEngine(cfg, "shared-prod-boundary-salt")
		require.NoError(t, err)

		guard := NewSlotGuard(SlotGuardConfig{SlotName: "dblab_slot", WarnPct: 60, PausePct: 80})
		pipe, err := NewPipeline(cfg, eng, schema, guard, DDLCaptureModeEventTrigger)
		require.NoError(t, err)

		// 1. Initial copy of parent user row.
		initUser, err := pipe.ProcessInitialRow("public.users", map[string]any{
			"id":    int64(777),
			"email": "ceo@prod.example.com",
		})
		require.NoError(t, err)
		assert.Contains(t, initUser.MaskedNewRow["email"].(string), "@example.invalid")

		// 2. CDC INSERT of child order referencing same user_id -> FK hash must match initial copy!
		cdcOrder, err := pipe.ProcessCDCEvent(CDCEvent{
			Operation: OpInsert,
			Table:     "public.orders",
			NewRow:    map[string]any{"id": int64(500), "user_id": int64(777)},
		})
		require.NoError(t, err)
		assert.Equal(t, initUser.MaskedNewRow["id"], cdcOrder.MaskedNewRow["user_id"])

		// 3. CDC UPDATE on users with a brand-new drifted column "personal_phone" -> auto-obfuscated!
		cdcUpdate, err := pipe.ProcessCDCEvent(CDCEvent{
			Operation: OpUpdate,
			Table:     "public.users",
			OldRow:    map[string]any{"id": int64(777), "email": "ceo@prod.example.com"},
			NewRow: map[string]any{
				"id":             int64(777),
				"email":          "ceo@prod.example.com",
				"personal_phone": "+1-415-555-9999",
			},
		})
		require.NoError(t, err)
		assert.Equal(t, initUser.MaskedNewRow["id"], cdcUpdate.MaskedOldRow["id"])
		assert.Equal(t, initUser.MaskedNewRow["email"], cdcUpdate.MaskedNewRow["email"])
		assert.NotEqual(t, "+1-415-555-9999", cdcUpdate.MaskedNewRow["personal_phone"])
		assert.True(t, strings.HasPrefix(cdcUpdate.MaskedNewRow["personal_phone"].(string), "+1-555-"))
		require.Len(t, cdcUpdate.DriftResults, 1)
		assert.Equal(t, masking.DriftActionAutoObfuscated, cdcUpdate.DriftResults[0].Action)

		// 4. SlotGuard pause blocks further CDC events!
		guard.Evaluate(SlotLagSnapshot{SlotName: "dblab_slot", LagBytes: 900, MaxSlotWALKeepBytes: 1000})
		_, err = pipe.ProcessCDCEvent(CDCEvent{
			Operation: OpDelete,
			Table:     "public.orders",
			OldRow:    map[string]any{"id": int64(500), "user_id": int64(777)},
		})
		require.ErrorIs(t, err, ErrReplicationPaused)

		st := pipe.Status()
		assert.True(t, st.Paused)
		assert.Equal(t, DDLCaptureModeEventTrigger, st.DDLCaptureMode)
		require.NotNil(t, st.Provenance)
		assert.Len(t, st.Provenance.MaskingPolicySHA, 64)
	})

	t.Run("fail_closed policy holds snapshot promotion on unmapped new column", func(t *testing.T) {
		cfg := &models.MaskingConfig{
			Version:         "1",
			SaltEnv:         "DBLAB_SALT",
			NewColumnPolicy: models.NewColumnPolicyFailClosed,
			Rules:           baseRules,
		}
		eng, err := masking.NewEngine(cfg, "shared-prod-boundary-salt")
		require.NoError(t, err)

		pipe, err := NewPipeline(cfg, eng, schema, nil, DDLCaptureModeCatalogDiff)
		require.NoError(t, err)

		res, err := pipe.ProcessCDCEvent(CDCEvent{
			Operation: OpInsert,
			Table:     "public.users",
			NewRow: map[string]any{
				"id":        int64(888),
				"email":     "new@prod.example.com",
				"tax_id_no": "999-99-9999",
			},
		})
		require.ErrorIs(t, err, ErrSnapshotPromotionHeld)
		assert.True(t, res.HeldPromotion)
		assert.Nil(t, res.MaskedNewRow)

		st := pipe.Status()
		assert.True(t, st.HeldPromotion)
		assert.NotEmpty(t, st.HoldReasons)
	})
}
