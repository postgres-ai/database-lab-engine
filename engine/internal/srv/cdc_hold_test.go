/*
2026 © Postgres.ai
*/

package srv

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/internal/logicalcdc"
	srvCfg "gitlab.com/postgres-ai/database-lab/v3/internal/srv/config"
	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/mw"
)

func newCDCHoldServer(t *testing.T) *Server {
	t.Helper()

	return &Server{Config: &srvCfg.Config{}, cdcStatePath: filepath.Join(t.TempDir(), cdcStateFileName)}
}

func TestCDCHoldRecordedHoldGatesUntilThePipelineLoads(t *testing.T) {
	s := newCDCHoldServer(t)
	require.NoError(t, writeCDCFile(cdcHoldPath(s.cdcStatePath), cdcHold{Held: true, Reasons: []string{"public.users.ssn"}}))

	restarted := newCDCHoldServer(t)
	restarted.cdcStatePath = s.cdcStatePath
	restarted.cdcHoldStored = loadCDCHold(cdcHoldPath(restarted.cdcStatePath))

	held, reasons := restarted.cdcPromotionGate(compatPoolName)
	require.True(t, held, "no pipeline has loaded the target yet, so the recorded hold applies")
	assert.Equal(t, []string{"public.users.ssn"}, reasons)

	pipe := newFailClosedPipeline(t)
	restarted.AttachCDCPipeline(pipe)

	held, _ = restarted.cdcPromotionGate(compatPoolName)
	assert.False(t, held, "the loaded target holds nothing")
}

func TestCDCHoldIsRecordedAndForgotten(t *testing.T) {
	s := newCDCHoldServer(t)
	pipe := newFailClosedPipeline(t)
	s.AttachCDCPipeline(pipe)

	s.recordCDCHold()
	assert.NoFileExists(t, cdcHoldPath(s.cdcStatePath), "nothing is held")

	holdSSNColumn(pipe)
	s.recordCDCHold()

	recorded := loadCDCHold(cdcHoldPath(s.cdcStatePath))
	require.True(t, recorded.Held)
	assert.NotEmpty(t, recorded.Reasons)

	pipe.ApproveColumn("public.users", "ssn")
	s.recordCDCHold()
	assert.NoFileExists(t, cdcHoldPath(s.cdcStatePath))
}

func TestCDCHoldAppliesToItsPool(t *testing.T) {
	s := newCDCHoldServer(t)
	pipe := newFailClosedPipeline(t)
	s.AttachCDCPipeline(pipe)
	holdSSNColumn(pipe)

	s.cdcPool = "cdc_pool"

	held, _ := s.cdcPromotionGate("cdc_pool")
	assert.True(t, held)

	held, _ = s.cdcPromotionGate("other_pool")
	assert.False(t, held)

	rec := httptest.NewRecorder()
	assert.False(t, s.rejectHeldPromotion(rec, "other_pool"))
	assert.True(t, s.rejectHeldPromotion(rec, "cdc_pool"))
	assert.Equal(t, http.StatusConflict, rec.Code)

	s.recordCDCHold()
	assert.Equal(t, "cdc_pool", loadCDCHold(cdcHoldPath(s.cdcStatePath)).Pool, "the recorded hold keeps its pool")

	s.cdcPool = ""

	held, _ = s.cdcPromotionGate("other_pool")
	assert.True(t, held, "a pipeline bound to no pool holds every pool")
}

func TestCDCHoldReleasedByAnExplicitStop(t *testing.T) {
	s := newCDCHoldServer(t)
	pipe := newFailClosedPipeline(t)
	s.AttachCDCPipeline(pipe)
	holdSSNColumn(pipe)
	s.recordCDCHold()
	require.FileExists(t, cdcHoldPath(s.cdcStatePath))

	s.releaseCDCHold()

	held, _ := s.cdcPromotionGate(compatPoolName)
	assert.False(t, held, "the stopped pipeline still reports its hold, but no longer gates snapshots")
	assert.NoFileExists(t, cdcHoldPath(s.cdcStatePath))

	s.recordCDCHold()
	assert.NoFileExists(t, cdcHoldPath(s.cdcStatePath), "a stopped pipeline's hold is not recorded again")
}

