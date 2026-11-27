/*
2026 © Postgres.ai
*/

package upgrade

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

type fakeRunner struct {
	calls  []string
	failOn string
}

func (f *fakeRunner) Run(_ context.Context, name string, args ...string) (string, error) {
	call := name + " " + strings.Join(args, " ")
	f.calls = append(f.calls, call)

	if f.failOn != "" && strings.Contains(call, f.failOn) {
		return "boom", errors.New("exit status 1")
	}

	return "ok", nil
}

type fakePG struct {
	execs      []string
	execErrs   map[string]error
	queries    map[string][][]string
	queryCalls []string
}

func (f *fakePG) Exec(_ context.Context, sql string, args ...any) error {
	f.execs = append(f.execs, strings.TrimSpace(sql+" "+fmt.Sprint(args...)))

	for needle, err := range f.execErrs {
		if strings.Contains(sql+" "+fmt.Sprint(args...), needle) {
			return err
		}
	}

	return nil
}

func (f *fakePG) QueryStrings(_ context.Context, sql string, _ ...any) ([][]string, error) {
	f.queryCalls = append(f.queryCalls, sql)

	for needle, rows := range f.queries {
		if strings.Contains(sql, needle) {
			return rows, nil
		}
	}

	return nil, fmt.Errorf("unexpected query %q", sql)
}

func req(source, target int, strategy models.UpgradeStrategy, exts ...string) models.SkipReleaseUpgradeRequest {
	return models.SkipReleaseUpgradeRequest{CloneID: "c1", SourcePGMajor: source, TargetPGMajor: target, Strategy: strategy, Extensions: exts}
}

func TestUpgradePreflight_MultiMajorJumps(t *testing.T) {
	tests := []struct {
		name     string
		req      models.SkipReleaseUpgradeRequest
		ready    bool
		strategy models.UpgradeStrategy
		blocker  string
		warning  string
	}{
		{name: "pg14 to pg18 auto picks pg_upgrade", req: req(14, 18, models.UpgradeStrategyAuto, "pg_stat_statements"), ready: true,
			strategy: models.UpgradeStrategyPGUpgrade},
		{name: "pg14 to pg19 auto falls back to logical", req: req(14, 19, models.UpgradeStrategyAuto), ready: true,
			strategy: models.UpgradeStrategyLogical, warning: "falling back to dump/restore"},
		{name: "pg14 to pg19 explicit pg_upgrade is blocked", req: req(14, 19, models.UpgradeStrategyPGUpgrade),
			strategy: models.UpgradeStrategyPGUpgrade, blocker: "at most 4 preceding majors"},
		{name: "pg14 to pg19 logical is ready", req: req(14, 19, models.UpgradeStrategyLogical), ready: true, strategy: models.UpgradeStrategyLogical},
		{name: "downgrade", req: req(17, 16, models.UpgradeStrategyAuto), blocker: "must be greater than", strategy: models.UpgradeStrategyPGUpgrade},
		{name: "unknown future major", req: req(17, 20, models.UpgradeStrategyLogical), blocker: "newest major the engine knows",
			strategy: models.UpgradeStrategyLogical},
		{name: "source too old", req: req(9, 13, models.UpgradeStrategyAuto), blocker: "oldest supported source", strategy: models.UpgradeStrategyPGUpgrade},
		{name: "unknown strategy", req: req(14, 18, "magic"), blocker: "unknown strategy", strategy: "magic"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := Preflight(PreflightInput{Request: tt.req})

			assert.Equal(t, tt.ready, res.Ready, res.Blockers)
			assert.Equal(t, tt.strategy, res.Strategy)

			if tt.blocker != "" {
				assert.Contains(t, strings.Join(res.Blockers, "\n"), tt.blocker)
			}

			if tt.warning != "" {
				assert.Contains(t, strings.Join(res.Warnings, "\n"), tt.warning)
			}
		})
	}
}

