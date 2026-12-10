/*
2026 © Postgres.ai
*/

package srv

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/mux"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/internal/cloning"
	"gitlab.com/postgres-ai/database-lab/v3/internal/governance"
	"gitlab.com/postgres-ai/database-lab/v3/internal/platform"
	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/config"
	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/mw"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const govToken = "secret"

type govClones struct {
	clones    map[string]*models.Clone
	snapshots map[string]*models.Snapshot
}

func (g *govClones) GetClone(id string) (*models.Clone, error) {
	if c, ok := g.clones[id]; ok {
		return c, nil
	}

	return nil, errors.New("not found")
}

func (g *govClones) GetClones() []*models.Clone {
	list := make([]*models.Clone, 0, len(g.clones))
	for _, c := range g.clones {
		list = append(list, c)
	}

	return list
}

func (g *govClones) GetSnapshotByID(id string) (*models.Snapshot, error) {
	if s, ok := g.snapshots[id]; ok {
		return s, nil
	}

	return nil, errors.New("not found")
}

type govRow struct {
	val int
	err error
}

func (r govRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}

	switch d := dest[0].(type) {
	case *int:
		*d = r.val
	case *bool:
		*d = false
	}

	return nil
}

type govConn struct {
	mu        sync.Mutex
	execs     []string
	major     int
	dbName    string
	failSQL   string
	failQuery string
	onExec    func(sql string)
}

func (c *govConn) Exec(_ context.Context, sql string, _ ...any) (pgconn.CommandTag, error) {
	c.mu.Lock()
	c.execs = append(c.execs, sql)
	failSQL := c.failSQL
	onExec := c.onExec
	c.mu.Unlock()

	if onExec != nil {
		onExec(sql)
	}

	if failSQL != "" && strings.Contains(sql, failSQL) {
		return pgconn.CommandTag{}, errors.New("boom")
	}

	return pgconn.CommandTag{}, nil
}

func (c *govConn) QueryRow(_ context.Context, sql string, _ ...any) pgx.Row {
	c.mu.Lock()
	failQuery := c.failQuery
	major := c.major
	c.mu.Unlock()

	if failQuery != "" && strings.Contains(sql, failQuery) {
		return govRow{err: errors.New("db query failed")}
	}

	switch {
	case strings.Contains(sql, "server_version_num"):
		return govRow{val: major * 10000}
	case strings.Contains(sql, "pg_ls_dir"):
		return govRow{val: 300}
	}

	return govRow{}
}

func (c *govConn) Close(context.Context) error { return nil }

type govFixture struct {
	api        *governanceAPI
	router     *mux.Router
	conn       *govConn
	source     *govClones
	probedPool string
}

func newGovFixture(t *testing.T) *govFixture {
	t.Helper()

	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	snap := &models.Snapshot{
		ID:          "pool@snap1",
		Pool:        "pool",
		Branch:      "main",
		DataStateAt: models.NewLocalTime(now.Add(-time.Hour)),
	}
	source := &govClones{
		clones: map[string]*models.Clone{
			"c1": {
				ID:        "c1",
				Branch:    "main",
				DBVersion: "18",
				Snapshot:  snap,
				DB: models.Database{
					Host:      "localhost",
					Port:      "6000",
					Username:  "dblab",
					DBName:    "app",
					OwnerUser: "ann@acme.io",
				},
			},
		},
		snapshots: map[string]*models.Snapshot{snap.ID: snap},
	}
	conn := &govConn{major: 18}
	f := &govFixture{conn: conn, source: source}

	g := &governanceAPI{
		clones: func() governanceClones { return source },
		connect: func(_ context.Context, _, dbName string) (subcloneConn, error) {
			conn.mu.Lock()
			conn.dbName = dbName
			conn.mu.Unlock()

			return conn, nil
		},
		probe: func(pool string) (cloning.BlockCloningProbe, error) {
			f.probedPool = pool

			return cloning.BlockCloningProbe{
				ZFSVersion:    "zfs-2.3.1-1\nzfs-kmod-2.3.1-1",
				BlockCloning:  "enabled",
				BcloneEnabled: "1",
			}, nil
		},
		policy:      governance.NewPolicyStore(models.QuotaPolicy{}),
		policyPath:  filepath.Join(t.TempDir(), "governance_policy.json"),
		stamper:     governance.NewStamper(nil),
		subclones:   cloning.NewSubcloneRegistry(),
		cloneAgents: make(map[string]string),
		cloneOwners: make(map[string]string),
		now:         func() time.Time { return now },
	}

	r := mux.NewRouter()
	g.register(r, mw.NewAuth(mw.StaticToken(govToken), nil))

	f.api = g
	f.router = r

	return f
}

