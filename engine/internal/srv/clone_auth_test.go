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
	"net/url"
	"os"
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
	"gitlab.com/postgres-ai/database-lab/v3/pkg/client/dblabapi/types"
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
		{name: "clone provenance", method: http.MethodGet, path: "/governance/provenance/alice-clone"},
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
			{http.MethodGet, "/governance/provenance/alice-clone", ""},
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

func TestFilterAuthorizedClones(t *testing.T) {
	aliceClone := &models.Clone{ID: "c-alice", DB: models.Database{OwnerUser: "alice@example.com"}}
	bobClone := &models.Clone{ID: "c-bob", DB: models.Database{OwnerUser: "bob@example.com"}}
	sharedClone := &models.Clone{ID: "c-shared"}
	all := []*models.Clone{aliceClone, bobClone, sharedClone}

	t.Run("admin without identity sees all clones", func(t *testing.T) {
		got := filterAuthorizedClones(context.Background(), all)
		assert.Equal(t, all, got)
	})

	t.Run("personal token caller sees only own and unowned clones", func(t *testing.T) {
		ctx := mw.WithUserIdentity(context.Background(), platform.UserIdentity{Email: "alice@example.com"})
		got := filterAuthorizedClones(ctx, all)
		assert.Equal(t, []*models.Clone{aliceClone, sharedClone}, got)
	})

	t.Run("non-matching personal token caller sees empty non-nil slice when all clones owned", func(t *testing.T) {
		ctx := mw.WithUserIdentity(context.Background(), platform.UserIdentity{Email: "charlie@example.com"})
		got := filterAuthorizedClones(ctx, []*models.Clone{aliceClone, bobClone})
		require.NotNil(t, got)
		assert.Empty(t, got)
	})
}

