/*
2026 © Postgres.ai
*/

package logicalcdc

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/internal/masking"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const renamedOID = 10

func namedTable(name string, columns ...any) models.TableSchema {
	return models.TableSchema{Schema: "public", Name: name, OID: renamedOID, Columns: columnsAt(columns...)}
}

func renamePipeline(t *testing.T, cfg *models.MaskingConfig, schema *models.DatabaseSchema) *Pipeline {
	t.Helper()

	engine, err := masking.NewEngine(cfg, "rename-salt")
	require.NoError(t, err)

	pipe, err := NewPipeline(cfg, engine, schema, nil, DDLCaptureModeEventTrigger)
	require.NoError(t, err)

	return pipe
}

func TestApplyRenamesMovesTheMaskingState(t *testing.T) {
	cfg := &models.MaskingConfig{Version: "1", SaltEnv: "SALT"}
	before := &models.DatabaseSchema{Tables: []models.TableSchema{namedTable("users", 1, "id", 2, "note", 3, "email")}}
	rule := models.MaskingRule{Table: "public.users", Column: "note", Transform: models.TransformSaltedHash}
	pipe := renamePipeline(t, cfg, before)
	pipe.RestoreState(PipelineStateSnapshot{PerTableInheritance: true,
		BaselineColumns: map[string]map[string]bool{"public.users": {"id": true, "email": true}},
		DynamicRules:    map[string]map[string]models.MaskingRule{"public.users": {"note": rule}},
		Identities:      map[string]TableIdentity{"public.users": {OID: 10, Columns: map[string]int{"id": 1, "note": 2, "email": 3}}},
		SourceTables:    pipe.ExportState().SourceTables,
	})

	original, err := pipe.engine.TransformValue(rule, "value")
	require.NoError(t, err)

	// email and note swap their names, and the table is renamed.
	after := &models.DatabaseSchema{Tables: []models.TableSchema{namedTable("accounts", 1, "id", 2, "email", 3, "note")}}

	applied, err := pipe.applyRenames(after)
	require.NoError(t, err)
	require.Len(t, applied.renames, 1)
	assert.Empty(t, applied.warnings)

	state := pipe.ExportState()
	assert.Equal(t, map[string]map[string]bool{"public.accounts": {"id": true, "note": true}}, state.BaselineColumns)
	assert.Equal(t, map[string]int{"id": 1, "email": 2, "note": 3}, state.Identities["public.accounts"].Columns)

	moved := state.DynamicRules["public.accounts"]["email"]
	assert.Equal(t, "public.accounts", moved.Table)
	assert.Equal(t, "email", moved.Column)

	masked, err := pipe.engine.TransformValue(moved, "value")
	require.NoError(t, err)
	assert.Equal(t, original, masked, "a value masks as it did under the former name")

	assert.Equal(t, "accounts", state.SourceTables[10].Name)
	assert.Equal(t, map[string][]int{"note": {2}, "email": {3}}, state.SourceTables[10].Former)

	again, err := pipe.applyRenames(after)
	require.NoError(t, err)
	assert.Empty(t, again.renames)

	diff, _, err := pipe.HandleSchemaSnapshot(after)
	require.NoError(t, err)
	assert.Empty(t, diff.Changes, "the renames are not seen as drops and adds")
}

func TestApplyRenamesKeepsTheRulesOnTheObject(t *testing.T) {
	before := &models.DatabaseSchema{Tables: []models.TableSchema{namedTable("users", 1, "id", 2, "email")}}
	renamed := &models.DatabaseSchema{Tables: []models.TableSchema{namedTable("users", 1, "id", 2, "contact")}}
	moved := &models.DatabaseSchema{Tables: []models.TableSchema{namedTable("accounts", 1, "id", 2, "email")}}
	onEmail := models.MaskingRule{Table: "public.users", Column: "email", Transform: models.TransformRedact}
	onContact := models.MaskingRule{Table: "public.users", Column: "contact", Transform: models.TransformRedact}
	excluded := models.MaskingRule{Table: "public.users", Transform: models.TransformExcludeTable}
	excludedNew := models.MaskingRule{Table: "public.accounts", Transform: models.TransformExcludeTable}

	cases := []struct {
		name          string
		before, after []models.MaskingRule
		schema        *models.DatabaseSchema
		wantErr       string
		wantWarning   bool
	}{
		{name: "the rule still names the old column", before: []models.MaskingRule{onEmail}, after: []models.MaskingRule{onEmail},
			schema: renamed, wantErr: "the rule of public.users.email is not on public.users.contact"},
		{name: "the rule was removed", before: []models.MaskingRule{onEmail}, schema: renamed,
			wantErr: "the rule of public.users.email is not on public.users.contact"},
		{name: "a rule added for a column the state did not rule", after: []models.MaskingRule{onEmail}, schema: renamed,
			wantErr: "is not on public.users.contact"},
		{name: "the rule names the new column", before: []models.MaskingRule{onEmail}, after: []models.MaskingRule{onContact},
			schema: renamed},
		{name: "the new name is ruled for the first time", after: []models.MaskingRule{onContact}, schema: renamed, wantWarning: true},
		{name: "an excluded table renamed", before: []models.MaskingRule{excluded}, after: []models.MaskingRule{excluded},
			schema: moved, wantErr: "exclude_table of public.users is not on public.accounts"},
		{name: "an excluded table renamed and excluded", before: []models.MaskingRule{excluded},
			after: []models.MaskingRule{excludedNew}, schema: moved},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			recorded := renamePipeline(t, &models.MaskingConfig{Version: "1", SaltEnv: "SALT", Rules: tc.before}, before).ExportState()
			pipe := renamePipeline(t, &models.MaskingConfig{Version: "1", SaltEnv: "SALT", Rules: tc.after}, tc.schema)
			pipe.RestoreState(recorded)

			applied, err := pipe.applyRenames(tc.schema)

			if tc.wantErr != "" {
				require.ErrorIs(t, err, ErrRenameNotApplicable)
				assert.True(t, isPermanentError(err))
				assert.Contains(t, err.Error(), tc.wantErr)

				return
			}

			require.NoError(t, err)
			assert.Len(t, applied.renames, 1)
			assert.Equal(t, tc.wantWarning, len(applied.warnings) > 0)
		})
	}
}

