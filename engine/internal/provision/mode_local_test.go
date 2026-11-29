package provision

import (
	"context"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/client"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v2"

	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/pool"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/resources"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/runners"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/thinclones"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/util/branching"
)

type mockPortChecker struct{}

func (c *mockPortChecker) checkPortAvailability(string, uint) error {
	return nil
}

func TestPortAllocation(t *testing.T) {
	cfg := &Config{
		PortPool: PortPool{
			From: 6000,
			To:   6002,
		},
	}

	p, err := New(context.Background(), cfg, &resources.DB{}, &client.Client{}, &pool.Manager{}, "instanceID", "networkID", "")
	require.NoError(t, err)

	p.portChecker = &mockPortChecker{}

	// Allocate a new port.
	port, err := p.allocatePort()
	require.NoError(t, err)

	assert.GreaterOrEqual(t, port, p.Config().PortPool.From)
	assert.LessOrEqual(t, port, p.Config().PortPool.To)

	// Allocate one more port.
	_, err = p.allocatePort()
	require.NoError(t, err)

	// Allocate one more port.
	_, err = p.allocatePort()
	require.NoError(t, err)

	// Impossible allocate a new port.
	_, err = p.allocatePort()
	assert.IsType(t, errors.Cause(err), &NoRoomError{})
	assert.EqualError(t, err, "session cannot be started because there is no room: no available ports")

	// Free port and allocate a new one.
	require.NoError(t, p.FreePort(port))
	port, err = p.allocatePort()
	require.NoError(t, err)
	assert.GreaterOrEqual(t, port, p.Config().PortPool.From)
	assert.LessOrEqual(t, port, p.Config().PortPool.To)

	// Try to free a non-existing port.
	err = p.FreePort(1)
	assert.EqualError(t, err, "port 1 is out of bounds of the port pool")
}

func TestStripReceivedAutoConf(t *testing.T) {
	t.Run("removes postgresql.auto.conf for received snapshots", func(t *testing.T) {
		dir := t.TempDir()
		autoConf := path.Join(dir, pgAutoConfFileName)
		require.NoError(t, os.WriteFile(autoConf, []byte("archive_command = 'evil'\n"), 0o600))

		fsm := mockFSManager{
			isReceived: func(snapshotID string) (bool, error) {
				assert.Equal(t, "pool/dataset_1@snap_1", snapshotID)
				return true, nil
			},
		}

		require.NoError(t, stripReceivedAutoConf(fsm, "pool/dataset_1@snap_1", dir))
		_, err := os.Stat(autoConf)
		assert.True(t, os.IsNotExist(err), "postgresql.auto.conf must be removed for received snapshot clones")
	})

	t.Run("preserves postgresql.auto.conf for local physical snapshots", func(t *testing.T) {
		dir := t.TempDir()
		autoConf := path.Join(dir, pgAutoConfFileName)
		require.NoError(t, os.WriteFile(autoConf, []byte("shared_buffers = '256MB'\n"), 0o600))

		fsm := mockFSManager{
			isReceived: func(_ string) (bool, error) { return false, nil },
		}

		require.NoError(t, stripReceivedAutoConf(fsm, "pool/dataset_1@local_1", dir))
		content, err := os.ReadFile(autoConf)
		require.NoError(t, err)
		assert.Contains(t, string(content), "shared_buffers")
	})

	t.Run("succeeds when postgresql.auto.conf does not exist", func(t *testing.T) {
		dir := t.TempDir()
		fsm := mockFSManager{
			isReceived: func(_ string) (bool, error) { return true, nil },
		}

		require.NoError(t, stripReceivedAutoConf(fsm, "pool/dataset_1@snap_2", dir))
	})

	t.Run("fails closed when dle:received lookup errors", func(t *testing.T) {
		dir := t.TempDir()
		fsm := mockFSManager{
			isReceived: func(_ string) (bool, error) { return false, errors.New("zfs unavailable") },
		}

		err := stripReceivedAutoConf(fsm, "pool/dataset_1@snap_3", dir)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "check dle:received")
	})
}