func (f *govFixture) do(t *testing.T, method, path, body string, headers ...string) *httptest.ResponseRecorder {
	t.Helper()

	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set(mw.VerificationTokenHeader, govToken)

	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}

	rec := httptest.NewRecorder()
	f.router.ServeHTTP(rec, req)

	return rec
}

func TestSubclone_HTTPPreCreateListResetDelete(t *testing.T) {
	f := newGovFixture(t)

	rec := f.do(t, http.MethodPost, "/clone/c1/subclones", `{"count": 2}`)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

	var created subcloneResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))
	require.Len(t, created.Subclones, 2)
	assert.Equal(t, "db_1", created.Subclones[0].Name)
	assert.Equal(t, "app_template", created.Subclones[0].TemplateDB)
	assert.Equal(t, "host=localhost port=6000 user=dblab dbname=db_1", created.Subclones[0].DSN)
	assert.Contains(t, created.Warnings, cloning.JoeBenchmarkWarning())
	assert.Equal(t, "postgres", f.conn.dbName)
	assert.NotContains(t, f.conn.execs, `alter database "app" with allow_connections = false`)
	assert.Contains(t, f.conn.execs, `alter database "app_template" with allow_connections = false`)
	assert.Contains(t, f.conn.execs, `create database "db_2" template "app_template" strategy = file_copy`)

	rec = f.do(t, http.MethodGet, "/clone/c1/subclones", "")
	require.Equal(t, http.StatusOK, rec.Code)

	var listed []models.SubcloneInfo
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &listed))
	assert.Len(t, listed, 2)

	f.conn.execs = nil
	rec = f.do(t, http.MethodPost, "/clone/c1/subclones/db_1/reset", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, f.conn.execs, `drop database if exists "db_1" with (force)`)
	assert.Contains(t, f.conn.execs, `create database "db_1" template "app_template" strategy = file_copy`)

	rec = f.do(t, http.MethodDelete, "/clone/c1/subclones/db_2", "")
	require.Equal(t, http.StatusNoContent, rec.Code)
	assert.Len(t, f.api.subclones.List("c1"), 1)

	rec = f.do(t, http.MethodDelete, "/clone/c1/subclones/db_2", "")
	assert.Equal(t, http.StatusNotFound, rec.Code)
}

func TestSubclone_HTTPMintNamed(t *testing.T) {
	f := newGovFixture(t)

	rec := f.do(t, http.MethodPost, "/clone/c1/subclones", `{"name": "feature_x"}`)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	assert.NotContains(t, f.conn.execs, `alter database "app" with allow_connections = false`)
	assert.Contains(t, f.conn.execs, `alter database "app_template" with allow_connections = false`)
	assert.Contains(t, f.conn.execs, `create database "feature_x" template "app_template" strategy = file_copy`)

	f2 := newGovFixture(t)
	rec = f2.do(t, http.MethodPost, "/clone/c1/subclones", `{"templateDb": "custom_tpl", "name": "feature_y"}`)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	assert.Contains(t, f2.conn.execs, `alter database "custom_tpl" with allow_connections = false`)
	assert.Contains(t, f2.conn.execs, `create database "feature_y" template "custom_tpl" strategy = file_copy`)
}

