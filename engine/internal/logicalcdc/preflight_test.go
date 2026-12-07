/*
2026 © Postgres.ai
*/

package logicalcdc

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

func TestCheckPreflight_ValidationAndRedaction(t *testing.T) {
	t.Run("reports config failure when required fields are missing", func(t *testing.T) {
		report, err := CheckPreflight(context.Background(), ConsumerConfig{})
		require.NoError(t, err)
		require.NotNil(t, report)
		assert.False(t, report.OK)
		require.NotEmpty(t, report.Checks)
		assert.Equal(t, "config", report.Checks[0].Name)
		assert.Equal(t, preflightFail, report.Checks[0].Status)
	})

	t.Run("reports unreachable source and target without leaking credentials", func(t *testing.T) {
		report, err := CheckPreflight(context.Background(), ConsumerConfig{
			SourceDSN: "postgres://postgres:supersecret@127.0.0.1:1/appdb?sslmode=disable",
			TargetDSN: "postgres://postgres:othersecret@127.0.0.1:1/appdb?sslmode=disable",
			MaskingConfig: &models.MaskingConfig{
				Version:         "1",
				NewColumnPolicy: models.NewColumnPolicyFailClosed,
			},
			MaskingSalt: "unit-test-salt",
		})
		require.NoError(t, err)
		require.NotNil(t, report)
		assert.False(t, report.OK)

		for _, chk := range report.Checks {
			assert.NotContains(t, chk.Detail, "supersecret")
			assert.NotContains(t, chk.Detail, "othersecret")
		}
	})

	t.Run("redactConnErr hides password parameter", func(t *testing.T) {
		assert.Equal(t, "", redactConnErr(nil))
		assert.Equal(t, "dial failed: password=***", redactConnErr(errors.New("dial failed: password=topsecret host=db")))
	})
}

