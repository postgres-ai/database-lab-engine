/*
2026 © Postgres.ai
*/

package srv

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/mux"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/internal/cloud"
	"gitlab.com/postgres-ai/database-lab/v3/internal/platform"
	srvCfg "gitlab.com/postgres-ai/database-lab/v3/internal/srv/config"
	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/mw"
	"gitlab.com/postgres-ai/database-lab/v3/internal/upgrade"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const testV5Token = "secret"

type fakeV5Clones map[string]*models.Clone

func (f fakeV5Clones) GetClone(id string) (*models.Clone, error) {
	if c, ok := f[id]; ok {
		return c, nil
	}

	return nil, errors.New("clone not found")
}

func (f fakeV5Clones) GetClones() []*models.Clone {
	out := make([]*models.Clone, 0, len(f))
	for _, c := range f {
		out = append(out, c)
	}

	return out
}

type fakeV5Executor struct {
	explain string
	execs   []string
}

func (f *fakeV5Executor) Exec(_ context.Context, sql string, _ ...any) error {
	f.execs = append(f.execs, sql)
	return nil
}

func (f *fakeV5Executor) QueryStrings(_ context.Context, sql string, _ ...any) ([][]string, error) {
	if strings.HasPrefix(sql, "explain") {
		return [][]string{{f.explain}}, nil
	}

	return [][]string{{"16401", "public", "orders", "orders_pkey"}}, nil
}

func v5Clone(id, version string) *models.Clone {
	return &models.Clone{ID: id, Branch: "main", DBVersion: version, Status: models.Status{Code: models.StatusOK},
		Snapshot: &models.Snapshot{ID: "dblab_pool@snap1", Pool: "dblab_pool"}, DB: models.Database{Username: "postgres", DBName: "app"}}
}

type v5Harness struct {
	api      *upgradeV5API
	router   *mux.Router
	started  []string
	upgraded *fakeV5Executor
	baseline *fakeV5Executor
}

func newV5Harness(t *testing.T) *v5Harness {
	t.Helper()

	h := &v5Harness{
		upgraded: &fakeV5Executor{explain: `[{"Plan": {"Node Type": "Seq Scan", "Relation Name": "orders", "Alias": "orders", "Total Cost": 1800},
 "Execution Time": 95}]`},
		baseline: &fakeV5Executor{explain: `[{"Plan": {"Node Type": "Index Scan", "Relation Name": "orders", "Alias": "orders",
 "Index Name": "orders_pkey", "Total Cost": 8}, "Execution Time": 0.05}]`},
	}

	clones := fakeV5Clones{"c1": v5Clone("c1", "18"), "c0": v5Clone("c0", "14"), "old": v5Clone("old", "14")}
	clones["busy"] = v5Clone("busy", "18")
	clones["busy"].Status.Code = models.StatusUpgrading

	h.api = &upgradeV5API{
		clones:      clones,
		targetMajor: func() (int, error) { return 18, nil },
		sourceMajor: func(c *models.Clone) string { return c.DBVersion },
		startUpgrade: func(c *models.Clone) (models.CloneUpgradePlan, error) {
			h.started = append(h.started, c.ID)
			return models.CloneUpgradePlan{TargetVersion: 18, DockerImage: "postgresai/extended-postgres:18"}, nil
		},
		connect: func(_ context.Context, c *models.Clone) (upgrade.PGExecutor, func(), error) {
			if c.ID == "c0" {
				return h.baseline, func() {}, nil
			}

			return h.upgraded, func() {}, nil
		},
		history:  cloud.NewPlanHistoryStore(0, 0, nil),
		verifier: &upgrade.Verifier{},
		maxJump:  maxUpgradeMajorJump,
	}

	h.router = mux.NewRouter()
	h.api.register(h.router, mw.NewAuth(mw.StaticToken(testV5Token), nil))

	return h
}

func (h *v5Harness) do(t *testing.T, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()

	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(method, path, nil)
	} else {
		req = httptest.NewRequest(method, path, strings.NewReader(body))
	}

	req.Header.Set(mw.VerificationTokenHeader, testV5Token)

	rec := httptest.NewRecorder()
	h.router.ServeHTTP(rec, req)

	return rec
}

func decodeV5[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()

	var v T
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &v), rec.Body.String())

	return v
}

