/*
2026 © Postgres.ai
*/

package srv

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gorilla/mux"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/internal/logicalcdc"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/pool"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/thinclones/zfs"
	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/dbmarker"
	srvCfg "gitlab.com/postgres-ai/database-lab/v3/internal/srv/config"
	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/mw"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

func TestPersistableCDCStartOmitsSecrets(t *testing.T) {
	cases := []struct {
		name        string
		dsn         string
		wantOmitted bool
	}{
		{"uri with password in userinfo", "postgres://app:s3cret@db.example.com:5432/app", true},
		{"uri with password parameter", "postgres://app@db.example.com/app?password=s3cret", true},
		{"key value password", "host=db.example.com user=app password='s3cret' dbname=app", true},
		{"ssl key password", "host=db.example.com user=app sslpassword=s3cret dbname=app", true},
		{"uri with upper-case password parameter", "postgres://app@db.example.com/app?PASSWORD=s3cret", true},
		{"uri with a second password parameter", "postgres://app@db.example.com/app?password=&password=s3cret", true},
		{"uri without password", "postgres://app@db.example.com:5432/app?sslmode=require", false},
		{"key value without password", "host=db.example.com user=app dbname=app", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, omitted := persistableCDCStart(cdcStartRequest{SourceDSN: tc.dsn, TargetDSN: "postgres://app@target/app"})
			if tc.wantOmitted {
				assert.Empty(t, got.SourceDSN)
				assert.Equal(t, []string{"source_dsn"}, omitted)

				return
			}

			assert.Equal(t, tc.dsn, got.SourceDSN)
			assert.Empty(t, omitted)
		})
	}

	got, omitted := persistableCDCStart(cdcStartRequest{
		SourceDSN: "postgres://app@src/app", TargetDSN: "postgres://app:pw@dst/app",
		MaskingSalt: "salt-value", ForceResync: true, StartLSN: "0/16B3748", SlotName: "s1",
	})
	assert.Equal(t, []string{"target_dsn", "masking_salt"}, omitted)
	assert.Empty(t, got.TargetDSN)
	assert.Empty(t, got.MaskingSalt)
	assert.True(t, got.ForceResync, "force_resync is kept until the start acting on it has recorded it on the target")
	assert.Empty(t, got.StartLSN, "start_lsn acts on one start only")
	assert.Equal(t, "s1", got.SlotName)
}

func TestCDCDesiredStateFileIsOwnerOnlyAndRoundTrips(t *testing.T) {
	path := filepath.Join(t.TempDir(), "meta", cdcStateFileName)
	st := cdcDesiredState{Running: true, Start: cdcStartRequest{SourceDSN: "postgres://app@src/app", SlotName: "s1"}}

	require.NoError(t, writeCDCDesiredState(path, st))

	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	loaded, ok, err := loadCDCDesiredState(path)
	require.NoError(t, err)
	require.True(t, ok)
	assert.True(t, loaded.Running)
	assert.Equal(t, "s1", loaded.Start.SlotName)

	require.NoError(t, clearCDCDesiredState(path))
	require.NoError(t, clearCDCDesiredState(path))

	_, ok, err = loadCDCDesiredState(path)
	require.NoError(t, err)
	assert.False(t, ok)
}

func newTestPoolManager(t *testing.T, poolName string) *pool.Manager {
	t.Helper()

	mountDir := t.TempDir()
	dataDir := filepath.Join(mountDir, poolName, "data")
	require.NoError(t, os.MkdirAll(dataDir, 0o755))

	marker := dbmarker.NewMarker(dataDir)
	require.NoError(t, marker.CreateConfig())
	require.NoError(t, marker.SaveConfig(&dbmarker.Config{DataStateAt: "20261125010000"}))

	pm := pool.NewPoolManager(&pool.Config{
		MountDir:          mountDir,
		DataSubDir:        "data",
		CloneSubDir:       "clones",
		SocketSubDir:      "sockets",
		ObserverSubDir:    "observer",
		PreSnapshotSuffix: "_pre",
	}, newCompatZFSRunner(poolName, mountDir), pool.WithFSInfo(func(string) (string, error) {
		return zfs.PoolMode, nil
	}))
	require.NoError(t, pm.ReloadPools())

	return pm
}

