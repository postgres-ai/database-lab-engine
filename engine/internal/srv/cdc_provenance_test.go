/*
2026 © Postgres.ai
*/

package srv

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/internal/logicalcdc"
	"gitlab.com/postgres-ai/database-lab/v3/internal/masking"
	"gitlab.com/postgres-ai/database-lab/v3/internal/platform"
	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval"
	srvCfg "gitlab.com/postgres-ai/database-lab/v3/internal/srv/config"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/client/dblabapi/types"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

// newFailClosedPipeline returns a pipeline that holds snapshot promotion once holdSSNColumn adds a column.
func newFailClosedPipeline(t *testing.T) *logicalcdc.Pipeline {
	t.Helper()

	maskCfg := &models.MaskingConfig{
		Version:         "1",
		SaltEnv:         "DBLAB_MASKING_SALT",
		NewColumnPolicy: models.NewColumnPolicyFailClosed,
		Rules: []models.MaskingRule{
			{
				Table:     "public.users",
				Column:    "email",
				Transform: models.TransformFormatPreservingEmail,
			},
		},
	}

	engine, err := masking.NewEngine(maskCfg, "test-salt")
	require.NoError(t, err)

	initialSchema := &models.DatabaseSchema{
		Tables: []models.TableSchema{
			{
				Schema:     "public",
				Name:       "users",
				PrimaryKey: []string{"id"},
				Columns: []models.ColumnSchema{
					{Name: "id", DataType: "bigint", AttNum: 1},
					{Name: "email", DataType: "text", AttNum: 2},
				},
			},
		},
	}

	pipe, err := logicalcdc.NewPipeline(
		maskCfg,
		engine,
		initialSchema,
		logicalcdc.NewSlotGuard(logicalcdc.SlotGuardConfig{}),
		logicalcdc.DDLCaptureModeEventTrigger,
	)
	require.NoError(t, err)

	return pipe
}

func holdSSNColumn(pipe *logicalcdc.Pipeline) {
	pipe.ApplyNewColumnPolicy([]logicalcdc.NewColumnChange{
		{Table: "public.users", Column: models.ColumnSchema{Name: "ssn", DataType: "text", AttNum: 3}},
	})
}

func TestCDCPromotionHold(t *testing.T) {
	pl, err := platform.New(context.Background(), platform.Config{}, "test-instance")
	require.NoError(t, err)

	pipe := newFailClosedPipeline(t)

	s := &Server{
		Config:               &srvCfg.Config{VerificationToken: "admin-secret"},
		Platform:             pl,
		governancePolicyPath: filepath.Join(t.TempDir(), "governance_policy.json"),
		Retrieval:            &retrieval.Retrieval{},
	}
	s.AttachCDCPipeline(pipe)
	s.Retrieval.SetPromotionGate(s.cdcPromotionGate)

	rec := httptest.NewRecorder()
	assert.False(t, s.rejectHeldPromotion(rec, "dblab_pool"), "nothing is held yet")

	// 1. Trigger fail_closed hold on an unapproved column -> Retrieval.SnapshotData refuses with ErrPromotionHeld.
	holdSSNColumn(pipe)

	held, reasons := s.cdcPromotionGate("dblab_pool")
	require.True(t, held)
	require.NotEmpty(t, reasons)

	err = s.Retrieval.SnapshotData(context.Background(), "dblab_pool")
	require.ErrorIs(t, err, retrieval.ErrPromotionHeld)

	// every snapshot route answers through this helper.
	recHeld := httptest.NewRecorder()
	require.True(t, s.rejectHeldPromotion(recHeld, "dblab_pool"))
	assert.Equal(t, http.StatusConflict, recHeld.Code)
	assert.Contains(t, recHeld.Body.String(), "snapshot promotion held")

	// approving the column clears the promotion gate.
	pipe.ApproveColumn("public.users", "ssn")
	assert.False(t, s.rejectHeldPromotion(httptest.NewRecorder(), "dblab_pool"))
}

