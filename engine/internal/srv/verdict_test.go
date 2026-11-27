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
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/internal/observer"
	"gitlab.com/postgres-ai/database-lab/v3/internal/platform"
	srvCfg "gitlab.com/postgres-ai/database-lab/v3/internal/srv/config"
	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/mw"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

type stubMigrationDB struct {
	mu                sync.Mutex
	beforeRelations   []observer.RelationSnapshot
	afterRelations    []observer.RelationSnapshot
	beforeConstraints []observer.ConstraintSnapshot
	afterConstraints  []observer.ConstraintSnapshot
	relCalls          int
	conCalls          int
	execErr           error
	closed            bool
}

func (s *stubMigrationDB) BackendPID(_ context.Context) (int32, error) { return 101, nil }

func (s *stubMigrationDB) SnapshotRelations(_ context.Context) ([]observer.RelationSnapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.relCalls++
	if s.relCalls == 1 {
		return s.beforeRelations, nil
	}

	return s.afterRelations, nil
}

func (s *stubMigrationDB) SnapshotConstraints(_ context.Context) ([]observer.ConstraintSnapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.conCalls++
	if s.conCalls == 1 {
		return s.beforeConstraints, nil
	}

	return s.afterConstraints, nil
}

func (s *stubMigrationDB) SampleLocks(_ context.Context, _ int32) ([]observer.ActiveLockSample, error) {
	return nil, nil
}

func (s *stubMigrationDB) SetTimeout(_ context.Context, _, _ string) error { return nil }

func (s *stubMigrationDB) ExecStatement(_ context.Context, _ string) error { return s.execErr }

func (s *stubMigrationDB) Rollback(_ context.Context) (bool, error) { return false, nil }

func (s *stubMigrationDB) Close(_ context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.closed = true
	return nil
}

func TestVerdictRoutes_AnalyzeEndpoint(t *testing.T) {
	pl, err := platform.New(context.Background(), platform.Config{}, "instanceID")
	require.NoError(t, err)

	s := &Server{
		Config:   &srvCfg.Config{VerificationToken: "secret-token"},
		Platform: pl,
	}
	router := s.newRouter()

	t.Run("requires authorization token", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/verify-migration/analyze",
			strings.NewReader(`{"sql":"CREATE INDEX CONCURRENTLY idx_a ON users (id);"}`))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusUnauthorized, rec.Code)
	})

	t.Run("safe migration returns 200 pass JSON contract with exit_code 0", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/verify-migration/analyze",
			strings.NewReader(`{"sql":"CREATE INDEX CONCURRENTLY idx_a ON users (id);"}`))
		req.Header.Set(mw.VerificationTokenHeader, "secret-token")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		assert.Contains(t, rec.Header().Get("Content-Type"), "application/json")

		var raw map[string]interface{}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &raw))
		for _, key := range []string{"verdict", "exit_code", "execution_time_ms", "succeeded", "locks", "rewrites", "hazards", "invalid_constraints", "summary"} {
			_, exists := raw[key]
			assert.True(t, exists, "missing JSON field %q", key)
		}

		var verdict models.MigrationVerdict
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &verdict))
		assert.Equal(t, models.VerdictPass, verdict.Verdict)
		assert.Equal(t, models.ExitCodeOK, verdict.ExitCode)
		assert.True(t, verdict.Succeeded)
		assert.Empty(t, verdict.Hazards)
	})

	t.Run("warning hazard returns 200 warn with exit_code 0", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/verify-migration/analyze",
			strings.NewReader(`{"sql":"LOCK TABLE orders IN ACCESS EXCLUSIVE MODE;"}`))
		req.Header.Set(mw.VerificationTokenHeader, "secret-token")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)

		var verdict models.MigrationVerdict
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &verdict))
		assert.Equal(t, models.VerdictWarn, verdict.Verdict)
		assert.Equal(t, models.ExitCodeOK, verdict.ExitCode)
	})

	t.Run("non-concurrent index returns 200 with fail verdict and exit_code 4", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/verify-migration/analyze",
			strings.NewReader(`{"sql":"CREATE INDEX idx_a ON users (id);"}`))
		req.Header.Set(mw.VerificationTokenHeader, "secret-token")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)

		var verdict models.MigrationVerdict
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &verdict))
		assert.Equal(t, models.VerdictFail, verdict.Verdict)
		assert.Equal(t, models.ExitCodePolicyFailed, verdict.ExitCode)
		require.Len(t, verdict.Hazards, 1)
		assert.Equal(t, observer.HazardNonConcurrentIndex, verdict.Hazards[0].Code)
	})

	t.Run("empty sql returns 400 with exit_code 2", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/verify-migration/analyze",
			strings.NewReader(`{"sql":"   "}`))
		req.Header.Set(mw.VerificationTokenHeader, "secret-token")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		require.Equal(t, http.StatusBadRequest, rec.Code)

		var verdict models.MigrationVerdict
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &verdict))
		assert.Equal(t, models.VerdictFail, verdict.Verdict)
		assert.Equal(t, models.ExitCodeInvalidRequest, verdict.ExitCode)
	})

	t.Run("empty body, null body, and malformed json return 400", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			body *http.Request
		}{
			{name: "no body", body: httptest.NewRequest(http.MethodPost, "/verify-migration/analyze", http.NoBody)},
			{name: "null body", body: httptest.NewRequest(http.MethodPost, "/verify-migration/analyze", strings.NewReader("null"))},
			{name: "malformed json", body: httptest.NewRequest(http.MethodPost, "/verify-migration/analyze", strings.NewReader("{bad"))},
		} {
			t.Run(tc.name, func(t *testing.T) {
				tc.body.Header.Set(mw.VerificationTokenHeader, "secret-token")
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, tc.body)
				assert.Equal(t, http.StatusBadRequest, rec.Code)
			})
		}
	})
}

