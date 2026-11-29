/*
2026 © Postgres.ai
*/

package logicalcdc

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/internal/masking"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

// TestAcceptance_SnapshotVsCDCMaskingConsistency verifies that identical input rows processed
// through initial snapshot copy vs ongoing CDC INSERT and UPDATE produce bit-for-bit identical
// transformed output across deterministic_fk_hash, format_preserving_email, redact, nullify,
// and drop_column, and that dropped columns never appear in either output.
func TestAcceptance_SnapshotVsCDCMaskingConsistency(t *testing.T) {
	schema := &models.DatabaseSchema{
		Tables: []models.TableSchema{
			{
				Schema:          "public",
				Name:            "accounts",
				PrimaryKey:      []string{"id"},
				ReplicaIdentity: "full",
				Columns: []models.ColumnSchema{
					{Name: "id", DataType: "bigint", Nullable: false},
					{Name: "email", DataType: "text", Nullable: false},
					{Name: "notes", DataType: "text", Nullable: false},
					{Name: "backup_phone", DataType: "text", Nullable: true},
					{Name: "raw_ssn", DataType: "varchar(11)", Nullable: false},
					{Name: "plan_tier", DataType: "text", Nullable: false},
				},
			},
			{
				Schema:          "public",
				Name:            "ledger_entries",
				PrimaryKey:      []string{"id"},
				ReplicaIdentity: "full",
				Columns: []models.ColumnSchema{
					{Name: "id", DataType: "bigint", Nullable: false},
					{Name: "account_id", DataType: "bigint", Nullable: false},
					{Name: "memo", DataType: "text", Nullable: true},
					{Name: "secret_token", DataType: "text", Nullable: false},
				},
				ForeignKeys: []models.ForeignKey{
					{
						Name:              "ledger_account_fkey",
						Columns:           []string{"account_id"},
						ReferencedSchema:  "public",
						ReferencedTable:   "accounts",
						ReferencedColumns: []string{"id"},
					},
				},
			},
		},
	}

	cfg := &models.MaskingConfig{
		Version:         "1",
		SaltEnv:         "DBLAB_MASKING_SALT",
		GitSHA:          "20261126accept",
		NewColumnPolicy: models.NewColumnPolicyFailClosed,
		Rules: []models.MaskingRule{
			{Table: "public.accounts", Column: "id", Transform: models.TransformDeterministicFKHash, FKGroup: "acct_id"},
			{Table: "public.accounts", Column: "email", Transform: models.TransformFormatPreservingEmail, Domain: "masked.invalid"},
			{Table: "public.accounts", Column: "notes", Transform: models.TransformRedact},
			{Table: "public.accounts", Column: "backup_phone", Transform: models.TransformNullify},
			{Table: "public.accounts", Column: "raw_ssn", Transform: models.TransformDropColumn},
			{Table: "public.accounts", Column: "plan_tier", Transform: models.TransformCheckPreserving, AllowedValues: []string{"free", "pro"}},
			{Table: "public.ledger_entries", Column: "id", Transform: models.TransformDeterministicFKHash, FKGroup: "ledger_id"},
			{Table: "public.ledger_entries", Column: "account_id", Transform: models.TransformDeterministicFKHash, FKGroup: "acct_id"},
			{Table: "public.ledger_entries", Column: "memo", Transform: models.TransformRedact},
			{Table: "public.ledger_entries", Column: "secret_token", Transform: models.TransformDropColumn},
		},
	}

	// Config itself must validate cleanly with zero errors under fail_closed.
	dryRun, err := masking.ValidateAndDryRun(cfg, schema, "acceptance-salt-v5")
	require.NoError(t, err)
	require.True(t, dryRun.Valid, "dry-run failed: %+v", dryRun.Errors)

	eng, err := masking.NewEngine(cfg, "acceptance-salt-v5")
	require.NoError(t, err)

	pipe, err := NewPipeline(cfg, eng, schema, NewSlotGuard(SlotGuardConfig{SlotName: "dblab_accept"}), DDLCaptureModeEventTrigger)
	require.NoError(t, err)

	accountRow := map[string]any{
		"id":           int64(424242),
		"email":        "founder@customer.example.com",
		"notes":        "VIP customer with real street address",
		"backup_phone": "+1-415-555-0142",
		"raw_ssn":      "987-65-4321",
		"plan_tier":    "pro",
	}

	// 1. Initial snapshot copy.
	snapRes, err := pipe.ProcessInitialRow("public.accounts", accountRow)
	require.NoError(t, err)
	require.NotNil(t, snapRes.MaskedNewRow)

	// 2. Ongoing CDC INSERT with identical row values.
	cdcInsertRes, err := pipe.ProcessCDCEvent(CDCEvent{
		Operation: OpInsert,
		Table:     "public.accounts",
		NewRow:    accountRow,
		LSN:       "0/2000100",
	})
	require.NoError(t, err)
	require.NotNil(t, cdcInsertRes.MaskedNewRow)

	// 3. Ongoing CDC UPDATE with identical OldRow and NewRow values (plus text-encoded int from pgoutput).
	cdcUpdateRes, err := pipe.ProcessCDCEvent(CDCEvent{
		Operation: OpUpdate,
		Table:     "public.accounts",
		OldRow:    accountRow,
		NewRow: map[string]any{
			"id":           "424242", // pgoutput text representation must hash identically to int64(424242)
			"email":        "founder@customer.example.com",
			"notes":        "VIP customer with real street address",
			"backup_phone": "+1-415-555-0142",
			"raw_ssn":      "987-65-4321",
			"plan_tier":    "pro",
		},
		LSN: "0/2000200",
	})
	require.NoError(t, err)
	require.NotNil(t, cdcUpdateRes.MaskedOldRow)
	require.NotNil(t, cdcUpdateRes.MaskedNewRow)

	// Bit-for-bit equality across initial snapshot, CDC INSERT, CDC UPDATE OldRow, and CDC UPDATE NewRow.
	assert.Equal(t, snapRes.MaskedNewRow, cdcInsertRes.MaskedNewRow)
	assert.Equal(t, snapRes.MaskedNewRow, cdcUpdateRes.MaskedOldRow)
	assert.Equal(t, snapRes.MaskedNewRow, cdcUpdateRes.MaskedNewRow)

	// Verify each transform semantics and that dropped columns NEVER appear in any output.
	for label, out := range map[string]map[string]any{
		"snapshot":   snapRes.MaskedNewRow,
		"cdc_insert": cdcInsertRes.MaskedNewRow,
		"cdc_old":    cdcUpdateRes.MaskedOldRow,
		"cdc_new":    cdcUpdateRes.MaskedNewRow,
	} {
		assert.NotEqual(t, int64(424242), out["id"], "%s: id must be hashed", label)
		assert.Contains(t, out["email"].(string), "@masked.invalid", "%s: email format preserved", label)
		assert.Equal(t, "[REDACTED]", out["notes"], "%s: redact output", label)
		assert.Nil(t, out["backup_phone"], "%s: nullify output", label)
		_, hasDropped := out["raw_ssn"]
		assert.False(t, hasDropped, "%s: dropped column raw_ssn must NEVER appear in output", label)
	}

	// Verify FK integrity between initial snapshot parent row and CDC child row (plus child drop_column).
	childSnap, err := pipe.ProcessInitialRow("public.ledger_entries", map[string]any{
		"id":           int64(9001),
		"account_id":   int64(424242),
		"memo":         "invoice wire details",
		"secret_token": "tok_live_secret_xyz",
	})
	require.NoError(t, err)

	childCDC, err := pipe.ProcessCDCEvent(CDCEvent{
		Operation: OpInsert,
		Table:     "public.ledger_entries",
		NewRow: map[string]any{
			"id":           "9001",
			"account_id":   "424242",
			"memo":         "invoice wire details",
			"secret_token": "tok_live_secret_xyz",
		},
	})
	require.NoError(t, err)

	assert.Equal(t, childSnap.MaskedNewRow, childCDC.MaskedNewRow)
	assert.Equal(t, snapRes.MaskedNewRow["id"], childCDC.MaskedNewRow["account_id"], "FK parent/child hash must match")
	_, hasSecret := childCDC.MaskedNewRow["secret_token"]
	assert.False(t, hasSecret, "dropped column secret_token must NEVER appear in child CDC output")
}