type mockFSManager struct {
	pool        *resources.Pool
	cloneList   []string
	datasets    []thinclones.CloneDataset
	destroyed   *[]thinclones.CloneDataset
	createClone func() error
	isReceived  func(snapshotID string) (bool, error)
}

func (m mockFSManager) IsReceivedSnapshot(snapshotID string) (bool, error) {
	if m.isReceived != nil {
		return m.isReceived(snapshotID)
	}

	return false, nil
}

func (m mockFSManager) CreateClone(_, _, _ string, _ int) error {
	if m.createClone != nil {
		return m.createClone()
	}

	return nil
}

func (m mockFSManager) DestroyClone(branch, name string, revision int) error {
	if m.destroyed != nil {
		*m.destroyed = append(*m.destroyed, thinclones.CloneDataset{Branch: branch, Name: name, Revision: revision})
	}

	return nil
}

func (m mockFSManager) ListClonesNames() ([]string, error) {
	return m.cloneList, nil
}

func (m mockFSManager) ListCloneDatasets() ([]thinclones.CloneDataset, error) {
	return m.datasets, nil
}

func (m mockFSManager) EnsureDataOwnership(_ string) error {
	return nil
}

func (m mockFSManager) CreateSnapshot(_, _ string) (snapshotName string, err error) {
	return "", nil
}

func (m mockFSManager) DestroySnapshot(_ string, _ thinclones.DestroyOptions) (err error) {
	return nil
}

func (m mockFSManager) CleanupSnapshots(_ int, _ models.RetrievalMode) ([]string, error) {
	return nil, nil
}

func (m mockFSManager) SnapshotList() []resources.Snapshot {
	return nil
}

func (m mockFSManager) RefreshSnapshotList() {
}

func (m mockFSManager) GetSessionState(_, _ string) (*resources.SessionState, error) {
	return nil, nil
}

func (m mockFSManager) GetBatchSessionState(_ []resources.SessionStateRequest) (map[string]resources.SessionState, error) {
	return make(map[string]resources.SessionState), nil
}

func (m mockFSManager) GetFilesystemState() (models.FileSystem, error) {
	return models.FileSystem{Mode: "zfs"}, nil
}

func (m mockFSManager) Pool() *resources.Pool {
	return m.pool
}

func (m mockFSManager) InitBranching() error {
	return nil
}

func (m mockFSManager) VerifyBranchMetadata() error {
	return nil
}

func (m mockFSManager) CreateDataset(_ string) error {
	return nil
}

func (m mockFSManager) CreateBranch(_, _ string) error {
	return nil
}

func (m mockFSManager) DestroyDataset(_ string) error {
	return nil
}

func (m mockFSManager) Snapshot(_ string) error {
	return nil
}

func (m mockFSManager) SnapshotBranch(_, _ string) error {
	return nil
}

func (m mockFSManager) Reset(_ string, _ thinclones.ResetOptions) error {
	return nil
}

func (m mockFSManager) ListBranches() (map[string]string, error) {
	return nil, nil
}

func (m mockFSManager) ListAllBranches(_ []string) ([]models.BranchEntity, error) {
	return nil, nil
}

func (m mockFSManager) GetSnapshotProperties(_ string) (thinclones.SnapshotProperties, error) {
	return thinclones.SnapshotProperties{}, nil
}

func (m mockFSManager) SetProtectedTill(_, _ string) error { return nil }

func (m mockFSManager) SetDeleteAt(_, _ string) error { return nil }

func (m mockFSManager) GetProtection(_ string) (thinclones.ProtectionProperties, error) {
	return thinclones.ProtectionProperties{}, nil
}

func (m mockFSManager) ListProtection() (map[string]thinclones.ProtectionProperties, error) {
	return nil, nil
}

func (m mockFSManager) DestroyBranchDataset(_ string) error { return nil }

func (m mockFSManager) AddBranchProp(_, _ string) error {
	return nil
}

func (m mockFSManager) DeleteBranchProp(_, _ string) error {
	return nil
}

func (m mockFSManager) SetRelation(_, _ string) error {
	return nil
}