func TestUpgradeV5Routes_RegisteredOnServerRouter(t *testing.T) {
	router := (&Server{Config: &srvCfg.Config{}}).newRouter()

	tests := []struct {
		method string
		path   string
		tmpl   string
	}{
		{method: http.MethodPost, path: "/clone/c1/upgrade/preflight", tmpl: "/clone/{id}/upgrade/preflight"},
		{method: http.MethodPost, path: "/clone/c1/upgrade/skip-release", tmpl: "/clone/{id}/upgrade/skip-release"},
		{method: http.MethodPost, path: "/clone/c1/upgrade/verify", tmpl: "/clone/{id}/upgrade/verify"},
		{method: http.MethodPost, path: "/clone/c1/upgrade", tmpl: "/clone/{id}/upgrade"},
		{method: http.MethodPost, path: "/cloud/plan-config", tmpl: "/cloud/plan-config"},
		{method: http.MethodGet, path: "/plans/history", tmpl: "/plans/history"},
		{method: http.MethodPost, path: "/plans/history", tmpl: "/plans/history"},
	}

	for _, tt := range tests {
		t.Run(tt.method+" "+tt.path, func(t *testing.T) {
			var match mux.RouteMatch

			require.True(t, router.Match(httptest.NewRequest(tt.method, tt.path, nil), &match))
			require.NoError(t, match.MatchErr)

			tmpl, err := match.Route.GetPathTemplate()
			require.NoError(t, err)
			assert.Equal(t, tt.tmpl, tmpl)
		})
	}
}

func TestUpgradeV5Routes_RequireToken(t *testing.T) {
	h := newV5Harness(t)
	req := httptest.NewRequest(http.MethodPost, "/clone/old/upgrade/preflight", nil)
	rec := httptest.NewRecorder()
	h.router.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusUnauthorized, rec.Code)
}