func TestUpgradePreflight_ExtensionBlockers(t *testing.T) {
	tests := []struct {
		name       string
		req        models.SkipReleaseUpgradeRequest
		ready      bool
		blocker    string
		warning    string
		strategy   models.UpgradeStrategy
		compatible map[string]bool
	}{
		{name: "adminpack is gone in pg17", req: req(14, 18, models.UpgradeStrategyAuto, "adminpack", "pg_trgm"), blocker: `"adminpack"`,
			strategy: models.UpgradeStrategyPGUpgrade, compatible: map[string]bool{"adminpack": false, "pg_trgm": true}},
		{name: "plpython2u is gone in pg15", req: req(14, 15, models.UpgradeStrategyAuto, "plpython2u"), blocker: "Python 2",
			strategy: models.UpgradeStrategyPGUpgrade, compatible: map[string]bool{"plpython2u": false}},
		{name: "postgis has no pg19 build", req: req(14, 19, models.UpgradeStrategyLogical, "postgis"), blocker: "no build is known for PostgreSQL 19",
			strategy: models.UpgradeStrategyLogical, compatible: map[string]bool{"postgis": false}},
		{name: "postgis upgrades to pg18", req: req(14, 18, models.UpgradeStrategyAuto, "PostGIS", "postgis"), ready: true,
			strategy: models.UpgradeStrategyPGUpgrade, compatible: map[string]bool{"postgis": true}},
		{name: "unknown extension is a warning", req: req(14, 18, models.UpgradeStrategyAuto, "my_ext"), ready: true, warning: `"my_ext"`,
			strategy: models.UpgradeStrategyPGUpgrade, compatible: map[string]bool{"my_ext": true}},
		{name: "extension without pg_upgrade support forces logical", req: req(13, 15, models.UpgradeStrategyAuto, "zombodb"), ready: true,
			strategy: models.UpgradeStrategyLogical, compatible: map[string]bool{"zombodb": true}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := Preflight(PreflightInput{Request: tt.req})

			assert.Equal(t, tt.ready, res.Ready, res.Blockers)
			assert.Equal(t, tt.strategy, res.Strategy)
			require.Len(t, res.ExtensionChecks, len(tt.compatible))

			for _, c := range res.ExtensionChecks {
				assert.Equal(t, tt.compatible[c.Name], c.Compatible, c.Name)
			}

			if tt.blocker != "" {
				assert.Contains(t, strings.Join(res.Blockers, "\n"), tt.blocker)
			}

			if tt.warning != "" {
				assert.Contains(t, strings.Join(res.Warnings, "\n"), tt.warning)
			}
		})
	}
}

func TestUpgradePreflight_Glibc(t *testing.T) {
	tests := []struct {
		name    string
		source  string
		target  string
		changed bool
	}{
		{name: "same version", source: "2.36", target: "glibc236", changed: false},
		{name: "bump", source: "2.31", target: "2.36", changed: true},
		{name: "unknown on one side", source: "2.31", target: "", changed: true},
		{name: "unknown on both sides", source: "", target: "", changed: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := req(14, 18, models.UpgradeStrategyAuto)
			r.SourceGlibc, r.TargetGlibc = tt.source, tt.target

			res := Preflight(PreflightInput{Request: r})
			assert.Equal(t, tt.changed, res.GlibcChanged)
			assert.Equal(t, tt.changed, strings.Contains(strings.Join(res.Warnings, "\n"), "enable runVerification"))
		})
	}
}

