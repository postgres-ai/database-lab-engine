/*
2026 © Postgres.ai
*/

package local

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	yamlv2 "gopkg.in/yaml.v2"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/config"
)

func TestBuildBootstrapPlanEmpty(t *testing.T) {
	plan, err := BuildBootstrapPlan(BootstrapOptions{
		Platform: PlatformMacOSColima, Arch: ArchARM64, From: "empty",
		PGVersion: 18, MaxIdleMinutes: 45, VerificationToken: "local-test-token",
	})
	require.NoError(t, err)
	require.NotNil(t, plan)

	assert.Equal(t, "linux/arm64", plan.Images.DockerPlatform)
	assert.Equal(t, "postgresai/extended-postgres:18", plan.Images.Database)
	assert.True(t, plan.Config.EmbeddedUI.Enabled)
	assert.False(t, plan.Config.Platform.EnableTelemetry)
	assert.Empty(t, plan.Config.Platform.OrgKey)
	assert.Empty(t, plan.Config.Platform.AccessToken)
	assert.Equal(t, uint(45), plan.Config.Cloning.MaxIdleMinutes)
	assert.Equal(t, []string{"physicalSnapshot"}, plan.Config.Retrieval.Jobs)
	assert.Equal(t, "dblab_pool/dataset_1@initial_data", plan.InitialSnapshot)
	assert.Equal(t, [][]string{{"pg_isready", "-U", "postgres", "-d", "postgres"}}, plan.InitCommands)
	assert.NotContains(t, string(plan.ConfigYAML), "embeddedJoe")
	assert.NotContains(t, string(plan.ConfigYAML), "databaseContainer")

	// Verify generated YAML strictly unmarshals into the real engine Config struct with zero unknown keys.
	var engineCfg config.Config
	require.NoError(t, yamlv2.UnmarshalStrict(plan.ConfigYAML, &engineCfg))
	assert.Equal(t, "local-test-token", engineCfg.Server.VerificationToken)
	assert.Equal(t, uint(2345), engineCfg.Server.Port)
	assert.Equal(t, "postgresai/extended-postgres:18", engineCfg.Provision.DockerImage)
	assert.Equal(t, "512mb", engineCfg.Provision.ContainerConfig["shm-size"])
	assert.True(t, engineCfg.EmbeddedUI.Enabled)
	assert.Equal(t, uint(45), engineCfg.Cloning.MaxIdleMinutes)
}

func TestBuildBootstrapPlanPGDump(t *testing.T) {
	tmpDir := t.TempDir()

	customFile := filepath.Join(tmpDir, "app.dump")
	require.NoError(t, os.WriteFile(customFile, []byte("PGDMP\x01\x0e\x00test"), 0o600))

	plainFile := filepath.Join(tmpDir, "schema.sql")
	require.NoError(t, os.WriteFile(plainFile, []byte("create table t(id int);"), 0o600))

	gzFile := filepath.Join(tmpDir, "schema.sql.gz")
	require.NoError(t, os.WriteFile(gzFile, []byte{0x1f, 0x8b, 0x08, 0x00}, 0o600))

	dumpDir := filepath.Join(tmpDir, "dir_dump")
	require.NoError(t, os.MkdirAll(dumpDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dumpDir, "toc.dat"), []byte("PGDMP"), 0o600))

	cases := []struct {
		name           string
		from           string
		expectedFormat DumpFormat
		expectedBinary string
	}{
		{name: "custom archive", from: "pg_dump:" + customFile, expectedFormat: DumpFormatCustom, expectedBinary: "pg_restore"},
		{name: "directory archive", from: "pg_dump:" + dumpDir, expectedFormat: DumpFormatDirectory, expectedBinary: "pg_restore"},
		{name: "plain sql", from: "pg_dump:" + plainFile, expectedFormat: DumpFormatPlain, expectedBinary: "psql"},
		{name: "gzipped sql", from: "pg_dump:" + gzFile, expectedFormat: DumpFormatPlain, expectedBinary: "sh"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := BuildBootstrapPlan(BootstrapOptions{
				Platform: PlatformUbuntu, Arch: ArchAMD64, From: tc.from, PGVersion: 19,
			})
			require.NoError(t, err)
			assert.Equal(t, SourcePGDump, plan.Source.Kind)
			assert.Equal(t, tc.expectedFormat, plan.Source.DumpFormat)
			assert.Equal(t, "linux/amd64", plan.Images.DockerPlatform)
			assert.Equal(t, "postgresai/extended-postgres:19", plan.Images.Database)
			assert.Equal(t, "dblab_pool/dataset_1@initial_data", plan.InitialSnapshot)
			require.Len(t, plan.InitCommands, 1)
			assert.Equal(t, tc.expectedBinary, plan.InitCommands[0][0])
		})
	}

	t.Run("missing dump file fails", func(t *testing.T) {
		_, err := BuildBootstrapPlan(BootstrapOptions{From: "pg_dump:" + filepath.Join(tmpDir, "missing.dump")})
		require.Error(t, err)
	})

	t.Run("empty dump file fails", func(t *testing.T) {
		emptyFile := filepath.Join(tmpDir, "empty.sql")
		require.NoError(t, os.WriteFile(emptyFile, nil, 0o600))
		_, err := BuildBootstrapPlan(BootstrapOptions{From: "pg_dump:" + emptyFile})
		require.Error(t, err)
	})
}