func newCDCStateTestServer(t *testing.T) (*Server, *mux.Router, string) {
	t.Helper()

	const adminToken = "cdc-state-admin"

	pm := newTestPoolManager(t, compatPoolName)
	path := filepath.Join(t.TempDir(), cdcStateFileName)
	s := &Server{Config: &srvCfg.Config{VerificationToken: adminToken}, cdcStatePath: path, pm: pm}
	router := mux.NewRouter()
	s.registerMaskingRoutes(router, mw.NewAuth(func() string { return adminToken }, nil))

	t.Cleanup(func() { _, _ = s.CDCRunner().Stop(context.Background(), logicalcdc.TeardownOptions{}) })

	return s, router, adminToken
}

func TestCDCStartAndStopKeepTheDesiredStateWithoutSecrets(t *testing.T) {
	s, router, token := newCDCStateTestServer(t)

	body, err := json.Marshal(map[string]any{
		"source_dsn":     "postgres://app:src-secret@127.0.0.1:1/app?sslmode=disable",
		"target_dsn":     "postgres://app:dst-secret@127.0.0.1:1/app?sslmode=disable",
		"pool":           compatPoolName,
		"slot_name":      "dblab_state_slot",
		"masking_salt":   "salt-secret",
		"masking_config": map[string]any{"version": "1", "salt_env": "DBLAB_CDC_STATE_SALT"},
	})
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodPost, "/cdc/start", bytes.NewReader(body))
	req.Header.Set(mw.VerificationTokenHeader, token)
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)
	require.Equal(t, http.StatusAccepted, rr.Code)

	raw, err := os.ReadFile(s.cdcStatePath)
	require.NoError(t, err)

	for _, secret := range []string{"src-secret", "dst-secret", "salt-secret"} {
		assert.NotContains(t, string(raw), secret)
	}

	st, ok, err := loadCDCDesiredState(s.cdcStatePath)
	require.NoError(t, err)
	require.True(t, ok)
	assert.True(t, st.Running)
	assert.Equal(t, "dblab_state_slot", st.Start.SlotName)
	assert.Equal(t, []string{"source_dsn", "target_dsn", "masking_salt"}, st.OmittedSecrets)

	// an engine shutdown stops the runner the same way and must leave the desired state in place.
	_, err = s.CDCRunner().Stop(context.Background(), logicalcdc.TeardownOptions{})
	require.NoError(t, err)

	_, ok, err = loadCDCDesiredState(s.cdcStatePath)
	require.NoError(t, err)
	assert.True(t, ok)

	req = httptest.NewRequest(http.MethodPost, "/cdc/stop", nil)
	req.Header.Set(mw.VerificationTokenHeader, token)
	rr = httptest.NewRecorder()
	router.ServeHTTP(rr, req)
	require.Equal(t, http.StatusOK, rr.Code)

	_, ok, err = loadCDCDesiredState(s.cdcStatePath)
	require.NoError(t, err)
	assert.False(t, ok, "an explicit stop clears the desired state")
}

func TestResumeCDCAfterEngineRestart(t *testing.T) {
	t.Run("a start request whose secrets were not stored comes back stopped with a notice", func(t *testing.T) {
		s, _, _ := newCDCStateTestServer(t)
		require.NoError(t, writeCDCDesiredState(s.cdcStatePath, cdcDesiredState{
			Running: true, OmittedSecrets: []string{"source_dsn", "masking_salt"},
		}))

		s.resumeCDC()

		st := s.CDCRunner().Status()
		assert.Equal(t, "stopped", st.State)
		assert.False(t, st.Running)
		assert.Contains(t, st.LastError, "source_dsn embeds a password: give it through source_password_env")
		assert.Contains(t, st.LastError, "give it through salt_env")
		assert.Contains(t, st.LastError, "POST /cdc/start")
	})

	t.Run("a complete start request starts the runner again", func(t *testing.T) {
		t.Setenv("DBLAB_CDC_STATE_SALT", "env-salt")

		s, _, _ := newCDCStateTestServer(t)
		start := cdcStartRequest{
			SourceDSN:     "postgres://app@127.0.0.1:1/app?sslmode=disable",
			TargetDSN:     "postgres://app@127.0.0.1:1/app?sslmode=disable",
			Pool:          compatPoolName,
			SlotName:      "dblab_state_slot",
			MaskingConfig: &models.MaskingConfig{Version: "1", SaltEnv: "DBLAB_CDC_STATE_SALT"},
		}
		require.NoError(t, writeCDCDesiredState(s.cdcStatePath, cdcDesiredState{Running: true, Start: start}))

		s.resumeCDC()

		cfg, err := cdcConsumerConfig(start)
		require.NoError(t, err)
		_, err = s.CDCRunner().Start(cfg)
		require.ErrorIs(t, err, logicalcdc.ErrConsumerAlreadyRunning)
	})

	t.Run("no desired state starts nothing", func(t *testing.T) {
		s, _, _ := newCDCStateTestServer(t)

		s.resumeCDC()

		assert.Equal(t, "awaiting_samples", s.CDCRunner().Status().State)
	})
}