func TestUpgradePreflight_Isolation(t *testing.T) {
	clone := CloneRef{ID: "c1", Branch: "dev", Dataset: "dblab_pool/branch/dev/c1/r0"}
	tests := []struct {
		name    string
		in      IsolationInput
		blocker string
	}{
		{name: "isolated clone", in: IsolationInput{PoolDataset: "dblab_pool", SnapshotID: "dblab_pool@snap1", Clone: clone,
			Siblings: []CloneRef{clone, {ID: "c2", Branch: "main", Dataset: "dblab_pool/branch/main/c2/r0"}}}},
		{name: "clone is the pool", in: IsolationInput{PoolDataset: "dblab_pool", Clone: CloneRef{ID: "c1", Dataset: "dblab_pool"}}, blocker: "is the pool itself"},
		{name: "unknown dataset", in: IsolationInput{PoolDataset: "dblab_pool", Clone: CloneRef{ID: "c1"}}, blocker: "dataset is unknown"},
		{name: "outside pool", in: IsolationInput{PoolDataset: "dblab_pool", Clone: CloneRef{ID: "c1", Dataset: "other/c1"}}, blocker: "outside pool"},
		{name: "sibling shares dataset", in: IsolationInput{PoolDataset: "dblab_pool", Clone: clone,
			Siblings: []CloneRef{{ID: "c3", Branch: "dev", Dataset: "dblab_pool/branch/dev/c1/r0"}}}, blocker: `clone "c3" on branch "dev"`},
		{name: "snapshot of the clone itself", in: IsolationInput{PoolDataset: "dblab_pool", SnapshotID: "dblab_pool/branch/dev/c1/r0@s", Clone: clone},
			blocker: "siblings would see the conversion"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := tt.in
			res := Preflight(PreflightInput{Request: req(14, 18, models.UpgradeStrategyAuto), Isolation: &in})

			if tt.blocker == "" {
				assert.True(t, res.Ready, res.Blockers)
				return
			}

			assert.False(t, res.Ready)
			assert.Contains(t, strings.Join(res.Blockers, "\n"), tt.blocker)
		})
	}
}

func testLayout() CloneLayout {
	return CloneLayout{CloneDir: "/var/lib/dblab/clones/c1", DataDir: "/var/lib/dblab/clones/c1/data",
		NewDataDir: "/var/lib/dblab/clones/c1/data_new", DumpDir: "/var/lib/dblab/clones/c1/upgrade/dump",
		BinDirPattern: "/usr/lib/postgresql/%d/bin", SocketDir: "/var/lib/dblab/clones/c1/socket", Port: 6000, NewPort: 6001,
		Username: "postgres", Database: "app", Jobs: 8, Encoding: "UTF8", LCCollate: "en_US.UTF-8", LCCtype: "en_US.UTF-8"}
}

func TestSkipRelease_PlanPGUpgrade(t *testing.T) {
	o := &Orchestrator{}
	plan, err := o.Plan(req(14, 18, models.UpgradeStrategyAuto, "pg_stat_statements"), testLayout(), nil)
	require.NoError(t, err)

	names := make([]string, 0, len(plan.Steps))
	for _, s := range plan.Steps {
		names = append(names, s.Name)
	}

	assert.Equal(t, []string{"initdb target cluster", "pg_upgrade check", "pg_upgrade link", "start target cluster",
		"update extension pg_stat_statements", "analyze"}, names)

	upgradeArgs := strings.Join(plan.Steps[2].Args, " ")
	assert.Equal(t, "/usr/lib/postgresql/18/bin/pg_upgrade", plan.Steps[2].Command)
	assert.Contains(t, upgradeArgs, "--old-bindir /usr/lib/postgresql/14/bin --new-bindir /usr/lib/postgresql/18/bin")
	assert.Contains(t, upgradeArgs, "--link")
	assert.Contains(t, strings.Join(plan.Steps[1].Args, " "), "--check")
	assert.Contains(t, strings.Join(plan.Steps[5].Args, " "), "--missing-stats-only")
	assert.Equal(t, []string{"--pgdata", "/var/lib/dblab/clones/c1/data_new", "--username", "postgres", "--encoding", "UTF8",
		"--lc-collate", "en_US.UTF-8", "--lc-ctype", "en_US.UTF-8", "--no-data-checksums"}, plan.Steps[0].Args)
}