func TestCDCHoldRefusesSnapshotRoutes(t *testing.T) {
	env := newGitLabCompatEnv(t)

	_, err := env.client.CreateCloneAsync(context.Background(), types.CloneCreateRequest{ID: "held-clone", Branch: "main",
		DB: &types.DatabaseRequest{Username: "held_user", Password: "StrongHeldPassword!2026", DBName: "gitlabhq-production"}})
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		clone, getErr := env.server.Cloning.GetClone("held-clone")
		return getErr == nil && clone.Status.Code != models.StatusCreating
	}, 5*time.Second, 10*time.Millisecond)
	require.NoError(t, env.server.Cloning.UpdateCloneStatus("held-clone", models.Status{Code: models.StatusOK}))

	pipe := newFailClosedPipeline(t)
	env.server.AttachCDCPipeline(pipe)
	env.server.Retrieval.SetPromotionGate(env.server.cdcPromotionGate)
	holdSSNColumn(pipe)

	snapshots := env.zfsRunner.liveSnapshots()
	fromClone := types.SnapshotCloneCreateRequest{CloneID: "held-clone"}

	testCases := []struct {
		path string
		body any
	}{
		{path: "/snapshot"},
		{path: "/snapshot/clone", body: fromClone},
		{path: "/branch/snapshot", body: fromClone},
	}

	for _, tc := range testCases {
		t.Run(tc.path, func(t *testing.T) {
			code, _, body := env.rawRequest(t, http.MethodPost, tc.path, compatSharedToken, tc.body)
			assert.Equal(t, http.StatusConflict, code, string(body))
			assert.Contains(t, string(body), "snapshot promotion held")
			assert.Equal(t, snapshots, env.zfsRunner.liveSnapshots(), "no snapshot is taken")
		})
	}
}

