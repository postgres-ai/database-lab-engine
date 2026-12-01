/*
2026 © Postgres.ai
*/

package logicalcdc

import (
	"testing"

	"github.com/jackc/pglogrepl"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/internal/masking"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

func redactRule(table, column string) models.MaskingRule {
	return models.MaskingRule{Table: table, Column: column, Transform: models.TransformRedact}
}

func excludeRule(table string) models.MaskingRule {
	return models.MaskingRule{Table: table, Transform: models.TransformExcludeTable}
}

// treeTable is a table of public with text columns that inherits from parents, the top one first named.
func treeTable(name string, columns []string, parents ...string) models.TableSchema {
	tbl := models.TableSchema{Schema: "public", Name: name, InheritsFrom: parents}
	if len(parents) > 0 {
		tbl.ParentTable = parents[0]
	}

	for _, col := range columns {
		tbl.Columns = append(tbl.Columns, models.ColumnSchema{Name: col, DataType: "text"})
	}

	return tbl
}

func partitionOf(name, root string, columns []string, parents ...string) models.TableSchema {
	tbl := treeTable(name, columns, parents...)
	tbl.IsPartition, tbl.ParentTable = true, root

	return tbl
}

func TestCheckTableHierarchy(t *testing.T) {
	columns := []string{"x"}
	schema := []models.TableSchema{
		{Schema: "public", Name: "events", IsPartitioned: true},
		partitionOf("events_leaf", "public.events", columns, "public.events"),
		treeTable("pa", columns), treeTable("pb", columns), treeTable("pc", columns, "public.pa", "public.pb"),
	}
	leaf := redactRule("public.events_leaf", "x")
	both := []models.MaskingRule{redactRule("public.pa", "x"), redactRule("public.pb", "x")}

	cases := []struct {
		name    string
		rules   []models.MaskingRule
		viaRoot bool
		want    string
	}{
		{name: "no rules", viaRoot: true},
		{name: "a rule below the root", rules: []models.MaskingRule{leaf}, viaRoot: true, want: "public.events_leaf (partition of"},
		{name: "the stream names partitions", rules: []models.MaskingRule{leaf}},
		{name: "the root is excluded", rules: []models.MaskingRule{leaf, excludeRule("public.events")}, viaRoot: true},
		{name: "a rule of the root", rules: []models.MaskingRule{redactRule("public.events", "x")}, viaRoot: true},
		{name: "rules from two parents", rules: both, want: "public.pc.x (rules on public.pa and public.pb)"},
		{name: "the child has its own", rules: append([]models.MaskingRule{redactRule("public.pc", "x")}, both...)},
		{name: "the child is excluded", rules: append([]models.MaskingRule{excludeRule("public.pc")}, both...)},
		{name: "one parent only", rules: both[:1]},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			engine, err := masking.NewEngine(&models.MaskingConfig{Version: "1", SaltEnv: "SALT", Rules: tc.rules}, "salt")
			require.NoError(t, err)
			engine.SetSchema(&models.DatabaseSchema{Tables: schema})

			err = checkTableHierarchy(engine, schema, tc.viaRoot)

			if tc.want == "" {
				require.NoError(t, err)
				return
			}

			require.ErrorIs(t, err, ErrRuleNotEnforceable)
			assert.Contains(t, err.Error(), tc.want)
			assert.True(t, isPermanentError(err))
		})
	}
}