func TestSkipRelease_InitdbChecksums(t *testing.T) {
	l := testLayout()
	l.DataChecksums = true

	plan, err := (&Orchestrator{}).Plan(req(14, 17, models.UpgradeStrategyPGUpgrade), l, nil)
	require.NoError(t, err)
	assert.Contains(t, plan.Steps[0].Args, "--data-checksums")

	plan, err = (&Orchestrator{}).Plan(req(14, 17, models.UpgradeStrategyPGUpgrade), testLayout(), nil)
	require.NoError(t, err)
	assert.NotContains(t, plan.Steps[0].Args, "--data-checksums")
	assert.NotContains(t, plan.Steps[0].Args, "--no-data-checksums")
}

func TestSkipRelease_PlanCloneModeAndOldTarget(t *testing.T) {
	r := req(14, 17, models.UpgradeStrategyPGUpgrade)
	r.TransferMode = models.TransferModeClone

	plan, err := (&Orchestrator{}).Plan(r, testLayout(), nil)
	require.NoError(t, err)
	assert.Equal(t, "pg_upgrade clone", plan.Steps[2].Name)
	assert.Contains(t, plan.Steps[2].Args, "--clone")
	assert.NotContains(t, plan.Steps[len(plan.Steps)-1].Args, "--missing-stats-only")
}

func TestSkipRelease_PlanLogicalForPG19(t *testing.T) {
	plan, err := (&Orchestrator{}).Plan(req(14, 19, models.UpgradeStrategyAuto), testLayout(), nil)
	require.NoError(t, err)
	assert.Equal(t, models.UpgradeStrategyLogical, plan.Preflight.Strategy)

	var cmds []string
	for _, s := range plan.Steps {
		cmds = append(cmds, s.Command)
	}

	assert.Contains(t, cmds, "/usr/lib/postgresql/19/bin/pg_dump")
	assert.Contains(t, cmds, "/usr/lib/postgresql/19/bin/pg_restore")
	assert.Contains(t, strings.Join(plan.Steps[len(plan.Steps)-1].Args, " "), "--port 6001")
}

func TestSkipRelease_PlanRejectsBadLayoutAndBlockers(t *testing.T) {
	escape := testLayout()
	escape.NewDataDir = "/var/lib/dblab/clones/c1/../c2/data"

	_, err := (&Orchestrator{}).Plan(req(14, 18, models.UpgradeStrategyAuto), escape, nil)
	require.ErrorContains(t, err, "outside the clone directory")

	badPattern := testLayout()
	badPattern.BinDirPattern = "/usr/lib/postgresql/bin"

	_, err = (&Orchestrator{}).Plan(req(14, 18, models.UpgradeStrategyAuto), badPattern, nil)
	require.ErrorContains(t, err, "exactly one %d")

	plan, err := (&Orchestrator{}).Plan(req(14, 18, models.UpgradeStrategyAuto, "adminpack"), testLayout(), nil)
	require.ErrorIs(t, err, ErrNotReady)
	assert.Empty(t, plan.Steps)
}

func TestSkipRelease_RunExecutesInOrderAndVerifies(t *testing.T) {
	runner := &fakeRunner{}
	o := &Orchestrator{Runner: runner}
	r := req(14, 18, models.UpgradeStrategyPGUpgrade)
	r.RunVerification = true

	verified := false
	res, err := o.Run(context.Background(), r, testLayout(), nil, func(context.Context) (*models.UpgradeVerificationReport, error) {
		verified = true
		return &models.UpgradeVerificationReport{CloneID: "c1"}, nil
	})
	require.NoError(t, err)
	assert.True(t, res.Succeeded)
	assert.True(t, verified)
	require.NotNil(t, res.Verification)
	assert.Len(t, runner.calls, len(res.Plan.Steps))
	assert.True(t, strings.HasPrefix(runner.calls[0], "/usr/lib/postgresql/18/bin/initdb"))
}