func TestARuleUnderTheNewNameReleasesAHoldWithoutApprovingTheColumn(t *testing.T) {
	before := &models.DatabaseSchema{Tables: []models.TableSchema{namedTable("users", 1, "id", 2, "contact")}}
	after := &models.DatabaseSchema{Tables: []models.TableSchema{namedTable("users", 1, "id", 2, "email")}}
	config := func(rules ...models.MaskingRule) *models.MaskingConfig {
		return &models.MaskingConfig{Version: "1", SaltEnv: "SALT", NewColumnPolicy: models.NewColumnPolicyFailClosed, Rules: rules}
	}

	held := renamePipeline(t, config(), before)
	held.RestoreState(PipelineStateSnapshot{PerTableInheritance: true, HeldPromotion: true,
		BaselineColumns: map[string]map[string]bool{"public.users": {"id": true}},
		HeldColumns:     map[string]map[string]bool{"public.users": {"contact": true}},
		SourceTables:    held.ExportState().SourceTables,
	})

	pipe := renamePipeline(t, config(redactRule("public.users", "email")), after)
	pipe.RestoreState(held.ExportState())
	require.True(t, pipe.IsHeld())

	applied, err := pipe.applyRenames(after)
	require.NoError(t, err)
	require.Len(t, applied.renames, 1)

	state := pipe.ExportState()
	assert.False(t, pipe.IsHeld())
	assert.Empty(t, state.HeldColumns)
	assert.Equal(t, map[string]map[string]bool{"public.users": {"id": true}}, state.BaselineColumns)

	removed := renamePipeline(t, config(), after)
	removed.RestoreState(state)

	row := map[string]any{"id": "1", "email": "raw"}
	_, err = removed.ProcessCDCEvent(CDCEvent{Operation: OpInsert, Table: "public.users", NewRow: row})
	require.ErrorIs(t, err, ErrSnapshotPromotionHeld, "without the rule the column is new again, not raw")
}

func TestAColumnRuledAtTheFirstStartStaysOutOfTheBaselineWhenRenamed(t *testing.T) {
	before := &models.DatabaseSchema{Tables: []models.TableSchema{namedTable("users", 1, "id", 2, "email")}}
	after := &models.DatabaseSchema{Tables: []models.TableSchema{namedTable("users", 1, "id", 2, "contact")}}
	config := func(rules ...models.MaskingRule) *models.MaskingConfig {
		return &models.MaskingConfig{Version: "1", SaltEnv: "SALT", NewColumnPolicy: models.NewColumnPolicyFailClosed, Rules: rules}
	}

	first := renamePipeline(t, config(redactRule("public.users", "email")), before).ExportState()

	pipe := renamePipeline(t, config(redactRule("public.users", "contact")), after)
	pipe.RestoreState(first)

	applied, err := pipe.applyRenames(after)
	require.NoError(t, err)
	require.Len(t, applied.renames, 1)

	state := pipe.ExportState()
	assert.Equal(t, map[string]map[string]bool{"public.users": {"id": true}}, state.BaselineColumns)
	assert.Equal(t, map[string]int{"id": 1, "contact": 2}, state.Identities["public.users"].Columns)

	removed := renamePipeline(t, config(), after)
	removed.RestoreState(state)

	row := map[string]any{"id": "1", "contact": "raw"}
	_, err = removed.ProcessCDCEvent(CDCEvent{Operation: OpInsert, Table: "public.users", NewRow: row})
	require.ErrorIs(t, err, ErrSnapshotPromotionHeld, "the renamed column is not baseline under its new name")
}