func (m mockFSManager) SetRoot(_, _ string) error {
	return nil
}

func (m mockFSManager) GetRepo() (*models.Repo, error) {
	return nil, nil
}

func (m mockFSManager) GetAllRepo() (*models.Repo, error) {
	return nil, nil
}

func (m mockFSManager) SetDSA(_, _ string) error {
	return nil
}

func (m mockFSManager) SetMessage(_, _ string) error {
	return nil
}

func (m mockFSManager) DeleteBranch(_ string) error {
	return nil
}

func (m mockFSManager) DeleteChildProp(_, _ string) error {
	return nil
}

func (m mockFSManager) DeleteRootProp(_, _ string) error {
	return nil
}

func (m mockFSManager) HasDependentEntity(_ string) ([]string, error) {
	return nil, nil
}

func (m mockFSManager) KeepRelation(_ string) error {
	return nil
}

func (m mockFSManager) GetDatasetOrigins(_ string) ([]string, error) {
	return nil, nil
}

func (m mockFSManager) GetActiveDatasets(_ string) ([]string, error) {
	return nil, nil
}

type noopRunner struct{}

func (noopRunner) Run(string, ...bool) (string, error) {
	return "", nil
}

func TestStopPoolSessionsDestroysClonesByDataset(t *testing.T) {
	destroyed := []thinclones.CloneDataset{}
	fsm := mockFSManager{
		pool: &resources.Pool{Name: "test_pool"},
		datasets: []thinclones.CloneDataset{
			{Branch: "main", Name: "clone_main", Revision: 0},
			{Branch: "dev", Name: "clone_dev", Revision: 2},
			{Branch: "dev", Name: "clone_kept", Revision: 0},
		},
		destroyed: &destroyed,
	}

	p := &Provisioner{runner: noopRunner{}}

	err := p.stopPoolSessions(fsm, map[string]struct{}{"clone_kept": {}})
	require.NoError(t, err)

	assert.Equal(t, []thinclones.CloneDataset{
		{Branch: "main", Name: "clone_main", Revision: 0},
		{Branch: "dev", Name: "clone_dev", Revision: 2},
	}, destroyed)
}

func TestStartSessionRevertsAnUnfinishedSession(t *testing.T) {
	testCases := []struct {
		name        string
		createClone func() error
	}{
		{name: "an error", createClone: func() error { return errors.New("no space left on device") }},
		{name: "a panic", createClone: func() error { panic("broken pool") }},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			destroyed := []thinclones.CloneDataset{}
			fsm := mockFSManager{pool: &resources.Pool{Name: "test_pool"}, destroyed: &destroyed, createClone: tc.createClone}

			cfg := &Config{PortPool: PortPool{From: 6000, To: 6000}}

			p, err := New(context.Background(), cfg, &resources.DB{}, &client.Client{}, &pool.Manager{}, "instanceID", "networkID", "127.0.0.1")
			require.NoError(t, err)

			p.portChecker = &mockPortChecker{}
			p.runner = noopRunner{}

			clone := &models.Clone{ID: "clone", Branch: "main", Revision: 1}

			func() {
				defer func() { _ = recover() }()

				session, err := p.startSession(fsm, clone, "snapshot", resources.EphemeralUser{}, nil)
				assert.Nil(t, session)
				assert.Error(t, err)
			}()

			assert.Equal(t, []thinclones.CloneDataset{{Branch: "main", Name: "clone", Revision: 1}}, destroyed)

			port, err := p.allocatePort()
			require.NoError(t, err, "the only port of the pool must be free again")
			assert.Equal(t, uint(6000), port)
		})
	}
}