func TestBuildBootstrapPlanDSN(t *testing.T) {
	t.Run("uri dsn strips user:pass@ from connectionString and server.yml", func(t *testing.T) {
		plan, err := BuildBootstrapPlan(BootstrapOptions{
			Platform: PlatformUbuntu, Arch: ArchAMD64, PGVersion: 17,
			From: "dsn:postgresql://readonly:s3cr3t@db.internal:5433/prod?sslmode=require",
		})
		require.NoError(t, err)
		assert.Equal(t, SourceDSN, plan.Source.Kind)
		assert.Equal(t, "db.internal", plan.Source.Host)
		assert.Equal(t, 5433, plan.Source.Port)
		assert.Equal(t, "readonly", plan.Source.User)
		assert.Equal(t, "prod", plan.Source.DBName)
		assert.Equal(t, "s3cr3t", plan.Source.Password)
		assert.Equal(t, "s3cr3t", plan.EnvVars["PGPASSWORD"])
		assert.Empty(t, plan.InitialSnapshot)
		assert.NotContains(t, plan.Source.DSN, "s3cr3t")
		assert.NotContains(t, string(plan.ConfigYAML), "s3cr3t")
		assert.Contains(t, plan.Source.DSN, "sslmode=require")
		assert.Equal(t, []string{"logicalDump", "logicalRestore", "logicalSnapshot"}, plan.Config.Retrieval.Jobs)
		assert.Equal(t, "data", plan.Config.PoolManager.DataSubDir)
		assert.NotEmpty(t, plan.Warnings)

		dumpSrc, ok := plan.Config.Retrieval.JobsSpec["logicalDump"].Options["source"].(map[string]interface{})
		require.True(t, ok)
		assert.Equal(t, "remote", dumpSrc["type"])
		assert.NotContains(t, dumpSrc["connectionString"], "s3cr3t")

		connMap, ok := dumpSrc["connection"].(map[string]interface{})
		require.True(t, ok)
		_, hasPwd := connMap["password"]
		assert.False(t, hasPwd, "server.yml connection block must never contain raw passwords")

		var engineCfg config.Config
		require.NoError(t, yamlv2.UnmarshalStrict(plan.ConfigYAML, &engineCfg))
	})

	t.Run("uri dsn strips ?password= query param", func(t *testing.T) {
		plan, err := BuildBootstrapPlan(BootstrapOptions{
			Platform: PlatformUbuntu, Arch: ArchAMD64, PGVersion: 18,
			From: "dsn:postgresql://readonly@db.internal:5432/prod?password=querySecret123",
		})
		require.NoError(t, err)
		assert.Equal(t, "querySecret123", plan.Source.Password)
		assert.Equal(t, "querySecret123", plan.EnvVars["PGPASSWORD"])
		assert.Equal(t, "postgresql://readonly@db.internal:5432/prod", plan.Source.DSN)
		assert.NotContains(t, plan.Source.DSN, "password")
		assert.NotContains(t, plan.Source.DSN, "querySecret123")
		assert.NotContains(t, string(plan.ConfigYAML), "querySecret123")
	})

	t.Run("uri dsn strips &password= while preserving other query params", func(t *testing.T) {
		plan, err := BuildBootstrapPlan(BootstrapOptions{
			Platform: PlatformUbuntu, Arch: ArchAMD64, PGVersion: 18,
			From: "dsn:postgres://app@db.internal:5432/shop?sslmode=require&password=ampSecret456&connect_timeout=5",
		})
		require.NoError(t, err)
		assert.Equal(t, "ampSecret456", plan.Source.Password)
		assert.Equal(t, "ampSecret456", plan.EnvVars["PGPASSWORD"])
		assert.NotContains(t, plan.Source.DSN, "password")
		assert.NotContains(t, plan.Source.DSN, "ampSecret456")
		assert.NotContains(t, string(plan.ConfigYAML), "ampSecret456")
		assert.Contains(t, plan.Source.DSN, "sslmode=require")
		assert.Contains(t, plan.Source.DSN, "connect_timeout=5")
	})

	t.Run("keyword dsn strips unquoted password= from connectionString and server.yml", func(t *testing.T) {
		plan, err := BuildBootstrapPlan(BootstrapOptions{
			Platform: PlatformMacOSColima, Arch: ArchARM64,
			From: "dsn:host=10.0.0.5 port=5432 user=app dbname=orders password=kwSecret789 sslmode=verify-full",
		})
		require.NoError(t, err)
		assert.Equal(t, "10.0.0.5", plan.Source.Host)
		assert.Equal(t, "orders", plan.Source.DBName)
		assert.Equal(t, "kwSecret789", plan.Source.Password)
		assert.Equal(t, "kwSecret789", plan.EnvVars["PGPASSWORD"])
		assert.NotContains(t, plan.Source.DSN, "password=")
		assert.NotContains(t, plan.Source.DSN, "kwSecret789")
		assert.NotContains(t, string(plan.ConfigYAML), "kwSecret789")
		assert.Contains(t, plan.Source.DSN, "sslmode=verify-full")
	})

	t.Run("keyword dsn strips quoted password= containing spaces", func(t *testing.T) {
		plan, err := BuildBootstrapPlan(BootstrapOptions{
			Platform: PlatformMacOSColima, Arch: ArchARM64,
			From: "dsn:host=10.0.0.5 dbname=orders user=app password='my spaced secret' sslmode=require",
		})
		require.NoError(t, err)
		assert.Equal(t, "my spaced secret", plan.Source.Password)
		assert.Equal(t, "my spaced secret", plan.EnvVars["PGPASSWORD"])
		assert.NotContains(t, plan.Source.DSN, "password=")
		assert.NotContains(t, plan.Source.DSN, "spaced")
		assert.NotContains(t, string(plan.ConfigYAML), "spaced")
		assert.Contains(t, plan.Source.DSN, "sslmode=require")
	})

	t.Run("invalid dsn fails", func(t *testing.T) {
		_, err := BuildBootstrapPlan(BootstrapOptions{From: "dsn:dbname=only"})
		require.Error(t, err)
	})
}