func TestRenamesOfAStateWithoutSourceTables(t *testing.T) {
	cfg := &models.MaskingConfig{Version: "1", SaltEnv: "SALT"}
	live := &models.DatabaseSchema{Tables: []models.TableSchema{namedTable("Accounts", 1, "id", 2, "Memo")}}
	pipe := renamePipeline(t, cfg, live)

	restored, err := restoreTargetState(pipe, PipelineStateSnapshot{PerTableInheritance: true,
		BaselineColumns: map[string]map[string]bool{"public.users": {"id": true, "note": true}},
		Identities:      map[string]TableIdentity{"public.users": {OID: 10, Columns: map[string]int{"id": 1, "note": 2}}},
	}, true, live)

	require.NoError(t, err)
	require.Len(t, restored.renames.renames, 1)
	assert.Equal(t, []columnRename{{attNum: 2, from: "note", to: "Memo"}}, restored.renames.renames[0].columns)
	assert.Equal(t, map[string]map[string]bool{"public.accounts": {"id": true, "memo": true}},
		pipe.ExportState().BaselineColumns)
}

func TestRenameTargetSwapsNamesThroughTemporaryOnes(t *testing.T) {
	c, fake := newFakeTargetConsumer(t, &models.MaskingConfig{Version: "1", SaltEnv: "SALT"}, &models.DatabaseSchema{})
	fake.answer = func(sql string, args []any) [][]any {
		if sql == relationExistsQuery {
			return [][]any{{args[0] != `"app"."a"`}}
		}

		return [][]any{{"email"}, {"note"}}
	}

	renames := []tableRename{
		{oid: 10, fromSchema: "public", fromName: "a", toSchema: "public", toName: "b",
			columns: []columnRename{{attNum: 2, from: "email", to: "note"}, {attNum: 3, from: "note", to: "email"}}},
		{oid: 11, fromSchema: "public", fromName: "b", toSchema: "app", toName: "a"},
	}

	require.NoError(t, c.renameTarget(t.Context(), nil, renames))

	assert.Equal(t, []string{
		`alter table "public"."a" rename to "dblab_cdc_renaming_10"`,
		`alter table "public"."b" rename to "dblab_cdc_renaming_11"`,
		`alter table "public"."dblab_cdc_renaming_10" rename to "b"`,
		`create schema if not exists "app"`,
		`alter table "public"."dblab_cdc_renaming_11" set schema "app"`,
		`alter table "app"."dblab_cdc_renaming_11" rename to "a"`,
		`alter table "public"."b" rename column "email" to "dblab_cdc_renaming_2"`,
		`alter table "public"."b" rename column "note" to "dblab_cdc_renaming_3"`,
		`alter table "public"."b" rename column "dblab_cdc_renaming_2" to "note"`,
		`alter table "public"."b" rename column "dblab_cdc_renaming_3" to "email"`,
	}, fake.queries[:10])
}

func TestApplyRenamesKeepsTheRulesOfTablesBelow(t *testing.T) {
	// the rule on the parent names a column only the child has.
	rule := models.MaskingRule{Table: "public.base", Column: "extra", Transform: models.TransformRedact}
	cfg := &models.MaskingConfig{Version: "1", SaltEnv: "SALT", Rules: []models.MaskingRule{rule}}
	schema := func(parent string) *models.DatabaseSchema {
		return &models.DatabaseSchema{Tables: []models.TableSchema{
			{Schema: "public", Name: parent, OID: 1, Columns: columnsAt(1, "id")},
			{Schema: "public", Name: "child", OID: 2, Columns: columnsAt(1, "id", 2, "extra"),
				InheritsFrom: []string{"public." + parent}},
		}}
	}
	pipe := renamePipeline(t, cfg, schema("base"))

	_, err := pipe.applyRenames(schema("archive"))

	require.ErrorIs(t, err, ErrRenameNotApplicable)
	assert.Contains(t, err.Error(), "public.child.extra")
}

func TestRenamesAreNotReadAcrossSourceDatabases(t *testing.T) {
	cfg := &models.MaskingConfig{Version: "1", SaltEnv: "SALT"}
	// another database can give two tables of the same names each other's oids.
	schema := func(users, orders uint32) *models.DatabaseSchema {
		return &models.DatabaseSchema{Tables: []models.TableSchema{
			{Schema: "public", Name: "users", OID: users, Columns: columnsAt(1, "id")},
			{Schema: "public", Name: "orders", OID: orders, Columns: columnsAt(1, "id")},
		}}
	}
	first := renamePipeline(t, cfg, schema(1, 2))
	first.sourceID = "system-a/16384"
	saved := first.ExportState()

	cases := []struct {
		name, sourceID string
		renames        int
	}{
		{name: "the same database", sourceID: "system-a/16384", renames: 2},
		{name: "another cluster", sourceID: "system-b/16384"},
		{name: "another database of the cluster", sourceID: "system-a/16999"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			live := schema(2, 1)
			pipe := renamePipeline(t, cfg, live)
			pipe.sourceID = tc.sourceID

			restored, err := restoreTargetState(pipe, saved, true, live)

			require.NoError(t, err)
			assert.Len(t, restored.renames.renames, tc.renames)
			assert.Equal(t, tc.sourceID, pipe.ExportState().SourceID)
		})
	}
}
