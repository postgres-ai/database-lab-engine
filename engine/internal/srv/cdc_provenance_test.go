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
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/mux"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/internal/governance"
	"gitlab.com/postgres-ai/database-lab/v3/internal/logicalcdc"
	"gitlab.com/postgres-ai/database-lab/v3/internal/masking"
	"gitlab.com/postgres-ai/database-lab/v3/internal/platform"
	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval"
	srvCfg "gitlab.com/postgres-ai/database-lab/v3/internal/srv/config"
	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/mw"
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
	pm := newTestPoolManager(t, "pool_check")
	pl, err := platform.New(context.Background(), platform.Config{}, "test-instance")
	require.NoError(t, err)

	s := &Server{
		Config:   &srvCfg.Config{VerificationToken: "admin-secret"},
		Platform: pl,
		pm:       pm,
	}
	router := s.newRouter()

	// unauthenticated request is rejected.
	recAuth := httptest.NewRecorder()
	reqAuth := httptest.NewRequest(http.MethodPost, "/cdc/check", strings.NewReader(`{}`))
	router.ServeHTTP(recAuth, reqAuth)
	assert.Equal(t, http.StatusUnauthorized, recAuth.Code)

	// valid request shape returns HTTP 200 with structured PreflightReport (ok=false for closed port).
	body := `{
		"pool": "pool_check",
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

func TestCDCStatusSurfacesHoldYAMLDiffsAndApproveValidatesRule(t *testing.T) {
	const (
		adminToken    = "admin-secret"
		personalToken = "dev-personal-token"
	)

	s := &Server{Config: &srvCfg.Config{VerificationToken: adminToken}}
	router := mux.NewRouter()
	authMW := mw.NewAuth(
		func() string { return adminToken },
		stubPersonalTokenVerifier{validToken: personalToken, email: "dev@example.com"},
	)
	s.registerMaskingRoutes(router, authMW)

	pipe := newFailClosedPipeline(t)
	s.AttachCDCPipeline(pipe)
	holdSSNColumn(pipe)

	// Admin GET /cdc/status surfaces hold_yaml_diffs.
	reqAdmin := httptest.NewRequest(http.MethodGet, "/cdc/status", nil)
	reqAdmin.Header.Set(mw.VerificationTokenHeader, adminToken)
	rrAdmin := httptest.NewRecorder()
	router.ServeHTTP(rrAdmin, reqAdmin)
	require.Equal(t, http.StatusOK, rrAdmin.Code)

	var adminResp cdcStatusResponse
	require.NoError(t, json.Unmarshal(rrAdmin.Body.Bytes(), &adminResp))
	assert.True(t, adminResp.HeldPromotion)
	require.Len(t, adminResp.HoldYAMLDiffs, 1)
	assert.Contains(t, adminResp.HoldYAMLDiffs[0], "column: ssn")

	// Non-admin personal token hides hold_yaml_diffs.
	reqDev := httptest.NewRequest(http.MethodGet, "/cdc/status", nil)
	reqDev.Header.Set(mw.VerificationTokenHeader, personalToken)
	rrDev := httptest.NewRecorder()
	router.ServeHTTP(rrDev, reqDev)
	require.Equal(t, http.StatusOK, rrDev.Code)
	assert.NotContains(t, rrDev.Body.String(), "hold_yaml_diffs")

	// Unknown approval rule returns 400.
	reqBadRule := httptest.NewRequest(http.MethodPost, "/cdc/approve-column",
		bytes.NewBufferString(`{"table":"public.users","column":"ssn","rule":"not_a_real_transform"}`))
	reqBadRule.Header.Set(mw.VerificationTokenHeader, adminToken)
	rrBadRule := httptest.NewRecorder()
	router.ServeHTTP(rrBadRule, reqBadRule)
	assert.Equal(t, http.StatusBadRequest, rrBadRule.Code)
	assert.Contains(t, rrBadRule.Body.String(), "unsupported approval rule")
}

func TestPoolSnapshotDoesNotInheritCDCMaskingProvenance(t *testing.T) {
	pipe := newFailClosedPipeline(t)
	wantSHA := models.NormalizeMaskingPolicySHA(pipe.Status().Provenance.MaskingPolicySHA)
	require.True(t, models.IsValidMaskingPolicySHA(wantSHA))

	pm := newTestPoolManager(t, "pool_masked")

	s := &Server{
		pm:                   pm,
		governancePolicyPath: filepath.Join(t.TempDir(), "governance_policy.json"),
		cdcPool:              "pool_masked",
	}
	s.AttachCDCPipeline(pipe)

	gov := s.getGovernance()

	// cdc does not prove masking coverage for the whole pool snapshot.
	gov.stampSnapshot(&models.Snapshot{ID: "pool_masked/branch/main@snap1", Pool: "pool_masked", Branch: "main"})
	prov, ok := gov.stamper.Get(governance.KindSnapshot, "pool_masked/branch/main@snap1")
	require.True(t, ok)
	assert.False(t, prov.Masked)
	assert.Empty(t, prov.MaskingPolicySHA)

	// another pool also gets unmasked provenance.
	gov.stampSnapshot(&models.Snapshot{ID: "pool_other/branch/main@snap2", Pool: "pool_other", Branch: "main"})
	provOther, ok := gov.stamper.Get(governance.KindSnapshot, "pool_other/branch/main@snap2")
	require.True(t, ok)
	assert.False(t, provOther.Masked)
	assert.Empty(t, provOther.MaskingPolicySHA)

	// a clone snapshot from an unmasked parent clone inherits unmasked provenance.
	unmaskedParent := &models.Snapshot{ID: "pool_masked@unmasked_parent", Pool: "pool_masked", Branch: "main"}
	_, err := gov.stamper.Stamp(governance.KindSnapshot, unmaskedParent.ID, unmaskedParent.ID, models.Provenance{
		SnapshotID: unmaskedParent.ID,
		Masked:     false,
	})
	require.NoError(t, err)
	unmaskedClone := &models.Clone{ID: "clone-unmasked", Branch: "main", Snapshot: unmaskedParent}
	gov.stampClone(unmaskedClone)

	cloneSnap := &models.Snapshot{ID: "pool_masked/branch/main/clone-unmasked/r0@snap_c1", Pool: "pool_masked", Branch: "main"}
	gov.stampCloneSnapshot(cloneSnap, unmaskedClone)
	provCloneSnap, ok := gov.stamper.Get(governance.KindSnapshot, cloneSnap.ID)
	require.True(t, ok)
	assert.False(t, provCloneSnap.Masked, "unmasked clone snapshot must stay unmasked")
	assert.Empty(t, provCloneSnap.MaskingPolicySHA)

	// a clone snapshot from an explicitly masked parent clone inherits masked provenance and policy sha.
	maskedClone := &models.Clone{
		ID:       "clone-masked",
		Branch:   "main",
		Snapshot: &models.Snapshot{ID: "pool_masked/branch/main@explicitly_masked", Pool: "pool_masked", Branch: "main"},
	}
	require.NoError(t, s.StampLocalMaskedSnapshot(maskedClone.Snapshot.ID, maskedClone.Branch, wantSHA))
	gov.stampClone(maskedClone)

	maskedCloneSnap := &models.Snapshot{ID: "pool_masked/branch/main/clone-masked/r0@snap_c2", Pool: "pool_masked", Branch: "main"}
	gov.stampCloneSnapshot(maskedCloneSnap, maskedClone)
	provMaskedCloneSnap, ok := gov.stamper.Get(governance.KindSnapshot, maskedCloneSnap.ID)
	require.True(t, ok)
	assert.True(t, provMaskedCloneSnap.Masked)
	assert.Equal(t, wantSHA, provMaskedCloneSnap.MaskingPolicySHA)

	// an empty cdc pool still stamps unmasked provenance.
	s.cdcPool = ""
	gov.stampSnapshot(&models.Snapshot{ID: "pool_masked/branch/main@snap_empty_pool", Pool: "pool_masked", Branch: "main"})
	provEmptyPool, ok := gov.stamper.Get(governance.KindSnapshot, "pool_masked/branch/main@snap_empty_pool")
	require.True(t, ok)
	assert.False(t, provEmptyPool.Masked)
	s.cdcPool = "pool_masked"

	// active copy_pending holds snapshot promotion and keeps pool snapshots unmasked.
	s.CDCTracker().SetCopyPending(true)
	heldCopy, reasonsCopy := s.cdcPromotionGate("pool_masked")
	assert.True(t, heldCopy)
	assert.NotEmpty(t, reasonsCopy)
	gov.stampSnapshot(&models.Snapshot{ID: "pool_masked/branch/main@snap_mid_copy", Pool: "pool_masked", Branch: "main"})
	provMidCopy, ok := gov.stamper.Get(governance.KindSnapshot, "pool_masked/branch/main@snap_mid_copy")
	require.True(t, ok)
	assert.False(t, provMidCopy.Masked)
	s.CDCTracker().SetCopyPending(false)

	// active fail_closed hold keeps pool snapshots unmasked.
	holdSSNColumn(pipe)
	gov.stampSnapshot(&models.Snapshot{ID: "pool_masked/branch/main@snap3", Pool: "pool_masked", Branch: "main"})
	provHeld, ok := gov.stamper.Get(governance.KindSnapshot, "pool_masked/branch/main@snap3")
	require.True(t, ok)
	assert.False(t, provHeld.Masked)
	assert.Empty(t, provHeld.MaskingPolicySHA)

	// explicit local masked stamping succeeds and rejects an incompatible policy sha.
	require.NoError(t, s.StampLocalMaskedSnapshot("pool_masked/branch/main@local1", "main", wantSHA))
	require.Error(t, s.StampLocalMaskedSnapshot("pool_masked/branch/main@local1", "main", strings.Repeat("b", 64)))
}

func TestReloadLogicalCDCSIGHUP(t *testing.T) {
	t.Setenv("DBLAB_MASKING_SALT", "sighup-salt")

	dir := t.TempDir()
	maskPath := filepath.Join(dir, "masking.yml")
	maskYAMLv1 := "version: \"1\"\nnew_column_policy: auto_obfuscate\nsalt_env: DBLAB_MASKING_SALT\nrules:\n  - table: public.users\n    column: email\n    transform: format_preserving_email\n"
	require.NoError(t, os.WriteFile(maskPath, []byte(maskYAMLv1), 0o600))

	pm := newTestPoolManager(t, compatPoolName)
	s := &Server{pm: pm, cdcStatePath: filepath.Join(dir, "cdc.json")}
	t.Cleanup(func() {
		_, _ = s.CDCRunner().Stop(context.Background(), logicalcdc.TeardownOptions{})
	})

	// 1. Flipping enabled false -> true on SIGHUP starts the declarative runner.
	cfg1 := srvCfg.LogicalCDC{
		Enabled:           true,
		SourceDSN:         "postgres://cdc@127.0.0.1:1/src?sslmode=disable",
		TargetDSN:         "postgres://cdc@127.0.0.1:1/dst?sslmode=disable",
		Pool:              compatPoolName,
		SlotName:          "sighup_slot_v1",
		MaskingConfigPath: maskPath,
	}
	s.ReloadLogicalCDC(context.Background(), cfg1)
	assert.True(t, s.CDCRunner().Active())
	assert.Equal(t, "sighup_slot_v1", s.CDCRunner().Status().SlotName)

	// 2. Invalid reloaded config keeps the currently active runner running untouched.
	cfgInvalid := cfg1
	cfgInvalid.SourceDSN = "postgres://cdc:leaked@127.0.0.1:1/src"
	s.ReloadLogicalCDC(context.Background(), cfgInvalid)
	assert.True(t, s.CDCRunner().Active())
	assert.Equal(t, "sighup_slot_v1", s.CDCRunner().Status().SlotName)

	// With the policy loaded, a settings-only change restarts the runner.
	maskCfg, err := masking.ParseConfigYAML([]byte(maskYAMLv1))
	require.NoError(t, err)
	engine, err := masking.NewEngine(maskCfg, "sighup-salt")
	require.NoError(t, err)
	pipeV1, err := logicalcdc.NewPipeline(maskCfg, engine, nil, nil, "")
	require.NoError(t, err)
	s.AttachCDCPipeline(pipeV1)

	cfg2 := cfg1
	cfg2.SlotName = "sighup_slot_v2"
	s.ReloadLogicalCDC(context.Background(), cfg2)
	assert.True(t, s.CDCRunner().Active())
	assert.Equal(t, "sighup_slot_v2", s.CDCRunner().Status().SlotName)

	// Once the restarted runner has loaded v1, a changed policy is refused.
	s.AttachCDCPipeline(pipeV1)

	maskYAMLv2 := "version: \"1\"\nnew_column_policy: auto_obfuscate\nsalt_env: DBLAB_MASKING_SALT\nrules:\n  - table: public.users\n    column: email\n    transform: redact\n"
	require.NoError(t, os.WriteFile(maskPath, []byte(maskYAMLv2), 0o600))

	cfgChangedPolicy := cfg2
	cfgChangedPolicy.SlotName = "sighup_slot_v3"
	s.ReloadLogicalCDC(context.Background(), cfgChangedPolicy)
	assert.Equal(t, "sighup_slot_v2", s.CDCRunner().Status().SlotName, "silent restart must be refused on policy SHA mismatch")
	assert.Contains(t, strings.Join(s.CDCRunner().Status().Alerts, "\n"), "masking policy SHA changed")

	// 5. Flipping enabled true -> false on SIGHUP stops the declarative runner cleanly.
	cfgDisabled := cfg2
	cfgDisabled.Enabled = false
	s.ReloadLogicalCDC(context.Background(), cfgDisabled)
	assert.False(t, s.CDCRunner().Active())
	assert.Equal(t, "stopped", s.CDCRunner().Status().State)
}

func TestApproveCDCColumn_RefusesUnheldColumn(t *testing.T) {
	s, router, token := newCDCStateTestServer(t)
	pipe := newFailClosedPipeline(t)
	s.AttachCDCPipeline(pipe)

	// Approving a column that is NOT held fails with 400.
	req := httptest.NewRequest(http.MethodPost, "/cdc/approve-column",
		strings.NewReader(`{"table":"public.users","column":"email","allow_unmasked":true}`))
	req.Header.Set(mw.VerificationTokenHeader, token)
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)
	assert.Equal(t, http.StatusBadRequest, rr.Code)
}

// heldWorker ends every run on a snapshot promotion hold.
type heldWorker struct{}

func (heldWorker) Prepare(context.Context) error { return nil }

func (heldWorker) Run(context.Context) error { return logicalcdc.ErrSnapshotPromotionHeld }

func (heldWorker) Status() models.CDCStatus { return models.CDCStatus{} }

func (heldWorker) ApproveColumn(context.Context, string, string) error { return nil }

func (heldWorker) Teardown(context.Context, logicalcdc.TeardownOptions) error { return nil }

func TestApproveCDCColumn_ResumesOnlyARunnerThatEndedOnHold(t *testing.T) {
	const approve = `{"table":"public.users","column":"ssn","allow_unmasked":true}`

	cfg, err := cdcConsumerConfig(cdcStartRequest{
		SourceDSN: "postgres://app@127.0.0.1:1/app?sslmode=disable", TargetDSN: "postgres://app@127.0.0.1:1/app?sslmode=disable",
		MaskingSalt: "salt", MaskingConfig: &models.MaskingConfig{Version: "1", SaltEnv: "UNUSED"},
	})
	require.NoError(t, err)

	cases := []struct {
		name      string
		body      string
		stop      bool
		resumeErr error
		wantCode  int
		wantStart int
	}{
		{name: "approve resumes the held runner on its pool", body: approve, wantCode: http.StatusOK, wantStart: 2},
		{name: "an explicit stop blocks the resume", body: approve, stop: true, wantCode: http.StatusOK, wantStart: 1},
		{name: "resume false does not restart", body: `{"table":"public.users","column":"ssn","allow_unmasked":true,"resume":false}`,
			wantCode: http.StatusOK, wantStart: 1},
		{name: "a failed resume answers 400", body: approve, resumeErr: errors.New("resume refused"), wantCode: http.StatusBadRequest, wantStart: 2},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, router, token := newCDCStateTestServer(t)
			starts := 0
			s.cdcRunner = logicalcdc.NewRunnerWithWorkers(s.CDCTracker(),
				func(logicalcdc.ConsumerConfig, *logicalcdc.StatusTracker) (logicalcdc.Worker, error) {
					starts++
					if starts > 1 && tc.resumeErr != nil {
						return nil, tc.resumeErr
					}

					return heldWorker{}, nil
				})

			_, err := s.startCDCRunner(cfg, compatPoolName)
			require.NoError(t, err)
			require.Eventually(t, s.CDCRunner().EndedOnHold, 5*time.Second, 10*time.Millisecond)

			post := func(path, body string) *httptest.ResponseRecorder {
				req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
				req.Header.Set(mw.VerificationTokenHeader, token)
				rr := httptest.NewRecorder()
				router.ServeHTTP(rr, req)

				return rr
			}

			if tc.stop {
				require.Equal(t, http.StatusOK, post("/cdc/stop", "").Code)
			}

			rr := post("/cdc/approve-column", tc.body)
			assert.Equal(t, tc.wantCode, rr.Code, rr.Body.String())
			assert.Equal(t, tc.wantStart, starts)

			s.cdcHoldMu.Lock()
			pool := s.cdcPool
			s.cdcHoldMu.Unlock()

			if tc.stop {
				return
			}

			assert.Equal(t, compatPoolName, pool)
		})
	}
}