func TestUpgradeV5Routes_PreflightFillsVersionsFromClone(t *testing.T) {
	h := newV5Harness(t)

	rec := h.do(t, http.MethodPost, "/clone/old/upgrade/preflight", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	res := decodeV5[models.UpgradePreflightResult](t, rec)
	assert.True(t, res.Ready, res.Blockers)
	assert.Equal(t, models.UpgradeStrategyPGUpgrade, res.Strategy)

	rec = h.do(t, http.MethodPost, "/clone/old/upgrade/preflight", `{"targetPgMajor": 19, "extensions": ["postgis"], "strategy": "auto"}`)
	require.Equal(t, http.StatusOK, rec.Code)

	res = decodeV5[models.UpgradePreflightResult](t, rec)
	assert.False(t, res.Ready)
	assert.Equal(t, models.UpgradeStrategyLogical, res.Strategy)
	assert.Contains(t, strings.Join(res.Blockers, " "), "postgis")

	assert.Equal(t, http.StatusNotFound, h.do(t, http.MethodPost, "/clone/nope/upgrade/preflight", "").Code)
	assert.Equal(t, http.StatusBadRequest, h.do(t, http.MethodPost, "/clone/old/upgrade/preflight", "{").Code)
}

func TestUpgradeV5Routes_PreflightReportsMissingTarget(t *testing.T) {
	h := newV5Harness(t)
	h.api.targetMajor = func() (int, error) { return 0, errors.New("provision.pgUpgradeImage is not configured") }

	res := decodeV5[models.UpgradePreflightResult](t, h.do(t, http.MethodPost, "/clone/old/upgrade/preflight", ""))
	assert.False(t, res.Ready)
	assert.Contains(t, res.Blockers[0], "pgUpgradeImage is not configured")
}

func TestSkipReleaseRoute_DryRunReturnsPlan(t *testing.T) {
	h := newV5Harness(t)

	rec := h.do(t, http.MethodPost, "/clone/old/upgrade/skip-release", `{"targetPgMajor": 19, "dryRun": true}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	resp := decodeV5[skipReleaseResponse](t, rec)
	assert.False(t, resp.Started)
	assert.Equal(t, models.UpgradeStrategyLogical, resp.Plan.Preflight.Strategy)
	assert.NotEmpty(t, resp.Plan.Steps)
	assert.Equal(t, "/usr/lib/postgresql/19/bin/initdb", resp.Plan.Steps[0].Command)
	assert.Empty(t, h.started)
}

func TestSkipReleaseRoute_ExecutesThroughEngineUpgrade(t *testing.T) {
	h := newV5Harness(t)

	rec := h.do(t, http.MethodPost, "/clone/old/upgrade/skip-release", `{"strategy": "pg_upgrade", "runVerification": true}`)
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())

	resp := decodeV5[skipReleaseResponse](t, rec)
	assert.True(t, resp.Started)
	require.NotNil(t, resp.Upgrade)
	assert.Equal(t, 18, resp.Upgrade.TargetVersion)
	assert.Equal(t, []string{"old"}, h.started)
	assert.Contains(t, strings.Join(resp.Notes, " "), "/clone/old/upgrade/verify")
}

func TestSkipReleaseRoute_RefusesWhatTheEngineCannotExecute(t *testing.T) {
	tests := []struct {
		name string
		body string
		want string
	}{
		{name: "logical strategy", body: `{"targetPgMajor": 19}`, want: "logical strategy cannot be executed"},
		{name: "other target than the instance", body: `{"targetPgMajor": 17, "strategy": "pg_upgrade"}`, want: "upgrades clones to PostgreSQL 18"},
		{name: "clone transfer mode", body: `{"strategy": "pg_upgrade", "transferMode": "clone"}`, want: "--clone is available as a plan only"},
		{name: "preflight blockers", body: `{"extensions": ["adminpack"]}`, want: "upgrade preflight failed"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newV5Harness(t)

			rec := h.do(t, http.MethodPost, "/clone/old/upgrade/skip-release", tt.body)
			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			assert.Contains(t, rec.Body.String(), tt.want)
			assert.Empty(t, h.started)
		})
	}
}

func TestAmcheckRoute_VerifyReportsFlipAndExitCode(t *testing.T) {
	h := newV5Harness(t)

	body := `{"baselineCloneId": "c0", "sourceGlibc": "2.31", "targetGlibc": "2.36",
 "queries": [{"queryId": "q1", "query": "select * from orders where id = $1", "params": ["42"]}]}`

	rec := h.do(t, http.MethodPost, "/clone/c1/upgrade/verify", body)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	report := decodeV5[models.UpgradeVerificationReport](t, rec)
	assert.Equal(t, upgrade.ExitCodeRegression, report.ExitCode)
	assert.Equal(t, 14, report.SourceVersion)
	assert.Equal(t, 18, report.TargetVersion)
	assert.True(t, report.GlibcChanged)
	require.NotNil(t, report.Amcheck)
	assert.True(t, report.Amcheck.ReindexExecuted)
	assert.Equal(t, 1, report.Amcheck.IndexesChecked)
	require.Len(t, report.PlanRegressions, 1)
	assert.Equal(t, models.RegressionMajor, report.PlanRegressions[0].RegressionSeverity)
	assert.Contains(t, h.upgraded.execs, `reindex database concurrently "app"`)
	assert.NotContains(t, h.baseline.execs, `reindex database concurrently "app"`)
}

func TestAmcheckRoute_VerifyRejectsSQLInjectionBypass(t *testing.T) {
	h := newV5Harness(t)

	body := `{"baselineCloneId": "c0", "skipAmcheck": true,
 "queries": [{"queryId": "sqli", "query": "select E'\\''; commit; delete from users;"}]}`

	rec := h.do(t, http.MethodPost, "/clone/c1/upgrade/verify", body)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	report := decodeV5[models.UpgradeVerificationReport](t, rec)
	assert.Equal(t, upgrade.ExitCodeRegression, report.ExitCode)
	require.Len(t, report.PlanRegressions, 1)
	assert.Equal(t, models.RegressionMajor, report.PlanRegressions[0].RegressionSeverity)
	assert.Contains(t, report.PlanRegressions[0].Error, "single statement")
	assert.Empty(t, h.baseline.execs)
	assert.Empty(t, h.upgraded.execs)
}

func TestAmcheckRoute_VerifyRejectsUnavailableClones(t *testing.T) {
	h := newV5Harness(t)

	assert.Equal(t, http.StatusNotFound, h.do(t, http.MethodPost, "/clone/nope/upgrade/verify", "").Code)
	assert.Contains(t, h.do(t, http.MethodPost, "/clone/busy/upgrade/verify", "").Body.String(), "verification needs a running clone")
	assert.Contains(t, h.do(t, http.MethodPost, "/clone/c1/upgrade/verify", `{"baselineCloneId": "gone"}`).Body.String(), "does not exist")

	h.api.connect = nil
	assert.Equal(t, http.StatusInternalServerError, h.do(t, http.MethodPost, "/clone/c1/upgrade/verify", "").Code)
}

func TestMultiCloudRoute_PlanConfig(t *testing.T) {
	h := newV5Harness(t)

	rec := h.do(t, http.MethodPost, "/cloud/plan-config", `{"provider": "aws", "arch": "arm64", "nvmeMode": "none",
 "multiDiskVdevs": {"layout": "raidz2", "targetTiB": 120, "diskSizeTiB": 16}, "privateNetwork": "privatelink", "noCustomerSsh": true}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	plan := decodeV5[cloud.DeploymentPlan](t, rec)
	assert.Equal(t, "m7g.2xlarge", plan.Instance.Name)
	assert.Equal(t, "linux/arm64", plan.DockerPlatform)
	require.NotNil(t, plan.Pool)
	assert.GreaterOrEqual(t, plan.Pool.UsableTiB, 120.0)
	require.NoError(t, cloud.AssertNoCustomerSSH(plan.Access))

	rec = h.do(t, http.MethodPost, "/cloud/plan-config", `{"provider": "aws", "arch": "amd64", "privateNetwork": "privatelink"}`)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), "noCustomerSsh")

	rec = h.do(t, http.MethodPost, "/cloud/plan-config", `{"provider": "aws", "arch": "amd64", "nvmeMode": "none",
 "multiDiskVdevs": {"targetTiB": 999999}, "privateNetwork": "privatelink", "noCustomerSsh": true}`)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), "exceeds maximum")

	rec = h.do(t, http.MethodPost, "/cloud/plan-config", `{"provider": "aws", "arch": "amd64", "nvmeMode": "none",
 "multiDiskVdevs": {"targetTiB": 100, "diskSizeTiB": 0.001}, "privateNetwork": "privatelink", "noCustomerSsh": true}`)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), "must be at least")
}