func TestDeclarativeLogicalCDCConfig(t *testing.T) {
	t.Run("rejects embedded passwords in sourceDSN and targetDSN", func(t *testing.T) {
		_, err := buildDeclarativeCDCStartRequest(srvCfg.LogicalCDC{
			Enabled:           true,
			SourceDSN:         "postgres://user:secret@db.internal:5432/app",
			TargetDSN:         "postgres://user@localhost:5432/app",
			MaskingConfigPath: "/tmp/masking.yml",
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "sourceDSN must not embed a password")

		_, err = buildDeclarativeCDCStartRequest(srvCfg.LogicalCDC{
			Enabled:           true,
			SourceDSN:         "postgres://user@db.internal:5432/app",
			TargetDSN:         "postgres://user:secret@localhost:5432/app",
			MaskingConfigPath: "/tmp/masking.yml",
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "targetDSN must not embed a password")
	})

	t.Run("loads masking YAML from maskingConfigPath with env password references", func(t *testing.T) {
		maskPath := filepath.Join(t.TempDir(), "masking.yml")
		maskYAML := "version: \"1\"\nnew_column_policy: fail_closed\nsalt_env: DBLAB_MASKING_SALT\nrules:\n  - table: public.users\n    column: email\n    transform: format_preserving_email\n"
		require.NoError(t, os.WriteFile(maskPath, []byte(maskYAML), 0o600))

		req, err := buildDeclarativeCDCStartRequest(srvCfg.LogicalCDC{
			Enabled:           true,
			SourceDSN:         "postgres://cdc@src.internal:5432/app?sslmode=require",
			TargetDSN:         "postgres://cdc@localhost:5432/app?sslmode=disable",
			SourcePasswordEnv: "DBLAB_CDC_SOURCE_PASSWORD",
			TargetPasswordEnv: "DBLAB_CDC_TARGET_PASSWORD",
			SlotName:          "dblab_slot",
			PublicationName:   "dblab_pub",
			MaskingConfigPath: maskPath,
		})
		require.NoError(t, err)
		assert.Equal(t, "DBLAB_CDC_SOURCE_PASSWORD", req.SourcePasswordEnv)
		assert.Equal(t, "DBLAB_CDC_TARGET_PASSWORD", req.TargetPasswordEnv)
		assert.Contains(t, req.MaskingConfigYAML, "format_preserving_email")

		t.Setenv("DBLAB_MASKING_SALT", "decl-salt")

		cfg, err := cdcConsumerConfig(req)
		require.NoError(t, err)
		assert.Equal(t, "dblab_slot", cfg.SlotName)
		assert.Equal(t, "dblab_pub", cfg.PublicationName)
	})

	t.Run("an explicit stop keeps the declarative section from starting CDC again", func(t *testing.T) {
		statePath := filepath.Join(t.TempDir(), "cdc.json")
		s := &Server{cdcStatePath: statePath}
		// any start attempt of this section leaves a last_error, which makes the attempt visible.
		s.SetLogicalCDC(srvCfg.LogicalCDC{Enabled: true, SourceDSN: "postgres://user:leaked@db:5432/app"})

		s.recordCDCStopRequested()
		s.recordCDCStopped()
		s.resumeCDC()

		st := s.CDCRunner().Status()
		assert.False(t, st.Running)
		assert.Empty(t, st.LastError)

		stored, ok, err := loadCDCDesiredState(statePath)
		require.NoError(t, err)
		require.True(t, ok)
		assert.False(t, stored.Running)
	})

	t.Run("a stop without the declarative section leaves no record", func(t *testing.T) {
		statePath := filepath.Join(t.TempDir(), "cdc.json")
		s := &Server{cdcStatePath: statePath}
		require.NoError(t, writeCDCDesiredState(statePath, cdcDesiredState{Running: true}))

		s.recordCDCStopRequested()
		s.recordCDCStopped()

		assert.NoFileExists(t, statePath)
	})

	t.Run("resumeCDC reports invalid declarative config when no cdc.json exists", func(t *testing.T) {
		s := &Server{
			cdcStatePath: filepath.Join(t.TempDir(), "cdc.json"),
		}
		s.SetLogicalCDC(srvCfg.LogicalCDC{
			Enabled:   true,
			SourceDSN: "postgres://user:leaked@db:5432/app",
			TargetDSN: "postgres://user@localhost:5432/app",
		})

		s.resumeCDC()

		st := s.CDCRunner().Status()
		assert.False(t, st.Running)
		assert.Contains(t, st.LastError, "sourceDSN must not embed a password")
		assert.NotContains(t, st.LastError, "leaked")
	})
}

func TestCDCCheckEndpoint(t *testing.T) {
	pl, err := platform.New(context.Background(), platform.Config{}, "test-instance")
	require.NoError(t, err)

	s := &Server{
		Config:   &srvCfg.Config{VerificationToken: "admin-secret"},
		Platform: pl,
	}
	router := s.newRouter()

	// unauthenticated request is rejected.
	recAuth := httptest.NewRecorder()
	reqAuth := httptest.NewRequest(http.MethodPost, "/cdc/check", strings.NewReader(`{}`))
	router.ServeHTTP(recAuth, reqAuth)
	assert.Equal(t, http.StatusUnauthorized, recAuth.Code)

	// valid request shape returns HTTP 200 with structured PreflightReport (ok=false for closed port).
	body := `{
		"source_dsn": "postgres://postgres:srcpass@127.0.0.1:1/appdb?sslmode=disable",
		"target_dsn": "postgres://postgres:dstpass@127.0.0.1:1/appdb?sslmode=disable",
		"masking_salt": "check-salt",
		"masking_config": {"version":"1","salt_env":"DBLAB_MASKING_SALT","new_column_policy":"fail_closed"}
	}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/cdc/check", strings.NewReader(body))
	req.Header.Set("Verification-Token", "admin-secret")
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var report logicalcdc.PreflightReport
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &report))
	assert.False(t, report.OK)
	assert.NotEmpty(t, report.Checks)
	assert.NotContains(t, rec.Body.String(), "srcpass")
	assert.NotContains(t, rec.Body.String(), "dstpass")
}
