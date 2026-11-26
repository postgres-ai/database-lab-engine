/*
2026 © Postgres.ai
*/

package srv

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/mux"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/internal/platform"
	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/engine/postgres/physical"
	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/parity"
	srvCfg "gitlab.com/postgres-ai/database-lab/v3/internal/srv/config"
	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/mw"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

func TestParityEndpoints(t *testing.T) {
	reg := prometheus.NewRegistry()
	s := &Server{
		Config: &srvCfg.Config{
			VerificationToken: "secret-token",
			SyncAlerts: srvCfg.SyncAlerts{
				WarnLagSeconds:     30,
				CriticalLagSeconds: 120,
				StallIntervals:     2,
			},
		},
		Platform:        &platform.Service{},
		metricsRegistry: reg,
	}
	router := s.newRouter()

	t.Run("GET /parity/matrix requires authorization", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/parity/matrix", nil)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusUnauthorized, rec.Code)
	})

	t.Run("GET /parity/matrix returns PG19 extensions and glibc matrix", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/parity/matrix", nil)
		req.Header.Set(mw.VerificationTokenHeader, "secret-token")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)

		var resp ParityMatrixResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Contains(t, resp.SupportedPGMajors, 19)
		assert.Equal(t, []string{"linux/amd64", "linux/arm64"}, resp.SupportedArches)
		assert.NotEmpty(t, resp.PG19Extensions)
		assert.GreaterOrEqual(t, len(resp.GlibcMatrix), 5)
	})

	t.Run("POST /parity/check validates PG19, minor version, glibc, real image tag, and word-boundary PII", func(t *testing.T) {
		payload := ParityCheckRequest{
			SourceVersion:          "19beta1",
			TargetVersion:          "19.0",
			MinorPolicy:            "strict",
			CollationProvider:      "c",
			SourceCollationVersion: "2.41",
			TargetGlibcVersion:     "2.36",
			Extensions:             []string{"pg_stat_statements", "pgvector", "postgis"},
			DatabaseSizeBytes:      150 * (1 << 30),
			Arch:                   "linux/arm64",
			Columns: []parity.ColumnMeta{
				{Schema: "public", Table: "accounts", Column: "email", DataType: "text"},
				{Schema: "public", Table: "accounts", Column: "rating", DataType: "int"},
				{Schema: "public", Table: "accounts", Column: "settings", DataType: "jsonb"},
				{Schema: "public", Table: "accounts", Column: "user_tin", DataType: "text"},
			},
		}

		body, err := json.Marshal(payload)
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodPost, "/parity/check", bytes.NewReader(body))
		req.Header.Set(mw.VerificationTokenHeader, "secret-token")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)

		var resp ParityCheckResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))

		assert.Equal(t, "physical", resp.Enriched.RecommendedMode)
		assert.Equal(t, "postgresai/extended-postgres:19", resp.Enriched.RecommendedImage)
		require.NotNil(t, resp.Enriched.CustomBuildArgs)
		assert.Equal(t, "trixie", resp.Enriched.CustomBuildArgs.OSDistro)
		assert.Len(t, resp.Enriched.PIIHints, 2)

		require.NotNil(t, resp.MinorCheck)
		assert.False(t, resp.MinorCheck.Compatible)
		assert.Equal(t, "block", resp.MinorCheck.Action)

		assert.False(t, resp.CollationCheck.Match)
		assert.True(t, resp.CollationCheck.IndexCorruptionRisk)

		require.NotNil(t, resp.PG19Extensions)
		assert.False(t, resp.PG19Extensions.ReadyForPG19)
	})

	t.Run("POST /parity/check handles ICU collation without false glibc corruption alarm", func(t *testing.T) {
		payload := ParityCheckRequest{
			SourceVersionNum:       170006,
			CollationProvider:      "icu",
			SourceCollationVersion: "153.120",
			TargetGlibcVersion:     "2.36",
		}

		body, err := json.Marshal(payload)
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodPost, "/parity/check", bytes.NewReader(body))
		req.Header.Set(mw.VerificationTokenHeader, "secret-token")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)

		var resp ParityCheckResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.True(t, resp.CollationCheck.Match)
		assert.False(t, resp.CollationCheck.IndexCorruptionRisk)
		assert.Equal(t, "none", resp.CollationCheck.RiskLevel)
		assert.Equal(t, "postgresai/extended-postgres:17-0.7.0", resp.Enriched.RecommendedImage)
	})

	t.Run("POST /parity/check rejects invalid requests", func(t *testing.T) {
		invalidBodies := []string{
			`{`,
			`{}`,
			`{"source_version":"17.6","minor_policy":"bogus"}`,
			`{"source_version":"not-a-version"}`,
			`{"source_version":"17.6","target_version":"not-a-version"}`,
		}

		for _, payload := range invalidBodies {
			req := httptest.NewRequest(http.MethodPost, "/parity/check", bytes.NewReader([]byte(payload)))
			req.Header.Set(mw.VerificationTokenHeader, "secret-token")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			assert.Equal(t, http.StatusBadRequest, rec.Code, "payload: %s", payload)
		}
	})

	t.Run("GET /sync/health omits io_method for PG17 and undetected major, enables for PG18+", func(t *testing.T) {
		reqUnknown := httptest.NewRequest(http.MethodGet, "/sync/health?host_ram_gb=256", nil)
		reqUnknown.Header.Set(mw.VerificationTokenHeader, "secret-token")
		recUnknown := httptest.NewRecorder()
		router.ServeHTTP(recUnknown, reqUnknown)
		require.Equal(t, http.StatusOK, recUnknown.Code)

		var respUnknown SyncHealthResponse
		require.NoError(t, json.Unmarshal(recUnknown.Body.Bytes(), &respUnknown))
		assert.True(t, respUnknown.Health.Healthy)
		assert.Equal(t, 0, respUnknown.TuningRecommendation.PGMajor)
		assert.Empty(t, respUnknown.TuningRecommendation.IOMethod)

		reqPG17 := httptest.NewRequest(http.MethodGet, "/sync/health?host_ram_gb=128&pg_major=17", nil)
		reqPG17.Header.Set(mw.VerificationTokenHeader, "secret-token")
		recPG17 := httptest.NewRecorder()
		router.ServeHTTP(recPG17, reqPG17)
		require.Equal(t, http.StatusOK, recPG17.Code)

		var respPG17 SyncHealthResponse
		require.NoError(t, json.Unmarshal(recPG17.Body.Bytes(), &respPG17))
		assert.Equal(t, 17, respPG17.TuningRecommendation.PGMajor)
		assert.Empty(t, respPG17.TuningRecommendation.IOMethod)

		reqPG19 := httptest.NewRequest(http.MethodGet, "/sync/health?host_ram_gb=256&pg_major=19", nil)
		reqPG19.Header.Set(mw.VerificationTokenHeader, "secret-token")
		recPG19 := httptest.NewRecorder()
		router.ServeHTTP(recPG19, reqPG19)
		require.Equal(t, http.StatusOK, recPG19.Code)

		var respPG19 SyncHealthResponse
		require.NoError(t, json.Unmarshal(recPG19.Body.Bytes(), &respPG19))
		assert.Equal(t, "48GB", respPG19.TuningRecommendation.SharedBuffers)
		assert.Equal(t, "worker", respPG19.TuningRecommendation.IOMethod)
		assert.Equal(t, "8K", respPG19.TuningRecommendation.ZFS.DataRecordsize)
	})

	t.Run("POST /sync/health/sample updates persistent monitor, samples history, and Prometheus metrics", func(t *testing.T) {
		pgUp := true
		body, err := json.Marshal(SyncHealthSampleRequest{
			ReplayLagSeconds: 180,
			WALBacklogBytes:  512 << 20,
			LastReplayedLSN:  "0/5000000",
			PostgresUp:       &pgUp,
			RecordRestart:    true,
		})
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodPost, "/sync/health/sample?pg_major=18", bytes.NewReader(body))
		req.Header.Set(mw.VerificationTokenHeader, "secret-token")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)

		var postResp SyncHealthResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &postResp))
		assert.False(t, postResp.Health.Healthy)
		assert.Equal(t, physical.SyncSeverityCritical, postResp.Health.Severity)
		assert.Equal(t, uint64(1), postResp.Health.Restarts)
		assert.Len(t, postResp.Samples, 1)

		// subsequent GET /sync/health observes the same persistent monitor state and recorded samples.
		getReq := httptest.NewRequest(http.MethodGet, "/sync/health?pg_major=18", nil)
		getReq.Header.Set(mw.VerificationTokenHeader, "secret-token")
		getRec := httptest.NewRecorder()
		router.ServeHTTP(getRec, getReq)
		require.Equal(t, http.StatusOK, getRec.Code)

		var getResp SyncHealthResponse
		require.NoError(t, json.Unmarshal(getRec.Body.Bytes(), &getResp))
		assert.False(t, getResp.Health.Healthy)
		assert.Equal(t, uint64(1), getResp.Health.Restarts)
		assert.Equal(t, 180.0, getResp.Health.ReplayLagSeconds)
		assert.Len(t, getResp.Samples, 1)

		// verify prometheus registry exposes all 4 sync reliability metrics with live values.
		families, err := reg.Gather()
		require.NoError(t, err)

		gotMetrics := make(map[string]float64, len(families))
		for _, mf := range families {
			if len(mf.GetMetric()) == 0 {
				continue
			}

			m := mf.GetMetric()[0]
			switch {
			case m.GetGauge() != nil:
				gotMetrics[mf.GetName()] = m.GetGauge().GetValue()
			case m.GetCounter() != nil:
				gotMetrics[mf.GetName()] = m.GetCounter().GetValue()
			}
		}

		assert.Equal(t, 180.0, gotMetrics["dblab_sync_replay_lag_seconds"])
		assert.Equal(t, float64(512<<20), gotMetrics["dblab_sync_wal_backlog_bytes"])
		assert.Equal(t, 1.0, gotMetrics["dblab_sync_restarts_total"])
		assert.Equal(t, 0.0, gotMetrics["dblab_sync_healthy"])

		// invalid JSON body returns 400.
		badReq := httptest.NewRequest(http.MethodPost, "/sync/health/sample", bytes.NewReader([]byte(`{`)))
		badReq.Header.Set(mw.VerificationTokenHeader, "secret-token")
		badRec := httptest.NewRecorder()
		router.ServeHTTP(badRec, badReq)
		assert.Equal(t, http.StatusBadRequest, badRec.Code)
	})
}