func TestBuildPoolEntry(t *testing.T) {
	testCases := []struct {
		pool          *resources.Pool
		poolStatus    resources.PoolStatus
		cloneList     []string
		expectedEntry models.PoolEntry
	}{
		{
			pool: &resources.Pool{
				Name: "TestPool",
				Mode: "zfs",
				DSA:  time.Date(2021, 8, 1, 0, 0, 0, 0, time.UTC),
			},
			poolStatus: resources.ActivePool,
			cloneList:  []string{"test_clone_0001", "test_clone_0002"},
			expectedEntry: models.PoolEntry{
				Name:        "TestPool",
				Mode:        "zfs",
				DataStateAt: &models.LocalTime{Time: time.Date(2021, 8, 01, 0, 0, 0, 0, time.UTC)},
				Status:      resources.ActivePool,
				CloneList:   []string{"test_clone_0001", "test_clone_0002"},
				FileSystem:  models.FileSystem{Mode: "zfs"},
			},
		},
		{
			pool: &resources.Pool{
				Name: "TestPoolWithoutDSA",
				Mode: "zfs",
			},
			poolStatus: resources.EmptyPool,
			cloneList:  []string{},
			expectedEntry: models.PoolEntry{
				Name:        "TestPoolWithoutDSA",
				Mode:        "zfs",
				DataStateAt: &models.LocalTime{},
				Status:      resources.EmptyPool,
				CloneList:   []string{},
				FileSystem:  models.FileSystem{Mode: "zfs"},
			},
		},
	}

	for _, tc := range testCases {
		p := tc.pool
		p.SetStatus(tc.poolStatus)

		testFSManager := mockFSManager{
			pool:      p,
			cloneList: tc.cloneList,
		}

		poolEntry, err := buildPoolEntry(testFSManager)
		assert.Nil(t, err)
		assert.Equal(t, tc.expectedEntry, poolEntry)
	}
}

func TestParsingDockerImage(t *testing.T) {
	t.Run("Parse PostgreSQL version from tags of a Docker image", func(t *testing.T) {
		testCases := []struct {
			image           string
			expectedVersion string
		}{
			{
				image:           "postgresai/extended-postgres:11",
				expectedVersion: "11",
			},
			{
				image:           "postgresai/extended-postgres:11-alpine",
				expectedVersion: "11",
			},
			{
				image:           "postgresai/extended-postgres:alpine",
				expectedVersion: "",
			},
			{
				image:           "internal.example.com:5000/pg:9.6-ext",
				expectedVersion: "9",
			},
			{
				image:           "postgresai/extended-postgres:14.2",
				expectedVersion: "14",
			},
			{
				image:           "postgresai/extended-postgres:16-0.7.0-glibc236",
				expectedVersion: "16",
			},
			{
				image:           "registry.gitlab.com/postgres-ai/se-images/rds:15-0.8.0",
				expectedVersion: "15",
			},
			{
				image:           "internal.example.com:5000/postgres:16-0.7.0-glibc236",
				expectedVersion: "16",
			},
		}

		for _, tc := range testCases {
			version := parseImageVersion(tc.image)
			assert.Equal(t, tc.expectedVersion, version)
		}
	})
}

func TestLatestSnapshot(t *testing.T) {
	t.Run("Test selecting the latest snapshot ID", func(t *testing.T) {
		dateTime := time.Date(2023, 1, 1, 0, 0, 0, 0, time.UTC)

		testCases := []struct {
			snapshots  []resources.Snapshot
			expectedID string
			err        error
		}{
			{
				err: errors.New("no snapshots available"),
			},
			{
				snapshots: []resources.Snapshot{
					{ID: "test1", CreatedAt: dateTime},
					{ID: "test2", CreatedAt: dateTime.Add(time.Hour)},
					{ID: "test3", CreatedAt: dateTime.Add(-time.Hour)},
				},
				expectedID: "test2",
			},
			{
				snapshots: []resources.Snapshot{
					{ID: "test1", DataStateAt: dateTime},
					{ID: "test2", DataStateAt: dateTime.Add(time.Hour)},
					{ID: "test3", DataStateAt: dateTime.Add(2 * time.Hour)},
				},
				expectedID: "test3",
			},
			{
				snapshots: []resources.Snapshot{
					{ID: "test1", CreatedAt: dateTime, DataStateAt: dateTime},
					{ID: "test2", CreatedAt: dateTime.Add(time.Hour), DataStateAt: dateTime.Add(time.Hour)},
					{ID: "test3", CreatedAt: dateTime.Add(-time.Hour), DataStateAt: dateTime.Add(2 * time.Hour)},
				},
				expectedID: "test3",
			},
		}

		for _, tc := range testCases {
			latest, err := getLatestSnapshot(tc.snapshots)
			if err != nil {
				assert.EqualError(t, err, tc.err.Error())
				continue
			}

			assert.Equal(t, tc.expectedID, latest.ID)
		}
	})
}