func TestSkipRelease_RunStopsAtFirstFailure(t *testing.T) {
	runner := &fakeRunner{failOn: "--check"}
	res, err := (&Orchestrator{Runner: runner}).Run(context.Background(), req(14, 18, models.UpgradeStrategyPGUpgrade), testLayout(), nil, nil)

	require.ErrorContains(t, err, `step "pg_upgrade check" failed`)
	assert.False(t, res.Succeeded)
	assert.Len(t, runner.calls, 2)
	require.Len(t, res.Executed, 2)
	assert.Equal(t, "exit status 1", res.Executed[1].Error)
}

func TestSkipRelease_RunRequiresRunner(t *testing.T) {
	_, err := (&Orchestrator{}).Run(context.Background(), req(14, 18, models.UpgradeStrategyAuto), testLayout(), nil, nil)
	require.ErrorContains(t, err, "no command runner")
}

func indexRows() [][]string {
	return [][]string{{"16401", "public", "orders", "orders_pkey"}, {"16405", "public", "orders", "orders_created_at_idx"}}
}

func fixedClock() func() time.Time {
	start := time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC)
	n := 0

	return func() time.Time {
		n++
		return start.Add(time.Duration(n-1) * 250 * time.Millisecond)
	}
}

func TestAmcheck_GlibcChangeTriggersReindexFirst(t *testing.T) {
	db := &fakePG{queries: map[string][][]string{"pg_am": indexRows()}}
	v := &Verifier{Now: fixedClock()}

	res, err := v.Amcheck(context.Background(), db, VerifyInput{Database: "app", GlibcChanged: true})
	require.NoError(t, err)

	assert.True(t, res.ReindexExecuted)
	assert.Equal(t, 2, res.IndexesChecked)
	assert.Empty(t, res.CorruptedIndexes)
	assert.Equal(t, int64(250), res.DurationMs)
	assert.Equal(t, []string{
		`reindex database concurrently "app"`,
		`reindex system "app"`,
		"create extension if not exists amcheck",
		"select bt_index_check($1::oid::regclass, true) 16401",
		"select bt_index_check($1::oid::regclass, true) 16405",
	}, db.execs)
}

func TestAmcheck_NoGlibcChangeSkipsReindexAndCollectsCorruption(t *testing.T) {
	db := &fakePG{
		queries:  map[string][][]string{"pg_am": indexRows()},
		execErrs: map[string]error{"16405": errors.New(`item order invariant violated for index "orders_created_at_idx"`)},
	}

	res, err := (&Verifier{}).Amcheck(context.Background(), db, VerifyInput{Database: "app", ParentCheck: true})
	require.NoError(t, err)

	assert.False(t, res.ReindexExecuted)
	assert.NotContains(t, strings.Join(db.execs, "\n"), "reindex")
	assert.Contains(t, strings.Join(db.execs, "\n"), "bt_index_parent_check")
	require.Len(t, res.CorruptedIndexes, 1)
	assert.Equal(t, models.AmcheckFinding{Schema: "public", Table: "orders", Index: "orders_created_at_idx",
		Error: `item order invariant violated for index "orders_created_at_idx"`}, res.CorruptedIndexes[0])
}

func TestAmcheck_ReindexFailureIsAnError(t *testing.T) {
	db := &fakePG{execErrs: map[string]error{"reindex database": errors.New("deadlock detected")}}

	_, err := (&Verifier{}).Amcheck(context.Background(), db, VerifyInput{Database: "app", GlibcChanged: true})
	require.ErrorContains(t, err, "failed to reindex database concurrently")
}

func TestAmcheck_ExcludesPartitionedIndexShells(t *testing.T) {
	db := &fakePG{queries: map[string][][]string{"pg_am": indexRows()}}

	_, err := (&Verifier{}).Amcheck(context.Background(), db, VerifyInput{Database: "app"})
	require.NoError(t, err)
	require.Len(t, db.queryCalls, 1)
	assert.Contains(t, db.queryCalls[0], "c.relkind = 'i'")
	assert.Contains(t, listBTreeIndexesSQL, "c.relkind = 'i'")
}