func TestSyncHealthSample_RequiresAdminToken(t *testing.T) {
	s := &Server{
		Config:   &srvCfg.Config{VerificationToken: "admin-secret"},
		Platform: &platform.Service{},
	}

	// Verify route wiring with a real personal-token verifier accepting "personal-user-token".
	r := mux.NewRouter().StrictSlash(true)
	authMW := mw.NewAuth(s.verificationToken, fakePersonalTokenVerifier{"personal-user-token": "dev@example.com"})
	s.registerParityRoutes(r, authMW)

	// Also verify Server.newRouter() enforces AdminMW on /sync/health/sample.
	fullRouter := s.newRouter()

	payload := `{"replay_lag_seconds":0,"wal_backlog_bytes":0,"last_replayed_lsn":"0/100"}`

	t.Run("rejects personal token with 401", func(t *testing.T) {
		for _, router := range []*mux.Router{r, fullRouter} {
			req := httptest.NewRequest(http.MethodPost, "/sync/health/sample", bytes.NewReader([]byte(payload)))
			req.Header.Set(mw.VerificationTokenHeader, "personal-user-token")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)

			assert.Equal(t, http.StatusUnauthorized, rec.Code)
			assert.Contains(t, rec.Body.String(), "personal tokens are not accepted")
		}
	})

	t.Run("accepts admin shared verification token with 200", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/sync/health/sample", bytes.NewReader([]byte(payload)))
		req.Header.Set(mw.VerificationTokenHeader, "admin-secret")
		rec := httptest.NewRecorder()
		fullRouter.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	})

	t.Run("GET /sync/health still allows personal token", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/sync/health", nil)
		req.Header.Set(mw.VerificationTokenHeader, "personal-user-token")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	})
}