func TestGradeStoredState(t *testing.T) {
	const sourceA, sourceB = "system-a/16384", "system-b/16384"

	schemaOf := func(tbl models.TableSchema) *models.DatabaseSchema {
		return &models.DatabaseSchema{Tables: []models.TableSchema{tbl}}
	}
	recorded := func(rules []models.MaskingRule, schema *models.DatabaseSchema) PipelineStateSnapshot {
		pipe := renamePipeline(t, &models.MaskingConfig{Version: "1", SaltEnv: "SALT", Rules: rules}, schema)
		pipe.sourceID = sourceA

		return pipe.ExportState()
	}

	users := schemaOf(namedTable("users", 1, "id", 2, "email", 3, "note"))
	withSecret := schemaOf(namedTable("users", 1, "id", 2, "email", 3, "note", 4, "secret"))
	renamed := schemaOf(namedTable("accounts", 1, "id", 2, "contact", 3, "note"))
	readded := schemaOf(namedTable("users", 1, "id", 2, "email", 3, "memo", 4, "note"))
	generated := namedTable("users", 1, "id", 2, "email")
	generated.Columns = append(generated.Columns, models.ColumnSchema{AttNum: 3, Name: "full", Generated: true})
	emailRule := []models.MaskingRule{redactRule("public.users", "email")}

	plain := recorded(nil, users)
	narrow := recorded(nil, schemaOf(namedTable("users", 1, "id", 2, "email")))
	emailRuled := recorded(emailRule, users)
	held := recorded(nil, users)
	held.HeldPromotion, held.HeldColumns = true, map[string]map[string]bool{"public.users": {"secret": true}}
	held.HoldReasons = []string{"new unmapped column public.users.secret detected under fail_closed policy"}

	cases := []struct {
		name, sourceID, policy       string
		action                       startAction
		saved                        PipelineStateSnapshot
		hasSaved                     bool
		err                          error
		rules                        []models.MaskingRule
		source, target               *models.DatabaseSchema
		wantRenames, wantHolds, want string
	}{
		{name: "no stored state", sourceID: sourceA, policy: models.NewColumnPolicyFailClosed, source: users, target: users,
			wantHolds: preflightPass, want: "no stored masking state"},
		{name: "a held column no rule covers", sourceID: sourceA, saved: held, hasSaved: true, source: withSecret, target: users,
			wantRenames: preflightPass, wantHolds: preflightFail, want: "1 held column(s): public.users.secret"},
		{name: "a held column a new rule covers", sourceID: sourceA, policy: models.NewColumnPolicyFailClosed, saved: held,
			hasSaved: true, rules: []models.MaskingRule{redactRule("public.users", "secret")}, source: withSecret, target: users,
			wantRenames: preflightPass, wantHolds: preflightPass},
		{name: "a rename only the former name has a rule for", sourceID: sourceA, saved: emailRuled, hasSaved: true,
			rules: emailRule, source: renamed, target: users, wantRenames: preflightFail,
			want: "the rule of public.users.email is not on public.accounts.contact"},
		{name: "a state of another source database", sourceID: sourceB, saved: emailRuled, hasSaved: true, rules: emailRule,
			source: renamed, target: users, wantRenames: preflightPass, wantHolds: preflightPass, want: "renamed no table"},
		{name: "a column the target lacks under fail_closed", sourceID: sourceA, policy: models.NewColumnPolicyFailClosed,
			saved: plain, hasSaved: true, source: withSecret, target: users, wantRenames: preflightPass, wantHolds: preflightFail,
			want: "public.users.secret"},
		{name: "a column added under the former name of a renamed one", sourceID: sourceA,
			policy: models.NewColumnPolicyFailClosed, saved: plain, hasSaved: true, source: readded, target: users,
			wantRenames: preflightPass, wantHolds: preflightFail, want: "1 held column(s): public.users.note"},
		{name: "a live column the state does not know under fail_closed without a start action", sourceID: sourceA,
			policy: models.NewColumnPolicyFailClosed, saved: narrow, hasSaved: true, source: users, target: users,
			wantRenames: preflightPass, wantHolds: preflightWarn, want: "first row holds CDC: public.users.note"},
		{name: "a live column the state does not know before a start that streams", sourceID: sourceA,
			policy: models.NewColumnPolicyFailClosed, action: startActionResume, saved: narrow, hasSaved: true, source: users,
			target: users, wantRenames: preflightPass, wantHolds: preflightWarn, want: "first row holds CDC: public.users.note"},
		{name: "a live column the state does not know before a start that copies", sourceID: sourceA,
			policy: models.NewColumnPolicyFailClosed, action: startActionRecreateCopy, saved: narrow, hasSaved: true,
			source: users, target: users, wantRenames: preflightPass, wantHolds: preflightFail,
			want: "copy it runs (recreate_and_copy) holds at its first row of 1 table(s) or column(s) without a masking rule, " +
				"baseline entry or dynamic rule, and commits nothing; add masking rules for them: public.users.note"},
		{name: "a start that copies with every column reviewed", sourceID: sourceA, policy: models.NewColumnPolicyFailClosed,
			action: startActionCreateAndCopy, saved: plain, hasSaved: true, source: users, target: users,
			wantRenames: preflightPass, wantHolds: preflightPass, want: "without a hold"},
		{name: "a generated column the state does not know before a start that copies", sourceID: sourceA,
			policy: models.NewColumnPolicyFailClosed, action: startActionRecreateCopy, saved: narrow, hasSaved: true,
			source: schemaOf(generated), target: schemaOf(generated), wantRenames: preflightPass, wantHolds: preflightPass},
		{name: "no stored state before a start that copies", sourceID: sourceA, policy: models.NewColumnPolicyFailClosed,
			action: startActionCreateAndCopy, source: users, target: users, wantHolds: preflightPass,
			want: "no stored masking state"},
		{name: "a live column the state does not know under auto_obfuscate", sourceID: sourceA, saved: narrow, hasSaved: true,
			source: users, target: users, wantRenames: preflightPass, wantHolds: preflightPass},
		{name: "a stored state that could not be read", sourceID: sourceA, err: errors.New("load masking state: permission denied"),
			source: users, wantHolds: preflightFail, want: "permission denied"},
		{name: "a source that could not be identified", policy: models.NewColumnPolicyFailClosed, saved: plain, hasSaved: true,
			source: users, target: users, wantHolds: preflightWarn, want: "not checked"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := ConsumerConfig{MaskingSalt: "preflight-salt", MaskingConfig: &models.MaskingConfig{
				Version: "1", SaltEnv: "SALT", NewColumnPolicy: tc.policy, Rules: tc.rules}}

			grade := gradeStoredState(cfg, storedState{saved: tc.saved, hasSaved: tc.hasSaved, err: tc.err,
				sourceID: tc.sourceID, source: tc.source, target: tc.target, action: tc.action})

			assert.Equal(t, tc.wantRenames, grade.renames.Status)
			assert.Equal(t, tc.wantHolds, grade.holds.Status)
			assert.Contains(t, grade.renames.Detail+grade.holds.Detail, tc.want)

			if tc.wantRenames == preflightFail {
				assert.Contains(t, grade.renames.Detail, ErrRenameNotApplicable.Error())
			}
		})
	}
}