func TestPersonalTokenRouteOwnershipAndPrivacy(t *testing.T) {
	env := newGitLabCompatEnv(t)
	ctx := context.Background()

	// Create Alice's clone (owned by alice@gitlab.example), Bob's clone (owned by bob@gitlab.example),
	// and a shared unowned clone — all from compatSecondSnapID.
	createReadyClone := func(id, owner string) {
		t.Helper()

		_, err := env.server.Cloning.CreateClone(&types.CloneCreateRequest{
			ID:       id,
			Branch:   "main",
			Snapshot: &types.SnapshotCloneFieldRequest{ID: compatSecondSnapID},
			DB: &types.DatabaseRequest{
				Username:  "pguser_" + strings.ReplaceAll(id, "-", "_"),
				Password:  "StrongClonePassword!2026",
				DBName:    "gitlabhq_production",
				OwnerUser: owner,
			},
		})
		require.NoError(t, err)

		require.Eventually(t, func() bool {
			cl, getErr := env.server.Cloning.GetClone(id)
			return getErr == nil && cl.Status.Code != models.StatusCreating
		}, 5*time.Second, 10*time.Millisecond)
		require.NoError(t, env.server.Cloning.UpdateCloneStatus(id, models.Status{Code: models.StatusOK}))

		cl, err := env.server.Cloning.GetClone(id)
		require.NoError(t, err)
		require.Equal(t, owner, cl.DB.OwnerUser)
	}

	createReadyClone("alice-clone-1", "alice@gitlab.example")
	createReadyClone("bob-secret-clone", "bob@gitlab.example")
	createReadyClone("shared-clone-1", "")

	// Populate ZFS clones property on compatSecondSnapID so branch log/commit and deleteSnapshot see all clones.
	env.zfsRunner.mu.Lock()
	env.zfsRunner.snapshots[compatSecondSnapID].clones = strings.Join([]string{
		compatPoolName + "/branch/main/alice-clone-1/r0",
		compatPoolName + "/branch/main/bob-secret-clone/r0",
		compatPoolName + "/branch/main/shared-clone-1/r0",
	}, ",")
	env.zfsRunner.datasets[compatPoolName+"/branch/main/alice-clone-1/r0"] = map[string]string{}
	env.zfsRunner.datasets[compatPoolName+"/branch/main/bob-secret-clone/r0"] = map[string]string{}
	env.zfsRunner.datasets[compatPoolName+"/branch/main/shared-clone-1/r0"] = map[string]string{}
	env.zfsRunner.mu.Unlock()

	require.NoError(t, env.server.Cloning.ReloadSnapshots())

	t.Run("observation endpoints require access to a live clone", func(t *testing.T) {
		const artifactType = "objects_size"
		for _, tc := range []struct {
			id       string
			wantCode int
		}{
			{id: "alice-clone-1", wantCode: http.StatusOK},
			{id: "bob-secret-clone", wantCode: http.StatusForbidden},
			{id: "destroyed-clone", wantCode: http.StatusNotFound},
		} {
			observed := observer.NewObservingClone(types.Config{}, nil)
			env.server.Observer.AddObservingClone(tc.id, "main", 0, 0, observed)
			observed.AddArtifact(1)

			artifactPath := observed.BuildArtifactPath(1, artifactType)
			require.NoError(t, os.MkdirAll(filepath.Dir(artifactPath), 0700))
			require.NoError(t, os.WriteFile(artifactPath, []byte(`{}`), 0600))
			summaryPath := filepath.Join(filepath.Dir(filepath.Dir(artifactPath)), "summary.json")
			require.NoError(t, os.WriteFile(summaryPath, []byte(`{}`), 0600))

			for _, path := range []string{
				"/observation/summary/" + tc.id + "/1",
				"/observation/download?clone_id=" + tc.id + "&session_id=1&artifact_type=" + artifactType,
			} {
				code, _, body := env.rawRequest(t, http.MethodGet, path, compatPersonalToken, nil)
				assert.Equal(t, tc.wantCode, code, "%s: %s", path, body)
			}
		}

		env.server.onCloneDestroyed("destroyed-clone")
		_, err := env.server.Observer.GetObservingClone("destroyed-clone")
		require.Error(t, err)
	})

	t.Run("GET /clones filters other users clones", func(t *testing.T) {
		clones, err := env.personalClient.ListClones(ctx)
		require.NoError(t, err)

		ids := make([]string, 0, len(clones))
		for _, c := range clones {
			ids = append(ids, c.ID)
		}

		assert.Contains(t, ids, "alice-clone-1")
		assert.Contains(t, ids, "shared-clone-1")
		assert.NotContains(t, ids, "bob-secret-clone")
	})

	t.Run("GET /status filters cloning and pools[].cloneList", func(t *testing.T) {
		st, err := env.personalClient.Status(ctx)
		require.NoError(t, err)
		assert.Equal(t, uint64(2), st.Cloning.NumClones)

		for _, c := range st.Cloning.Clones {
			assert.NotEqual(t, "bob-secret-clone", c.ID)
		}

		require.NotEmpty(t, st.Pools)
		for _, p := range st.Pools {
			assert.NotContains(t, p.CloneList, "bob-secret-clone")
		}

		// Admin client still sees all 3 clones.
		adminSt, err := env.client.Status(ctx)
		require.NoError(t, err)
		assert.Equal(t, uint64(3), adminSt.Cloning.NumClones)
	})

	t.Run("GET /snapshots filters Snapshot.Clones and NumClones", func(t *testing.T) {
		snaps, err := env.personalClient.ListSnapshots(ctx)
		require.NoError(t, err)

		var target *models.Snapshot
		for _, sn := range snaps {
			if sn.ID == compatSecondSnapID {
				target = sn
				break
			}
		}

		require.NotNil(t, target)
		assert.Equal(t, 2, target.NumClones)
		assert.Contains(t, target.Clones, "alice-clone-1")
		assert.Contains(t, target.Clones, "shared-clone-1")
		assert.NotContains(t, target.Clones, "bob-secret-clone")

		// Admin client sees all 3 clones on the snapshot.
		adminSnaps, err := env.client.ListSnapshots(ctx)
		require.NoError(t, err)

		for _, sn := range adminSnaps {
			if sn.ID == compatSecondSnapID {
				assert.Equal(t, 3, sn.NumClones)
				assert.Contains(t, sn.Clones, "bob-secret-clone")
			}
		}
	})

	t.Run("GET /snapshot/{id} filters Snapshot.Clones and NumClones", func(t *testing.T) {
		code, _, body := env.rawRequest(t, http.MethodGet, "/snapshot/"+url.PathEscape(compatSecondSnapID), compatPersonalToken, nil)
		require.Equal(t, http.StatusOK, code, string(body))

		var sn models.Snapshot
		require.NoError(t, json.Unmarshal(body, &sn))
		assert.Equal(t, 2, sn.NumClones)
		assert.NotContains(t, sn.Clones, "bob-secret-clone")
		assert.NotContains(t, string(body), "bob-secret-clone")
	})

	t.Run("branch log and commit routes filter SnapshotDetails.Clones", func(t *testing.T) {
		code, _, logBody := env.rawRequest(t, http.MethodGet, "/branch/main/log", compatPersonalToken, nil)
		require.Equal(t, http.StatusOK, code, string(logBody))
		assert.NotContains(t, string(logBody), "bob-secret-clone")

		code, _, commitBody := env.rawRequest(t, http.MethodGet, "/branch/snapshot/"+url.PathEscape(compatSecondSnapID), compatPersonalToken, nil)
		require.Equal(t, http.StatusOK, code, string(commitBody))
		assert.NotContains(t, string(commitBody), "bob-secret-clone")
	})

	t.Run("DELETE /snapshot/{id} returns generic error without enumerating other users clone IDs", func(t *testing.T) {
		snapPath := "/snapshot/" + url.PathEscape(compatSecondSnapID)

		code, _, body := env.rawRequest(t, http.MethodDelete, snapPath, compatPersonalToken, nil)
		require.Equal(t, http.StatusBadRequest, code, string(body))
		assert.Contains(t, string(body), "dependent clones")
		assert.NotContains(t, string(body), "bob-secret-clone")

		codeForce, _, bodyForce := env.rawRequest(t, http.MethodDelete, snapPath+"?force=true", compatPersonalToken, nil)
		require.Equal(t, http.StatusForbidden, codeForce, string(bodyForce))
		assert.NotContains(t, string(bodyForce), "bob-secret-clone")
	})

	t.Run("POST /diff returns 403 on restricted clone for personal token", func(t *testing.T) {
		r := mux.NewRouter().StrictSlash(true)
		authMW := mw.NewAuth(env.server.verificationToken, fakePersonalTokenVerifier{
			compatPersonalToken: "alice@gitlab.example",
		})
		dh := &diffHandler{
			inspect: fakeInspector(map[string]*diff.Inspection{
				"alice-clone-1":  diffInspection("users"),
				"shared-clone-1": diffInspection("users"),
			}, nil),
			getClone: env.server.Cloning.GetClone,
			checkRestricted: func(_ context.Context, cloneID string) error {
				if cloneID == "alice-clone-1" {
					return models.New(models.ErrCodeForbidden, "restricted clone")
				}

				return nil
			},
			authorize: env.server.authorizeCloneAccess,
			now:       time.Now,
		}
		r.HandleFunc("/diff", authMW.Authorized(dh.diffClones)).Methods(http.MethodPost)

		req := httptest.NewRequest(http.MethodPost, "/diff", strings.NewReader(`{"sourceCloneId":"alice-clone-1","targetCloneId":"shared-clone-1"}`))
		req.Header.Set(mw.VerificationTokenHeader, compatPersonalToken)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	})
}