func TestCDCHoldUnreadableRecordHoldsEveryPool(t *testing.T) {
	path := filepath.Join(t.TempDir(), cdcHoldFileName)
	require.NoError(t, os.WriteFile(path, []byte("{not json"), 0o600))

	hold := loadCDCHold(path)
	assert.True(t, hold.covers("any_pool"))
	assert.Equal(t, []string{unreadableCDCHoldReason}, hold.Reasons)

	assert.False(t, loadCDCHold(filepath.Join(t.TempDir(), cdcHoldFileName)).Held, "a missing record holds nothing")
}

func TestValidateCDCPool(t *testing.T) {
	env := newGitLabCompatEnv(t)

	require.ErrorContains(t, env.server.validateCDCPool(""), "pool is required")
	require.NoError(t, env.server.validateCDCPool(compatPoolName))
	require.ErrorContains(t, env.server.validateCDCPool("missing_pool"), `pool "missing_pool" not found`)
	require.ErrorContains(t, newCDCHoldServer(t).validateCDCPool(compatPoolName), "no pools are configured")
}

func TestCDCStartRefusesEmptyPool(t *testing.T) {
	_, router, token := newCDCStateTestServer(t)

	body := `{"source_dsn":"postgres://app@127.0.0.1:1/app","target_dsn":"postgres://app@127.0.0.1:1/app",` +
		`"masking_config":{"version":"1","salt_env":"DBLAB_CDC_STATE_SALT"}}`

	req := httptest.NewRequest(http.MethodPost, "/cdc/start", strings.NewReader(body))
	req.Header.Set(mw.VerificationTokenHeader, token)
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusBadRequest, rr.Code)
	assert.Contains(t, rr.Body.String(), "pool is required")
}

func TestCDCStartRefusesAnUnknownPool(t *testing.T) {
	_, router, token := newCDCStateTestServer(t)

	body := `{"source_dsn":"postgres://app@127.0.0.1:1/app","target_dsn":"postgres://app@127.0.0.1:1/app",` +
		`"masking_config":{"version":"1","salt_env":"DBLAB_CDC_STATE_SALT"},"pool":"missing_pool"}`

	for _, path := range []string{"/cdc/start", "/cdc/check"} {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set(mw.VerificationTokenHeader, token)
		rr := httptest.NewRecorder()
		router.ServeHTTP(rr, req)

		assert.Equal(t, http.StatusBadRequest, rr.Code, path)
		assert.Contains(t, rr.Body.String(), `pool \"missing_pool\" not found`, path)
	}
}

func TestCDCStopReleasesTheHoldAndShutdownDoesNot(t *testing.T) {
	s, router, token := newCDCStateTestServer(t)
	pipe := newFailClosedPipeline(t)
	s.AttachCDCPipeline(pipe)
	holdSSNColumn(pipe)
	s.recordCDCHold()

	_, err := s.CDCRunner().Stop(context.Background(), logicalcdc.TeardownOptions{})
	require.NoError(t, err)

	held, _ := s.cdcPromotionGate(compatPoolName)
	assert.True(t, held, "an engine shutdown is not a stop")

	req := httptest.NewRequest(http.MethodPost, "/cdc/stop", nil)
	req.Header.Set(mw.VerificationTokenHeader, token)
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

	held, _ = s.cdcPromotionGate(compatPoolName)
	assert.False(t, held)
	assert.NoFileExists(t, cdcHoldPath(s.cdcStatePath))
}

func TestCopyPendingHoldSurvivesConsumerRetry(t *testing.T) {
	s := newCDCHoldServer(t)
	s.cdcPool = "target"
	s.cdcHoldStored = cdcHold{Held: true, Pool: "target", Reasons: []string{"stored masking hold"}}

	tracker := s.CDCTracker()
	tracker.SetCopyPending(true)
	tracker.ConfigureGuard(logicalcdc.SlotGuardConfig{})
	s.recordCDCHold()

	held, reasons := s.cdcPromotionGate("target")
	assert.True(t, held)
	assert.Equal(t, []string{"stored masking hold", copyPendingHoldReason}, reasons)
	assert.Equal(t, s.cdcHoldStored, loadCDCHold(cdcHoldPath(s.cdcStatePath)))
}
