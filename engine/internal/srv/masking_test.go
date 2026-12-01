/*
2026 © Postgres.ai
*/

package srv

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/internal/logicalcdc"
	"gitlab.com/postgres-ai/database-lab/v3/internal/masking"
	"gitlab.com/postgres-ai/database-lab/v3/internal/platform"
	srvCfg "gitlab.com/postgres-ai/database-lab/v3/internal/srv/config"
	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/mw"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

func newMaskingTestServer(t *testing.T) *Server {
	t.Helper()

	pl, err := platform.New(context.Background(), platform.Config{}, "test-instance")
	require.NoError(t, err)

	return &Server{
		Config: &srvCfg.Config{
			VerificationToken: "secret-token",
		},
		Platform: pl,
	}
}

func testMaskingSchema() *models.DatabaseSchema {
	return &models.DatabaseSchema{
		Tables: []models.TableSchema{
			{
				Schema:     "public",
				Name:       "users",
				PrimaryKey: []string{"id"},
				Columns: []models.ColumnSchema{
					{Name: "id", DataType: "bigint", Nullable: false},
					{Name: "email", DataType: "varchar(255)", Nullable: false, SampleValues: []string{"person@prod.example.com"}},
					{Name: "created_at", DataType: "timestamptz", Nullable: false},
				},
			},
			{
				Schema:     "public",
				Name:       "orders",
				PrimaryKey: []string{"id"},
				Columns: []models.ColumnSchema{
					{Name: "id", DataType: "bigint", Nullable: false},
					{Name: "user_id", DataType: "bigint", Nullable: false},
					{Name: "created_at", DataType: "timestamptz", Nullable: false},
				},
				ForeignKeys: []models.ForeignKey{
					{
						Name:              "orders_user_id_fkey",
						Columns:           []string{"user_id"},
						ReferencedSchema:  "public",
						ReferencedTable:   "users",
						ReferencedColumns: []string{"id"},
					},
				},
			},
		},
	}
}

