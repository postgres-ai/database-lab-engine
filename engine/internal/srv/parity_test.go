/*
2026 © Postgres.ai
*/

package srv

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/internal/platform"
	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/parity"
	srvCfg "gitlab.com/postgres-ai/database-lab/v3/internal/srv/config"
	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/mw"
)

func TestParityEndpoints(t *testing.T) {
	s := &Server{
		Config: &srvCfg.Config{
			VerificationToken: "secret-token",
		},
		Platform: &platform.Service{},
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

	t.Run("POST /parity/check validates PG19, minor version, glibc, and PII", func(t *testing.T) {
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
		assert.Equal(t, "postgresai/extended-postgres:19beta1-glibc241", resp.Enriched.RecommendedImage)
		assert.Len(t, resp.Enriched.PIIHints, 1)

		require.NotNil(t, resp.MinorCheck)
		assert.False(t, resp.MinorCheck.Compatible)
		assert.Equal(t, "block", resp.MinorCheck.Action)

		assert.False(t, resp.CollationCheck.Match)
		assert.True(t, resp.CollationCheck.IndexCorruptionRisk)

		require.NotNil(t, resp.PG19Extensions)
		assert.False(t, resp.PG19Extensions.ReadyForPG19)
	})

	t.Run("POST /parity/check rejects missing source version", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/parity/check", bytes.NewReader([]byte(`{}`)))
		req.Header.Set(mw.VerificationTokenHeader, "secret-token")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusBadRequest, rec.Code)
	})

	t.Run("GET /sync/health returns health and high-RAM tuning recommendation", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/sync/health?host_ram_gb=256&pg_major=19", nil)
		req.Header.Set(mw.VerificationTokenHeader, "secret-token")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)

		var resp SyncHealthResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.True(t, resp.Health.Healthy)
		assert.Equal(t, "48GB", resp.TuningRecommendation.SharedBuffers)
		assert.Equal(t, "worker", resp.TuningRecommendation.IOMethod)
		assert.Equal(t, "8K", resp.TuningRecommendation.ZFS.DataRecordsize)
	})
}