func TestAnnouncedPartitionWithRulesStopsTheStream(t *testing.T) {
	relation := func(id uint32) pglogrepl.Message { return &pglogrepl.RelationMessage{RelationID: id} }
	insert := func(id uint32) pglogrepl.Message { return &pglogrepl.InsertMessage{RelationID: id} }

	archive := "public.archive (published as public.events)"

	cases := []struct {
		name     string
		messages []pglogrepl.Message
		want     string
		skipped  bool
	}{
		{name: "the partition of a row", messages: []pglogrepl.Message{relation(1), relation(2), insert(1)}, want: archive},
		{name: "types in between", messages: []pglogrepl.Message{relation(2), &pglogrepl.TypeMessage{}, insert(1)}, want: archive},
		{name: "a row of the table itself", messages: []pglogrepl.Message{relation(2), insert(2)}},
		{name: "a row of another table later", messages: []pglogrepl.Message{relation(2), insert(2), insert(1)}},
		{name: "a truncate of both", messages: []pglogrepl.Message{relation(2), &pglogrepl.TruncateMessage{}, insert(1)}},
		{name: "rules on the root and above it only", messages: []pglogrepl.Message{relation(1), relation(3), insert(1)}},
		{name: "a partitioned table with rules in between", messages: []pglogrepl.Message{relation(1), relation(4), insert(1)},
			want: "public.moved (above partition public.moved_leaf, published as public.events)"},
		{name: "a partitioned table with rules the partition left", messages: []pglogrepl.Message{relation(1), relation(5), insert(1)},
			want: "public.detached (above partition public.detached_leaf, published as public.events)"},
		{name: "a dropped partition", messages: []pglogrepl.Message{relation(1), relation(6), insert(1)}, skipped: true},
		{name: "a dropped partition of an excluded root", messages: []pglogrepl.Message{relation(7), relation(6), insert(7)}},
	}

	cfg := &models.MaskingConfig{Version: "1", SaltEnv: "SALT", Rules: []models.MaskingRule{redactRule("public.archive", "x"),
		redactRule("public.moved", "x"), redactRule("public.detached", "x"), redactRule("public.events", "x"),
		redactRule("public.outer", "x"), excludeRule("public.hidden")}}
	engine, err := masking.NewEngine(cfg, "salt")
	require.NoError(t, err)
	engine.SetSchema(&models.DatabaseSchema{Tables: []models.TableSchema{
		partitionOf("events", "public.outer", nil, "public.outer"),
		partitionOf("events_low", "public.outer", nil, "public.events"),
		partitionOf("moved", "public.outer", nil, "public.events"),
		partitionOf("moved_leaf", "public.outer", nil, "public.moved"),
		partitionOf("detached_leaf", "public.detached", nil, "public.detached"),
	}})

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := &Consumer{engine: engine, relations: map[uint32]*relationInfo{
				1: {QualifiedName: "public.events"}, 2: {QualifiedName: "public.archive"}, 3: {QualifiedName: "public.events_low"},
				4: {QualifiedName: "public.moved_leaf"}, 5: {QualifiedName: "public.detached_leaf"},
				6: {QualifiedName: "public.gone", Stale: true}, 7: {QualifiedName: "public.hidden"},
			}}

			var (
				skipped *relationInfo
				last    error
			)

			for _, msg := range tc.messages {
				skipped, last = c.checkAnnouncedPartition(msg)
			}

			if tc.want == "" {
				require.NoError(t, last)
				assert.Equal(t, tc.skipped, skipped != nil)
				return
			}

			require.ErrorIs(t, last, ErrRuleNotEnforceable)
			assert.Contains(t, last.Error(), tc.want)
		})
	}
}

// legacyTree is a live inheritance tree and the state the previous key scheme kept for it: one
// merged entry under the top table.
func legacyTree() (*models.DatabaseSchema, PipelineStateSnapshot) {
	live := &models.DatabaseSchema{Tables: []models.TableSchema{
		treeTable("people", []string{"id", "email", "nickname"}),
		treeTable("staff", []string{"id", "email", "nickname", "dept"}, "public.people"),
		treeTable("admins", []string{"id", "email", "nickname", "dept", "level"}, "public.staff"),
		treeTable("visitors", []string{"id", "email", "nickname", "badge", "note"}, "public.people"),
	}}
	live.Tables[2].ParentTable = "public.people"

	rule := func(column string) models.MaskingRule {
		return models.MaskingRule{Table: "public.people", Column: column, Transform: models.TransformSaltedHash}
	}

	return live, PipelineStateSnapshot{
		BaselineColumns: map[string]map[string]bool{
			"public.people": {"id": true, "email": true, "dept": true, "badge": true, "level": true}},
		DynamicRules: map[string]map[string]models.MaskingRule{"public.people": {"nickname": rule("nickname"), "note": rule("note")}},
	}
}

func restoredPipeline(t *testing.T, policy string, live *models.DatabaseSchema, saved PipelineStateSnapshot) *Pipeline {
	t.Helper()

	cfg := &models.MaskingConfig{Version: "1", SaltEnv: "SALT", NewColumnPolicy: policy}
	engine, err := masking.NewEngine(cfg, "legacy-salt")
	require.NoError(t, err)
	pipe, err := NewPipeline(cfg, engine, live, nil, DDLCaptureModeEventTrigger)
	require.NoError(t, err)
	restoreState(t, pipe, saved, true, live)

	return pipe
}