func TestSyncMonitorWebhookWiring(t *testing.T) {
	var (
		mu   sync.Mutex
		hits int
	)

	hookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer hookSrv.Close()

	t.Setenv("DBLAB_SYNC_WEBHOOK_URL", hookSrv.URL)
	t.Setenv("DBLAB_SYNC_CRITICAL_LAG_SECONDS", "50")

	s := &Server{
		Config: &srvCfg.Config{
			VerificationToken: "secret-token",
			SyncAlerts: srvCfg.SyncAlerts{
				WarnLagSeconds:       10,
				WarnBacklogBytes:     1024,
				CriticalBacklogBytes: 4096,
			},
		},
		Platform: &platform.Service{},
	}
	router := s.newRouter()

	body, err := json.Marshal(SyncHealthSampleRequest{ReplayLagSeconds: 75})
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodPost, "/sync/health/sample", bytes.NewReader(body))
	req.Header.Set(mw.VerificationTokenHeader, "secret-token")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)

	mu.Lock()
	assert.Equal(t, 1, hits)
	mu.Unlock()
}

func TestSyncHealthHelpersAndPoller(t *testing.T) {
	t.Run("sampleFromSyncStatus handles error, OK, Down, and nil", func(t *testing.T) {
		errSample := sampleFromSyncStatus(nil, errors.New("sync unreachable"))
		assert.False(t, errSample.PostgresUp)

		okSample := sampleFromSyncStatus(&models.Sync{
			Status:          models.Status{Code: models.SyncStatusOK},
			ReplicationLag:  42,
			LastReplayedLsn: "0/1234",
		}, nil)
		assert.True(t, okSample.PostgresUp)
		assert.Equal(t, 42.0, okSample.ReplayLagSeconds)
		assert.Equal(t, "0/1234", okSample.LastReplayedLSN)

		downSample := sampleFromSyncStatus(&models.Sync{
			Status: models.Status{Code: models.SyncStatusDown},
		}, nil)
		assert.False(t, downSample.PostgresUp)

		nilSample := sampleFromSyncStatus(nil, nil)
		assert.True(t, nilSample.PostgresUp)
	})

	t.Run("parsePGMajorHint resolves detected version, image tag fallback, and unknown", func(t *testing.T) {
		assert.Equal(t, 17, parsePGMajorHint("17.6", "postgresai/extended-postgres:18-0.7.0"))
		assert.Equal(t, 16, parsePGMajorHint("unknown", "postgresai/extended-postgres:16-0.7.0"))
		assert.Equal(t, 0, parsePGMajorHint("", "custom:latest"))
	})

	t.Run("runSyncHealthPoller ticks and exits cleanly on cancel", func(t *testing.T) {
		s := &Server{Config: &srvCfg.Config{}}
		ctx, cancel := context.WithCancel(context.Background())

		done := make(chan struct{})
		go func() {
			s.runSyncHealthPoller(ctx, 5*time.Millisecond)
			close(done)
		}()

		time.Sleep(15 * time.Millisecond)
		cancel()

		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("sync health poller did not stop after context cancel")
		}
	})
}
