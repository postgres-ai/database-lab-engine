/*
2026 © Postgres.ai
*/

package logicalcdc

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/internal/masking"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

type col struct {
	name   string
	typ    string
	attNum int
}

func usersWith(oid uint32, cols ...col) *models.DatabaseSchema {
	tbl := models.TableSchema{Schema: "public", Name: "users", PrimaryKey: []string{"id"}, OID: oid}
	for _, c := range cols {
		tbl.Columns = append(tbl.Columns, models.ColumnSchema{Name: c.name, DataType: c.typ, AttNum: c.attNum})
	}

	return &models.DatabaseSchema{Tables: []models.TableSchema{tbl}}
}

func newIdentityPipeline(t *testing.T, policy string, schema *models.DatabaseSchema) *Pipeline {
	t.Helper()

	cfg := &models.MaskingConfig{Version: "1", SaltEnv: "SALT", NewColumnPolicy: policy}
	eng, err := masking.NewEngine(cfg, "identity-salt")
	require.NoError(t, err)

	pipe, err := NewPipeline(cfg, eng, schema, nil, DDLCaptureModeCatalogDiff)
	require.NoError(t, err)

	return pipe
}

// assertNeverRaw checks that a row carrying raw in column is held under fail_closed and masked under
// auto_obfuscate.
func assertNeverRaw(t *testing.T, pipe *Pipeline, policy, column, raw string) {
	t.Helper()

	res, err := pipe.ProcessCDCEvent(CDCEvent{Operation: OpInsert, Table: "public.users", NewRow: map[string]any{"id": "1", column: raw}})
	if policy == models.NewColumnPolicyFailClosed {
		require.ErrorIs(t, err, ErrSnapshotPromotionHeld)
		assert.True(t, pipe.IsHeld())

		return
	}

	require.NoError(t, err)
	assert.NotEqual(t, raw, res.MaskedNewRow[column])
	assert.Contains(t, pipe.ExportState().DynamicRules["public.users"], column)
}

func TestSchemaSnapshotTreatsARecreatedColumnAsNew(t *testing.T) {
	before := usersWith(100, col{"id", "bigint", 1}, col{"note", "text", 2})

	cases := []struct {
		name  string
		after *models.DatabaseSchema
	}{
		{"dropped and added again with the same type", usersWith(100, col{"id", "bigint", 1}, col{"note", "text", 3})},
		{"dropped and added again with another type", usersWith(100, col{"id", "bigint", 1}, col{"note", "integer", 3})},
	}

	for _, tc := range cases {
		for _, policy := range []string{models.NewColumnPolicyFailClosed, models.NewColumnPolicyAutoObfuscate} {
			t.Run(tc.name+"/"+policy, func(t *testing.T) {
				pipe := newIdentityPipeline(t, policy, before)
				require.Contains(t, pipe.ExportState().BaselineColumns["public.users"], "note")
				assert.Equal(t, 2, pipe.ExportState().Identities["public.users"].Columns["note"])

				_, drifts, err := pipe.HandleSchemaSnapshot(tc.after)
				require.NoError(t, err)
				require.Len(t, drifts, 1)
				assert.Equal(t, "note", drifts[0].Column)

				snap := pipe.ExportState()
				assert.NotContains(t, snap.BaselineColumns["public.users"], "note", "the old column's baseline entry is gone")
				assert.Equal(t, []string{"public.users"}, snap.RecreatedTables)
				assert.Contains(t, pipe.Status().PendingResyncTables, "public.users")

				assertNeverRaw(t, pipe, policy, "note", "raw-note")
				assert.Equal(t, 3, pipe.ExportState().Identities["public.users"].Columns["note"])
			})
		}
	}
}

func TestSchemaSnapshotTreatsARecreatedTableAsNew(t *testing.T) {
	before := usersWith(100, col{"id", "bigint", 1}, col{"note", "text", 2})
	after := usersWith(200, col{"id", "bigint", 1}, col{"note", "text", 2})

	for _, policy := range []string{models.NewColumnPolicyFailClosed, models.NewColumnPolicyAutoObfuscate} {
		t.Run(policy, func(t *testing.T) {
			pipe := newIdentityPipeline(t, policy, before)

			_, drifts, err := pipe.HandleSchemaSnapshot(after)
			require.NoError(t, err)
			assert.Len(t, drifts, 2, "every column of the new table goes through new_column_policy")

			snap := pipe.ExportState()
			assert.Empty(t, snap.BaselineColumns["public.users"])
			assert.Equal(t, []string{"public.users"}, snap.RecreatedTables)

			assertNeverRaw(t, pipe, policy, "note", "raw-note")
			assert.Equal(t, uint32(200), pipe.ExportState().Identities["public.users"].OID)
		})
	}
}