func TestSubclone_HTTPExtractsRootPoolName(t *testing.T) {
	f := newGovFixture(t)
	f.source.clones["c1"].Snapshot.Pool = "dblab_pool/dataset_1"

	rec := f.do(t, http.MethodPost, "/clone/c1/subclones", `{"count": 1}`)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	assert.Equal(t, "dblab_pool", f.probedPool)
}

func TestSubclone_HTTPRejectsVulnerableKmod(t *testing.T) {
	f := newGovFixture(t)
	f.api.probe = func(string) (cloning.BlockCloningProbe, error) {
		return cloning.BlockCloningProbe{
			ZFSVersion:   "zfs-2.3.0-1\nzfs-kmod-2.2.2-1",
			BlockCloning: "enabled",
		}, nil
	}

	rec := f.do(t, http.MethodPost, "/clone/c1/subclones", `{"count": 1}`)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), "2.2.4+")
	assert.Empty(t, f.conn.execs)
}

func TestSubclone_HTTPPartialPreCreateRegistersCreated(t *testing.T) {
	f := newGovFixture(t)
	f.conn.failSQL = `create database "db_2"`

	rec := f.do(t, http.MethodPost, "/clone/c1/subclones", `{"count": 3}`)
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
	assert.Contains(t, rec.Body.String(), "db_1")

	listed := f.api.subclones.List("c1")
	require.Len(t, listed, 1)
	assert.Equal(t, "db_1", listed[0].Name)
}

func TestSubclone_HTTPServerErrorsReturn500(t *testing.T) {
	tests := []struct {
		name  string
		setup func(f *govFixture)
	}{
		{
			name:  "server version query error",
			setup: func(f *govFixture) { f.conn.failQuery = "server_version_num" },
		},
		{
			name:  "relation files query error",
			setup: func(f *govFixture) { f.conn.failQuery = "pg_ls_dir" },
		},
		{
			name: "probe error",
			setup: func(f *govFixture) {
				f.api.probe = func(string) (cloning.BlockCloningProbe, error) {
					return cloning.BlockCloningProbe{}, errors.New("zpool failed")
				}
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newGovFixture(t)
			tc.setup(f)

			rec := f.do(t, http.MethodPost, "/clone/c1/subclones", `{"count": 1}`)
			assert.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
		})
	}
}

func TestSubclone_HTTPConcurrentResetAndDeleteSerialized(t *testing.T) {
	f := newGovFixture(t)

	rec := f.do(t, http.MethodPost, "/clone/c1/subclones", `{"count": 1}`)
	require.Equal(t, http.StatusCreated, rec.Code)

	inDrop := make(chan struct{})
	release := make(chan struct{})

	var once sync.Once
	f.conn.onExec = func(sql string) {
		if strings.Contains(sql, `drop database if exists "db_1"`) {
			once.Do(func() {
				close(inDrop)
				<-release
			})
		}
	}

	var resetCode, deleteCode int
	var wg sync.WaitGroup

	wg.Add(2)

	go func() {
		defer wg.Done()

		resetCode = f.do(t, http.MethodPost, "/clone/c1/subclones/db_1/reset", "").Code
	}()

	<-inDrop

	go func() {
		defer wg.Done()

		deleteCode = f.do(t, http.MethodDelete, "/clone/c1/subclones/db_1", "").Code
	}()

	time.Sleep(10 * time.Millisecond)
	close(release)
	wg.Wait()

	assert.Equal(t, http.StatusOK, resetCode)
	assert.Equal(t, http.StatusNoContent, deleteCode)
	assert.Empty(t, f.api.subclones.List("c1"))
}