func TestStateOfAnInheritanceTreeIsSplitByTable(t *testing.T) {
	row := map[string]any{"id": "1", "email": "a@x", "nickname": "nick", "dept": "raw-dept", "level": "raw-level"}

	t.Run("every child gets its own entries", func(t *testing.T) {
		live, saved := legacyTree()
		snap := restoredPipeline(t, "", live, saved).ExportState()

		inherited := map[string]bool{"id": true, "email": true}
		assert.Equal(t, map[string]map[string]bool{"public.people": inherited, "public.staff": inherited,
			"public.admins": inherited, "public.visitors": inherited}, snap.BaselineColumns)
		assert.Equal(t, saved.DynamicRules["public.people"]["nickname"], snap.DynamicRules["public.admins"]["nickname"])
		assert.Equal(t, saved.DynamicRules["public.people"]["note"], snap.DynamicRules["public.visitors"]["note"])
		assert.NotContains(t, snap.DynamicRules["public.people"], "note", "the table has no such column")
		assert.True(t, snap.PerTableInheritance)
		assert.Len(t, saved.BaselineColumns, 1, "the stored snapshot is not changed")

		again := restoredPipeline(t, "", live, snap).ExportState()
		assert.Equal(t, snap.BaselineColumns, again.BaselineColumns)
		assert.Equal(t, snap.DynamicRules, again.DynamicRules)
	})

	t.Run("columns of the child are never raw", func(t *testing.T) {
		live, saved := legacyTree()
		res, err := restoredPipeline(t, "", live, saved).ProcessCDCEvent(CDCEvent{Operation: OpInsert, Table: "public.admins",
			NewRow: row})

		require.NoError(t, err)
		assert.Equal(t, "1", res.MaskedNewRow["id"])
		assert.NotEqual(t, "nick", res.MaskedNewRow["nickname"])
		assert.NotEqual(t, "raw-dept", res.MaskedNewRow["dept"])
		assert.NotEqual(t, "raw-level", res.MaskedNewRow["level"])
	})

	t.Run("fail_closed holds them", func(t *testing.T) {
		live, saved := legacyTree()
		pipe := restoredPipeline(t, models.NewColumnPolicyFailClosed, live, saved)

		_, err := pipe.ProcessCDCEvent(CDCEvent{Operation: OpInsert, Table: "public.admins", NewRow: row})

		require.ErrorIs(t, err, ErrSnapshotPromotionHeld)
		assert.Equal(t, map[string]bool{"dept": true, "level": true}, pipe.ExportState().HeldColumns["public.admins"])
	})

	t.Run("a hold reaches every child that has the column", func(t *testing.T) {
		live, saved := legacyTree()
		saved.HeldPromotion = true
		saved.HeldColumns = map[string]map[string]bool{"public.people": {"level": true}}

		snap := restoredPipeline(t, models.NewColumnPolicyFailClosed, live, saved).ExportState()

		assert.True(t, snap.HeldPromotion)
		assert.Equal(t, map[string]map[string]bool{"public.admins": {"level": true}}, snap.HeldColumns)
		assert.NotContains(t, snap.BaselineColumns["public.admins"], "level")
	})

	t.Run("a state that is already per table is left alone", func(t *testing.T) {
		live, saved := legacyTree()
		saved.PerTableInheritance = true

		snap := restoredPipeline(t, "", live, saved).ExportState()

		assert.NotContains(t, snap.BaselineColumns, "public.admins")
	})
}

func TestAChildThatLeavesARuledParentIsNew(t *testing.T) {
	below := &models.DatabaseSchema{Tables: []models.TableSchema{
		treeTable("base", []string{"secret"}), treeTable("child", []string{"secret"}, "public.base"),
	}}
	alone := &models.DatabaseSchema{Tables: []models.TableSchema{
		treeTable("base", []string{"secret"}), treeTable("child", []string{"secret"}),
	}}
	ruled := []models.MaskingRule{redactRule("public.base", "secret")}

	cases := []struct {
		name  string
		rules []models.MaskingRule
		raw   bool
	}{
		{name: "the parent had a rule", rules: ruled},
		{name: "the parent was excluded", rules: []models.MaskingRule{excludeRule("public.base")}},
		{name: "the parent had none", raw: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &models.MaskingConfig{Version: "1", SaltEnv: "SALT", Rules: tc.rules}
			engine, err := masking.NewEngine(cfg, "salt")
			require.NoError(t, err)
			pipe, err := NewPipeline(cfg, engine, below, nil, DDLCaptureModeEventTrigger)
			require.NoError(t, err)

			_, _, err = pipe.HandleSchemaSnapshot(alone)
			require.NoError(t, err)
			res, err := pipe.ProcessCDCEvent(CDCEvent{Operation: OpInsert, Table: "public.child",
				NewRow: map[string]any{"secret": "raw-secret"}})

			require.NoError(t, err)
			assert.Equal(t, tc.raw, res.MaskedNewRow["secret"] == "raw-secret")
		})
	}
}