func TestBuildBootstrapPlanSupabaseAndValidation(t *testing.T) {
	plan, err := BuildBootstrapPlan(BootstrapOptions{
		Platform: PlatformMacOSColima, Arch: ArchARM64, Supabase: true, From: "empty",
	})
	require.NoError(t, err)
	assert.Equal(t, supabasePostgresImage, plan.Images.Database)
	assert.Equal(t, supabaseAdminUser, plan.Config.Global.Database.Username)
	assert.Equal(t, "", plan.Config.PoolManager.DataSubDir)

	cfgPath := filepath.Join(t.TempDir(), "server.yml")
	require.NoError(t, WriteConfig(cfgPath, plan))

	info, err := os.Stat(cfgPath)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	written, err := os.ReadFile(cfgPath)
	require.NoError(t, err)
	assert.Equal(t, plan.ConfigYAML, written)

	_, err = BuildBootstrapPlan(BootstrapOptions{PGVersion: 16})
	require.Error(t, err)

	_, err = BuildBootstrapPlan(BootstrapOptions{From: "unknown:foo"})
	require.Error(t, err)
}

type fakeRunner struct {
	mu      sync.Mutex
	calls   []string
	handler func(name string, args []string) ([]byte, error)
}

func (f *fakeRunner) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	f.mu.Lock()
	f.calls = append(f.calls, strings.Join(append([]string{name}, args...), " "))
	f.mu.Unlock()

	return f.handler(name, args)
}