func TestPlanHistoryRoutes_RecordAndList(t *testing.T) {
	h := newV5Harness(t)

	rec := h.do(t, http.MethodPost, "/plans/history", `{"query": "SELECT * FROM orders WHERE id = 7", "label": "pg14->pg18",
 "beforePlan": [{"Plan": {"Node Type": "Index Scan"}}], "afterPlan": [{"Plan": {"Node Type": "Seq Scan"}}],
 "metrics": {"callsPerSec": 120.5, "meanTimeMs": 0.4, "topWaitEvent": "IO:DataFileRead", "pgssRank": 3}}`)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

	entry := decodeV5[models.LinkedPlanEntry](t, rec)
	assert.Equal(t, "select * from orders where id = ?", entry.NormalizedSQL)
	require.NotNil(t, entry.Metrics)
	assert.Equal(t, 3, entry.Metrics.PGSSRank)

	list := decodeV5[[]models.LinkedPlanEntry](t, h.do(t, http.MethodGet, "/plans/history?fingerprint="+entry.Fingerprint, ""))
	require.Len(t, list, 1)
	assert.Equal(t, "IO:DataFileRead", list[0].Metrics.TopWaitEvent)

	assert.Empty(t, decodeV5[[]models.LinkedPlanEntry](t, h.do(t, http.MethodGet, "/plans/history?fingerprint=ffff", "")))
	assert.Equal(t, http.StatusBadRequest, h.do(t, http.MethodGet, "/plans/history?limit=-1", "").Code)
	assert.Equal(t, http.StatusBadRequest, h.do(t, http.MethodPost, "/plans/history", `{"query": "select 1"}`).Code)
}