func TestPersistableCDCStartKeepsPasswordReferences(t *testing.T) {
	got, omitted := persistableCDCStart(cdcStartRequest{
		SourceDSN: "postgres://app@src/app", TargetDSN: "postgres://app@dst/app",
		SourcePasswordEnv: "DBLAB_CDC_SOURCE_PASSWORD", TargetPasswordEnv: "DBLAB_CDC_TARGET_PASSWORD",
		TargetSSLPasswordEnv: "DBLAB_CDC_TARGET_SSLPASSWORD",
	})

	assert.Empty(t, omitted)
	assert.Equal(t, "postgres://app@src/app", got.SourceDSN)
	assert.Equal(t, "DBLAB_CDC_SOURCE_PASSWORD", got.SourcePasswordEnv)
	assert.Equal(t, "DBLAB_CDC_TARGET_PASSWORD", got.TargetPasswordEnv)
	assert.Equal(t, "DBLAB_CDC_TARGET_SSLPASSWORD", got.TargetSSLPasswordEnv)
}

func TestCDCStartRejectsAnEmbeddedPasswordWithAReference(t *testing.T) {
	t.Setenv("DBLAB_CDC_SOURCE_STATE_PASSWORD", "env-password")

	s, router, token := newCDCStateTestServer(t)

	body, err := json.Marshal(map[string]any{
		"source_dsn":          "postgres://app:embedded@127.0.0.1:1/app",
		"source_password_env": "DBLAB_CDC_SOURCE_STATE_PASSWORD",
		"target_dsn":          "postgres://app@127.0.0.1:1/app",
		"pool":                compatPoolName,
		"masking_salt":        "salt",
		"masking_config":      map[string]any{"version": "1", "salt_env": "UNUSED"},
	})
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodPost, "/cdc/start", bytes.NewReader(body))
	req.Header.Set(mw.VerificationTokenHeader, token)
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)

	require.Equal(t, http.StatusBadRequest, rr.Code)
	assert.Contains(t, rr.Body.String(), "source_dsn embeds a password and source_password_env is set")
	assert.NotContains(t, rr.Body.String(), "embedded@")

	_, ok, err := loadCDCDesiredState(s.cdcStatePath)
	require.NoError(t, err)
	assert.False(t, ok, "a rejected start is not remembered")
}

func TestResumeCDCReportsAStartThatFails(t *testing.T) {
	s, _, _ := newCDCStateTestServer(t)
	require.NoError(t, writeCDCDesiredState(s.cdcStatePath, cdcDesiredState{Running: true, Start: cdcStartRequest{
		SourceDSN: "postgres://app@127.0.0.1:1/app", TargetDSN: "postgres://app@127.0.0.1:1/app",
		Pool:              compatPoolName,
		SourcePasswordEnv: "DBLAB_CDC_SOURCE_STATE_UNSET_PASSWORD",
		MaskingConfig:     &models.MaskingConfig{Version: "1", SaltEnv: "DBLAB_CDC_STATE_UNSET_SALT"},
	}}))

	s.resumeCDC()

	st := s.CDCRunner().Status()
	assert.Equal(t, "stopped", st.State)
	assert.Contains(t, st.LastError, "could not be started again")
	assert.Contains(t, st.LastError, "DBLAB_CDC_STATE_UNSET_SALT")
}