func TestExecRunnerOutput(t *testing.T) {
	t.Run("success returns standard output alone", func(t *testing.T) {
		out, err := ExecRunner{}.Run(context.Background(), "sh", "-c", "echo out; echo warn >&2")
		require.NoError(t, err)
		assert.Equal(t, "out\n", string(out))
	})

	t.Run("failure returns the diagnostics as well", func(t *testing.T) {
		out, err := ExecRunner{}.Run(context.Background(), "sh", "-c", "echo out; echo warn >&2; exit 1")
		require.Error(t, err)
		assert.Equal(t, "out\nwarn\n", string(out))
	})
}

func TestWatchdogHealthyAndSleepWakeRecovery(t *testing.T) {
	poolImported := false
	datasetsMounted := false
	rsharedSet := false
	loopAttached := false

	runner := &fakeRunner{
		handler: func(name string, args []string) ([]byte, error) {
			cmd := strings.Join(append([]string{name}, args...), " ")

			switch {
			case strings.Contains(cmd, "zpool get -H -p -o name,property,value,source health dblab_pool"):
				if !poolImported {
					return []byte("cannot open 'dblab_pool': no such pool"), errors.New("exit status 1")
				}
				return []byte("dblab_pool\thealth\tONLINE\t-\n"), nil
			case strings.Contains(cmd, "zfs list -H -p -r -o name,mounted dblab_pool"):
				if !poolImported {
					return []byte("cannot open 'dblab_pool': dataset does not exist"), errors.New("exit status 1")
				}
				if !datasetsMounted {
					return []byte("dblab_pool\tyes\ndblab_pool/dataset_1\tno\n"), nil
				}
				return []byte("dblab_pool\tyes\ndblab_pool/dataset_1\tyes\n"), nil
			case strings.Contains(cmd, "findmnt -no PROPAGATION"):
				if !rsharedSet {
					return []byte("private\n"), nil
				}
				return []byte("shared\n"), nil
			case strings.Contains(cmd, "losetup -j"):
				if !loopAttached {
					return []byte(""), nil
				}
				return []byte("/dev/loop0: [0000]:1 (/var/lib/dblab/zfs-disk.img)\n"), nil
			case strings.Contains(cmd, "losetup -fP"):
				loopAttached = true
				return []byte(""), nil
			case strings.Contains(cmd, "zpool import -f -N"):
				poolImported = true
				return []byte(""), nil
			case strings.Contains(cmd, "zfs mount -a"):
				datasetsMounted = true
				return []byte(""), nil
			case strings.Contains(cmd, "mount --make-rshared"):
				rsharedSet = true
				return []byte(""), nil
			default:
				return []byte(""), nil
			}
		},
	}

	nowVal := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)
	wd := NewWatchdog(WatchdogConfig{
		PoolName:           "dblab_pool",
		MountDir:           "/var/lib/dblab",
		DiskFile:           "/var/lib/dblab/zfs-disk.img",
		ExpectedDatasets:   []string{"dataset_1"},
		UseColima:          true,
		ColimaProfile:      "dblab",
		UseSudo:            true,
		CheckInterval:      10 * time.Second,
		SleepJumpThreshold: 30 * time.Second,
	}, runner, func() time.Time { return nowVal })

	// First check fails and triggers full recovery (rshared + loop + import + mount).
	status, err := wd.CheckAndRecover(context.Background())
	require.NoError(t, err)
	assert.True(t, status.Healthy)
	assert.True(t, status.Recovered)
	assert.True(t, status.PoolOnline)
	assert.True(t, status.MountsValid)
	assert.True(t, status.RSharedValid)
	assert.GreaterOrEqual(t, len(status.ActionsTaken), 4)
	assert.True(t, strings.HasPrefix(runner.calls[0], "colima ssh --profile dblab -- env LC_ALL=C sudo zpool get "), runner.calls[0])
	assert.Contains(t, runner.calls, "colima ssh --profile dblab -- sudo findmnt -no PROPAGATION /var/lib/dblab")
	assert.Contains(t, runner.calls, "colima ssh --profile dblab -- env LC_ALL=C sudo zpool import -f -N dblab_pool")
	assert.Contains(t, runner.calls, "colima ssh --profile dblab -- env LC_ALL=C sudo zfs mount -a")

	// Simulate macOS sleep/wake jump of 5 minutes where mounts dropped.
	nowVal = nowVal.Add(5 * time.Minute)
	datasetsMounted = false

	status, err = wd.CheckAndRecover(context.Background())
	require.NoError(t, err)
	assert.True(t, status.SleepDetected)
	assert.True(t, status.Healthy)
	assert.True(t, status.Recovered)
	assert.Contains(t, status.ActionsTaken, "zfs mount -a")
}

