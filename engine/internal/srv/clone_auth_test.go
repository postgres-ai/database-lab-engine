/*
2026 © Postgres.ai
*/

package srv

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/mux"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/internal/cloning"
	"gitlab.com/postgres-ai/database-lab/v3/internal/cloud"
	"gitlab.com/postgres-ai/database-lab/v3/internal/diff"
	"gitlab.com/postgres-ai/database-lab/v3/internal/governance"
	"gitlab.com/postgres-ai/database-lab/v3/internal/observer"
	"gitlab.com/postgres-ai/database-lab/v3/internal/platform"
	srvCfg "gitlab.com/postgres-ai/database-lab/v3/internal/srv/config"
	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/mw"
	"gitlab.com/postgres-ai/database-lab/v3/internal/upgrade"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

type fakePersonalTokenVerifier map[string]string

func (f fakePersonalTokenVerifier) IsPersonalTokenEnabled() bool { return true }

func (f fakePersonalTokenVerifier) IsAllowedToken(_ context.Context, token string) bool {
	_, ok := f[token]
	return ok
}

func (f fakePersonalTokenVerifier) AuthenticatePersonalToken(_ context.Context, token string) (platform.UserIdentity, bool) {
	email, ok := f[token]
	if !ok {
		return platform.UserIdentity{}, false
	}

	return platform.UserIdentity{Email: email}, true
}

func TestAuthorizeCloneAccess_Unit(t *testing.T) {
	s := &Server{}
	ownedClone := &models.Clone{ID: "c-alice", DB: models.Database{OwnerUser: "alice@example.com"}}
	unownedClone := &models.Clone{ID: "c-shared"}

	t.Run("allows admin caller with no user identity in context", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/clone/c-alice/checkpoint", nil)
		assert.NoError(t, s.authorizeCloneAccess(req, ownedClone))
	})

	t.Run("allows matching owner (case-insensitive)", func(t *testing.T) {
		ctx := mw.WithUserIdentity(context.Background(), platform.UserIdentity{Email: "Alice@Example.com"})
		req := httptest.NewRequest(http.MethodPost, "/clone/c-alice/checkpoint", nil).WithContext(ctx)
		assert.NoError(t, s.authorizeCloneAccess(req, ownedClone))
	})

	t.Run("rejects non-owner with 403 ErrCodeForbidden", func(t *testing.T) {
		ctx := mw.WithUserIdentity(context.Background(), platform.UserIdentity{Email: "bob@example.com"})
		req := httptest.NewRequest(http.MethodPost, "/clone/c-alice/checkpoint", nil).WithContext(ctx)
		err := s.authorizeCloneAccess(req, ownedClone)
		require.Error(t, err)

		var modelErr *models.Error
		require.ErrorAs(t, err, &modelErr)
		assert.Equal(t, models.ErrCodeForbidden, modelErr.Code)
	})

	t.Run("rejects identity with empty email on owned clone", func(t *testing.T) {
		ctx := mw.WithUserIdentity(context.Background(), platform.UserIdentity{Email: ""})
		req := httptest.NewRequest(http.MethodPost, "/clone/c-alice/checkpoint", nil).WithContext(ctx)
		err := s.authorizeCloneAccess(req, ownedClone)
		require.Error(t, err)

		var modelErr *models.Error
		require.ErrorAs(t, err, &modelErr)
		assert.Equal(t, models.ErrCodeForbidden, modelErr.Code)
	})

	t.Run("allows any authenticated user on unowned clone", func(t *testing.T) {
		ctx := mw.WithUserIdentity(context.Background(), platform.UserIdentity{Email: "bob@example.com"})
		req := httptest.NewRequest(http.MethodPost, "/clone/c-shared/checkpoint", nil).WithContext(ctx)
		assert.NoError(t, s.authorizeCloneAccess(req, unownedClone))
	})
}