func TestEngineShutdownKeepsTheDesiredState(t *testing.T) {
	s, _, _ := newCDCStateTestServer(t)
	s.httpSrv = &http.Server{}
	s.CDCRunner()
	require.NoError(t, writeCDCDesiredState(s.cdcStatePath, cdcDesiredState{Running: true}))

	require.NoError(t, s.Shutdown(context.Background()))

	st, ok, err := loadCDCDesiredState(s.cdcStatePath)
	require.NoError(t, err)
	require.True(t, ok)
	assert.True(t, st.Running)
}

func TestCDCPasswordReferencesMustUseTheirRolePrefix(t *testing.T) {
	cases := []struct {
		name     string
		field    string
		envName  string
		accepted bool
		pattern  string
	}{
		{"source prefix for the source", "source_password_env", "DBLAB_CDC_SOURCE_PASSWORD", true, ""},
		{"target prefix for the target", "target_password_env", "DBLAB_CDC_TARGET_PASSWORD", true, ""},
		{"empty means no reference", "target_password_env", "", true, ""},
		{"target prefix for the source", "source_password_env", "DBLAB_CDC_TARGET_PASSWORD", false, "^DBLAB_CDC_SOURCE_[A-Z0-9_]+$"},
		{"source prefix for the target", "target_sslpassword_env", "DBLAB_CDC_SOURCE_PASSWORD", false, "^DBLAB_CDC_TARGET_[A-Z0-9_]+$"},
		{"shared prefix only", "source_password_env", "DBLAB_CDC_PASSWORD", false, "^DBLAB_CDC_SOURCE_[A-Z0-9_]+$"},
		{"salt variable", "target_password_env", "DBLAB_MASKING_SALT_CI", false, "^DBLAB_CDC_TARGET_[A-Z0-9_]+$"},
		{"wrong prefix", "source_password_env", "AWS_SECRET_ACCESS_KEY", false, "^DBLAB_CDC_SOURCE_[A-Z0-9_]+$"},
		{"remote token prefix", "target_password_env", "DBLAB_REMOTE_TOKEN", false, "^DBLAB_CDC_TARGET_[A-Z0-9_]+$"},
		{"lowercase", "source_sslpassword_env", "dblab_cdc_source_key", false, "^DBLAB_CDC_SOURCE_[A-Z0-9_]+$"},
		{"name with equals sign", "target_sslpassword_env", "DBLAB_CDC_TARGET_X=Y", false, "^DBLAB_CDC_TARGET_[A-Z0-9_]+$"},
	}

	for _, tc := range cases {
		t.Run("start/"+tc.name, func(t *testing.T) {
			t.Setenv("DBLAB_CDC_SOURCE_PASSWORD", "env-password")
			t.Setenv("DBLAB_CDC_TARGET_PASSWORD", "env-password")

			s, router, token := newCDCStateTestServer(t)

			req := map[string]any{
				"source_dsn":     "postgres://app@127.0.0.1:1/app?sslmode=disable",
				"target_dsn":     "postgres://app@127.0.0.1:1/app?sslmode=disable",
				"pool":           compatPoolName,
				"masking_salt":   "salt",
				"masking_config": map[string]any{"version": "1", "salt_env": "UNUSED"},
			}
			if tc.envName != "" {
				req[tc.field] = tc.envName
			}

			body, err := json.Marshal(req)
			require.NoError(t, err)

			httpReq := httptest.NewRequest(http.MethodPost, "/cdc/start", bytes.NewReader(body))
			httpReq.Header.Set(mw.VerificationTokenHeader, token)
			rr := httptest.NewRecorder()
			router.ServeHTTP(rr, httpReq)

			_, persisted, err := loadCDCDesiredState(s.cdcStatePath)
			require.NoError(t, err)

			if tc.accepted {
				assert.Equal(t, http.StatusAccepted, rr.Code)
				assert.True(t, persisted)

				return
			}

			require.Equal(t, http.StatusBadRequest, rr.Code)
			assert.Contains(t, rr.Body.String(), "invalid "+tc.field+" name")
			assert.Contains(t, rr.Body.String(), tc.pattern)
			assert.False(t, persisted, "a rejected reference is never stored")
			assert.Equal(t, "awaiting_samples", s.CDCRunner().Status().State, "nothing was started")
		})
	}

	t.Run("auto-restart revalidates a stored name", func(t *testing.T) {
		t.Setenv("PGPASSWORD", "engine-secret")

		s, _, _ := newCDCStateTestServer(t)
		require.NoError(t, writeCDCDesiredState(s.cdcStatePath, cdcDesiredState{Running: true, Start: cdcStartRequest{
			SourceDSN: "postgres://app@127.0.0.1:1/app", TargetDSN: "postgres://app@127.0.0.1:1/app",
			SourcePasswordEnv: "PGPASSWORD",
			MaskingConfig:     &models.MaskingConfig{Version: "1", SaltEnv: "UNUSED"},
		}}))

		s.resumeCDC()

		st := s.CDCRunner().Status()
		assert.Equal(t, "stopped", st.State)
		assert.Contains(t, st.LastError, `invalid source_password_env name "PGPASSWORD"`)
		assert.Contains(t, st.LastError, "^DBLAB_CDC_SOURCE_[A-Z0-9_]+$")
		assert.NotContains(t, st.LastError, "engine-secret")
	})
}