func TestWatchdogUnrecoverableReturnsError(t *testing.T) {
	runner := &fakeRunner{
		handler: func(_ string, _ []string) ([]byte, error) {
			return nil, errors.New("zfs kernel module unavailable")
		},
	}

	wd := NewWatchdog(WatchdogConfig{PoolName: "dblab_pool"}, runner, nil)
	status, err := wd.CheckAndRecover(context.Background())
	require.Error(t, err)
	assert.False(t, status.Healthy)
	assert.False(t, status.Recovered)
}

type fakeCloneBackend struct {
	mu           sync.Mutex
	created      map[string]ManagedClone
	destroyed    []string
	activeClones map[string]bool
	failCreate   bool
	failDestroy  map[string]error
	createCalls  atomic.Int64
}

func newFakeCloneBackend() *fakeCloneBackend {
	return &fakeCloneBackend{
		created:      make(map[string]ManagedClone),
		activeClones: make(map[string]bool),
		failDestroy:  make(map[string]error),
	}
}

func (b *fakeCloneBackend) CreateClone(_ context.Context, clone ManagedClone) error {
	b.createCalls.Add(1)
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.failCreate {
		return errors.New("disk full")
	}

	b.created[clone.CloneID] = clone

	return nil
}

func (b *fakeCloneBackend) DestroyClone(_ context.Context, cloneID string) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	if err, ok := b.failDestroy[cloneID]; ok {
		return err
	}

	delete(b.created, cloneID)
	b.destroyed = append(b.destroyed, cloneID)

	return nil
}

func (b *fakeCloneBackend) CloneActive(_ context.Context, cloneID string) (bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.activeClones[cloneID], nil
}

func TestAgentCloneManagerParallelIsolationAndConcurrencyGuard(t *testing.T) {
	backend := newFakeCloneBackend()
	nowVal := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)

	mgr := NewAgentCloneManager(AgentClonePolicy{
		MaxParallelClones: 6,
		DefaultIdleTTL:    15 * time.Minute,
		DefaultSnapshotID: "dblab_pool/dataset_1@initial_data",
	}, backend, func() time.Time { return nowVal })

	const workers = 10
	results := make(chan ManagedClone, workers)
	errs := make(chan error, workers)

	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			clone, err := mgr.Acquire(context.Background(), AgentCloneRequest{
				AgentID: fmt.Sprintf("Agent_%d", idx),
				TaskID:  fmt.Sprintf("issue #%d", idx),
				Labels:  map[string]string{"team": "backend"},
			})
			if err != nil {
				errs <- err
				return
			}
			results <- clone
		}(i)
	}

	wg.Wait()
	close(results)
	close(errs)

	seenIDs := make(map[string]bool)
	for clone := range results {
		assert.False(t, seenIDs[clone.CloneID], "duplicate clone ID %s", clone.CloneID)
		seenIDs[clone.CloneID] = true
		assert.Equal(t, "dblab_pool/dataset_1@initial_data", clone.SnapshotID)
		assert.Equal(t, "true", clone.Labels[LabelManaged])
		assert.Equal(t, clone.AgentID, clone.Labels[LabelAgent])
		assert.Equal(t, "backend", clone.Labels["team"])
		assert.True(t, strings.HasPrefix(clone.CloneID, "agent-"))
	}

	capErrors := 0
	for err := range errs {
		assert.ErrorIs(t, err, ErrMaxParallelClones)
		capErrors++
	}

	assert.Len(t, seenIDs, 6)
	assert.Equal(t, 4, capErrors)
	assert.Len(t, mgr.List(""), 6)

	// Releasing one clone frees a slot for another agent.
	all := mgr.List("")
	require.NoError(t, mgr.Release(context.Background(), all[0].CloneID))
	nextClone, err := mgr.Acquire(context.Background(), AgentCloneRequest{AgentID: "codex-7", TaskID: "pr-99"})
	require.NoError(t, err)
	assert.Contains(t, nextClone.CloneID, "agent-codex-7-pr-99-")
}

