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
	"time"

	"github.com/gorilla/mux"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/internal/cloning"
	"gitlab.com/postgres-ai/database-lab/v3/internal/governance"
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

type govRow struct{ val int }

func (r govRow) Scan(dest ...any) error {
	switch d := dest[0].(type) {
	case *int:
		*d = r.val
	case *bool:
		*d = false
	}

	return nil
}

type govConn struct {
	execs   []string
	major   int
	dbName  string
	failSQL string
}

func (c *govConn) Exec(_ context.Context, sql string, _ ...any) (pgconn.CommandTag, error) {
	c.execs = append(c.execs, sql)

	if c.failSQL != "" && strings.Contains(sql, c.failSQL) {
		return pgconn.CommandTag{}, errors.New("boom")
	}

	return pgconn.CommandTag{}, nil
}

func (c *govConn) QueryRow(_ context.Context, sql string, _ ...any) pgx.Row {
	switch {
	case strings.Contains(sql, "server_version_num"):
		return govRow{val: c.major * 10000}
	case strings.Contains(sql, "pg_ls_dir"):
		return govRow{val: 300}
	}

	return govRow{}
}

func (c *govConn) Close(context.Context) error { return nil }

type govFixture struct {
	api    *governanceAPI
	router *mux.Router
	conn   *govConn
}

func newGovFixture(t *testing.T) *govFixture {
	t.Helper()

	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	snap := &models.Snapshot{ID: "pool@snap1", Pool: "pool", Branch: "main", DataStateAt: models.NewLocalTime(now.Add(-time.Hour))}
	source := &govClones{
		clones: map[string]*models.Clone{
			"c1": {ID: "c1", Branch: "main", DBVersion: "18", Snapshot: snap,
				DB: models.Database{Host: "localhost", Port: "6000", Username: "dblab", DBName: "app", OwnerUser: "ann@acme.io"}},
		},
		snapshots: map[string]*models.Snapshot{snap.ID: snap},
	}
	conn := &govConn{major: 18}

	g := &governanceAPI{
		clones: func() governanceClones { return source },
		connect: func(_ context.Context, _, dbName string) (subcloneConn, error) {
			conn.dbName = dbName
			return conn, nil
		},
		probe:     func(string) (string, string, error) { return "zfs-2.3.1-1", "enabled", nil },
		policy:    governance.NewPolicyStore(models.QuotaPolicy{}),
		stamper:   governance.NewStamper(nil),
		subclones: cloning.NewSubcloneRegistry(),
		now:       func() time.Time { return now },
	}

	r := mux.NewRouter()
	g.register(r, mw.NewAuth(mw.StaticToken(govToken), nil))

	return &govFixture{api: g, router: r, conn: conn}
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
	assert.Equal(t, "app", created.Subclones[0].TemplateDB)
	assert.Equal(t, "host=localhost port=6000 user=dblab dbname=db_1", created.Subclones[0].DSN)
	assert.Contains(t, created.Warnings, cloning.JoeBenchmarkWarning())
	assert.Equal(t, "postgres", f.conn.dbName)
	assert.Contains(t, f.conn.execs, `create database "db_2" template "app" strategy = file_copy`)

	rec = f.do(t, http.MethodGet, "/clone/c1/subclones", "")
	require.Equal(t, http.StatusOK, rec.Code)

	var listed []models.SubcloneInfo
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &listed))
	assert.Len(t, listed, 2)

	f.conn.execs = nil
	rec = f.do(t, http.MethodPost, "/clone/c1/subclones/db_1/reset", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, f.conn.execs, `drop database if exists "db_1" with (force)`)
	assert.Contains(t, f.conn.execs, `create database "db_1" template "app" strategy = file_copy`)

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
	assert.Contains(t, f.conn.execs, `alter database "app" with allow_connections = false`)
	assert.Contains(t, f.conn.execs, `create database "feature_x" template "app" strategy = file_copy`)
}

func TestSubclone_HTTPRejects(t *testing.T) {
	tests := []struct {
		name   string
		path   string
		body   string
		major  int
		status int
	}{
		{name: "unknown clone", path: "/clone/nope/subclones", body: `{"count": 1}`, major: 18, status: http.StatusNotFound},
		{name: "postgres 17", path: "/clone/c1/subclones", body: `{"count": 1}`, major: 17, status: http.StatusBadRequest},
		{name: "invalid name", path: "/clone/c1/subclones", body: `{"name": "Bad-Name"}`, major: 18, status: http.StatusBadRequest},
		{name: "invalid template", path: "/clone/c1/subclones", body: `{"targetDb": "x;y", "count": 1}`, major: 18, status: http.StatusBadRequest},
		{name: "zero count", path: "/clone/c1/subclones", body: `{}`, major: 18, status: http.StatusBadRequest},
		{name: "malformed body", path: "/clone/c1/subclones", body: `{`, major: 18, status: http.StatusBadRequest},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newGovFixture(t)
			f.conn.major = tc.major

			rec := f.do(t, http.MethodPost, tc.path, tc.body)
			assert.Equal(t, tc.status, rec.Code, rec.Body.String())
			assert.NotContains(t, strings.Join(f.conn.execs, ";"), "create database")
		})
	}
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

	_, err := f.api.stamper.Stamp(governance.KindSnapshot, "pool@snap1", "", models.Provenance{SnapshotID: "pool@snap1", Masked: true})
	require.NoError(t, err)

	rec = f.do(t, http.MethodGet, "/governance/provenance/c1", "")
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, governance.KindClone, resp.Kind)
	assert.True(t, resp.Provenance.Masked)
	assert.Equal(t, "18", resp.Provenance.PGVersion)
	assert.Equal(t, "main", resp.Provenance.ParentBranch)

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
		{name: "agent on unmasked snapshot denied", policy: models.QuotaPolicy{RequireMaskedForAgents: true},
			body: `{"action": "clone", "snapshotId": "pool@snap1"}`, headers: []string{AgentHeader, "claude"}, exitCode: 4},
		{name: "agent on masked snapshot allowed", policy: models.QuotaPolicy{RequireMaskedForAgents: true}, masked: true,
			body: `{"action": "clone", "snapshotId": "pool@snap1", "agent": "claude"}`, allowed: true},
		{name: "pull of unmasked snapshot denied", policy: models.QuotaPolicy{RequireMaskedForPull: true},
			body: `{"action": "pull", "snapshotId": "pool@snap1"}`, exitCode: 4},
		{name: "forwarded user over clone quota", policy: models.QuotaPolicy{MaxClonesPerUser: 1},
			body: `{"action": "clone", "user": "bob@acme.io"}`, headers: []string{mw.ForwardedUserEmailHeader, "ann@acme.io"}, exitCode: 4},
		{name: "body user under clone quota", policy: models.QuotaPolicy{MaxClonesPerUser: 1},
			body: `{"action": "clone", "user": "bob@acme.io"}`, allowed: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newGovFixture(t)
			_, err := f.api.policy.Set(tc.policy)
			require.NoError(t, err)

			if tc.masked {
				_, err := f.api.stamper.Stamp(governance.KindSnapshot, "pool@snap1", "", models.Provenance{SnapshotID: "pool@snap1", Masked: true})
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