func TestForceResyncStaysStoredUntilTheStartRecordsIt(t *testing.T) {
	s, router, token := newCDCStateTestServer(t)

	body, err := json.Marshal(map[string]any{
		"source_dsn":     "postgres://app@127.0.0.1:1/app?sslmode=disable",
		"target_dsn":     "postgres://app@127.0.0.1:1/app?sslmode=disable",
		"pool":           compatPoolName,
		"force_resync":   true,
		"start_lsn":      "0/16B3748",
		"masking_salt":   "salt",
		"masking_config": map[string]any{"version": "1", "salt_env": "UNUSED"},
	})
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodPost, "/cdc/start", bytes.NewReader(body))
	req.Header.Set(mw.VerificationTokenHeader, token)
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)
	require.Equal(t, http.StatusAccepted, rr.Code)

	st, ok, err := loadCDCDesiredState(s.cdcStatePath)
	require.NoError(t, err)
	require.True(t, ok)
	assert.True(t, st.Start.ForceResync, "a restart before the resync is recorded on the target performs it")
	assert.Empty(t, st.Start.StartLSN)

	s.recordCDCResyncDone()

	st, ok, err = loadCDCDesiredState(s.cdcStatePath)
	require.NoError(t, err)
	require.True(t, ok)
	assert.False(t, st.Start.ForceResync, "once recorded, a restart resumes instead of resyncing again")
	assert.True(t, st.Running)
}

func TestResumeCDCLeavesAManualStartRunning(t *testing.T) {
	s, _, _ := newCDCStateTestServer(t)
	start := cdcStartRequest{
		SourceDSN: "postgres://app@127.0.0.1:1/app?sslmode=disable", TargetDSN: "postgres://app@127.0.0.1:1/app?sslmode=disable",
		Pool: compatPoolName, MaskingSalt: "salt", MaskingConfig: &models.MaskingConfig{Version: "1", SaltEnv: "UNUSED"},
	}

	cfg, err := cdcConsumerConfig(start)
	require.NoError(t, err)
	_, err = s.CDCRunner().Start(cfg)
	require.NoError(t, err)

	require.NoError(t, writeCDCDesiredState(s.cdcStatePath, cdcDesiredState{Running: true, Start: start}))

	s.resumeCDC()

	st := s.CDCRunner().Status()
	assert.NotContains(t, st.LastError, "could not be started again")
	assert.NotEqual(t, "stopped", st.State, "the running pipeline is what the stored state asked for")
}

func stopCDCRequest(t *testing.T, router *mux.Router, token, body string) *httptest.ResponseRecorder {
	t.Helper()

	req := httptest.NewRequest(http.MethodPost, "/cdc/stop", strings.NewReader(body))
	req.Header.Set(mw.VerificationTokenHeader, token)
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)

	return rr
}