func TestAgentCloneManagerIdleTTLSweeper(t *testing.T) {
	backend := newFakeCloneBackend()
	nowVal := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)

	mgr := NewAgentCloneManager(AgentClonePolicy{
		MaxParallelClones: 10,
		DefaultIdleTTL:    10 * time.Minute,
		MaxIdleTTL:        time.Hour,
		DefaultSnapshotID: "snap_1",
	}, backend, func() time.Time { return nowVal })

	idleClone, err := mgr.Acquire(context.Background(), AgentCloneRequest{AgentID: "agent-idle", TaskID: "t1"})
	require.NoError(t, err)

	activeClone, err := mgr.Acquire(context.Background(), AgentCloneRequest{AgentID: "agent-active", TaskID: "t2"})
	require.NoError(t, err)
	backend.activeClones[activeClone.CloneID] = true

	protectedClone, err := mgr.Acquire(context.Background(), AgentCloneRequest{
		AgentID: "agent-protected", TaskID: "t3", Protected: true,
	})
	require.NoError(t, err)

	touchedClone, err := mgr.Acquire(context.Background(), AgentCloneRequest{AgentID: "agent-touched", TaskID: "t4"})
	require.NoError(t, err)

	// Track a pre-existing clone discovered externally (e.g. from DBLab API).
	mgr.Track(ManagedClone{
		CloneID:        "agent-existing-1",
		AgentID:        "existing",
		CreatedAt:      nowVal.Add(-20 * time.Minute),
		LastActivityAt: nowVal.Add(-20 * time.Minute),
	})

	// Advance 6 minutes and touch touchedClone so it stays fresh at +12m.
	nowVal = nowVal.Add(6 * time.Minute)
	require.NoError(t, mgr.Touch(touchedClone.CloneID))

	// Advance to +12 minutes from start: idleClone, activeClone, protectedClone, and agent-existing-1 pass 10m TTL.
	nowVal = nowVal.Add(6 * time.Minute)
	report := mgr.SweepIdle(context.Background())

	assert.Equal(t, []string{idleClone.CloneID, "agent-existing-1"}, report.Destroyed)
	assert.Equal(t, []string{activeClone.CloneID}, report.ActiveSkipped)
	assert.Equal(t, []string{protectedClone.CloneID}, report.ProtectedSkipped)
	assert.Empty(t, report.Errors)
	assert.Len(t, mgr.List(""), 3)
	assert.Empty(t, mgr.List("agent-idle"))
	assert.Len(t, mgr.List("agent-active"), 1)
}

func TestAgentCloneManagerFailedCreateReleasesSlot(t *testing.T) {
	backend := newFakeCloneBackend()
	backend.failCreate = true

	mgr := NewAgentCloneManager(AgentClonePolicy{MaxParallelClones: 1}, backend, nil)

	_, err := mgr.Acquire(context.Background(), AgentCloneRequest{AgentID: "a1"})
	require.Error(t, err)

	backend.failCreate = false
	clone, err := mgr.Acquire(context.Background(), AgentCloneRequest{AgentID: "a1"})
	require.NoError(t, err)
	assert.NotEmpty(t, clone.CloneID)
}

