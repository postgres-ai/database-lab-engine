/*
2026 © Postgres.ai
*/

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	yamlv2 "gopkg.in/yaml.v2"

	"gitlab.com/postgres-ai/database-lab/v3/internal/local"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/config"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

type stubRunner struct {
	handler func(name string, args []string) ([]byte, error)
}

func (s *stubRunner) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	return s.handler(name, args)
}

func TestRunGenConfigAndSecretStripping(t *testing.T) {
	tmpDir := t.TempDir()
	outPath := filepath.Join(tmpDir, "server.yml")
	pwdPath := filepath.Join(tmpDir, "pgpassword")

	var stdout, stderr bytes.Buffer

	code := run(context.Background(), []string{
		"gen-config",
		"--from", "dsn:postgresql://reader:topSecret99@db.example:5432/app?sslmode=require&password=ignored",
		"--pg-version", "18",
		"--port", "3456",
		"--token", "test-tok",
		"--output", outPath,
		"--pgpassword-file", pwdPath,
	}, &stdout, &stderr, nil)

	require.Equal(t, exitCodeOK, code, "stderr: %s", stderr.String())
	assert.Empty(t, stdout.String())
	assert.NotContains(t, stderr.String(), "topSecret99")

	rawCfg, err := os.ReadFile(outPath)
	require.NoError(t, err)
	assert.NotContains(t, string(rawCfg), "topSecret99")
	assert.NotContains(t, string(rawCfg), "embeddedJoe")
	assert.NotContains(t, string(rawCfg), "databaseContainer")

	info, err := os.Stat(outPath)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	var parsed config.Config
	require.NoError(t, yamlv2.UnmarshalStrict(rawCfg, &parsed))
	assert.Equal(t, uint(3456), parsed.Server.Port)
	assert.Equal(t, "test-tok", parsed.Server.VerificationToken)

	rawPwd, err := os.ReadFile(pwdPath)
	require.NoError(t, err)
	assert.Equal(t, "topSecret99", string(rawPwd))

	pwdInfo, err := os.Stat(pwdPath)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), pwdInfo.Mode().Perm())
}

func TestRunGenConfigStdoutDryRunNeverPrintsPassword(t *testing.T) {
	var stdout, stderr bytes.Buffer

	code := run(context.Background(), []string{
		"gen-config",
		"--from", "dsn:host=10.0.0.2 dbname=mydb user=u password=neverLeakMe sslmode=require",
		"--token", "tok",
	}, &stdout, &stderr, nil)

	require.Equal(t, exitCodeOK, code, "stderr: %s", stderr.String())
	assert.NotContains(t, stdout.String(), "neverLeakMe")
	assert.NotContains(t, stderr.String(), "neverLeakMe")
	assert.Contains(t, stdout.String(), "sslmode=require")
}

func TestRunWatchdogCheck(t *testing.T) {
	runner := &stubRunner{
		handler: func(name string, args []string) ([]byte, error) {
			cmd := strings.Join(append([]string{name}, args...), " ")

			switch {
			case strings.Contains(cmd, "zpool get -H -p -o name,property,value,source health dblab_pool"):
				return []byte("dblab_pool\thealth\tONLINE\t-\n"), nil
			case strings.Contains(cmd, "zfs list -H -p -r -o name,mounted dblab_pool"):
				return []byte("dblab_pool\tyes\ndblab_pool/dataset_1\tyes\n"), nil
			case strings.Contains(cmd, "findmnt -no PROPAGATION"):
				return []byte("shared\n"), nil
			default:
				return []byte(""), nil
			}
		},
	}

	var stdout, stderr bytes.Buffer

	code := run(context.Background(), []string{
		"watchdog-check",
		"--pool-name", "dblab_pool",
		"--datasets", "dataset_1",
		"--json",
	}, &stdout, &stderr, runner)

	require.Equal(t, exitCodeOK, code, "stderr: %s", stderr.String())

	var status local.HealthStatus
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &status))
	assert.True(t, status.Healthy)
	assert.True(t, status.PoolOnline)
	assert.True(t, status.MountsValid)
	assert.True(t, status.RSharedValid)
}

func TestRunGenConfigReadsTokenFromEnv(t *testing.T) {
	t.Setenv("DBLAB_VERIFICATION_TOKEN", "env-secret-tok")

	var stdout, stderr bytes.Buffer

	code := run(context.Background(), []string{
		"gen-config",
		"--from", "empty",
	}, &stdout, &stderr, nil)

	require.Equal(t, exitCodeOK, code, "stderr: %s", stderr.String())

	var parsed config.Config
	require.NoError(t, yamlv2.UnmarshalStrict(stdout.Bytes(), &parsed))
	assert.Equal(t, "env-secret-tok", parsed.Server.VerificationToken)
}