func TestMaskingRoutes_ValidateDiscoverSubsetAndCDCStatus(t *testing.T) {
	s := newMaskingTestServer(t)
	router := s.newRouter()

	// Auth check: missing token must return 401.
	unauthReq := httptest.NewRequest(http.MethodGet, "/cdc/status", nil)
	unauthRec := httptest.NewRecorder()
	router.ServeHTTP(unauthRec, unauthReq)
	assert.Equal(t, http.StatusUnauthorized, unauthRec.Code)

	t.Run("POST /masking/validate returns synthetic dry-run report and provenance", func(t *testing.T) {
		body, err := json.Marshal(maskingValidateRequest{
			ConfigYAML: `
version: "1"
salt_env: DBLAB_MASKING_SALT
git_sha: "abc123"
rules:
  - table: public.users
    column: id
    transform: deterministic_fk_hash
    fk_group: uid
  - table: public.orders
    column: user_id
    transform: deterministic_fk_hash
    fk_group: uid
  - table: public.users
    column: email
    transform: format_preserving_email
`,
			Schema: testMaskingSchema(),
		})
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodPost, "/masking/validate", bytes.NewReader(body))
		req.Header.Set(mw.VerificationTokenHeader, "secret-token")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)

		var report masking.DryRunReport
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &report))
		assert.True(t, report.Valid)
		assert.Len(t, report.Provenance.MaskingPolicySHA, 64)
		assert.NotContains(t, rec.Body.String(), "person@prod.example.com")
	})

	t.Run("POST /masking/discover drafts GitOps YAML", func(t *testing.T) {
		body, err := json.Marshal(maskingDiscoverRequest{
			Schema: testMaskingSchema(),
		})
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodPost, "/masking/discover", bytes.NewReader(body))
		req.Header.Set(mw.VerificationTokenHeader, "secret-token")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)

		var res masking.DiscoveryResult
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &res))
		require.NotEmpty(t, res.Findings)
		assert.Contains(t, res.DraftYAML, "format_preserving_email")
		assert.NotContains(t, res.DraftYAML, "person@prod.example.com")
	})

	t.Run("POST /masking/subset-plan returns FK-closed plan", func(t *testing.T) {
		body, err := json.Marshal(maskingSubsetPlanRequest{
			Subsetting: &models.SubsettingConfig{
				Mode:       models.SubsettingModeTimeWindow,
				Days:       14,
				RootTables: []string{"orders"},
				FKClosure:  true,
			},
			Schema: testMaskingSchema(),
		})
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodPost, "/masking/subset-plan", bytes.NewReader(body))
		req.Header.Set(mw.VerificationTokenHeader, "secret-token")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)

		var plan masking.SubsetPlan
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &plan))
		assert.ElementsMatch(t, []string{"public.users", "public.orders"}, plan.IncludedTables)
		assert.Equal(t, []string{"public.users", "public.orders"}, plan.LoadOrder)
	})

	t.Run("GET /cdc/status uses persistent server-owned tracker with sample recording and pause/alert state", func(t *testing.T) {
		fetchStatus := func() models.CDCStatus {
			req := httptest.NewRequest(http.MethodGet, "/cdc/status", nil)
			req.Header.Set(mw.VerificationTokenHeader, "secret-token")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			require.Equal(t, http.StatusOK, rec.Code)

			var st models.CDCStatus
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &st))
			return st
		}

		// Configure persistent server-owned guard.
		s.CDCTracker().ConfigureGuard(logicalcdc.SlotGuardConfig{
			SlotName: "dblab_v5_slot",
			WarnPct:  60,
			PausePct: 80,
		})

		// Before any samples are recorded -> awaiting_samples (not hardcoded "idle").
		st0 := fetchStatus()
		assert.Equal(t, "awaiting_samples", st0.State)
		assert.Equal(t, "dblab_v5_slot", st0.SlotName)
		assert.Equal(t, 0, st0.SamplesRecorded)

		// Sample 1: healthy lag -> streaming.
		s.RecordCDCSlotSample(logicalcdc.SlotLagSnapshot{
			SlotName:            "dblab_v5_slot",
			Active:              true,
			RestartLSN:          "0/16B3748",
			LagBytes:            200,
			MaxSlotWALKeepBytes: 1000,
		})
		st1 := fetchStatus()
		assert.Equal(t, "streaming", st1.State)
		assert.Equal(t, 1, st1.SamplesRecorded)
		assert.Equal(t, "0/16B3748", st1.RestartLSN)
		assert.False(t, st1.Paused)
		assert.False(t, st1.SlotLost)
		assert.NotNil(t, st1.LastSampleAt)

		// sample 2: lag exceeds the critical threshold -> critical + alert persisted, never paused.
		s.RecordCDCSlotSample(logicalcdc.SlotLagSnapshot{
			SlotName:            "dblab_v5_slot",
			Active:              true,
			RestartLSN:          "0/16B3800",
			LagBytes:            850,
			MaxSlotWALKeepBytes: 1000,
		})
		st2 := fetchStatus()
		assert.Equal(t, "critical", st2.State)
		assert.False(t, st2.Paused)
		assert.False(t, st2.SlotLost)
		assert.Contains(t, st2.PauseReason, "critical threshold")
		assert.Equal(t, 2, st2.SamplesRecorded)
		assert.NotEmpty(t, st2.Alerts)
		assert.Equal(t, logicalcdc.DDLCaptureModeEventTrigger, st2.DDLCaptureMode)

		// Sample 3: lost slot (NULL/empty restart_lsn) -> critical + slot_lost.
		s.RecordCDCSlotSample(logicalcdc.SlotLagSnapshot{
			SlotName:            "dblab_v5_slot",
			Active:              false,
			RestartLSN:          "",
			LagBytes:            0,
			MaxSlotWALKeepBytes: 1000,
		})
		st3 := fetchStatus()
		assert.Equal(t, "critical", st3.State)
		assert.True(t, st3.SlotLost)
		assert.False(t, st3.Paused)
		assert.Equal(t, 3, st3.SamplesRecorded)
		assert.GreaterOrEqual(t, len(st3.Alerts), 2)
	})

	t.Run("H2: POST /masking/validate rejects min_length=68719476736 with HTTP 400", func(t *testing.T) {
		// Via YAML.
		yamlBody, err := json.Marshal(maskingValidateRequest{
			ConfigYAML: `
version: "1"
salt_env: DBLAB_MASKING_SALT
rules:
  - table: public.users
    column: email
    transform: check_preserving
    min_length: 68719476736
`,
			Schema: testMaskingSchema(),
		})
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodPost, "/masking/validate", bytes.NewReader(yamlBody))
		req.Header.Set(mw.VerificationTokenHeader, "secret-token")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusBadRequest, rec.Code)

		// Via JSON config struct.
		jsonBody, err := json.Marshal(maskingValidateRequest{
			Config: &models.MaskingConfig{
				Version: "1",
				SaltEnv: "DBLAB_MASKING_SALT",
				Rules: []models.MaskingRule{
					{
						Table:     "public.users",
						Column:    "email",
						Transform: models.TransformCheckPreserving,
						MinLength: 68719476736,
					},
				},
			},
			Schema: testMaskingSchema(),
		})
		require.NoError(t, err)

		req = httptest.NewRequest(http.MethodPost, "/masking/validate", bytes.NewReader(jsonBody))
		req.Header.Set(mw.VerificationTokenHeader, "secret-token")
		rec = httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusBadRequest, rec.Code)
	})

	t.Run("POST /masking/validate rejects a numeric precision or scale above 1000", func(t *testing.T) {
		numeric := func(dataType string) *models.DatabaseSchema {
			return &models.DatabaseSchema{Tables: []models.TableSchema{{Schema: "public", Name: "users",
				Columns: []models.ColumnSchema{{Name: "score", DataType: dataType}}}}}
		}
		rule := func(params map[string]string) *models.MaskingConfig {
			return &models.MaskingConfig{Version: "1", SaltEnv: "DBLAB_MASKING_SALT", Rules: []models.MaskingRule{
				{Table: "public.users", Column: "score", Transform: models.TransformAutoObfuscate, Params: params}}}
		}

		cases := []struct {
			name string
			body maskingValidateRequest
			want int
		}{
			{"within bounds", maskingValidateRequest{Config: rule(nil), Schema: numeric("numeric(1000,1000)")}, http.StatusOK},
			{"schema column", maskingValidateRequest{Config: rule(nil), Schema: numeric("numeric(200000,200000)")},
				http.StatusBadRequest},
			{"rule param", maskingValidateRequest{Config: rule(map[string]string{"data_type": "numeric(200000,200000)"}),
				Schema: numeric("")}, http.StatusBadRequest},
			{"base type of a domain", maskingValidateRequest{Config: rule(nil), Schema: &models.DatabaseSchema{
				Tables: []models.TableSchema{{Schema: "public", Name: "users", Columns: []models.ColumnSchema{
					{Name: "score", DataType: "public.score", BaseType: "numeric(200000,200000)"}}}}}}, http.StatusBadRequest},
		}

		for _, tc := range cases {
			body, err := json.Marshal(tc.body)
			require.NoError(t, err)

			req := httptest.NewRequest(http.MethodPost, "/masking/validate", bytes.NewReader(body))
			req.Header.Set(mw.VerificationTokenHeader, "secret-token")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			assert.Equal(t, tc.want, rec.Code, tc.name)
		}
	})

	t.Run("H3 & M6: masking endpoints reject schemas/configs exceeding table, FK, rule, and constraint caps", func(t *testing.T) {
		// >500 tables -> 400.
		manyTables := make([]models.TableSchema, maxMaskingTables+1)
		for i := range manyTables {
			manyTables[i] = models.TableSchema{Schema: "public", Name: fmt.Sprintf("t_%d", i)}
		}
		err := validateMaskingRequestLimits(&models.DatabaseSchema{Tables: manyTables}, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "tables")

		// >2000 FKs -> 400.
		manyFKs := make([]models.ForeignKey, maxMaskingFKs+1)
		for i := range manyFKs {
			manyFKs[i] = models.ForeignKey{Name: fmt.Sprintf("fk_%d", i)}
		}
		err = validateMaskingRequestLimits(&models.DatabaseSchema{
			Tables: []models.TableSchema{{Schema: "public", Name: "t0", ForeignKeys: manyFKs}},
		}, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "foreign keys")

		// >2000 constraints -> 400.
		manyChecks := make([]models.CheckConstraint, maxMaskingConstraints+1)
		for i := range manyChecks {
			manyChecks[i] = models.CheckConstraint{Name: fmt.Sprintf("chk_%d", i)}
		}
		err = validateMaskingRequestLimits(&models.DatabaseSchema{
			Tables: []models.TableSchema{{Schema: "public", Name: "t0", CheckConstraints: manyChecks}},
		}, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "constraints")

		// >2000 rules -> 400.
		manyRules := make([]models.MaskingRule, maxMaskingRules+1)
		err = validateMaskingRequestLimits(nil, &models.MaskingConfig{Rules: manyRules})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "rules")

		// HTTP check on /masking/subset-plan with >500 tables.
		body, err := json.Marshal(maskingSubsetPlanRequest{
			Subsetting: &models.SubsettingConfig{Mode: models.SubsettingModeNone},
			Schema:     &models.DatabaseSchema{Tables: manyTables},
		})
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPost, "/masking/subset-plan", bytes.NewReader(body))
		req.Header.Set(mw.VerificationTokenHeader, "secret-token")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusBadRequest, rec.Code)
	})
}