func TestDetectLogsTimeZone(t *testing.T) {
	tempDir := path.Join(os.TempDir(), "dle_logs_tz")
	defer os.RemoveAll(tempDir)

	const (
		layout         = "2006-01-02 15:04:05.000 MST"
		datetime       = "2023-04-28 12:50:10.779 CEST"
		emptyContent   = `# PostgreSQL configuration file`
		invalidContent = `# PostgreSQL configuration file
# TimeZone setting
log_timezone = 'America/Stockholm'
`
		validContent = `# PostgreSQL configuration file
# TimeZone setting
log_timezone = 'Europe/Stockholm'
`
	)

	tests := []struct {
		name        string
		dataDir     string
		fileName    string
		content     string
		expectedLoc *time.Location
	}{
		{
			name:        "no config file",
			dataDir:     "/path/to/missing/config",
			fileName:    "missing_config",
			expectedLoc: time.UTC,
		},
		{
			name:        "config file without timezone",
			dataDir:     "empty_config",
			fileName:    "postgresql.dblab.user_defined.conf",
			content:     emptyContent,
			expectedLoc: time.UTC,
		},
		{
			name:        "config file with invalid timezone",
			dataDir:     "invalid_dir",
			fileName:    "postgresql.dblab.user_defined.conf",
			content:     invalidContent,
			expectedLoc: time.UTC,
		},
		{
			name:        "config file with valid timezone",
			dataDir:     "valid_dir",
			fileName:    "postgresql.dblab.user_defined.conf",
			content:     validContent,
			expectedLoc: time.FixedZone("CEST", 2*60*60), // CEST (+2)
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			testCaseDir := path.Join(tempDir, tt.dataDir)
			err := createTempConfigFile(testCaseDir, tt.fileName, tt.content)
			require.NoError(t, err)

			loc := detectLogsTimeZone(testCaseDir)

			expectedTime, err := time.ParseInLocation(layout, datetime, tt.expectedLoc)
			require.NoError(t, err)

			locationTime, err := time.ParseInLocation(layout, datetime, loc)
			require.NoError(t, err)

			require.Truef(t, locationTime.UTC().Equal(expectedTime.UTC()), "detectLogsTimeZone(%s) returned unexpected location time. Expected %s, but got %s.", tt.dataDir, expectedTime, locationTime)
		})
	}
}

func createTempConfigFile(testCaseDir, fileName string, content string) error {
	err := os.MkdirAll(testCaseDir, 0777)
	if err != nil {
		return err
	}

	fn := path.Join(testCaseDir, fileName)

	return os.WriteFile(fn, []byte(content), 0666)
}

func TestProvisionHosts(t *testing.T) {
	tests := []struct {
		name          string
		udAddresses   string
		gateway       string
		expectedHosts string
	}{
		{
			name:          "Empty fields",
			udAddresses:   "",
			gateway:       "",
			expectedHosts: "",
		},
		{
			name:          "Empty user-defined address",
			udAddresses:   "",
			gateway:       "172.20.0.1",
			expectedHosts: "",
		},
		{
			name:          "Wildcard IP",
			udAddresses:   "0.0.0.0",
			gateway:       "172.20.0.1",
			expectedHosts: "0.0.0.0",
		},
		{
			name:          "User-defined address",
			udAddresses:   "192.168.1.1",
			gateway:       "172.20.0.1",
			expectedHosts: "172.20.0.1,192.168.1.1",
		},
		{
			name:          "Multiple user-defined addresses",
			udAddresses:   "192.168.1.1,10.0.58.1",
			gateway:       "172.20.0.1",
			expectedHosts: "172.20.0.1,192.168.1.1,10.0.58.1",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {

			p := Provisioner{
				config:  Config{CloneAccessAddresses: tt.udAddresses},
				gateway: tt.gateway,
			}

			assert.Equal(t, tt.expectedHosts, p.getProvisionHosts())
		})
	}
}