func TestSubclone_HTTPRejects(t *testing.T) {
	tests := []struct {
		name   string
		path   string
		body   string
		major  int
		dbName string
		status int
	}{
		{
			name: "unknown clone", path: "/clone/nope/subclones", body: `{"count": 1}`,
			major: 18, dbName: "app", status: http.StatusNotFound,
		},
		{
			name: "postgres 17", path: "/clone/c1/subclones", body: `{"count": 1}`,
			major: 17, dbName: "app", status: http.StatusBadRequest,
		},
		{
			name: "invalid name", path: "/clone/c1/subclones", body: `{"name": "Bad-Name"}`,
			major: 18, dbName: "app", status: http.StatusBadRequest,
		},
		{
			name: "invalid template", path: "/clone/c1/subclones", body: `{"targetDb": "x;y", "count": 1}`,
			major: 18, dbName: "app", status: http.StatusBadRequest,
		},
		{
			name: "system template postgres", path: "/clone/c1/subclones", body: `{"targetDb": "postgres", "count": 1}`,
			major: 18, dbName: "app", status: http.StatusBadRequest,
		},
		{
			name: "system template template1", path: "/clone/c1/subclones", body: `{"templateDb": "template1", "count": 1}`,
			major: 18, dbName: "app", status: http.StatusBadRequest,
		},
		{
			name: "clone database as the template", path: "/clone/c1/subclones", body: `{"templateDb": "app", "count": 1}`,
			major: 18, dbName: "app", status: http.StatusBadRequest,
		},
		{
			name: "clone database as the target", path: "/clone/c1/subclones", body: `{"targetDb": "app", "name": "feature_x"}`,
			major: 18, dbName: "app", status: http.StatusBadRequest,
		},
		{
			name: "missing template and empty clone db", path: "/clone/c1/subclones", body: `{"count": 1}`,
			major: 18, dbName: "", status: http.StatusBadRequest,
		},
		{
			name: "zero count", path: "/clone/c1/subclones", body: `{}`,
			major: 18, dbName: "app", status: http.StatusBadRequest,
		},
		{
			name: "malformed body", path: "/clone/c1/subclones", body: `{`,
			major: 18, dbName: "app", status: http.StatusBadRequest,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newGovFixture(t)
			f.conn.major = tc.major
			f.source.clones["c1"].DB.DBName = tc.dbName

			rec := f.do(t, http.MethodPost, tc.path, tc.body)
			assert.Equal(t, tc.status, rec.Code, rec.Body.String())
			assert.NotContains(t, strings.Join(f.conn.execs, ";"), "create database")
			assert.NotContains(t, strings.Join(f.conn.execs, ";"), "alter database")
		})
	}
}

func TestGovernance_CloneDestroyCleansSubclonesAndPolicyEnforcement(t *testing.T) {
	f := newGovFixture(t)

	rec := f.do(t, http.MethodPost, "/clone/c1/subclones", `{"count": 1}`)
	require.Equal(t, http.StatusCreated, rec.Code)
	require.Len(t, f.api.subclones.List("c1"), 1)

	// Record agent attribution & stamp clone provenance.
	req := httptest.NewRequest(http.MethodPost, "/clone", nil)
	req.Header.Set(AgentHeader, "agent-1")
	f.api.recordCloneCreated(req, f.source.clones["c1"])

	_, err := f.api.policy.Set(models.QuotaPolicy{MaxClonesPerAgent: 1})
	require.NoError(t, err)

	decision := f.api.evaluateCloneCreate(req, "pool@snap1", "ann@acme.io")
	assert.False(t, decision.Allowed)
	assert.Equal(t, governance.RuleClonesPerAgent, decision.Rule)

	// Destroying the clone clears subclones and agent attribution.
	f.api.onCloneDestroyed("c1")
	assert.Empty(t, f.api.subclones.List("c1"))
	assert.Empty(t, f.api.cloneAgent("c1"))
}