// TestAcceptance_FailureAndSlotLagSafeguards verifies SlotGuard warning/critical thresholds,
// max_slot_wal_keep_size breach without blocking events, null restart_lsn (invalidated/lost slot)
// immediate critical+alert, and fail_closed new-column drift refusal.
func TestAcceptance_FailureAndSlotLagSafeguards(t *testing.T) {
	const walLimit = int64(10 * 1024 * 1024 * 1024) // 10 GiB max_slot_wal_keep_size

	tracker := NewStatusTracker(SlotGuardConfig{
		SlotName: "dblab_prod_slot",
		WarnPct:  60,
		PausePct: 80,
	}, DDLCaptureModeEventTrigger)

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
		},
	}
	cfg := &models.MaskingConfig{
		Version:         "1",
		SaltEnv:         "DBLAB_MASKING_SALT",
		NewColumnPolicy: models.NewColumnPolicyFailClosed,
		Rules: []models.MaskingRule{
			{Table: "public.users", Column: "id", Transform: models.TransformDeterministicFKHash, FKGroup: "u"},
			{Table: "public.users", Column: "email", Transform: models.TransformFormatPreservingEmail},
		},
	}
	eng, err := masking.NewEngine(cfg, "safeguard-salt")
	require.NoError(t, err)

	pipe, err := NewPipeline(cfg, eng, schema, tracker.Guard(), DDLCaptureModeEventTrigger)
	require.NoError(t, err)
	tracker.AttachPipeline(pipe)

	// 1. Healthy below warning threshold (40%).
	dOK := tracker.RecordSample(SlotLagSnapshot{
		SlotName:            "dblab_prod_slot",
		Active:              true,
		RestartLSN:          "0/5000000",
		LagBytes:            4 * walLimit / 10,
		MaxSlotWALKeepBytes: walLimit,
		ObservedAt:          time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC),
	})
	assert.Equal(t, SlotActionOK, dOK.Action)
	assert.False(t, dOK.Critical)
	assert.Equal(t, "streaming", tracker.Status().State)

	// 2. Warning threshold (65%): emits warning alert, keeps streaming.
	dWarn := tracker.RecordSample(SlotLagSnapshot{
		SlotName:            "dblab_prod_slot",
		Active:              true,
		RestartLSN:          "0/5000100",
		LagBytes:            65 * walLimit / 100,
		MaxSlotWALKeepBytes: walLimit,
	})
	assert.Equal(t, SlotActionWarn, dWarn.Action)
	assert.False(t, dWarn.Critical)
	assert.Contains(t, dWarn.Alert, "warning threshold")
	assert.Equal(t, "warning", tracker.Status().State)

	// 3. critical / max_slot_wal_keep_size breach (105%): critical state + alert, cdc events keep flowing.
	dBreach := tracker.RecordSample(SlotLagSnapshot{
		SlotName:            "dblab_prod_slot",
		Active:              true,
		RestartLSN:          "0/5000200",
		LagBytes:            105 * walLimit / 100,
		MaxSlotWALKeepBytes: walLimit,
	})
	assert.Equal(t, SlotActionCritical, dBreach.Action)
	assert.True(t, dBreach.Critical)
	assert.GreaterOrEqual(t, dBreach.LagPercent, 100.0)
	assert.Contains(t, dBreach.Alert, "critical threshold")
	assert.Equal(t, "critical", tracker.Status().State)
	assert.False(t, tracker.Status().Paused)

	breachRes, err := pipe.ProcessCDCEvent(CDCEvent{
		Operation: OpInsert,
		Table:     "public.users",
		NewRow:    map[string]any{"id": int64(1), "email": "lagging@prod.example.com"},
	})
	require.NoError(t, err)
	assert.Contains(t, breachRes.MaskedNewRow["email"], "@example.invalid")

	// 4. null restart_lsn (invalidated/lost slot): immediate critical + alert, never healthy.
	dLost := tracker.RecordSample(SlotLagSnapshot{
		SlotName:            "dblab_prod_slot",
		Active:              false,
		RestartLSN:          "NULL",
		LagBytes:            0,
		MaxSlotWALKeepBytes: walLimit,
	})
	assert.Equal(t, SlotActionCritical, dLost.Action)
	assert.True(t, dLost.Critical)
	assert.True(t, dLost.SlotLost)
	assert.Contains(t, dLost.Alert, "CRITICAL")
	st := tracker.Status()
	assert.Equal(t, "critical", st.State)
	assert.True(t, st.SlotLost)
	assert.NotEmpty(t, st.Alerts)

	// Recover slot so we can verify fail_closed new-column drift refusal independently.
	tracker.RecordSample(SlotLagSnapshot{
		SlotName:            "dblab_prod_slot",
		Active:              true,
		RestartLSN:          "0/6000000",
		LagBytes:            walLimit / 10,
		MaxSlotWALKeepBytes: walLimit,
	})
	assert.Equal(t, "streaming", tracker.Status().State)

	// 5. fail_closed new-column drift refusal: raw unmapped column is held and never returned.
	driftRes, err := pipe.ProcessCDCEvent(CDCEvent{
		Operation: OpInsert,
		Table:     "public.users",
		NewRow: map[string]any{
			"id":            int64(2),
			"email":         "a@prod.example.com",
			"date_of_birth": "1990-05-15",
		},
	})
	require.ErrorIs(t, err, ErrSnapshotPromotionHeld)
	assert.True(t, driftRes.HeldPromotion)
	assert.Nil(t, driftRes.MaskedNewRow, "fail_closed must refuse and never leak unmapped column values")
	assert.True(t, tracker.Status().HeldPromotion)
	assert.NotEmpty(t, tracker.Status().HoldReasons)
}