func TestResolveCloneImage(t *testing.T) {
	const defaultImage = "postgresai/extended-postgres:16-0.8.0"

	tests := []struct {
		name       string
		cloneImage string
		expected   string
	}{
		{name: "no override keeps the engine image", cloneImage: "", expected: defaultImage},
		{name: "override wins", cloneImage: "postgresai/extended-postgres:17-0.8.0", expected: "postgresai/extended-postgres:17-0.8.0"},
		{name: "override equal to default", cloneImage: defaultImage, expected: defaultImage},
		{name: "override with registry path", cloneImage: "registry.gitlab.com/postgres-ai/se-images/rds:17-0.8.0", expected: "registry.gitlab.com/postgres-ai/se-images/rds:17-0.8.0"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, resolveCloneImage(defaultImage, tt.cloneImage))
		})
	}
}

func TestConfigPgUpgradeImage(t *testing.T) {
	tests := []struct {
		name     string
		yamlCfg  string
		expected string
	}{
		{name: "configured", yamlCfg: "dockerImage: \"img:16\"\npgUpgradeImage: \"postgresai/pg-upgrade:17\"\n", expected: "postgresai/pg-upgrade:17"},
		{name: "absent means feature unconfigured", yamlCfg: "dockerImage: \"img:16\"\n", expected: ""},
		{name: "explicitly empty", yamlCfg: "dockerImage: \"img:16\"\npgUpgradeImage: \"\"\n", expected: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Config{}
			require.NoError(t, yaml.Unmarshal([]byte(tt.yamlCfg), &cfg))
			assert.Equal(t, tt.expected, cfg.PgUpgradeImage)
			assert.Equal(t, "img:16", cfg.DockerImage)
		})
	}
}

func TestConfigPgUpgradeImageIsNotRequired(t *testing.T) {
	cfg := Config{PortPool: PortPool{From: 6000, To: 6100}}

	require.NoError(t, IsValidConfig(cfg), "an unconfigured upgrade image must not block engine startup")
}

func TestReloadRacesWithTheCloneCreatePath(t *testing.T) {
	t.Parallel()

	p := &Provisioner{
		config:  Config{DockerImage: "postgresai/extended-postgres:16", PortPool: PortPool{From: 6000, To: 6100}},
		dbCfg:   resources.DB{Username: "postgres", DBName: "postgres"},
		gateway: "172.17.0.1",
		mu:      &sync.Mutex{},
		ports:   make([]bool, 101),
	}

	const iterations = 200

	var wg sync.WaitGroup

	wg.Add(2)

	go func() {
		defer wg.Done()

		for i := 0; i < iterations; i++ {
			p.Reload(Config{
				DockerImage:           fmt.Sprintf("postgresai/extended-postgres:%d", i),
				PortPool:              PortPool{From: 6000, To: 6100},
				ContainerConfig:       map[string]string{"shared_buffers": "1GB"},
				UpgradeImageAllowList: []string{"postgresai/pg-upgrade"},
				CloneAccessAddresses:  "10.0.0.1",
			}, resources.DB{Username: "postgres", DBName: "postgres"})
		}
	}()

	go func() {
		defer wg.Done()

		pool := resources.NewPool("dblab_pool")

		for i := 0; i < iterations; i++ {
			_ = p.ContainerOptions()
			_ = p.UpgradeImageAllowList()
			_ = p.getProvisionHosts()
			_ = p.getAppConfig(pool, branching.DefaultBranch, "clone", branching.DefaultRevision, 6000)
		}
	}()

	wg.Wait()
}