func TestSchemaSnapshotKeepsStateAcrossATypeChangeInPlace(t *testing.T) {
	before := usersWith(100, col{"id", "bigint", 1}, col{"note", "text", 2}, col{"score", "bigint", 3})
	after := usersWith(100, col{"id", "bigint", 1}, col{"note", "varchar(20)", 2}, col{"score", "text", 3})

	pipe := newIdentityPipeline(t, models.NewColumnPolicyAutoObfuscate, before)
	pipe.RestoreState(PipelineStateSnapshot{
		BaselineColumns: map[string]map[string]bool{"public.users": {"id": true, "note": true}},
		DynamicRules:    map[string]map[string]models.MaskingRule{"public.users": {"score": {Transform: models.TransformNullify}}},
		Identities:      map[string]TableIdentity{"public.users": {OID: 100, Columns: map[string]int{"id": 1, "note": 2, "score": 3}}},
	})

	_, drifts, err := pipe.HandleSchemaSnapshot(after)
	require.NoError(t, err)
	assert.Empty(t, drifts)

	snap := pipe.ExportState()
	assert.True(t, snap.BaselineColumns["public.users"]["note"], "a type change keeps the column's baseline entry")
	assert.Empty(t, snap.RecreatedTables)

	want := masking.HandleNewColumn(pipe.cfg, "public.users", after.Tables[0].Columns[2]).AppliedRule
	require.NotNil(t, want)
	assert.Equal(t, *want, snap.DynamicRules["public.users"]["score"], "the dynamic rule is inferred again for the new type")
}

func TestReconcileWithSourceRenewsWhatWasRecreatedWhileDown(t *testing.T) {
	saved := PipelineStateSnapshot{
		BaselineColumns: map[string]map[string]bool{"public.users": {"id": true, "note": true}},
		Identities:      map[string]TableIdentity{"public.users": {OID: 100, Columns: map[string]int{"id": 1, "note": 2}}},
	}
	live := usersWith(100, col{"id", "bigint", 1}, col{"note", "text", 3})

	for _, policy := range []string{models.NewColumnPolicyFailClosed, models.NewColumnPolicyAutoObfuscate} {
		t.Run(policy, func(t *testing.T) {
			pipe := newIdentityPipeline(t, policy, live)

			assert.True(t, restoreState(t, pipe, saved, true, live), "the renewed state must be saved")
			assert.Equal(t, policy == models.NewColumnPolicyFailClosed, pipe.IsHeld(), "fail_closed holds the start before any row")
			assert.Equal(t, []string{"public.users"}, pipe.ExportState().RecreatedTables)

			assertNeverRaw(t, pipe, policy, "note", "raw-note")
		})
	}
}

func TestStateWithoutIdentitiesAdoptsTheLiveOnes(t *testing.T) {
	saved := PipelineStateSnapshot{
		BaselineColumns: map[string]map[string]bool{"public.users": {"id": true, "note": true}},
		DynamicRules:    map[string]map[string]models.MaskingRule{"public.users": {"score": {Transform: models.TransformNullify}}},
	}
	live := usersWith(100, col{"id", "bigint", 1}, col{"note", "text", 2}, col{"score", "bigint", 3}, col{"extra", "text", 4})

	pipe := newIdentityPipeline(t, models.NewColumnPolicyFailClosed, live)

	assert.True(t, restoreState(t, pipe, saved, true, live), "identities recorded for the first time are saved")
	assert.False(t, pipe.IsHeld())

	snap := pipe.ExportState()
	assert.Equal(t, saved.BaselineColumns, snap.BaselineColumns, "adopting identities changes nothing about masking")
	assert.Equal(t, saved.DynamicRules, snap.DynamicRules)
	assert.Empty(t, snap.RecreatedTables)
	assert.Equal(t, TableIdentity{OID: 100, Columns: map[string]int{"id": 1, "note": 2, "score": 3}}, snap.Identities["public.users"],
		"only columns with state get an identity")

	_, drifts, err := pipe.HandleSchemaSnapshot(usersWith(100, col{"id", "bigint", 1}, col{"note", "text", 5}, col{"score", "bigint", 3},
		col{"extra", "text", 4}))
	require.NoError(t, err)
	require.Len(t, drifts, 1, "from then on a recreated column is detected")
	assert.Equal(t, "note", drifts[0].Column)
}