// TestAcceptance_SystematicDDLEdgeCases exercises ddl_command_end + sql_drop decoding and
// CatalogDiffFallback across every DDL edge case identified in the 2026-11-26 sync and #902.
func TestAcceptance_SystematicDDLEdgeCases(t *testing.T) {
	baseSchema := &models.DatabaseSchema{
		Tables: []models.TableSchema{
			{
				Schema:          "public",
				Name:            "customers",
				PrimaryKey:      []string{"id"},
				ReplicaIdentity: "full",
				Columns: []models.ColumnSchema{
					{Name: "id", DataType: "bigint", Nullable: false},
					{Name: "email", DataType: "text", Nullable: false},
					{Name: "legacy_col", DataType: "text", Nullable: true},
					{Name: "old_name", DataType: "text", Nullable: true},
					{Name: "score", DataType: "integer", Nullable: false},
				},
			},
			{
				Schema:          "public",
				Name:            "sessions",
				PrimaryKey:      []string{"id"},
				ReplicaIdentity: "full",
				Columns: []models.ColumnSchema{
					{Name: "id", DataType: "bigint", Nullable: false},
					{Name: "payload", DataType: "jsonb", Nullable: true},
				},
			},
			{
				Schema:          "public",
				Name:            "audit_archive",
				PrimaryKey:      []string{"id"},
				ReplicaIdentity: "default",
				Columns: []models.ColumnSchema{
					{Name: "id", DataType: "bigint", Nullable: false},
				},
			},
		},
	}

	t.Run("ddl_command_end and sql_drop message decoding matrix", func(t *testing.T) {
		cases := []struct {
			name       string
			payload    string
			wantClass  DDLClassification
			wantResync bool
		}{
			{
				name:       "ALTER TABLE ADD COLUMN / ALTER COLUMN (ddl_command_end)",
				payload:    `{"command_tag":"ALTER TABLE","object_type":"table","schema_name":"public","object_identity":"public.customers","in_extension":false}`,
				wantClass:  DDLClassBreaking,
				wantResync: true,
			},
			{
				name:       "ALTER TABLE DROP COLUMN (sql_drop)",
				payload:    `{"command_tag":"ALTER TABLE","object_type":"table column","schema_name":"public","object_identity":"public.customers","in_extension":false}`,
				wantClass:  DDLClassBreaking,
				wantResync: true,
			},
			{
				name:       "DROP TABLE (sql_drop)",
				payload:    `{"command_tag":"DROP TABLE","object_type":"table","schema_name":"public","object_identity":"public.audit_archive","in_extension":false}`,
				wantClass:  DDLClassBreaking,
				wantResync: true,
			},
			{
				name:       "TRUNCATE TABLE",
				payload:    `{"command_tag":"TRUNCATE TABLE","object_type":"table","schema_name":"public","object_identity":"public.sessions","in_extension":false}`,
				wantClass:  DDLClassBreaking,
				wantResync: true,
			},
			{
				name:       "ALTER TYPE",
				payload:    `{"command_tag":"ALTER TYPE","object_type":"type","schema_name":"public","object_identity":"public.account_status","in_extension":false}`,
				wantClass:  DDLClassBreaking,
				wantResync: true,
			},
			{
				name:       "CREATE INDEX safe DDL",
				payload:    `{"command_tag":"CREATE INDEX","object_type":"index","schema_name":"public","object_identity":"public.customers_email_idx","in_extension":false}`,
				wantClass:  DDLClassSafe,
				wantResync: false,
			},
			{
				name:       "COMMENT safe DDL",
				payload:    `{"command_tag":"COMMENT","object_type":"table","schema_name":"public","object_identity":"public.customers","in_extension":false}`,
				wantClass:  DDLClassSafe,
				wantResync: false,
			},
			{
				name:       "extension-owned DDL ignored",
				payload:    `{"command_tag":"ALTER TABLE","object_type":"table","schema_name":"extensions","object_identity":"extensions.spatial_ref_sys","in_extension":true}`,
				wantClass:  DDLClassIgnored,
				wantResync: false,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				ev, err := ParseDDLMessage(DDLMessagePrefix, tc.payload)
				require.NoError(t, err)
				assert.Equal(t, tc.wantClass, ev.Classification)
				assert.Equal(t, tc.wantResync, ev.RequiresResync)
			})
		}
	})

	t.Run("CatalogDiffFallback covers ADD/DROP/RENAME/ALTER TYPE, DROP TABLE, and REPLICA IDENTITY downgrades", func(t *testing.T) {
		nextSchema := &models.DatabaseSchema{
			Tables: []models.TableSchema{
				{
					Schema:          "public",
					Name:            "customers",
					PrimaryKey:      []string{"id"},
					ReplicaIdentity: "default", // downgrade: full -> default (breaking!)
					Columns: []models.ColumnSchema{
						{Name: "id", DataType: "bigint", Nullable: false},
						{Name: "email", DataType: "text", Nullable: false},
						// legacy_col dropped -> breaking drop_column
						// old_name renamed to display_name -> drop_column + add_column (PII drift!)
						{Name: "display_name", DataType: "text", Nullable: true},
						{Name: "score", DataType: "numeric(10,2)", Nullable: false},                   // ALTER COLUMN TYPE -> breaking
						{Name: "phone_number", DataType: "text", Nullable: true},                      // ADD COLUMN nullable (PII drift)
						{Name: "required_code", DataType: "text", Nullable: false, HasDefault: false}, // ADD COLUMN NOT NULL without default -> breaking
					},
				},
				{
					Schema:          "public",
					Name:            "sessions",
					PrimaryKey:      []string{"id"},
					ReplicaIdentity: "nothing", // downgrade: full -> nothing (breaking!)
					Columns: []models.ColumnSchema{
						{Name: "id", DataType: "bigint", Nullable: false},
						{Name: "payload", DataType: "jsonb", Nullable: true},
					},
				},
				// audit_archive dropped -> breaking drop_table
			},
		}

		diff := CatalogDiffFallback(baseSchema, nextSchema)
		assert.ElementsMatch(t, []string{"public.audit_archive", "public.customers", "public.sessions"}, diff.ResyncTables)

		changesByKey := make(map[string]DDLChange)
		for _, ch := range diff.Changes {
			key := ch.Table + ":" + ch.Kind + ":" + ch.Column
			changesByKey[key] = ch
		}

		assert.Equal(t, DDLClassSafe, changesByKey["public.customers:add_column:phone_number"].Classification)
		assert.Equal(t, DDLClassBreaking, changesByKey["public.customers:add_column_not_null_no_default:required_code"].Classification)
		assert.Equal(t, DDLClassBreaking, changesByKey["public.customers:drop_column:legacy_col"].Classification)
		assert.Equal(t, DDLClassBreaking, changesByKey["public.customers:drop_column:old_name"].Classification)
		assert.Equal(t, DDLClassSafe, changesByKey["public.customers:add_column:display_name"].Classification)
		assert.Equal(t, DDLClassBreaking, changesByKey["public.customers:alter_column_type:score"].Classification)
		assert.Equal(t, DDLClassBreaking, changesByKey["public.customers:alter_replica_identity:"].Classification)
		assert.Equal(t, DDLClassBreaking, changesByKey["public.sessions:alter_replica_identity:"].Classification)
		assert.Equal(t, DDLClassBreaking, changesByKey["public.audit_archive:drop_table:"].Classification)

		// All newly added / renamed columns must be surfaced for C6 PII drift inspection.
		newColNames := make([]string, 0, len(diff.NewColumns))
		for _, nc := range diff.NewColumns {
			newColNames = append(newColNames, nc.Table+"."+nc.Column.Name)
		}
		assert.ElementsMatch(t, []string{
			"public.customers.display_name",
			"public.customers.phone_number",
			"public.customers.required_code",
		}, newColNames)
	})

	t.Run("unsupported platform falls back to catalog_diff and triggers full logical refresh / resync", func(t *testing.T) {
		cfg := &models.MaskingConfig{
			Version:         "1",
			SaltEnv:         "DBLAB_MASKING_SALT",
			NewColumnPolicy: models.NewColumnPolicyFailClosed,
			Rules: []models.MaskingRule{
				{Table: "public.customers", Column: "id", Transform: models.TransformDeterministicFKHash, FKGroup: "c"},
				{Table: "public.customers", Column: "email", Transform: models.TransformFormatPreservingEmail},
			},
		}
		eng, err := masking.NewEngine(cfg, "fallback-salt")
		require.NoError(t, err)

		// On a platform where event triggers cannot be installed, pipeline runs in catalog_diff mode.
		pipe, err := NewPipeline(cfg, eng, baseSchema, nil, DDLCaptureModeCatalogDiff)
		require.NoError(t, err)

		// Schema changes with breaking ALTER COLUMN TYPE + new PII column phone_number.
		driftedSchema := &models.DatabaseSchema{
			Tables: []models.TableSchema{
				{
					Schema:          "public",
					Name:            "customers",
					PrimaryKey:      []string{"id"},
					ReplicaIdentity: "full",
					Columns: []models.ColumnSchema{
						{Name: "id", DataType: "bigint", Nullable: false},
						{Name: "email", DataType: "text", Nullable: false},
						{Name: "legacy_col", DataType: "text", Nullable: true},
						{Name: "old_name", DataType: "text", Nullable: true},
						{Name: "score", DataType: "bigint", Nullable: false}, // breaking type change
						{Name: "phone_number", DataType: "text", Nullable: true},
					},
				},
				baseSchema.Tables[1],
				baseSchema.Tables[2],
			},
		}

		diff, drifts, err := pipe.HandleSchemaSnapshot(driftedSchema)
		require.NoError(t, err)
		assert.Equal(t, []string{"public.customers"}, diff.ResyncTables)
		require.Len(t, drifts, 1)
		assert.Equal(t, masking.DriftActionHeldFailClosed, drifts[0].Action)

		st := pipe.Status()
		assert.Equal(t, DDLCaptureModeCatalogDiff, st.DDLCaptureMode)
		assert.Equal(t, []string{"public.customers"}, st.PendingResyncTables)
		assert.True(t, st.HeldPromotion)
	})
}