func TestRunTTLSweep(t *testing.T) {
	now := time.Now()
	oldTime := models.NewLocalTime(now.Add(-2 * time.Hour))
	freshTime := models.NewLocalTime(now.Add(-2 * time.Minute))
	futureDelete := models.NewLocalTime(now.Add(20 * time.Minute))
	pastDelete := models.NewLocalTime(now.Add(-5 * time.Minute))

	newTestServer := func(clones []*models.Clone) (*httptest.Server, *[]string, *sync.Mutex) {
		var (
			mu      sync.Mutex
			deleted []string
		)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "secret-token", r.Header.Get("Verification-Token"))

			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/status":
				resp := models.InstanceStatus{
					Cloning: models.Cloning{Clones: clones},
				}
				_ = json.NewEncoder(w).Encode(resp)
			case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/clone/"):
				mu.Lock()
				deleted = append(deleted, strings.TrimPrefix(r.URL.Path, "/clone/"))
				mu.Unlock()
				w.WriteHeader(http.StatusOK)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))

		return srv, &deleted, &mu
	}

	t.Run("default sweep never blindly destroys unprotected clones without DeleteAt", func(t *testing.T) {
		srv, deleted, _ := newTestServer([]*models.Clone{
			{ID: "agent-active-no-deleteat-1", CreatedAt: oldTime, Protected: false},
			{ID: "agent-expired-deleteat-2", CreatedAt: oldTime, Protected: false, DeleteAt: pastDelete},
			{ID: "agent-protected-3", CreatedAt: oldTime, Protected: true},
			{ID: "agent-future-deleteat-4", CreatedAt: oldTime, DeleteAt: futureDelete},
			{ID: "agent-fresh-5", CreatedAt: freshTime},
			{ID: "manual-clone-6", CreatedAt: oldTime},
		})
		defer srv.Close()

		var stdout, stderr bytes.Buffer

		code := run(context.Background(), []string{
			"ttl-sweep",
			"--api-url", srv.URL,
			"--token", "secret-token",
			"--idle-ttl", "30m",
			"--json",
		}, &stdout, &stderr, nil)

		require.Equal(t, exitCodeOK, code, "stderr: %s", stderr.String())

		var report local.SweepReport
		require.NoError(t, json.Unmarshal(stdout.Bytes(), &report))
		assert.Equal(t, []string{"agent-expired-deleteat-2"}, report.Destroyed)
		assert.Equal(t, []string{"agent-active-no-deleteat-1", "agent-future-deleteat-4"}, report.ActiveSkipped)
		assert.Equal(t, []string{"agent-protected-3"}, report.ProtectedSkipped)
		assert.Equal(t, []string{"agent-expired-deleteat-2"}, *deleted)
	})

	t.Run("force-age sweeps old clones without DeleteAt while respecting per-clone maxIdleMinutes", func(t *testing.T) {
		srv, deleted, _ := newTestServer([]*models.Clone{
			{ID: "agent-old-1", CreatedAt: oldTime, Protected: false},
			{ID: "agent-long-ttl-2", CreatedAt: oldTime, Protected: false, Metadata: models.CloneMetadata{MaxIdleMinutes: 240}},
			{ID: "agent-protected-3", CreatedAt: oldTime, Protected: true},
			{ID: "agent-future-deleteat-4", CreatedAt: oldTime, DeleteAt: futureDelete},
		})
		defer srv.Close()

		var stdout, stderr bytes.Buffer

		code := run(context.Background(), []string{
			"ttl-sweep",
			"--api-url", srv.URL,
			"--token", "secret-token",
			"--idle-ttl", "30m",
			"--force-age",
			"--json",
		}, &stdout, &stderr, nil)

		require.Equal(t, exitCodeOK, code, "stderr: %s", stderr.String())

		var report local.SweepReport
		require.NoError(t, json.Unmarshal(stdout.Bytes(), &report))
		assert.Equal(t, []string{"agent-old-1"}, report.Destroyed)
		assert.Equal(t, []string{"agent-future-deleteat-4"}, report.ActiveSkipped)
		assert.Equal(t, []string{"agent-protected-3"}, report.ProtectedSkipped)
		assert.Equal(t, []string{"agent-old-1"}, *deleted)
	})
}