func TestPgxExecutor_UsesExtendedProtocol(t *testing.T) {
	args := extended([]any{"42", "abc"})
	require.Len(t, args, 3)

	mode, ok := args[0].(pgx.QueryExecMode)
	require.True(t, ok)
	assert.Equal(t, pgx.QueryExecModeExec, mode)
	assert.NotEqual(t, pgx.QueryExecModeSimpleProtocol, mode)
	assert.Equal(t, []any{"42", "abc"}, args[1:])
}

const indexScanPlan = `[{"Plan": {"Node Type": "Index Scan", "Relation Name": "orders", "Alias": "orders", "Index Name": "orders_pkey",
 "Total Cost": 8.44, "Actual Total Time": 0.04, "Actual Loops": 1, "Shared Hit Blocks": 4, "Shared Read Blocks": 0},
 "Planning Time": 0.1, "Execution Time": 0.05}]`

const seqScanPlan = `[{"Plan": {"Node Type": "Seq Scan", "Relation Name": "orders", "Alias": "orders",
 "Total Cost": 18334.0, "Actual Total Time": 95.2, "Actual Loops": 1, "Shared Hit Blocks": 512, "Shared Read Blocks": 7822},
 "Planning Time": 0.1, "Execution Time": 95.3}]`

func plan(nodeType string, timeMs float64, hit int64) string {
	return fmt.Sprintf(`[{"Plan": {"Node Type": %q, "Relation Name": "orders", "Alias": "orders", "Total Cost": 10,
 "Shared Hit Blocks": %d}, "Execution Time": %f}]`, nodeType, hit, timeMs)
}

func TestPlanRegression_ComparePairs(t *testing.T) {
	tests := []struct {
		name     string
		before   string
		after    string
		severity models.RegressionSeverity
		flipped  bool
		summary  string
	}{
		{name: "index scan to seq scan is major", before: indexScanPlan, after: seqScanPlan, severity: models.RegressionMajor, flipped: true,
			summary: "orders: Index Scan using orders_pkey -> Seq Scan"},
		{name: "same plan same time", before: indexScanPlan, after: indexScanPlan, severity: models.RegressionNone, summary: "no change"},
		{name: "seq scan to index scan is improved", before: seqScanPlan, after: indexScanPlan, severity: models.RegressionImproved, flipped: true},
		{name: "same plan 1.5x slower is minor", before: plan("Index Scan", 10, 4), after: plan("Index Scan", 15, 4),
			severity: models.RegressionMinor, summary: "time 10.000ms -> 15.000ms"},
		{name: "same plan 3x slower is major", before: plan("Index Scan", 10, 4), after: plan("Index Scan", 30, 4),
			severity: models.RegressionMajor},
		{name: "tiny absolute slowdown is noise", before: plan("Index Scan", 0.01, 4), after: plan("Index Scan", 0.05, 4),
			severity: models.RegressionNone},
		{name: "buffer blowup is major", before: plan("Index Scan", 10, 200), after: plan("Index Scan", 10, 900),
			severity: models.RegressionMajor, summary: "buffers 200 -> 900"},
		{name: "shape change without slowdown is minor", before: plan("Index Scan", 10, 4), after: plan("Index Only Scan", 10, 4),
			severity: models.RegressionMinor, flipped: true, summary: "plan shape"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before, err := ParseExplain([]byte(tt.before))
			require.NoError(t, err)
			after, err := ParseExplain([]byte(tt.after))
			require.NoError(t, err)

			cmp := ComparePlanPair(models.QueryPlanComparison{QueryID: "q1"}, before, after, DefaultThresholds)
			assert.Equal(t, tt.severity, cmp.RegressionSeverity, cmp.DiffSummary)
			assert.Equal(t, tt.flipped, cmp.PlanFlipped)

			if tt.summary != "" {
				assert.Contains(t, cmp.DiffSummary, tt.summary)
			}
		})
	}
}