func TestAppConfigKeepsItsDatabaseSnapshot(t *testing.T) {
	p := &Provisioner{
		config: Config{DockerImage: "postgresai/extended-postgres:16"},
		dbCfg:  resources.DB{Username: "postgres", DBName: "postgres"},
	}

	appConfig := p.getAppConfig(resources.NewPool("dblab_pool"), branching.DefaultBranch, "clone", branching.DefaultRevision, 6000)

	p.Reload(Config{DockerImage: "postgresai/extended-postgres:17"}, resources.DB{Username: "reloaded", DBName: "reloaded"})

	assert.Equal(t, "postgres", appConfig.DB.Username, "a reload must not rewrite a config handed to a running clone")
	assert.Equal(t, "reloaded", p.DBConfig().Username)
}

// scriptedRunner records every command and answers it from a function.
type scriptedRunner struct {
	cmds   []string
	answer func(cmd string) (string, error)
}

func (r *scriptedRunner) Run(cmd string, _ ...bool) (string, error) {
	r.cmds = append(r.cmds, cmd)

	return r.answer(cmd)
}

func (r *scriptedRunner) RunStream(_ context.Context, name string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
	out, err := r.Run(name + " " + strings.Join(args, " "))
	if err != nil {
		return &runners.StreamResult{Stderr: out}, err
	}

	_, _ = io.WriteString(opts.Stdout, out)

	return &runners.StreamResult{}, nil
}

func TestResetSessionRevertsWhenTheReceivedCheckFails(t *testing.T) {
	const (
		poolName     = "dblab_pool"
		snapshot     = poolName + "@snapshot_20261127"
		cloneDataset = poolName + "/branch/main/c1"
		snapshotRow  = snapshot + "\t1024\t-\t1.00\t-\tsnapshot\t-\t1764000000\t1024\t1024\t-\t-\t-\t20261127000000\tmain\t-\n"
	)

	mountDir := t.TempDir()
	require.NoError(t, os.MkdirAll(path.Join(mountDir, poolName, "data"), 0755))

	cloneExists := true

	runner := &scriptedRunner{}
	runner.answer = func(cmd string) (string, error) {
		switch {
		case strings.HasPrefix(cmd, "zfs list") && strings.Contains(cmd, "-t filesystem -o name,mountpoint"):
			return poolName + "\t" + path.Join(mountDir, poolName) + "\n", nil
		case strings.HasPrefix(cmd, "zfs list") && strings.Contains(cmd, "-t snapshot"):
			return snapshotRow, nil
		case strings.HasPrefix(cmd, "zfs list -H -p -o name "+cloneDataset) && !cloneExists:
			return "cannot open '" + cloneDataset + "/r0': dataset does not exist", errors.New("exit status 1")
		case strings.HasPrefix(cmd, "zfs destroy -r "+cloneDataset):
			cloneExists = false
		case strings.HasPrefix(cmd, "zfs clone "):
			cloneExists = true
		case strings.Contains(cmd, "dle:receive_pending"):
			return "permission denied", errors.New("exit status 1")
		}

		return "", nil
	}

	poolConfig := &pool.Config{MountDir: mountDir, DataSubDir: "data", SocketSubDir: "sockets", ObserverSubDir: "observer", PreSnapshotSuffix: "_pre"}
	pm := pool.NewPoolManager(poolConfig, runner, pool.WithFSInfo(func(string) (string, error) { return "zfs", nil }))
	require.NoError(t, pm.ReloadPools())
	pm.First().Pool().SetStatus(resources.ActivePool)

	p := &Provisioner{config: Config{DockerImage: "postgres:17"}, runner: runner, pm: pm}

	session := &resources.Session{Pool: poolName, Port: 6001}
	clone := &models.Clone{ID: "c1", Branch: "main", DB: models.Database{Port: "6001"}}

	_, err := p.ResetSession(session, clone, snapshot)
	require.ErrorContains(t, err, "failed to sanitize received snapshot configuration")
	assert.Contains(t, runner.cmds, "zfs clone -p -o mountpoint="+pm.First().Pool().CloneLocation("main", "c1", 0)+" "+snapshot+" "+cloneDataset+"/r0")
	assert.False(t, cloneExists, "the clone created from the snapshot is removed again")
	assert.NotContains(t, strings.Join(runner.cmds, "\n"), "docker run", "postgres does not start on a clone that was not sanitized")
}
