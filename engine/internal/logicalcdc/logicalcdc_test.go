/*
2026 © Postgres.ai
*/

package logicalcdc

import (
	"context"
	"errors"
	"fmt"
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

	// Must install BOTH ddl_command_end AND sql_drop pure-SQL triggers with zero C extensions.
	assert.Contains(t, sql, "create event trigger dblab_ddl_capture")
	assert.Contains(t, sql, "on ddl_command_end")
	assert.Contains(t, sql, "pg_event_trigger_ddl_commands()")
	assert.Contains(t, sql, "create event trigger dblab_ddl_drop_capture")
	assert.Contains(t, sql, "on sql_drop")
	assert.Contains(t, sql, "pg_event_trigger_dropped_objects()")
	assert.Contains(t, sql, "pg_logical_emit_message")
	assert.Contains(t, sql, "'dblab_ddl'")
	assert.Contains(t, sql, "jsonb_build_object")
	assert.Contains(t, strings.ToLower(sql), "truncate")
	assert.NotContains(t, strings.ToLower(sql), "shared_preload_libraries")
	assert.NotContains(t, strings.ToLower(sql), "create extension")

	// the installed body is compared with emitDDLMessageBody to tell an outdated function.
	assert.Contains(t, sql, "as $$"+emitDDLMessageBody+"$$;")
	assert.Contains(t, emitDDLMessageBody, "raise warning")
	assert.Contains(t, emitDDLMessageBody, "exception when others then")

	uninstallSQL := BuildDDLEventTriggerUninstallSQL()
	assert.Contains(t, uninstallSQL, "drop event trigger if exists dblab_ddl_capture;")
	assert.Contains(t, uninstallSQL, "drop event trigger if exists dblab_ddl_drop_capture;")
	assert.Contains(t, uninstallSQL, "drop function if exists _dblab_cdc.emit_ddl_message();")
	assert.Contains(t, uninstallSQL, "drop function if exists _dblab_cdc.emit_sql_drop_message();")

	// Parse valid DDL WAL marker.
	payload := `{"command_tag":"ALTER TABLE","object_type":"table","schema_name":"public","object_identity":"public.users","in_extension":false}`
	ev, err := ParseDDLMessage(DDLMessagePrefix, payload)
	require.NoError(t, err)
	assert.Equal(t, "ALTER TABLE", ev.CommandTag)
	assert.Equal(t, "public.users", ev.ObjectIdentity)
	assert.Equal(t, DDLClassBreaking, ev.Classification)
	assert.True(t, ev.RequiresResync)

	// Parse sql_drop DROP TABLE marker.
	dropTblPayload := `{"command_tag":"DROP TABLE","object_type":"table","schema_name":"public","object_identity":"public.legacy_users","in_extension":false}`
	dropTblEv, err := ParseDDLMessage(DDLMessagePrefix, dropTblPayload)
	require.NoError(t, err)
	assert.Equal(t, DDLClassBreaking, dropTblEv.Classification)
	assert.True(t, dropTblEv.RequiresResync)

	// Parse sql_drop DROP COLUMN marker (tg_tag = ALTER TABLE, object_type = table column).
	dropColPayload := `{"command_tag":"ALTER TABLE","object_type":"table column","schema_name":"public","object_identity":"public.users","in_extension":false}`
	dropColEv, err := ParseDDLMessage(DDLMessagePrefix, dropColPayload)
	require.NoError(t, err)
	assert.Equal(t, DDLClassBreaking, dropColEv.Classification)
	assert.True(t, dropColEv.RequiresResync)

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

	t.Run("slot guard reports warning and critical lag without pausing", func(t *testing.T) {
		guard := NewSlotGuard(SlotGuardConfig{
			SlotName: "dblab_v5_slot",
			WarnPct:  60,
			PausePct: 80,
		})

		const limit = int64(10 * 1024 * 1024 * 1024) // 10 GiB

		// 30% -> OK
		d1 := guard.Evaluate(SlotLagSnapshot{
			SlotName:            "dblab_v5_slot",
			Active:              true,
			RestartLSN:          "0/16B3748",
			LagBytes:            3 * limit / 10,
			MaxSlotWALKeepBytes: limit,
		})
		assert.Equal(t, SlotActionOK, d1.Action)
		assert.False(t, d1.Critical)
		assert.False(t, d1.SlotLost)

		// 65% -> Warn
		d2 := guard.Evaluate(SlotLagSnapshot{
			SlotName:            "dblab_v5_slot",
			Active:              true,
			RestartLSN:          "0/16B3800",
			LagBytes:            65 * limit / 100,
			MaxSlotWALKeepBytes: limit,
		})
		assert.Equal(t, SlotActionWarn, d2.Action)
		assert.False(t, d2.Critical)
		assert.NotEmpty(t, d2.Alert)

		// 85% -> critical, reported only.
		d3 := guard.Evaluate(SlotLagSnapshot{
			SlotName:            "dblab_v5_slot",
			Active:              true,
			RestartLSN:          "0/16B3900",
			LagBytes:            85 * limit / 100,
			MaxSlotWALKeepBytes: limit,
		})
		assert.Equal(t, SlotActionCritical, d3.Action)
		assert.True(t, d3.Critical)
		assert.Contains(t, d3.Alert, "consumption continues")
		assert.Equal(t, "critical", guard.Status().State)
		assert.False(t, guard.Status().Paused)
		lost, _ := guard.SlotLost()
		assert.False(t, lost)

		// dropping to 70% reports the current band: warning.
		d4 := guard.Evaluate(SlotLagSnapshot{
			SlotName:            "dblab_v5_slot",
			Active:              true,
			RestartLSN:          "0/16B3A00",
			LagBytes:            70 * limit / 100,
			MaxSlotWALKeepBytes: limit,
		})
		assert.Equal(t, SlotActionWarn, d4.Action)
		assert.False(t, d4.Critical)
		assert.Equal(t, "warning", guard.Status().State)

		// dropping to 40% clears the warning.
		d5 := guard.Evaluate(SlotLagSnapshot{
			SlotName:            "dblab_v5_slot",
			Active:              true,
			RestartLSN:          "0/16B3B00",
			LagBytes:            40 * limit / 100,
			MaxSlotWALKeepBytes: limit,
		})
		assert.False(t, d5.Critical)
		assert.Equal(t, SlotActionOK, d5.Action)
		assert.Empty(t, guard.Status().PauseReason)

		// Verify slot lag SQL query detects NULL restart_lsn as slot_lost without coalescing lag to 0.
		q := BuildSlotLagQuery("dblab_v5_slot")
		assert.Contains(t, q, "pg_replication_slots")
		assert.Contains(t, q, "max_slot_wal_keep_size")
		assert.Contains(t, q, "(restart_lsn is null) as slot_lost")
		assert.NotContains(t, q, "coalesce(pg_catalog.pg_wal_lsn_diff")
	})

	t.Run("NULL or empty restart_lsn is treated as CRITICAL lost slot, NEVER 0 lag healthy", func(t *testing.T) {
		guard := NewSlotGuard(SlotGuardConfig{SlotName: "dblab_lost_slot", WarnPct: 60, PausePct: 80})

		for _, snap := range []SlotLagSnapshot{
			{SlotName: "dblab_lost_slot", Active: false, RestartLSN: "", LagBytes: 0, MaxSlotWALKeepBytes: 1000},
			{SlotName: "dblab_lost_slot", Active: false, RestartLSN: "NULL", LagBytes: 0, MaxSlotWALKeepBytes: 1000},
			{SlotName: "dblab_lost_slot", Active: false, RestartLSN: "0/16B3748", SlotLost: true, LagBytes: 0, MaxSlotWALKeepBytes: 1000},
		} {
			d := guard.Evaluate(snap)
			assert.Equal(t, SlotActionCritical, d.Action)
			assert.True(t, d.Critical)
			assert.True(t, d.SlotLost)
			assert.Contains(t, d.Alert, "CRITICAL")

			st := guard.Status()
			assert.Equal(t, "critical", st.State)
			assert.True(t, st.SlotLost)
			assert.False(t, st.Paused)
			assert.Contains(t, st.PauseReason, "CRITICAL")

			lost, reason := guard.SlotLost()
			assert.True(t, lost)
			assert.Contains(t, reason, "CRITICAL")
		}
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

		// 1. Initial copy of parent user row (typed int64).
		initUser, err := pipe.ProcessInitialRow("public.users", map[string]any{
			"id":    int64(777),
			"email": "ceo@prod.example.com",
		})
		require.NoError(t, err)
		assert.Contains(t, initUser.MaskedNewRow["email"].(string), "@example.invalid")

		// 2. CDC INSERT of child order with string "777" -> FK hash MUST match int64(777) from initial copy!
		cdcOrder, err := pipe.ProcessCDCEvent(CDCEvent{
			Operation: OpInsert,
			Table:     "public.orders",
			NewRow:    map[string]any{"id": int64(500), "user_id": "777"},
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

		// 4. critical slot lag is reported and never blocks further cdc events.
		guard.Evaluate(SlotLagSnapshot{
			SlotName:            "dblab_slot",
			RestartLSN:          "0/16B3748",
			LagBytes:            900,
			MaxSlotWALKeepBytes: 1000,
		})
		delRes, err := pipe.ProcessCDCEvent(CDCEvent{
			Operation: OpDelete,
			Table:     "public.orders",
			OldRow:    map[string]any{"id": int64(500), "user_id": int64(777)},
		})
		require.NoError(t, err)
		assert.Equal(t, initUser.MaskedNewRow["id"], delRes.MaskedOldRow["user_id"])

		st := pipe.Status()
		assert.Equal(t, "critical", st.State)
		assert.False(t, st.Paused)
		assert.Equal(t, DDLCaptureModeEventTrigger, st.DDLCaptureMode)
		require.NotNil(t, st.Provenance)
		assert.Len(t, st.Provenance.MaskingPolicySHA, 64)
	})

	t.Run("HandleDDLMessage does not double-qualify resync key (public.public.users)", func(t *testing.T) {
		cfg := &models.MaskingConfig{
			Version: "1",
			SaltEnv: "DBLAB_SALT",
			Rules:   baseRules,
		}
		eng, err := masking.NewEngine(cfg, "shared-prod-boundary-salt")
		require.NoError(t, err)

		pipe, err := NewPipeline(cfg, eng, schema, nil, DDLCaptureModeEventTrigger)
		require.NoError(t, err)

		_, err = pipe.HandleDDLMessage(
			DDLMessagePrefix,
			`{"command_tag":"ALTER TABLE","object_type":"table","schema_name":"public","object_identity":"public.users","in_extension":false}`,
		)
		require.NoError(t, err)

		_, err = pipe.HandleDDLMessage(
			DDLMessagePrefix,
			`{"command_tag":"DROP TABLE","object_type":"table","schema_name":"billing","object_identity":"billing.invoices","in_extension":false}`,
		)
		require.NoError(t, err)

		st := pipe.Status()
		assert.Equal(t, []string{"billing.invoices", "public.users"}, st.PendingResyncTables)
		assert.NotContains(t, st.PendingResyncTables, "public.public.users")
		assert.NotContains(t, st.PendingResyncTables, "billing.billing.invoices")
	})

	t.Run("fail_closed regression: unknown table and held columns NEVER leak raw PII", func(t *testing.T) {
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

		// Regression 1: Unseen/unknown table MUST be held on BOTH initial copy and CDC — NEVER leak raw PII!
		for i := 0; i < 3; i++ {
			initRes, initErr := pipe.ProcessInitialRow("public.secret_cards", map[string]any{
				"id":          int64(i + 1),
				"card_number": "4111-2222-3333-4444",
			})
			require.ErrorIs(t, initErr, ErrSnapshotPromotionHeld)
			assert.True(t, initRes.HeldPromotion)
			assert.Nil(t, initRes.MaskedNewRow, "raw PII from unseen table must NEVER pass through initial copy")

			cdcRes, cdcErr := pipe.ProcessCDCEvent(CDCEvent{
				Operation: OpInsert,
				Table:     "public.secret_cards",
				NewRow: map[string]any{
					"id":          int64(i + 1),
					"card_number": "4111-2222-3333-4444",
				},
			})
			require.ErrorIs(t, cdcErr, ErrSnapshotPromotionHeld)
			assert.True(t, cdcRes.HeldPromotion)
			assert.Nil(t, cdcRes.MaskedNewRow, "raw PII from unseen table must NEVER pass through CDC")
		}

		// Regression 2: HandleSchemaSnapshot detects a new column under fail_closed.
		// It MUST NOT add the held column to knownColumns, so subsequent rows are ALSO held!
		nextSchema := &models.DatabaseSchema{
			Tables: []models.TableSchema{
				{
					Schema:     "public",
					Name:       "users",
					PrimaryKey: []string{"id"},
					Columns: []models.ColumnSchema{
						{Name: "id", DataType: "bigint", Nullable: false},
						{Name: "email", DataType: "text", Nullable: false},
						{Name: "tax_id_no", DataType: "text", Nullable: true},
					},
				},
				schema.Tables[1],
			},
		}

		_, snapDrifts, err := pipe.HandleSchemaSnapshot(nextSchema)
		require.NoError(t, err)
		require.Len(t, snapDrifts, 1)
		assert.True(t, snapDrifts[0].HoldSnapshotPromotion)

		// Subsequent CDC events AND initial rows carrying tax_id_no MUST ALL be held!
		for i := 0; i < 5; i++ {
			res, err := pipe.ProcessCDCEvent(CDCEvent{
				Operation: OpInsert,
				Table:     "public.users",
				NewRow: map[string]any{
					"id":        int64(888 + i),
					"email":     "new@prod.example.com",
					"tax_id_no": "999-99-9999",
				},
			})
			require.ErrorIs(t, err, ErrSnapshotPromotionHeld)
			assert.True(t, res.HeldPromotion)
			assert.Nil(t, res.MaskedNewRow, "row %d leaked raw tax_id_no after HandleSchemaSnapshot!", i)
		}

		// Once explicitly approved, subsequent rows are allowed.
		pipe.ApproveColumn("public.users", "tax_id_no")
		okRes, err := pipe.ProcessCDCEvent(CDCEvent{
			Operation: OpInsert,
			Table:     "public.users",
			NewRow: map[string]any{
				"id":        int64(999),
				"email":     "approved@prod.example.com",
				"tax_id_no": "approved-placeholder",
			},
		})
		require.NoError(t, err)
		assert.False(t, okRes.HeldPromotion)
		require.NotNil(t, okRes.MaskedNewRow)
	})

	t.Run("holdReasons is bounded so memory cannot grow unboundedly", func(t *testing.T) {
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

		for i := 0; i < MaxHoldReasons+50; i++ {
			col := fmt.Sprintf("unmapped_pii_%d", i)
			_, err := pipe.ProcessCDCEvent(CDCEvent{
				Operation: OpInsert,
				Table:     "public.users",
				NewRow: map[string]any{
					"id":    int64(i),
					"email": "u@prod.example.com",
					col:     "sensitive-value",
				},
			})
			require.ErrorIs(t, err, ErrSnapshotPromotionHeld)
		}

		st := pipe.Status()
		assert.True(t, st.HeldPromotion)
		assert.Len(t, st.HoldReasons, MaxHoldReasons)
	})
}