func TestPlanRegression_NestedFlipDetected(t *testing.T) {
	before := `[{"Plan": {"Node Type": "Nested Loop", "Total Cost": 20, "Plans": [
 {"Node Type": "Index Scan", "Relation Name": "users", "Alias": "u", "Index Name": "users_pkey"},
 {"Node Type": "Bitmap Heap Scan", "Relation Name": "orders", "Alias": "o", "Plans": [{"Node Type": "Bitmap Index Scan", "Index Name": "o_uid"}]}]},
 "Execution Time": 2}]`
	after := `[{"Plan": {"Node Type": "Hash Join", "Total Cost": 900, "Plans": [
 {"Node Type": "Index Scan", "Relation Name": "users", "Alias": "u", "Index Name": "users_pkey"},
 {"Node Type": "Hash", "Plans": [{"Node Type": "Seq Scan", "Relation Name": "orders", "Alias": "o"}]}]},
 "Execution Time": 2.5}]`

	b, err := ParseExplain([]byte(before))
	require.NoError(t, err)
	a, err := ParseExplain([]byte(after))
	require.NoError(t, err)

	cmp := ComparePlanPair(models.QueryPlanComparison{}, b, a, DefaultThresholds)
	assert.Equal(t, models.RegressionMajor, cmp.RegressionSeverity)
	assert.Equal(t, "o: Bitmap Heap Scan -> Seq Scan", cmp.DiffSummary)
}

func TestPlanRegression_ParseExplainErrors(t *testing.T) {
	_, err := ParseExplain([]byte("not json"))
	require.ErrorContains(t, err, "failed to parse")

	_, err = ParseExplain([]byte("[]"))
	require.ErrorContains(t, err, "no plan")
}