func TestGradeUnreviewed(t *testing.T) {
	items := []unreviewedItem{
		{table: "public.users", label: "public.users.note"},
		{table: "public.empty_audit", label: "public.empty_audit"},
	}

	t.Run("streaming warns regardless of empty tables", func(t *testing.T) {
		chk := gradeUnreviewed(items[:1], startActionResume, nil, nil)

		assert.Equal(t, preflightWarn, chk.Status)
		assert.Contains(t, chk.Detail, "first row holds CDC: public.users.note")
	})

	t.Run("copy with all empty tables warns", func(t *testing.T) {
		chk := gradeUnreviewed(items, startActionRecreateCopy,
			map[string]bool{"public.users": true, "public.empty_audit": true}, nil)

		assert.Equal(t, preflightWarn, chk.Status)
		assert.Contains(t, chk.Detail, "no rows to copy so the initial copy (recreate_and_copy) skips them")
		assert.Contains(t, chk.Detail, "public.users.note")
	})

	t.Run("copy with mixed empty and non-empty tables fails on non-empty", func(t *testing.T) {
		chk := gradeUnreviewed(items, startActionRecreateCopy,
			map[string]bool{"public.empty_audit": true}, nil)

		assert.Equal(t, preflightFail, chk.Status)
		assert.Contains(t, chk.Detail, "add masking rules for them: public.users.note")
		assert.NotContains(t, chk.Detail, "public.empty_audit")
	})

	t.Run("copy with probe error fails with query error instead of masking guidance", func(t *testing.T) {
		chk := gradeUnreviewed(items, startActionRecreateCopy,
			map[string]bool{"public.empty_audit": true},
			map[string]error{"public.users": errors.New("permission denied for table users")})

		assert.Equal(t, preflightFail, chk.Status)
		assert.Contains(t, chk.Detail, "could not check whether 1 unreviewed table(s) are empty")
		assert.Contains(t, chk.Detail, "public.users: permission denied for table users")
		assert.NotContains(t, chk.Detail, "add masking rules")
	})
}

func TestAnyRowQuery(t *testing.T) {
	testCases := []struct {
		name   string
		tables []models.TableSchema
		want   string
	}{
		{name: "one table", tables: []models.TableSchema{{Schema: "public", Name: "events_p1"}},
			want: `select exists (select 1 from only "public"."events_p1")`},
		{name: "tables in order", tables: []models.TableSchema{{Schema: "public", Name: "a"}, {Schema: "app", Name: "b"}},
			want: `select exists (select 1 from only "public"."a" union all select 1 from only "app"."b")`},
		{name: "quoted identifiers", tables: []models.TableSchema{{Schema: "My Schema", Name: `we"ird`}},
			want: `select exists (select 1 from only "My Schema"."we""ird")`},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, anyRowQuery(tc.tables))
		})
	}
}

func TestRenameTargetSchemaFindsTablesByName(t *testing.T) {
	target := &models.DatabaseSchema{Tables: []models.TableSchema{
		{Schema: "public", Name: "a", OID: 501, Columns: columnsAt(1, "id", 2, "email", 3, "note")},
		{Schema: "public", Name: "b", OID: 502, Columns: columnsAt(1, "id")},
		{Schema: "public", Name: "kept", OID: 503, Columns: columnsAt(1, "id")},
	}}
	renames := []tableRename{
		{oid: 10, fromSchema: "public", fromName: "a", toSchema: "public", toName: "b",
			columns: []columnRename{{attNum: 2, from: "email", to: "note"}, {attNum: 3, from: "note", to: "email"}}},
		{oid: 11, fromSchema: "public", fromName: "b", toSchema: "app", toName: "a"},
	}

	got := renameTargetSchema(target, renames)

	names := make([]string, 0, len(got.Tables))
	for _, tbl := range got.Tables {
		names = append(names, tbl.QualifiedName())
	}

	assert.Equal(t, []string{"public.b", "app.a", "public.kept"}, names)
	assert.Equal(t, columnsAt(1, "id", 2, "note", 3, "email"), got.Tables[0].Columns)
	assert.Equal(t, "a", target.Tables[0].Name, "the schema read from the target is left as it is")
	assert.Equal(t, "email", target.Tables[0].Columns[1].Name)
}