// TestAcceptance_RDSSupabaseSplitOwnership verifies that publication and event-trigger ownership
// are validated independently (fixing AWS RDS diagnostic b2ec9f4d where gate_admin owns the
// publication and rdsadmin owns the event trigger) while untrusted trigger owners fail closed.
func TestAcceptance_RDSSupabaseSplitOwnership(t *testing.T) {
	t.Run("AWS RDS split ownership: gate_admin publication + rdsadmin event trigger passes", func(t *testing.T) {
		res, err := VerifyBootstrapOwnership("gate_admin", "rdsadmin", KnownPlatformTriggerOwners)
		require.NoError(t, err)
		assert.True(t, res.Valid)
		assert.True(t, res.SplitOwnership)
		assert.True(t, res.MatchedAllowedTrigger)
		assert.Equal(t, "gate_admin", res.PublicationOwner)
		assert.Equal(t, "rdsadmin", res.TriggerOwner)
	})

	t.Run("Supabase and Cloud SQL split ownership pass when explicitly allowed", func(t *testing.T) {
		for _, trigOwner := range []string{"supabase_admin", "cloudsqladmin"} {
			res, err := VerifyBootstrapOwnership("postgres", trigOwner, KnownPlatformTriggerOwners)
			require.NoError(t, err)
			assert.True(t, res.Valid)
			assert.True(t, res.SplitOwnership)
			assert.True(t, res.MatchedAllowedTrigger)
		}
	})

	t.Run("self-managed matching ownership passes even without allowedTriggerOwners", func(t *testing.T) {
		res, err := VerifyBootstrapOwnership("dblab_cdc", "dblab_cdc", nil)
		require.NoError(t, err)
		assert.True(t, res.Valid)
		assert.False(t, res.SplitOwnership)
	})

	t.Run("unexpected untrusted trigger owner fails closed", func(t *testing.T) {
		res, err := VerifyBootstrapOwnership("gate_admin", "random_app_user", KnownPlatformTriggerOwners)
		require.ErrorIs(t, err, ErrOwnershipVerificationFailed)
		assert.False(t, res.Valid)
		assert.True(t, res.SplitOwnership)
		assert.False(t, res.MatchedAllowedTrigger)
	})

	t.Run("split ownership fails closed when allowedTriggerOwners is not configured", func(t *testing.T) {
		res, err := VerifyBootstrapOwnership("gate_admin", "rdsadmin", nil)
		require.ErrorIs(t, err, ErrOwnershipVerificationFailed)
		assert.False(t, res.Valid)
	})

	t.Run("empty or PUBLIC roles always fail closed", func(t *testing.T) {
		for _, pair := range [][2]string{
			{"", "rdsadmin"},
			{"gate_admin", ""},
			{"   ", "   "},
			{"PUBLIC", "PUBLIC"},
			{"gate_admin", "PUBLIC"},
			{"gate_admin", "rdsadmin\n"},
		} {
			res, err := VerifyBootstrapOwnership(pair[0], pair[1], KnownPlatformTriggerOwners)
			require.ErrorIs(t, err, ErrOwnershipVerificationFailed, "pair=%v", pair)
			assert.False(t, res.Valid)
		}
	})
}