func TestParseSource_RejectsSSLPasswordValueFree(t *testing.T) {
	const secretPassphrase = "super-secret-tls-key-passphrase"

	testCases := []struct {
		name string
		spec string
	}{
		{name: "uri dsn sslpassword lowercase", spec: "dsn:postgres://alice@db.example.com:5432/app?sslmode=verify-full&sslpassword=" + secretPassphrase},
		{name: "uri dsn sslpassword mixed case", spec: "dsn:postgresql://alice@db.example.com:5432/app?SSLPassword=" + secretPassphrase},
		{name: "uri dsn sslpassword percent-encoded", spec: "dsn:postgres://alice@db.example.com:5432/app?%73slpassword=" + secretPassphrase},
		{name: "uri dsn sslpassword whitespace padded", spec: "dsn:postgres://alice@db.example.com:5432/app?sslpassword%20=" + secretPassphrase},
		{name: "uri dsn sslpassword space literal", spec: "dsn:postgres://alice@db.example.com:5432/app?sslpassword =" + secretPassphrase},
		{name: "keyword dsn sslpassword unquoted", spec: "dsn:host=db.example.com user=alice sslpassword=" + secretPassphrase},
		{name: "keyword dsn sslpassword quoted", spec: "dsn:host=db.example.com user=alice SSLPASSWORD='" + secretPassphrase + "'"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseSource(tc.spec)
			require.Error(t, err)
			assert.Contains(t, strings.ToLower(err.Error()), "sslpassword")
			assert.NotContains(t, err.Error(), secretPassphrase)
		})
	}
}

func TestDBLabLocalScript_RedactsTokenAndRejectsSSLPassword(t *testing.T) {
	scriptPath, err := filepath.Abs(filepath.Join("..", "..", "scripts", "local", "dblab-local.sh"))
	require.NoError(t, err)

	t.Run("dry-run redacts verificationToken and keeps token file mode 0600", func(t *testing.T) {
		tmpHome := t.TempDir()
		const secretToken = "top-secret-verification-token-999"

		cmd := exec.Command("bash", scriptPath, "up", "--dry-run", "--from", "empty", "--token", secretToken)
		cmd.Env = append(os.Environ(), "HOME="+tmpHome, "DBLAB_LOCAL_BIN=/nonexistent")

		out, runErr := cmd.CombinedOutput()
		require.NoError(t, runErr, string(out))

		outputStr := string(out)
		assert.Contains(t, outputStr, `verificationToken: "<redacted>"`)
		assert.NotContains(t, outputStr, secretToken)

		tokenFile := filepath.Join(tmpHome, ".dblab", "local", "token")
		info, statErr := os.Stat(tokenFile)
		require.NoError(t, statErr)
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	})

	t.Run("startup banner references token file instead of raw secret", func(t *testing.T) {
		raw, readErr := os.ReadFile(scriptPath)
		require.NoError(t, readErr)

		content := string(raw)
		assert.Contains(t, content, `Token:  ${CONFIG_DIR}/token (mode 0600)`)
		assert.NotContains(t, content, `Token:  ${VERIFICATION_TOKEN}`)
	})

	t.Run("shell fallback rejects sslpassword in URI and keyword DSN without echoing value", func(t *testing.T) {
		const secretPassphrase = "shell-secret-key-passphrase"

		for _, fromSpec := range []string{
			"dsn:postgres://alice@db.example.com:5432/app?sslpassword=" + secretPassphrase,
			"dsn:postgres://alice@db.example.com:5432/app?%73slpassword=" + secretPassphrase,
			"dsn:postgres://alice@db.example.com:5432/app?sslpassword =" + secretPassphrase,
			"dsn:postgres://alice@db.example.com:5432/app?%20%73slpassword%20=" + secretPassphrase,
			"dsn:host=db.example.com user=alice sslpassword='" + secretPassphrase + "'",
		} {
			tmpHome := t.TempDir()
			cmd := exec.Command("bash", scriptPath, "up", "--dry-run", "--from", fromSpec)
			cmd.Env = append(os.Environ(), "HOME="+tmpHome, "DBLAB_LOCAL_BIN=/nonexistent")

			out, runErr := cmd.CombinedOutput()
			require.Error(t, runErr)
			assert.Contains(t, string(out), "sslpassword")
			assert.NotContains(t, string(out), secretPassphrase)
		}
	})
}