func TestPlanRegression_ValidateQuery(t *testing.T) {
	tests := []struct {
		query   string
		wantErr string
	}{
		{query: "select * from orders where id = $1;"},
		{query: "with x as (select 1) select * from x"},
		{query: "  (select 1)"},
		{query: "select ';' as s, $tag$ ; $tag$ as d -- ; comment\n"},
		{query: `select "a;b" from t /* ; */`},
		{query: `select E'it\'s;ok', e'a''b;c', $$x;y$$, $t1$z;w$t1$ from t`},
		{query: `select /* outer /* inner ; */ still comment */ 1`},
		{query: `select E'\''; commit; delete from users;`, wantErr: "single statement"},
		{query: `select E'\\'; commit; delete from users;`, wantErr: "single statement"},
		{query: `select e'\\\''; commit; delete from users;`, wantErr: "single statement"},
		{query: `select a$b$; commit; delete from users; $b$`, wantErr: "unterminated dollar-quoted"},
		{query: `select a$b$; commit; delete from users; $b$x$b$`, wantErr: "single statement"},
		{query: `select a$$; commit; delete from users; $$`, wantErr: "unterminated dollar-quoted"},
		{query: `select a$$; commit; delete from users; $$x$$`, wantErr: "single statement"},
		{query: `select $tag$ unterminated; commit; delete from users;`, wantErr: "unterminated dollar-quoted"},
		{query: `select E'unterminated\`, wantErr: "unterminated escape"},
		{query: `select 'unterminated`, wantErr: "unterminated quoted"},
		{query: `select /* outer /* inner */ 1`, wantErr: "unterminated block comment"},
		{query: "select 1;;", wantErr: "single statement"},
		{query: "select 1; drop table orders", wantErr: "single statement"},
		{query: "selectivity from orders", wantErr: "must be a select"},
		{query: "delete from orders", wantErr: "must be a select"},
		{query: " ; ", wantErr: "empty"},
	}

	for _, tt := range tests {
		t.Run(tt.query, func(t *testing.T) {
			err := ValidateQuery(tt.query)
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}

			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestPlanRegression_VerifyEmitsExitCode4(t *testing.T) {
	baseline := &fakePG{queries: map[string][][]string{"explain": {{indexScanPlan}}}}
	upgraded := &fakePG{queries: map[string][][]string{"explain": {{seqScanPlan}}, "pg_am": indexRows()}}

	report, err := (&Verifier{}).Verify(context.Background(), VerifyInput{CloneID: "c1", BaselineCloneID: "c0", Database: "app",
		SourceVersion: 14, TargetVersion: 18, GlibcChanged: true,
		Queries: []RepresentativeQuery{{QueryID: "q1", Query: "select * from orders where id = $1", Params: []string{"42"}}}},
		upgraded, baseline)
	require.NoError(t, err)

	assert.Equal(t, ExitCodeRegression, report.ExitCode)
	assert.True(t, report.HasRegressions)
	require.NotNil(t, report.Amcheck)
	assert.True(t, report.Amcheck.ReindexExecuted)
	require.Len(t, report.PlanRegressions, 1)
	assert.True(t, report.PlanRegressions[0].PlanFlipped)
	assert.Equal(t, []string{"42"}, report.PlanRegressions[0].Params)
	assert.Equal(t, []string{"begin transaction read only", "rollback"}, baseline.execs)
}

func TestPlanRegression_VerifyCleanIsExitCode0(t *testing.T) {
	baseline := &fakePG{queries: map[string][][]string{"explain": {{indexScanPlan}}}}
	upgraded := &fakePG{queries: map[string][][]string{"explain": {{indexScanPlan}}, "pg_am": indexRows()}}

	report, err := (&Verifier{}).Verify(context.Background(), VerifyInput{CloneID: "c1", Database: "app",
		Queries: []RepresentativeQuery{{QueryID: "q1", Query: "select 1"}, {QueryID: "bad", Query: "update orders set x = 1"}}},
		upgraded, baseline)
	require.NoError(t, err)

	require.Len(t, report.PlanRegressions, 2)
	assert.Equal(t, models.RegressionNone, report.PlanRegressions[0].RegressionSeverity)
	assert.Equal(t, models.RegressionMajor, report.PlanRegressions[1].RegressionSeverity)
	assert.Equal(t, ExitCodeRegression, report.ExitCode)

	report, err = (&Verifier{}).Verify(context.Background(), VerifyInput{CloneID: "c1", Database: "app",
		Queries: []RepresentativeQuery{{QueryID: "q1", Query: "select 1"}}}, upgraded, baseline)
	require.NoError(t, err)
	assert.Equal(t, ExitCodeOK, report.ExitCode)
	assert.False(t, report.HasRegressions)
}

func TestPlanRegression_FailingQueryOnUpgradedIsMajor(t *testing.T) {
	baseline := &fakePG{queries: map[string][][]string{"explain": {{indexScanPlan}}}}
	upgraded := &fakePG{queries: map[string][][]string{}}

	out, err := (&Verifier{}).ComparePlans(context.Background(), []RepresentativeQuery{{QueryID: "q1", Query: "select 1"}}, baseline, upgraded)
	require.NoError(t, err)
	require.Len(t, out, 1)
	assert.Equal(t, models.RegressionMajor, out[0].RegressionSeverity)
	assert.Contains(t, out[0].Error, "upgraded:")
	assert.Equal(t, []string{"begin transaction read only", "rollback"}, upgraded.execs)
}

func TestPGCtlStart_RedirectsLogInsideCloneDir(t *testing.T) {
	step := pgCtlStart(
		models.SkipReleaseUpgradeRequest{TargetPGMajor: 18},
		CloneLayout{
			CloneDir:      "/var/lib/dblab/clones/c1",
			BinDirPattern: "/usr/lib/postgresql/%d/bin",
			SocketDir:     "/var/lib/dblab/sockets/c1",
		},
		"/var/lib/dblab/clones/c1/new18",
		6001,
	)

	assert.Contains(t, step.Args, "--log")
	assert.Contains(t, step.Args, "/var/lib/dblab/clones/c1/pg_ctl_target.log")
}