func TestVerdictRoutes_CloneVerifyMigrationEndpoint(t *testing.T) {
	origOpen := openVerdictDB
	origGet := getVerdictClone
	origCheckpoint := checkpointVerdictClone
	origRewind := rewindVerdictClone
	origDrop := dropVerdictCheckpoint
	origCheckUser := checkVerdictCloneUser
	t.Cleanup(func() {
		checkVerdictCloneUser = origCheckUser
		openVerdictDB = origOpen
		getVerdictClone = origGet
		checkpointVerdictClone = origCheckpoint
		rewindVerdictClone = origRewind
		dropVerdictCheckpoint = origDrop
	})

	checkpointVerdictClone = func(_ context.Context, _ *Server, _ string) (string, error) { return "pre-verify-test", nil }
	checkVerdictCloneUser = func(_ context.Context, _ *Server, _ string) error { return nil }

	pl, err := platform.New(context.Background(), platform.Config{}, "instanceID")
	require.NoError(t, err)

	authServer := &Server{
		Config:   &srvCfg.Config{VerificationToken: "secret-token"},
		Platform: pl,
	}
	authRouter := authServer.newRouter()

	s := &Server{Config: &srvCfg.Config{}}
	router := s.newRouter()

	t.Run("missing authorization token returns 401", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/clone/clone-1/verify-migration",
			strings.NewReader(`{"sql":"SELECT 1;"}`))
		rec := httptest.NewRecorder()
		authRouter.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusUnauthorized, rec.Code)
	})

	t.Run("executes migration, detects rewrite, resets clone, and returns exit_code 4", func(t *testing.T) {
		stubDB := &stubMigrationDB{
			beforeRelations: []observer.RelationSnapshot{
				{OID: 100, Schema: "public", Name: "payments", Relfilenode: 100, SizeBytes: 1024},
			},
			afterRelations: []observer.RelationSnapshot{
				{OID: 100, Schema: "public", Name: "payments", Relfilenode: 200, SizeBytes: 2048},
			},
		}

		resetCalled := false
		closedBeforeReset := false

		getVerdictClone = func(_ *Server, cloneID string) (*models.Clone, string, error) {
			if cloneID != "clone-1" {
				return nil, "", errors.New("not found")
			}

			return &models.Clone{ID: cloneID, DB: models.Database{Port: "6000", DBName: "app"}}, "/tmp/sock", nil
		}
		openVerdictDB = func(_ context.Context, clone *models.Clone, _ string) (observer.MigrationDB, error) {
			assert.Equal(t, "custom_db", clone.DB.DBName)
			return stubDB, nil
		}
		rewindVerdictClone = func(_ *Server, cloneID, checkpoint string) error {
			assert.Equal(t, "clone-1", cloneID)
			assert.Equal(t, "pre-verify-test", checkpoint)
			resetCalled = true
			closedBeforeReset = stubDB.closed
			return nil
		}

		body := `{"sql":"ALTER TABLE public.payments ADD COLUMN extra text;","db_name":"custom_db","reset_after":true}`
		req := httptest.NewRequest(http.MethodPost, "/clone/clone-1/verify-migration", strings.NewReader(body))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		assert.True(t, resetCalled, "expected a rewind to the checkpoint when reset_after is true")
		assert.True(t, closedBeforeReset, "expected DB connections to be closed before the rewind")

		var verdict models.MigrationVerdict
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &verdict))
		assert.Equal(t, models.VerdictFail, verdict.Verdict)
		assert.Equal(t, models.ExitCodePolicyFailed, verdict.ExitCode)
		assert.True(t, verdict.Succeeded)
		require.Len(t, verdict.Rewrites, 1)
		assert.Equal(t, uint32(100), verdict.Rewrites[0].OldRelfilenode)
		assert.Equal(t, uint32(200), verdict.Rewrites[0].NewRelfilenode)
		assert.Equal(t, int64(2048), verdict.Rewrites[0].SizeBytes)
	})

	t.Run("passing migration returns 200 with exit_code 0", func(t *testing.T) {
		stubDB := &stubMigrationDB{}

		getVerdictClone = func(_ *Server, cloneID string) (*models.Clone, string, error) {
			return &models.Clone{ID: cloneID, DB: models.Database{Port: "6000", DBName: "app"}}, "", nil
		}
		openVerdictDB = func(_ context.Context, clone *models.Clone, _ string) (observer.MigrationDB, error) {
			assert.Equal(t, "app", clone.DB.DBName)
			return stubDB, nil
		}

		req := httptest.NewRequest(http.MethodPost, "/clone/clone-1/verify-migration",
			strings.NewReader(`{"sql":"SELECT 1;"}`))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)

		var verdict models.MigrationVerdict
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &verdict))
		assert.Equal(t, models.VerdictPass, verdict.Verdict)
		assert.Equal(t, models.ExitCodeOK, verdict.ExitCode)
		assert.True(t, verdict.Succeeded)
		assert.True(t, stubDB.closed)
	})

	t.Run("reset_after failure appends CLONE_RESET_FAILED hazard and bumps pass to warn", func(t *testing.T) {
		stubDB := &stubMigrationDB{}

		getVerdictClone = func(_ *Server, cloneID string) (*models.Clone, string, error) {
			return &models.Clone{ID: cloneID, DB: models.Database{Port: "6000", DBName: "app"}}, "", nil
		}
		openVerdictDB = func(_ context.Context, _ *models.Clone, _ string) (observer.MigrationDB, error) {
			return stubDB, nil
		}
		rewindVerdictClone = func(_ *Server, _, _ string) error {
			return errors.New("zfs rollback failed")
		}

		req := httptest.NewRequest(http.MethodPost, "/clone/clone-1/verify-migration",
			strings.NewReader(`{"sql":"SELECT 1;","reset_after":true}`))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)

		var verdict models.MigrationVerdict
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &verdict))
		assert.Equal(t, models.VerdictWarn, verdict.Verdict)
		assert.Equal(t, models.ExitCodeOK, verdict.ExitCode)
		require.Len(t, verdict.Hazards, 1)
		assert.Equal(t, observer.HazardCloneResetFailed, verdict.Hazards[0].Code)
		assert.Equal(t, models.HazardSeverityWarning, verdict.Hazards[0].Severity)
		assert.Contains(t, verdict.Summary, "zfs rollback failed")
	})

	t.Run("a clone with a restricted user is refused before anything runs", func(t *testing.T) {
		opened := false

		getVerdictClone = func(_ *Server, cloneID string) (*models.Clone, string, error) {
			return &models.Clone{ID: cloneID, DB: models.Database{Port: "6000", DBName: "app"}}, "", nil
		}
		openVerdictDB = func(_ context.Context, _ *models.Clone, _ string) (observer.MigrationDB, error) {
			opened = true
			return &stubMigrationDB{}, nil
		}
		checkVerdictCloneUser = func(ctx context.Context, _ *Server, cloneID string) error {
			return refuseRestrictedClone(ctx, ownedCloneProvider{restricted: true}, cloneID)
		}

		t.Cleanup(func() {
			checkVerdictCloneUser = func(_ context.Context, _ *Server, _ string) error { return nil }
		})

		req := httptest.NewRequest(http.MethodPost, "/clone/clone-1/verify-migration", strings.NewReader(`{"sql":"SELECT 1;"}`))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		require.Equal(t, http.StatusForbidden, rec.Code)
		assert.Contains(t, rec.Body.String(), "restricted user")
		assert.False(t, opened)
	})

	t.Run("reset_after without a checkpoint refuses to run the migration", func(t *testing.T) {
		opened, rewound := false, false

		getVerdictClone = func(_ *Server, cloneID string) (*models.Clone, string, error) {
			return &models.Clone{ID: cloneID, DB: models.Database{Port: "6000", DBName: "app"}}, "", nil
		}
		openVerdictDB = func(_ context.Context, _ *models.Clone, _ string) (observer.MigrationDB, error) {
			opened = true
			return &stubMigrationDB{}, nil
		}
		checkpointVerdictClone = func(_ context.Context, _ *Server, _ string) (string, error) {
			return "", errors.New("checkpoints are not supported by this pool")
		}
		rewindVerdictClone = func(_ *Server, _, _ string) error {
			rewound = true
			return nil
		}

		t.Cleanup(func() {
			checkpointVerdictClone = func(_ context.Context, _ *Server, _ string) (string, error) { return "pre-verify-test", nil }
		})

		req := httptest.NewRequest(http.MethodPost, "/clone/clone-1/verify-migration",
			strings.NewReader(`{"sql":"DROP TABLE public.payments;","reset_after":true}`))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		require.Equal(t, http.StatusInternalServerError, rec.Code)
		assert.Contains(t, rec.Body.String(), errVerifyCheckpoint)
		assert.False(t, opened, "the migration must not run without a checkpoint to rewind to")
		assert.False(t, rewound)
	})

	t.Run("reset_after drops the checkpoint when the clone cannot be reached", func(t *testing.T) {
		dropped := ""

		getVerdictClone = func(_ *Server, cloneID string) (*models.Clone, string, error) {
			return &models.Clone{ID: cloneID, DB: models.Database{Port: "6000"}}, "", nil
		}
		openVerdictDB = func(_ context.Context, _ *models.Clone, _ string) (observer.MigrationDB, error) {
			return nil, errors.New("connection refused")
		}
		dropVerdictCheckpoint = func(_ *Server, _, checkpoint string) { dropped = checkpoint }

		req := httptest.NewRequest(http.MethodPost, "/clone/clone-1/verify-migration",
			strings.NewReader(`{"sql":"SELECT 1;","reset_after":true}`))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusInternalServerError, rec.Code)
		assert.Equal(t, "pre-verify-test", dropped)
	})

	t.Run("openVerdictDB failure returns 500", func(t *testing.T) {
		getVerdictClone = func(_ *Server, cloneID string) (*models.Clone, string, error) {
			return &models.Clone{ID: cloneID, DB: models.Database{Port: "6000"}}, "", nil
		}
		openVerdictDB = func(_ context.Context, _ *models.Clone, _ string) (observer.MigrationDB, error) {
			return nil, errors.New("connection refused")
		}

		req := httptest.NewRequest(http.MethodPost, "/clone/clone-1/verify-migration",
			strings.NewReader(`{"sql":"SELECT 1;"}`))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusInternalServerError, rec.Code)
	})

	t.Run("unknown clone returns 404", func(t *testing.T) {
		getVerdictClone = func(_ *Server, _ string) (*models.Clone, string, error) {
			return nil, "", errors.New("clone not found")
		}

		req := httptest.NewRequest(http.MethodPost, "/clone/does-not-exist/verify-migration",
			strings.NewReader(`{"sql":"SELECT 1;"}`))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusNotFound, rec.Code)
	})

	t.Run("a second verification on the same clone is refused while one is running", func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})

		getVerdictClone = func(_ *Server, cloneID string) (*models.Clone, string, error) {
			return &models.Clone{ID: cloneID, DB: models.Database{Port: "6000", DBName: "app"}}, "", nil
		}
		openVerdictDB = func(_ context.Context, clone *models.Clone, _ string) (observer.MigrationDB, error) {
			if clone.ID == "clone-busy" {
				close(started)
				<-release

				return nil, errors.New("connection refused")
			}

			return &stubMigrationDB{}, nil
		}

		verify := func(cloneID string) *httptest.ResponseRecorder {
			req := httptest.NewRequest(http.MethodPost, "/clone/"+cloneID+"/verify-migration", strings.NewReader(`{"sql":"SELECT 1;"}`))
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)

			return rec
		}

		first := make(chan *httptest.ResponseRecorder, 1)
		go func() { first <- verify("clone-busy") }()

		<-started

		refused := verify("clone-busy")
		require.Equal(t, http.StatusBadRequest, refused.Code)
		assert.Contains(t, refused.Body.String(), errVerifyInProgress)

		assert.Equal(t, http.StatusOK, verify("clone-other").Code, "a run on another clone must not be refused")

		close(release)
		assert.Equal(t, http.StatusInternalServerError, (<-first).Code)

		openVerdictDB = func(_ context.Context, _ *models.Clone, _ string) (observer.MigrationDB, error) {
			return &stubMigrationDB{}, nil
		}

		assert.Equal(t, http.StatusOK, verify("clone-busy").Code, "the clone must be free again after a failed run")
	})

	t.Run("invalid payloads return 400 before clone lookup", func(t *testing.T) {
		lookupCalled := false
		getVerdictClone = func(_ *Server, _ string) (*models.Clone, string, error) {
			lookupCalled = true
			return nil, "", errors.New("should not be called")
		}

		cases := []struct {
			name         string
			body         string
			noBody       bool
			wantExitCode int
		}{
			{name: "empty body", noBody: true},
			{name: "null body", body: "null"},
			{name: "malformed json", body: "{not-json"},
			{name: "empty sql", body: `{"sql":"   "}`, wantExitCode: models.ExitCodeInvalidRequest},
			{name: "invalid lock_timeout", body: `{"sql":"SELECT 1;","lock_timeout":"bad"}`, wantExitCode: models.ExitCodeInvalidRequest},
			{name: "invalid statement_timeout", body: `{"sql":"SELECT 1;","statement_timeout":"bad"}`, wantExitCode: models.ExitCodeInvalidRequest},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				lookupCalled = false

				var req *http.Request
				if tc.noBody {
					req = httptest.NewRequest(http.MethodPost, "/clone/clone-1/verify-migration", http.NoBody)
				} else {
					req = httptest.NewRequest(http.MethodPost, "/clone/clone-1/verify-migration", strings.NewReader(tc.body))
				}

				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, req)

				require.Equal(t, http.StatusBadRequest, rec.Code)
				assert.False(t, lookupCalled)

				if tc.wantExitCode != 0 {
					var verdict models.MigrationVerdict
					require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &verdict))
					assert.Equal(t, tc.wantExitCode, verdict.ExitCode)
				}
			})
		}
	})

	t.Run("empty clone ID returns 400", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/clone//verify-migration", strings.NewReader(`{"sql":"SELECT 1;"}`))
		rec := httptest.NewRecorder()
		s.verifyMigration(rec, req)

		assert.Equal(t, http.StatusBadRequest, rec.Code)
	})

	t.Run("default hooks reject nil cloning service", func(t *testing.T) {
		_, _, err := origGet(&Server{}, "clone-1")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "cloning service is not initialized")

		_, err = origCheckpoint(context.Background(), &Server{}, "clone-1")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "cloning service is not initialized")
	})
}