// unreachableCDCStart is a start request whose source refuses connections.
func unreachableCDCStart() cdcStartRequest {
	return cdcStartRequest{
		SourceDSN:     "postgres://app@127.0.0.1:1/app?sslmode=disable",
		TargetDSN:     "postgres://app@127.0.0.1:1/app?sslmode=disable",
		Pool:          compatPoolName,
		SlotName:      "dblab_state_slot",
		MaskingConfig: &models.MaskingConfig{Version: "1", SaltEnv: "DBLAB_CDC_STATE_SALT"},
	}
}

func TestCDCStopTeardownAfterEngineRestart(t *testing.T) {
	const dropBoth = `{"drop_slot":true,"drop_publication":true}`

	cases := []struct {
		name     string
		stored   *cdcDesiredState
		wantCode int
		wantText string
	}{
		{"no stored start", nil, http.StatusBadRequest, "no stored CDC start"},
		{"source_dsn was not stored", &cdcDesiredState{Running: true, OmittedSecrets: []string{"source_dsn"}},
			http.StatusBadRequest, "source_dsn"},
		{"source cannot be reached", &cdcDesiredState{Running: true, Start: unreachableCDCStart()},
			http.StatusInternalServerError, "slot drop"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, router, token := newCDCStateTestServer(t)

			if tc.stored != nil {
				require.NoError(t, writeCDCDesiredState(s.cdcStatePath, *tc.stored))
			}

			rr := stopCDCRequest(t, router, token, dropBoth)
			assert.Equal(t, tc.wantCode, rr.Code)
			assert.Contains(t, rr.Body.String(), tc.wantText)

			st, ok, err := loadCDCDesiredState(s.cdcStatePath)
			require.NoError(t, err)
			require.Equal(t, tc.stored != nil, ok, "a teardown that did not happen keeps the stored start")
			assert.False(t, st.Running, "a stopped pipeline is not resumed")

			s.resumeCDC()
			assert.False(t, s.CDCRunner().Status().Running)
		})
	}

	t.Run("a failed teardown of a running consumer keeps the stored start", func(t *testing.T) {
		t.Setenv("DBLAB_CDC_STATE_SALT", "env-salt")

		s, router, token := newCDCStateTestServer(t)
		require.NoError(t, writeCDCDesiredState(s.cdcStatePath, cdcDesiredState{Running: true, Start: unreachableCDCStart()}))
		s.resumeCDC()

		assert.Equal(t, http.StatusInternalServerError, stopCDCRequest(t, router, token, dropBoth).Code)

		st, ok, err := loadCDCDesiredState(s.cdcStatePath)
		require.NoError(t, err)
		require.True(t, ok)
		assert.False(t, st.Running)
		assert.Equal(t, "dblab_state_slot", st.Start.SlotName)
	})

	t.Run("the record a stop leaves for the declarative section is not torn down from", func(t *testing.T) {
		s, router, token := newCDCStateTestServer(t)
		s.SetLogicalCDC(srvCfg.LogicalCDC{Enabled: true, SourceDSN: "postgres://user:leaked@db:5432/app"})

		for range 2 {
			rr := stopCDCRequest(t, router, token, dropBoth)
			assert.Equal(t, http.StatusBadRequest, rr.Code)
			assert.Contains(t, rr.Body.String(), "no stored CDC start")
		}

		st, ok, err := loadCDCDesiredState(s.cdcStatePath)
		require.NoError(t, err)
		require.True(t, ok, "a failed teardown still keeps the section from starting CDC again")
		assert.False(t, st.Running)

		s.resumeCDC()
		assert.Empty(t, s.CDCRunner().Status().LastError)
	})

	t.Run("a stop without teardown forgets the stored start", func(t *testing.T) {
		s, router, token := newCDCStateTestServer(t)
		require.NoError(t, writeCDCDesiredState(s.cdcStatePath, cdcDesiredState{Running: true, Start: unreachableCDCStart()}))

		assert.Equal(t, http.StatusOK, stopCDCRequest(t, router, token, "").Code)

		_, ok, err := loadCDCDesiredState(s.cdcStatePath)
		require.NoError(t, err)
		assert.False(t, ok)
	})
}