func TestCopyPlanTreatsAColumnRecreatedBeforeTheSnapshotAsNew(t *testing.T) {
	prepared := usersWith(100, col{"id", "bigint", 1}, col{"note", "text", 2})
	snapshot := usersWith(100, col{"id", "bigint", 1}, col{"note", "text", 3})
	cfg := &models.MaskingConfig{Version: "1", SaltEnv: "SALT", NewColumnPolicy: models.NewColumnPolicyFailClosed}
	c, fake := newFakeTargetConsumer(t, cfg, prepared)

	c.recordWarning("an earlier alert")

	_, err := c.copyPlanFromSnapshot(context.Background(), nil, snapshot, prepared)
	require.ErrorIs(t, err, ErrSnapshotPromotionHeld)
	assert.Empty(t, fake.queries)

	st := c.Status()
	assert.Contains(t, strings.Join(st.HoldReasons, "\n"), "public.users.note")
	assert.Contains(t, st.PendingResyncTables, "public.users")
	assert.Contains(t, st.Alerts, "an earlier alert")
	assert.Contains(t, strings.Join(st.Alerts, "\n"), "source table public.users, or a column of it, was dropped and created again")
}

func TestARuledColumnOutsideTheBaselineKeepsItsIdentity(t *testing.T) {
	cfg := &models.MaskingConfig{Version: "1", SaltEnv: "SALT", NewColumnPolicy: models.NewColumnPolicyAutoObfuscate,
		Rules: []models.MaskingRule{redactRule("public.users", "email")}}
	before := usersWith(100, col{"id", "bigint", 1}, col{"email", "text", 2})

	cases := []struct {
		name  string
		after *models.DatabaseSchema
	}{
		{"the column is dropped and added again", usersWith(100, col{"id", "bigint", 1}, col{"email", "text", 3})},
		{"the table is dropped and created again", usersWith(200, col{"id", "bigint", 1}, col{"email", "text", 2})},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			eng, err := masking.NewEngine(cfg, "identity-salt")
			require.NoError(t, err)
			pipe, err := NewPipeline(cfg, eng, before, nil, DDLCaptureModeCatalogDiff)
			require.NoError(t, err)

			snap := pipe.ExportState()
			require.NotContains(t, snap.BaselineColumns["public.users"], "email")
			assert.Equal(t, TableIdentity{OID: 100, Columns: map[string]int{"id": 1, "email": 2}}, snap.Identities["public.users"])

			_, _, err = pipe.HandleSchemaSnapshot(tc.after)
			require.NoError(t, err)
			assert.Equal(t, []string{"public.users"}, pipe.ExportState().RecreatedTables)
			assert.NotContains(t, pipe.ExportState().DynamicRules["public.users"], "email")

			res, err := pipe.ProcessCDCEvent(CDCEvent{Operation: OpInsert, Table: "public.users",
				NewRow: map[string]any{"id": "1", "email": "raw@corp.io"}})
			require.NoError(t, err)
			assert.Equal(t, "[REDACTED]", res.MaskedNewRow["email"])
		})
	}
}

func TestATableWithEveryColumnRuledStaysInTheState(t *testing.T) {
	tokens := func(oid uint32) *models.DatabaseSchema {
		return &models.DatabaseSchema{Tables: []models.TableSchema{{Schema: "public", Name: "tokens", OID: oid,
			Columns: []models.ColumnSchema{{Name: "secret", DataType: "text", AttNum: 1}}}}}
	}
	cfg := &models.MaskingConfig{Version: "1", SaltEnv: "SALT", NewColumnPolicy: models.NewColumnPolicyFailClosed,
		Rules: []models.MaskingRule{redactRule("public.tokens", "secret")}}
	start := func(t *testing.T) *Pipeline {
		t.Helper()

		eng, err := masking.NewEngine(cfg, "identity-salt")
		require.NoError(t, err)
		pipe, err := NewPipeline(cfg, eng, tokens(100), nil, DDLCaptureModeCatalogDiff)
		require.NoError(t, err)

		return pipe
	}

	t.Run("it is known and keeps its identity", func(t *testing.T) {
		pipe := start(t)
		snap := pipe.ExportState()

		assert.Equal(t, map[string]map[string]bool{"public.tokens": {}}, snap.BaselineColumns)
		assert.Equal(t, TableIdentity{OID: 100, Columns: map[string]int{"secret": 1}}, snap.Identities["public.tokens"])

		_, _, err := pipe.HandleSchemaSnapshot(tokens(200))
		require.NoError(t, err)
		assert.Equal(t, []string{"public.tokens"}, pipe.ExportState().RecreatedTables)
		assert.False(t, pipe.IsHeld())
	})

	t.Run("it is forgotten once dropped while CDC was down", func(t *testing.T) {
		pipe := start(t)

		assert.True(t, pipe.ReconcileWithSource(&models.DatabaseSchema{}))
		assert.Empty(t, pipe.ExportState().BaselineColumns)
		assert.Empty(t, pipe.ExportState().Identities)
	})
}