func TestGovernance_PolicyGetPut(t *testing.T) {
	f := newGovFixture(t)

	rec := f.do(t, http.MethodPut, "/governance/policy", `{"maxClonesPerUser": 2, "requireMaskedForAgents": true}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	rec = f.do(t, http.MethodGet, "/governance/policy", "")
	require.Equal(t, http.StatusOK, rec.Code)

	var policy models.QuotaPolicy
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &policy))
	assert.Equal(t, 2, policy.MaxClonesPerUser)
	assert.True(t, policy.RequireMaskedForAgents)

	rec = f.do(t, http.MethodPut, "/governance/policy", `{"allowedMaskingShas": ["nope"]}`)
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	req := httptest.NewRequest(http.MethodPut, "/governance/policy", strings.NewReader(`{}`))
	req.Header.Set(mw.VerificationTokenHeader, "wrong")
	unauthorized := httptest.NewRecorder()
	f.router.ServeHTTP(unauthorized, req)
	assert.Equal(t, http.StatusUnauthorized, unauthorized.Code)
}

func TestGovernance_ProvenanceEndpoint(t *testing.T) {
	f := newGovFixture(t)

	rec := f.do(t, http.MethodGet, "/governance/provenance/pool@snap1", "")
	require.Equal(t, http.StatusOK, rec.Code)

	var resp provenanceResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, governance.KindSnapshot, resp.Kind)
	assert.False(t, resp.Stamped)
	assert.False(t, resp.Provenance.Masked)
	assert.Equal(t, int64(3600), resp.Provenance.LagSeconds)

	_, err := f.api.stamper.Stamp(
		governance.KindSnapshot, "pool@snap1", "",
		models.Provenance{SnapshotID: "pool@snap1", Masked: true},
	)
	require.NoError(t, err)

	rec = f.do(t, http.MethodGet, "/governance/provenance/c1", "")
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, governance.KindClone, resp.Kind)
	assert.True(t, resp.Provenance.Masked)
	assert.Equal(t, "18", resp.Provenance.PGVersion)
	assert.Equal(t, "main", resp.Provenance.ParentBranch)

	_, err = f.api.stamper.Stamp(governance.KindClone, "c1", "", resp.Provenance)
	require.NoError(t, err)

	delete(f.source.clones, "c1")
	rec = f.do(t, http.MethodGet, "/governance/provenance/c1", "")
	assert.Equal(t, http.StatusNotFound, rec.Code)

	rec = f.do(t, http.MethodGet, "/governance/provenance/missing", "")
	assert.Equal(t, http.StatusNotFound, rec.Code)
}

func TestGovernance_EvaluateEndpoint(t *testing.T) {
	tests := []struct {
		name     string
		policy   models.QuotaPolicy
		masked   bool
		body     string
		headers  []string
		allowed  bool
		exitCode int
	}{
		{
			name:     "agent on unmasked snapshot denied",
			policy:   models.QuotaPolicy{RequireMaskedForAgents: true},
			body:     `{"action": "clone", "snapshotId": "pool@snap1"}`,
			headers:  []string{AgentHeader, "claude"},
			exitCode: 4,
		},
		{
			name:    "agent on masked snapshot allowed",
			policy:  models.QuotaPolicy{RequireMaskedForAgents: true},
			masked:  true,
			body:    `{"action": "clone", "snapshotId": "pool@snap1", "agent": "claude"}`,
			allowed: true,
		},
		{
			name:     "pull of unmasked snapshot denied",
			policy:   models.QuotaPolicy{RequireMaskedForPull: true},
			body:     `{"action": "pull", "snapshotId": "pool@snap1"}`,
			exitCode: 4,
		},
		{
			name:     "forwarded user over clone quota",
			policy:   models.QuotaPolicy{MaxClonesPerUser: 1},
			body:     `{"action": "clone", "user": "bob@acme.io"}`,
			headers:  []string{mw.ForwardedUserEmailHeader, "ann@acme.io"},
			exitCode: 4,
		},
		{
			name:    "body user under clone quota",
			policy:  models.QuotaPolicy{MaxClonesPerUser: 1},
			body:    `{"action": "clone", "user": "bob@acme.io"}`,
			allowed: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newGovFixture(t)
			_, err := f.api.policy.Set(tc.policy)
			require.NoError(t, err)

			if tc.masked {
				_, err := f.api.stamper.Stamp(
					governance.KindSnapshot, "pool@snap1", "",
					models.Provenance{SnapshotID: "pool@snap1", Masked: true},
				)
				require.NoError(t, err)
			}

			rec := f.do(t, http.MethodPost, "/governance/evaluate", tc.body, tc.headers...)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

			var d governance.Decision
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &d))
			assert.Equal(t, tc.allowed, d.Allowed, d.Reason)
			assert.Equal(t, tc.exitCode, d.ExitCode)
		})
	}
}

func TestGovernance_EvaluateRejectsUnknownAction(t *testing.T) {
	rec := newGovFixture(t).do(t, http.MethodPost, "/governance/evaluate", `{"action": "drop"}`)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestGovernance_RoutesRegisteredOnServer(t *testing.T) {
	router := (&Server{Config: &config.Config{}}).newRouter()

	routes := []struct{ method, path string }{
		{http.MethodPost, "/clone/c1/subclones"}, {http.MethodGet, "/clone/c1/subclones"},
		{http.MethodPost, "/clone/c1/subclones/db_1/reset"}, {http.MethodDelete, "/clone/c1/subclones/db_1"},
		{http.MethodGet, "/governance/policy"}, {http.MethodPut, "/governance/policy"},
		{http.MethodGet, "/governance/provenance/pool@snap1"}, {http.MethodPost, "/governance/evaluate"},
	}

	for _, rt := range routes {
		var match mux.RouteMatch
		assert.True(t, router.Match(httptest.NewRequest(rt.method, rt.path, nil), &match), rt.method+" "+rt.path)
	}
}

func TestGovernance_PolicyPersistsAcrossRestartAndFailsClosedOnCorruption(t *testing.T) {
	policyPath := filepath.Join(t.TempDir(), "governance_policy.json")
	sha := strings.Repeat("a", 64)

	srv1 := &Server{
		Config:               &config.Config{VerificationToken: govToken},
		governancePolicyPath: policyPath,
	}
	router1 := srv1.newRouter()

	body := `{"requireMaskedForAgents":true,"requireMaskedForPull":true,"maxClonesPerUser":3,"allowedMaskingShas":["` + sha + `"]}`
	req := httptest.NewRequest(http.MethodPut, "/governance/policy", strings.NewReader(body))
	req.Header.Set(mw.VerificationTokenHeader, govToken)
	rec := httptest.NewRecorder()
	router1.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// Verify file exists with 0600 permissions.
	info, err := os.Stat(policyPath)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	// Simulate engine restart with a brand new Server pointing to the same policy file.
	srv2 := &Server{
		Config:               &config.Config{VerificationToken: govToken},
		governancePolicyPath: policyPath,
	}
	router2 := srv2.newRouter()

	getReq := httptest.NewRequest(http.MethodGet, "/governance/policy", nil)
	getReq.Header.Set(mw.VerificationTokenHeader, govToken)
	getRec := httptest.NewRecorder()
	router2.ServeHTTP(getRec, getReq)
	require.Equal(t, http.StatusOK, getRec.Code)

	var reloaded models.QuotaPolicy
	require.NoError(t, json.Unmarshal(getRec.Body.Bytes(), &reloaded))
	assert.True(t, reloaded.RequireMaskedForAgents)
	assert.True(t, reloaded.RequireMaskedForPull)
	assert.Equal(t, 3, reloaded.MaxClonesPerUser)
	assert.Equal(t, []string{sha}, reloaded.AllowedMaskingSHAs)

	// Corrupt policy file on disk must fail closed on restart instead of resetting to permissive defaults.
	require.NoError(t, os.WriteFile(policyPath, []byte("{corrupt-json"), 0o600))

	srv3 := &Server{
		Config:               &config.Config{VerificationToken: govToken},
		governancePolicyPath: policyPath,
	}
	pol3 := srv3.getGovernance().policy.Get()
	assert.True(t, pol3.RequireMaskedForAgents)
	assert.True(t, pol3.RequireMaskedForPull)
}

func TestGovernance_ResetCloneEnforcesMaskingPolicy(t *testing.T) {
	policyPath := filepath.Join(t.TempDir(), "governance_policy.json")
	s := &Server{
		Config:               &config.Config{VerificationToken: govToken},
		governancePolicyPath: policyPath,
	}

	gov := s.getGovernance()
	_, err := gov.policy.Set(models.QuotaPolicy{RequireMaskedForAgents: true})
	require.NoError(t, err)

	// Stamp a masked snapshot while leaving pool@unmasked unstamped.
	_, err = gov.stamper.Stamp(
		governance.KindSnapshot, "pool@masked", "",
		models.Provenance{SnapshotID: "pool@masked", Masked: true},
	)
	require.NoError(t, err)

	router := s.newRouter()

	// Agent attempting to reset clone to an unmasked snapshot is rejected with 403 before touching Cloning.
	req := httptest.NewRequest(http.MethodPost, "/clone/c1/reset", strings.NewReader(`{"snapshotID":"pool@unmasked"}`))
	req.Header.Set(mw.VerificationTokenHeader, govToken)
	req.Header.Set(AgentHeader, "agent-1")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())

	assertPolicyDenialBody(t, rec.Body.Bytes())

	var decision governance.Decision
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &decision))
	assert.False(t, decision.Allowed)
	assert.Equal(t, governance.RuleMaskedForAgents, decision.Rule)

	var legacyErr models.Error
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &legacyErr))
	assert.Equal(t, models.ErrCodeForbidden, legacyErr.Code)
	assert.Equal(t, decision.Reason, legacyErr.Message)

	// The same reset through Joe is refused with the same body.
	joeReq := httptest.NewRequest(http.MethodPost, "/joe/reset", strings.NewReader(`{"clone_id":"c1","snapshot_id":"pool@unmasked"}`))
	joeReq.Header.Set(mw.VerificationTokenHeader, govToken)
	joeReq.Header.Set(AgentHeader, "agent-1")
	joeRec := httptest.NewRecorder()
	router.ServeHTTP(joeRec, joeReq)

	require.Equal(t, http.StatusForbidden, joeRec.Code, joeRec.Body.String())
	assertPolicyDenialBody(t, joeRec.Body.Bytes())

	// Clone previously created by an agent is still blocked even if reset omits X-DBLab-Agent.
	gov.setCloneAgent("c-agent", "agent-1")
	reqNoHdr := httptest.NewRequest(http.MethodPost, "/clone/c-agent/reset", strings.NewReader(`{"snapshotID":"pool@unmasked"}`))
	reqNoHdr.Header.Set(mw.VerificationTokenHeader, govToken)
	recNoHdr := httptest.NewRecorder()
	router.ServeHTTP(recNoHdr, reqNoHdr)
	assert.Equal(t, http.StatusForbidden, recNoHdr.Code)

	// Masked target snapshot is allowed by evaluateCloneReset even when user is at clone quota limit.
	_, err = gov.policy.Set(models.QuotaPolicy{RequireMaskedForAgents: true, MaxClonesPerUser: 1})
	require.NoError(t, err)
	d := gov.evaluateCloneReset(req, "c1", "pool@masked", "ann@acme.io")
	assert.True(t, d.Allowed, d.Reason)
}

func TestGovernance_PerUserQuotaCountsWithoutCloneUserBinding(t *testing.T) {
	f := newGovFixture(t)
	// Simulate clone-user binding OFF: clone.DB.OwnerUser is empty.
	f.source.clones["c1"].DB.OwnerUser = ""

	_, err := f.api.policy.Set(models.QuotaPolicy{MaxClonesPerUser: 1})
	require.NoError(t, err)

	aliceCtx := mw.WithUserIdentity(context.Background(), platform.UserIdentity{Email: "alice@example.com"})
	aliceReq := httptest.NewRequest(http.MethodPost, "/clone", nil).WithContext(aliceCtx)
	bobCtx := mw.WithUserIdentity(context.Background(), platform.UserIdentity{Email: "bob@example.com"})
	bobReq := httptest.NewRequest(http.MethodPost, "/clone", nil).WithContext(bobCtx)

	// Record c1 creation under Alice's authenticated request context (with OwnerUser still empty).
	f.api.recordCloneCreated(aliceReq, f.source.clones["c1"])

	// Alice's second clone request must be denied by maxClonesPerUser despite empty OwnerUser.
	aliceDecision := f.api.evaluateCloneCreate(aliceReq, "pool@snap1", "")
	assert.False(t, aliceDecision.Allowed)
	assert.Equal(t, governance.RuleClonesPerUser, aliceDecision.Rule)

	// Bob is still allowed his first clone.
	bobDecision := f.api.evaluateCloneCreate(bobReq, "pool@snap1", "")
	assert.True(t, bobDecision.Allowed, bobDecision.Reason)

	// Destroying c1 clears Alice's tracked owner count.
	f.api.onCloneDestroyed("c1")
	delete(f.source.clones, "c1")
	assert.True(t, f.api.evaluateCloneCreate(aliceReq, "pool@snap1", "").Allowed)
}

// assertPolicyDenialBody checks that a governance refusal decodes as the models.Error that clients
// of the unversioned routes expect.
func assertPolicyDenialBody(t *testing.T, body []byte) {
	t.Helper()

	var apiErr models.Error
	require.NoError(t, json.Unmarshal(body, &apiErr))
	assert.Equal(t, models.ErrCodeForbidden, apiErr.Code)
	assert.NotEmpty(t, apiErr.Message)
}

func TestSendProvisionError(t *testing.T) {
	denial := governance.Decision{ExitCode: 4, Rule: "max_clones_per_user", Reason: "quota reached"}

	testCases := []struct {
		name   string
		err    error
		status int
		rule   string
	}{
		{name: "a policy denial keeps its denial body", err: &policyDeniedError{decision: denial}, status: http.StatusForbidden, rule: "max_clones_per_user"},
		{name: "a wrapped policy denial keeps its denial body", err: fmt.Errorf("create: %w", &policyDeniedError{decision: denial}), status: http.StatusForbidden, rule: "max_clones_per_user"},
		{name: "a model error keeps its status", err: models.New(models.ErrCodeBadRequest, "branch not found"), status: http.StatusBadRequest},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			sendProvisionError(rec, httptest.NewRequest(http.MethodPost, "/clone", nil), tc.err)

			require.Equal(t, tc.status, rec.Code, rec.Body.String())

			var body policyDenial
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
			assert.Equal(t, tc.rule, body.Rule)
		})
	}
}

func TestNewPolicyDenial(t *testing.T) {
	testCases := []struct {
		name     string
		decision governance.Decision
		message  string
	}{
		{name: "reason becomes the message", decision: governance.Decision{ExitCode: 4, Rule: "max_clones_per_user", Reason: "quota reached"}, message: "quota reached"},
		{name: "empty reason gets a default message", decision: governance.Decision{ExitCode: 4, Rule: "max_clones_per_user"}, message: policyDeniedMessage},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			denial := newPolicyDenial(tc.decision)

			assert.Equal(t, models.ErrCodeForbidden, denial.Code)
			assert.Equal(t, tc.message, denial.Message)
			assert.False(t, denial.Allowed)
			assert.Equal(t, tc.decision.ExitCode, denial.ExitCode)
			assert.Equal(t, tc.decision.Rule, denial.Rule)
		})
	}
}