func TestCloneOwnershipEnforcedAcrossAllV5Handlers(t *testing.T) {
	verifier := fakePersonalTokenVerifier{
		"alice-token": "alice@example.com",
		"bob-token":   "bob@example.com",
	}

	const adminToken = "admin-secret"

	snap := &models.Snapshot{ID: "dblab_pool@snap1", Pool: "dblab_pool", Branch: "main"}
	aliceClone := &models.Clone{
		ID:        "alice-clone",
		Branch:    "main",
		DBVersion: "18",
		Status:    models.Status{Code: models.StatusOK},
		Snapshot:  snap,
		DB: models.Database{
			Host:      "localhost",
			Port:      "6000",
			Username:  "postgres",
			DBName:    "app",
			OwnerUser: "alice@example.com",
		},
	}
	bobClone := &models.Clone{
		ID:        "bob-clone",
		Branch:    "dev",
		DBVersion: "18",
		Status:    models.Status{Code: models.StatusOK},
		Snapshot:  snap,
		DB: models.Database{
			Host:      "localhost",
			Port:      "6001",
			Username:  "postgres",
			DBName:    "app",
			OwnerUser: "bob@example.com",
		},
	}

	clonesByID := map[string]*models.Clone{
		aliceClone.ID: aliceClone,
		bobClone.ID:   bobClone,
	}

	s := &Server{
		Config:               &srvCfg.Config{VerificationToken: adminToken},
		governancePolicyPath: filepath.Join(t.TempDir(), "governance_policy.json"),
	}

	authMW := mw.NewAuth(s.verificationToken, verifier)
	router := mux.NewRouter().StrictSlash(true)

	// 1. Verdict routes (hooked to return aliceClone / bobClone).
	origGetVerdict := getVerdictClone
	origOpenVerdict := openVerdictDB
	origCheckUser := checkVerdictCloneUser
	t.Cleanup(func() {
		getVerdictClone = origGetVerdict
		openVerdictDB = origOpenVerdict
		checkVerdictCloneUser = origCheckUser
	})

	checkVerdictCloneUser = func(_ context.Context, _ *Server, _ string) error { return nil }

	getVerdictClone = func(_ *Server, cloneID string) (*models.Clone, string, error) {
		if c, ok := clonesByID[cloneID]; ok {
			cp := *c
			return &cp, "", nil
		}

		return nil, "", errors.New("not found")
	}
	openVerdictDB = func(_ context.Context, _ *models.Clone, _ string) (observer.MigrationDB, error) {
		return &stubMigrationDB{}, nil
	}
	s.registerVerdictRoutes(router, authMW)

	// 2. Governance / subclone routes.
	govSource := &govClones{
		clones:    clonesByID,
		snapshots: map[string]*models.Snapshot{snap.ID: snap},
	}
	govConnStub := &govConn{major: 18}
	govAPI := &governanceAPI{
		clones:  func() governanceClones { return govSource },
		connect: func(_ context.Context, _, _ string) (subcloneConn, error) { return govConnStub, nil },
		probe: func(string) (cloning.BlockCloningProbe, error) {
			return cloning.BlockCloningProbe{ZFSVersion: "zfs-2.3.1-1\nzfs-kmod-2.3.1-1", BlockCloning: "enabled", BcloneEnabled: "1"}, nil
		},
		authorize: s.authorizeCloneAccess,
		policy:    governance.NewPolicyStore(models.QuotaPolicy{}),
		stamper:   governance.NewStamper(nil),
		subclones: cloning.NewSubcloneRegistry(),
		now:       time.Now,
	}
	govAPI.subclones.Put(models.SubcloneInfo{
		Name:       "db_1",
		CloneID:    aliceClone.ID,
		TemplateDB: "app_template",
		Status:     cloning.SubcloneStatusReady,
	})
	govAPI.register(router, authMW)

	// 3. Diff route.
	var diffInspectCalls []inspectCall
	dh := &diffHandler{
		inspect: fakeInspector(map[string]*diff.Inspection{
			aliceClone.ID: diffInspection("users"),
			bobClone.ID:   diffInspection("users"),
		}, &diffInspectCalls),
		listClones: func() []*models.Clone { return []*models.Clone{aliceClone, bobClone} },
		getClone: func(id string) (*models.Clone, error) {
			if c, ok := clonesByID[id]; ok {
				return c, nil
			}

			return nil, errors.New("not found")
		},
		authorize: s.authorizeCloneAccess,
		now:       time.Now,
	}
	router.HandleFunc("/diff", authMW.Authorized(dh.diffClones)).Methods(http.MethodPost)

	// 4. Upgrade v5 routes.
	v5Exec := &fakeV5Executor{explain: `[{"Plan": {"Node Type": "Seq Scan", "Relation Name": "orders", "Alias": "orders", "Total Cost": 10}, "Execution Time": 1}]`}
	v5API := &upgradeV5API{
		clones:      fakeV5Clones(clonesByID),
		targetMajor: func() (int, error) { return 18, nil },
		sourceMajor: func(c *models.Clone) string { return c.DBVersion },
		startUpgrade: func(_ *models.Clone) (models.CloneUpgradePlan, error) {
			return models.CloneUpgradePlan{TargetVersion: 18}, nil
		},
		connect: func(_ context.Context, _ *models.Clone) (upgrade.PGExecutor, func(), error) {
			return v5Exec, func() {}, nil
		},
		authorize: s.authorizeCloneAccess,
		history:   cloud.NewPlanHistoryStore(0, 0, nil),
		verifier:  &upgrade.Verifier{},
		maxJump:   maxUpgradeMajorJump,
	}
	v5API.register(router, authMW)

	// 5. Checkpoint routes.
	cpSvc := &fakeCheckpointService{}
	cpHandlers := checkpointHandlers{
		svc: cpSvc,
		getClone: func(id string) (*models.Clone, error) {
			if c, ok := clonesByID[id]; ok {
				return c, nil
			}

			return nil, errors.New("not found")
		},
		authorize:  s.authorizeCloneAccess,
		isObserved: func(string) bool { return false },
	}
	cpHandlers.register(router, authMW)

	routes := []struct {
		name   string
		method string
		path   string
		body   string
	}{
		{name: "verdict verify-migration", method: http.MethodPost, path: "/clone/alice-clone/verify-migration", body: `{"sql":"SELECT 1;"}`},
		{name: "subclones create", method: http.MethodPost, path: "/clone/alice-clone/subclones", body: `{"count":1}`},
		{name: "subclones list", method: http.MethodGet, path: "/clone/alice-clone/subclones"},
		{name: "subclones reset", method: http.MethodPost, path: "/clone/alice-clone/subclones/db_1/reset"},
		{name: "subclones delete", method: http.MethodDelete, path: "/clone/alice-clone/subclones/db_1"},
		{name: "diff as sourceCloneId", method: http.MethodPost, path: "/diff", body: `{"sourceCloneId":"alice-clone","targetCloneId":"bob-clone"}`},
		{name: "diff as targetCloneId", method: http.MethodPost, path: "/diff", body: `{"sourceCloneId":"bob-clone","targetCloneId":"alice-clone"}`},
		{name: "upgrade preflight", method: http.MethodPost, path: "/clone/alice-clone/upgrade/preflight", body: `{}`},
		{name: "upgrade skip-release", method: http.MethodPost, path: "/clone/alice-clone/upgrade/skip-release", body: `{"dryRun":true}`},
		{name: "upgrade verify target", method: http.MethodPost, path: "/clone/alice-clone/upgrade/verify", body: `{"skipAmcheck":true}`},
		{name: "upgrade verify baseline", method: http.MethodPost, path: "/clone/bob-clone/upgrade/verify", body: `{"baselineCloneId":"alice-clone","skipAmcheck":true}`},
		{name: "checkpoint create", method: http.MethodPost, path: "/clone/alice-clone/checkpoint", body: `{"name":"cp2"}`},
		{name: "checkpoints list", method: http.MethodGet, path: "/clone/alice-clone/checkpoints"},
		{name: "checkpoint list singular", method: http.MethodGet, path: "/clone/alice-clone/checkpoint"},
		{name: "checkpoint rewind", method: http.MethodPost, path: "/clone/alice-clone/checkpoint/cp1/rewind"},
		{name: "checkpoint delete", method: http.MethodDelete, path: "/clone/alice-clone/checkpoint/cp1"},
	}

	for _, rt := range routes {
		t.Run("non-owner personal token rejected 403 on "+rt.name, func(t *testing.T) {
			cpSvc.calls = nil
			diffInspectCalls = nil

			req := httptest.NewRequest(rt.method, rt.path, strings.NewReader(rt.body))
			req.Header.Set(mw.VerificationTokenHeader, "bob-token")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)

			assert.Equal(t, http.StatusForbidden, rec.Code, "body: %s", rec.Body.String())
			assert.Empty(t, cpSvc.calls)
			assert.Empty(t, diffInspectCalls)
		})
	}

	// Verify owner (alice-token) and admin (shared verification token) are NOT rejected with 403.
	t.Run("owner personal token allowed on own clone", func(t *testing.T) {
		for _, tc := range []struct {
			method string
			path   string
			body   string
		}{
			{http.MethodPost, "/clone/alice-clone/verify-migration", `{"sql":"SELECT 1;"}`},
			{http.MethodGet, "/clone/alice-clone/subclones", ""},
			{http.MethodPost, "/clone/alice-clone/upgrade/preflight", `{}`},
			{http.MethodGet, "/clone/alice-clone/checkpoints", ""},
		} {
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			req.Header.Set(mw.VerificationTokenHeader, "alice-token")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)

			assert.Equal(t, http.StatusOK, rec.Code, "%s %s: %s", tc.method, tc.path, rec.Body.String())
		}
	})

	t.Run("admin shared token allowed on any owned clone", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/diff", strings.NewReader(`{"sourceCloneId":"alice-clone","targetCloneId":"bob-clone"}`))
		req.Header.Set(mw.VerificationTokenHeader, adminToken)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	})
}