func TestPlanHistoryRoutes_CallerIsolation(t *testing.T) {
	h := newV5Harness(t)

	// Use the handler methods directly with user identity in context (mirroring personal-token auth middleware).
	postAs := func(body, email string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/plans/history", strings.NewReader(body))
		if email != "" {
			req = req.WithContext(mw.WithUserIdentity(req.Context(), platform.UserIdentity{Email: email}))
		}
		rec := httptest.NewRecorder()
		h.api.recordPlanHistory(rec, req)
		return rec
	}

	getAs := func(rawQuery, email string) *httptest.ResponseRecorder {
		path := "/plans/history"
		if rawQuery != "" {
			path += "?" + rawQuery
		}
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if email != "" {
			req = req.WithContext(mw.WithUserIdentity(req.Context(), platform.UserIdentity{Email: email}))
		}
		rec := httptest.NewRecorder()
		h.api.listPlanHistory(rec, req)
		return rec
	}

	// Alice records a plan while attempting to spoof owner="bob@example.com"; normalized Alice email must win.
	recAlice := postAs(`{"query":"SELECT * FROM accounts WHERE id = 1","owner":"bob@example.com","beforePlan":[{"Plan":{"Node Type":"Seq Scan"}}]}`, "Alice <alice@example.com>")
	require.Equal(t, http.StatusCreated, recAlice.Code, recAlice.Body.String())
	aliceEntry := decodeV5[models.LinkedPlanEntry](t, recAlice)
	assert.Equal(t, "alice@example.com", aliceEntry.Owner)

	// Bob records his own plan.
	recBob := postAs(`{"query":"SELECT * FROM invoices WHERE id = 2","beforePlan":[{"Plan":{"Node Type":"Index Scan"}}]}`, "bob@example.com")
	require.Equal(t, http.StatusCreated, recBob.Code, recBob.Body.String())
	bobEntry := decodeV5[models.LinkedPlanEntry](t, recBob)
	assert.Equal(t, "bob@example.com", bobEntry.Owner)

	// Admin records a global plan (no owner) and an owner-tagged plan.
	recGlobal := postAs(`{"query":"SELECT * FROM global_cfg WHERE id = 3","beforePlan":[{"Plan":{"Node Type":"Seq Scan"}}]}`, "")
	require.Equal(t, http.StatusCreated, recGlobal.Code, recGlobal.Body.String())
	globalEntry := decodeV5[models.LinkedPlanEntry](t, recGlobal)
	assert.Empty(t, globalEntry.Owner)

	// Alice only sees her own entry (even if she passes ?owner=bob@example.com).
	aliceList := decodeV5[[]models.LinkedPlanEntry](t, getAs("owner=bob@example.com", "alice@example.com"))
	require.Len(t, aliceList, 1)
	assert.Equal(t, "alice@example.com", aliceList[0].Owner)

	// Bob only sees his own entry.
	bobList := decodeV5[[]models.LinkedPlanEntry](t, getAs("", "bob@example.com"))
	require.Len(t, bobList, 1)
	assert.Equal(t, "bob@example.com", bobList[0].Owner)

	// Admin sees all 3 entries and can also filter by ?owner=.
	adminAll := decodeV5[[]models.LinkedPlanEntry](t, getAs("", ""))
	assert.Len(t, adminAll, 3)

	adminAlice := decodeV5[[]models.LinkedPlanEntry](t, getAs("owner=alice@example.com", ""))
	require.Len(t, adminAlice, 1)
	assert.Equal(t, "alice@example.com", adminAlice[0].Owner)

	// Personal token with empty email cannot write (403) and sees empty list on GET.
	reqEmptyPost := httptest.NewRequest(http.MethodPost, "/plans/history", strings.NewReader(`{"query":"SELECT 1","beforePlan":[{"Plan":{}}]}`))
	reqEmptyPost = reqEmptyPost.WithContext(mw.WithUserIdentity(reqEmptyPost.Context(), platform.UserIdentity{Email: ""}))
	recEmptyPost := httptest.NewRecorder()
	h.api.recordPlanHistory(recEmptyPost, reqEmptyPost)
	assert.Equal(t, http.StatusForbidden, recEmptyPost.Code)

	reqEmptyGet := httptest.NewRequest(http.MethodGet, "/plans/history", nil)
	reqEmptyGet = reqEmptyGet.WithContext(mw.WithUserIdentity(reqEmptyGet.Context(), platform.UserIdentity{Email: ""}))
	recEmptyGet := httptest.NewRecorder()
	h.api.listPlanHistory(recEmptyGet, reqEmptyGet)
	assert.Equal(t, http.StatusOK, recEmptyGet.Code)
	assert.Empty(t, decodeV5[[]models.LinkedPlanEntry](t, recEmptyGet))
}
