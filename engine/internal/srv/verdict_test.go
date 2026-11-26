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

	t.Run("safe migration returns 200 pass JSON contract", func(t *testing.T) {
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

	t.Run("null body returns 400", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/verify-migration/analyze", strings.NewReader("null"))
		req.Header.Set(mw.VerificationTokenHeader, "secret-token")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusBadRequest, rec.Code)
	})
}

func TestVerdictRoutes_CloneVerifyMigrationEndpoint(t *testing.T) {
	origOpen := openVerdictDB
	origGet := getVerdictClone
	origReset := resetVerdictClone
	t.Cleanup(func() {
		openVerdictDB = origOpen
		getVerdictClone = origGet
		resetVerdictClone = origReset
	})

	s := &Server{Config: &srvCfg.Config{}}
	router := s.newRouter()

	t.Run("executes migration, detects rewrite, and returns full JSON contract", func(t *testing.T) {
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
		resetVerdictClone = func(_ *Server, cloneID string) error {
			assert.Equal(t, "clone-1", cloneID)
			resetCalled = true
			closedBeforeReset = stubDB.closed
			return nil
		}

		body := `{"sql":"ALTER TABLE public.payments ADD COLUMN extra text;","db_name":"custom_db","reset_after":true}`
		req := httptest.NewRequest(http.MethodPost, "/clone/clone-1/verify-migration", strings.NewReader(body))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		assert.True(t, resetCalled, "expected clone reset when reset_after is true")
		assert.True(t, closedBeforeReset, "expected DB connections to be closed before clone reset")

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

	t.Run("invalid timeout returns 400 with exit_code 2 before clone lookup", func(t *testing.T) {
		lookupCalled := false
		getVerdictClone = func(_ *Server, _ string) (*models.Clone, string, error) {
			lookupCalled = true
			return nil, "", errors.New("should not be called")
		}

		req := httptest.NewRequest(http.MethodPost, "/clone/clone-1/verify-migration",
			strings.NewReader(`{"sql":"SELECT 1;","lock_timeout":"not-a-duration"}`))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		require.Equal(t, http.StatusBadRequest, rec.Code)
		assert.False(t, lookupCalled)

		var verdict models.MigrationVerdict
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &verdict))
		assert.Equal(t, models.ExitCodeInvalidRequest, verdict.ExitCode)
	})
}
