/*
2026 © Postgres.ai
*/

package provision

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/pool"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/resources"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/runners"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/thinclones/zfs"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

type fakeZFSRunner struct {
	poolName  string
	mountDir  string
	snapshots []fakeZFSSnap
	cmds      []string
	failOn    string
}

type fakeZFSSnap struct {
	name  string
	props map[string]string
}

func (f *fakeZFSRunner) RunStream(_ context.Context, name string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
	out, err := f.Run(name + " " + strings.Join(args, " "))
	if err != nil {
		return &runners.StreamResult{Stderr: out}, err
	}

	_, _ = io.WriteString(opts.Stdout, out)

	return &runners.StreamResult{}, nil
}

func (f *fakeZFSRunner) Run(cmd string, _ ...bool) (string, error) {
	f.cmds = append(f.cmds, cmd)

	if f.failOn != "" && strings.HasPrefix(cmd, f.failOn) {
		return "boom", errors.New("zfs failed")
	}

	switch {
	case strings.HasPrefix(cmd, "zfs list -Ho name,mountpoint -t filesystem"):
		return fmt.Sprintf("%s\t%s\n", f.poolName, path.Join(f.mountDir, f.poolName)), nil

	case strings.HasPrefix(cmd, "zfs list -H -p -d 1 -t snapshot -s createtxg"):
		fields := strings.Fields(cmd)
		dataset := fields[len(fields)-1]

		rows := make([]string, 0, len(f.snapshots))
		for _, s := range f.snapshots {
			if !strings.HasPrefix(s.name, dataset+"@") {
				continue
			}

			propVal := func(k string) string {
				if v, ok := s.props[k]; ok {
					return v
				}

				return "-"
			}

			rows = append(rows, strings.Join([]string{
				s.name,
				"1764000000",
				propVal("dle:checkpoint"),
				propVal("dle:checkpoint_name"),
				propVal("dle:checkpoint_auto"),
				propVal("dle:checkpoint_msg"),
				propVal("dle:created_at"),
				propVal("dle:pg_major"),
			}, "\t"))
		}

		return strings.Join(rows, "\n"), nil

	case strings.HasPrefix(cmd, "zfs snapshot "):
		fields := strings.Fields(cmd)
		props := make(map[string]string)

		for i := 2; i < len(fields)-1; i += 2 {
			k, v, _ := strings.Cut(fields[i+1], "=")
			props[k] = v
		}

		f.snapshots = append(f.snapshots, fakeZFSSnap{name: fields[len(fields)-1], props: props})

		return "", nil

	case strings.HasPrefix(cmd, "zfs rollback -r "):
		fields := strings.Fields(cmd)
		target := fields[len(fields)-1]

		for i, s := range f.snapshots {
			if s.name == target {
				f.snapshots = f.snapshots[:i+1]
				return "", nil
			}
		}

		return "", fmt.Errorf("snapshot %s not found", target)

	case strings.HasPrefix(cmd, "zfs destroy "):
		fields := strings.Fields(cmd)
		target := fields[len(fields)-1]

		for i, s := range f.snapshots {
			if s.name == target {
				f.snapshots = append(f.snapshots[:i], f.snapshots[i+1:]...)
				return "", nil
			}
		}

		return "", nil

	default:
		return "", nil
	}
}

func newCheckpointTestProvisioner(t *testing.T, mode string, runner runners.CommandRunner, ops *checkpointOps) (*Provisioner, *resources.Pool) {
	t.Helper()

	mountDir := t.TempDir()
	poolName := "dblab_pool"

	require.NoError(t, os.MkdirAll(path.Join(mountDir, poolName, "data"), 0755))

	if zf, ok := runner.(*fakeZFSRunner); ok {
		zf.poolName = poolName
		zf.mountDir = mountDir
	}

	fsPool := &resources.Pool{
		Mode:           mode,
		Name:           poolName,
		PoolDirName:    poolName,
		MountDir:       mountDir,
		DataSubDir:     "data",
		SocketSubDir:   "sockets",
		ObserverSubDir: "observer",
	}

	var fsm pool.FSManager
	if mode == zfs.PoolMode {
		fsm = zfs.NewFSManager(runner, zfs.Config{Pool: fsPool, PreSnapshotSuffix: "_pre"})
	} else {
		fsm = mockFSManager{pool: fsPool}
	}

	if ops == nil {
		ops = &checkpointOps{}
	}

	ops.getFSManager = func(name string) (pool.FSManager, error) {
		if name != poolName {
			return nil, fmt.Errorf("pool %q not found", name)
		}

		return fsm, nil
	}

	p := &Provisioner{
		config:        Config{DockerImage: "postgres:16"},
		runner:        runner,
		checkpointOps: ops,
	}

	return p, fsPool
}

func writeClonePGVersion(t *testing.T, p *resources.Pool, clone *models.Clone, version string) {
	t.Helper()

	dataDir := p.ClonePath(clone.Branch, clone.ID, clone.Revision)
	require.NoError(t, os.MkdirAll(dataDir, 0755))
	require.NoError(t, os.WriteFile(path.Join(dataDir, "PG_VERSION"), []byte(version+"\n"), 0644))
}

func TestCheckpointProvisionerOperations(t *testing.T) {
	session := &resources.Session{Pool: "dblab_pool", Port: 6001}
	clone := &models.Clone{ID: "c1", Branch: "main", Revision: 0, DBVersion: "16"}

	t.Run("create, list, check, rollback and delete on ZFS pool", func(t *testing.T) {
		zf := &fakeZFSRunner{}
		p, fsPool := newCheckpointTestProvisioner(t, zfs.PoolMode, zf, nil)
		writeClonePGVersion(t, fsPool, clone, "16")

		cp, err := p.CreateCheckpoint(session, clone, models.CheckpointCreateRequest{Name: "cp1", Message: "before", Auto: true})
		require.NoError(t, err)
		assert.Equal(t, "cp1", cp.Name)
		assert.Equal(t, "16", cp.PGMajor)

		list, err := p.ListCheckpoints(session, clone)
		require.NoError(t, err)
		require.Len(t, list, 1)
		assert.Equal(t, "16", list[0].PGMajor)

		checked, err := p.CheckRewind(session, clone, "cp1")
		require.NoError(t, err)
		assert.Equal(t, "cp1", checked.Name)

		rolled, err := p.RollbackCheckpoint(session, clone, "cp1")
		require.NoError(t, err)
		assert.Equal(t, "cp1", rolled.Name)

		require.NoError(t, p.DeleteCheckpoint(session, clone, "cp1"))

		list, err = p.ListCheckpoints(session, clone)
		require.NoError(t, err)
		assert.Empty(t, list)
	})

	t.Run("falls back to clone DBVersion when PG_VERSION is missing", func(t *testing.T) {
		zf := &fakeZFSRunner{}
		p, _ := newCheckpointTestProvisioner(t, zfs.PoolMode, zf, nil)

		cp, err := p.CreateCheckpoint(session, &models.Clone{ID: "c2", Branch: "main", DBVersion: "17"}, models.CheckpointCreateRequest{Name: "cp1"})
		require.NoError(t, err)
		assert.Equal(t, "17", cp.PGMajor)
	})

	t.Run("rejects non-ZFS pool", func(t *testing.T) {
		p, _ := newCheckpointTestProvisioner(t, "ext4", &fakeZFSRunner{}, nil)

		_, err := p.CreateCheckpoint(session, clone, models.CheckpointCreateRequest{Name: "cp1"})
		assert.ErrorIs(t, err, errCheckpointsUnsupported)

		_, err = p.ListCheckpoints(session, clone)
		assert.ErrorIs(t, err, errCheckpointsUnsupported)

		err = p.DeleteCheckpoint(session, clone, "cp1")
		assert.ErrorIs(t, err, errCheckpointsUnsupported)

		_, err = p.CheckRewind(session, clone, "cp1")
		assert.ErrorIs(t, err, errCheckpointsUnsupported)

		_, err = p.RollbackCheckpoint(session, clone, "cp1")
		assert.ErrorIs(t, err, errCheckpointsUnsupported)
	})

	t.Run("errors on unknown pool", func(t *testing.T) {
		zf := &fakeZFSRunner{}
		p, _ := newCheckpointTestProvisioner(t, zfs.PoolMode, zf, nil)

		_, err := p.ListCheckpoints(&resources.Session{Pool: "missing"}, clone)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to find the filesystem manager")
	})
}

func TestRewindPGMajorGuard(t *testing.T) {
	session := &resources.Session{Pool: "dblab_pool", Port: 6001}
	clone := &models.Clone{ID: "c1", Branch: "main", Revision: 0, DBVersion: "16"}

	zf := &fakeZFSRunner{}
	p, fsPool := newCheckpointTestProvisioner(t, zfs.PoolMode, zf, nil)
	writeClonePGVersion(t, fsPool, clone, "16")

	_, err := p.CreateCheckpoint(session, clone, models.CheckpointCreateRequest{Name: "pre-upgrade"})
	require.NoError(t, err)

	// Simulate an in-place major upgrade from PostgreSQL 16 to 17.
	writeClonePGVersion(t, fsPool, clone, "17")
	upgradedClone := *clone
	upgradedClone.DBVersion = "17"

	_, err = p.CheckRewind(session, &upgradedClone, "pre-upgrade")
	require.Error(t, err)
	assert.ErrorIs(t, err, zfs.ErrRewindPGMajorMismatch)

	_, err = p.RollbackCheckpoint(session, &upgradedClone, "pre-upgrade")
	require.Error(t, err)
	assert.ErrorIs(t, err, zfs.ErrRewindPGMajorMismatch)

	for _, cmd := range zf.cmds {
		assert.False(t, strings.HasPrefix(cmd, "zfs rollback"), "must never roll back across PG major upgrade")
	}
}

func TestRewindStopRollbackStartSequence(t *testing.T) {
	session := &resources.Session{
		Pool:        "dblab_pool",
		Port:        6001,
		ExtraConfig: map[string]string{"work_mem": "64MB"},
	}
	clone := &models.Clone{
		ID:          "c1",
		Branch:      "main",
		Revision:    0,
		DBVersion:   "16",
		DockerImage: "postgres:16-custom",
	}

	t.Run("full stop -> rollback -> start sequence with marker lifecycle", func(t *testing.T) {
		var calls []string
		var startedCfg *resources.AppConfig

		zf := &fakeZFSRunner{}
		ops := &checkpointOps{
			isCloneRunning: func(_ context.Context, _ string) bool { return true },
			stopPostgres: func(_ context.Context, containerName, dataDir string) error {
				calls = append(calls, "stop_pg:"+containerName)
				assert.Contains(t, dataDir, "c1/r0/data")

				return nil
			},
			stopContainer: func(_ runners.Runner, _ *resources.Pool, name, port string) error {
				calls = append(calls, "stop_container:"+name+":"+port)
				return nil
			},
			startContainer: func(_ runners.Runner, c *resources.AppConfig) error {
				calls = append(calls, "start_container:"+c.CloneName)
				startedCfg = c

				return nil
			},
		}

		p, fsPool := newCheckpointTestProvisioner(t, zfs.PoolMode, zf, ops)
		writeClonePGVersion(t, fsPool, clone, "16")

		_, err := p.CreateCheckpoint(session, clone, models.CheckpointCreateRequest{Name: "before"})
		require.NoError(t, err)

		require.NoError(t, p.MarkPendingRewind(session, clone, "before"))
		assert.True(t, p.HasPendingRewind(session, clone))

		require.NoError(t, p.StopCloneForRewind(context.Background(), session, clone))

		cp, err := p.RollbackCheckpoint(session, clone, "before")
		require.NoError(t, err)
		assert.Equal(t, "before", cp.Name)
		calls = append(calls, "rollback:"+cp.Name)

		// The pending-rewind marker lives outside the revision dataset, so rollback must not erase it.
		assert.True(t, p.HasPendingRewind(session, clone))

		require.NoError(t, p.StartCloneAfterRewind(session, clone))
		require.NoError(t, p.ClearPendingRewind(session, clone))
		assert.False(t, p.HasPendingRewind(session, clone))

		assert.Equal(t, []string{
			"stop_pg:c1",
			"stop_container:c1:6001",
			"rollback:before",
			"start_container:c1",
		}, calls)

		require.NotNil(t, startedCfg)
		assert.Equal(t, "postgres:16-custom", startedCfg.DockerImage)
		assert.Equal(t, uint(6001), startedCfg.Port)
		assert.Equal(t, "64MB", startedCfg.ExtraConf()["work_mem"])
	})

	t.Run("stopped container skips fast pg_ctl stop and still removes container", func(t *testing.T) {
		var calls []string

		zf := &fakeZFSRunner{}
		ops := &checkpointOps{
			isCloneRunning: func(_ context.Context, _ string) bool { return false },
			stopPostgres: func(_ context.Context, _, _ string) error {
				calls = append(calls, "stop_pg")
				return nil
			},
			stopContainer: func(_ runners.Runner, _ *resources.Pool, name, port string) error {
				calls = append(calls, "stop_container:"+name+":"+port)
				return nil
			},
		}

		p, _ := newCheckpointTestProvisioner(t, zfs.PoolMode, zf, ops)

		require.NoError(t, p.StopCloneForRewind(context.Background(), session, clone))
		assert.Equal(t, []string{"stop_container:c1:6001"}, calls)
	})

	t.Run("stopPostgres failure keeps container untouched", func(t *testing.T) {
		var stopContainerCalled bool

		zf := &fakeZFSRunner{}
		ops := &checkpointOps{
			isCloneRunning: func(_ context.Context, _ string) bool { return true },
			stopPostgres:   func(_ context.Context, _, _ string) error { return errors.New("pg_ctl timed out") },
			stopContainer: func(_ runners.Runner, _ *resources.Pool, _, _ string) error {
				stopContainerCalled = true
				return nil
			},
		}

		p, _ := newCheckpointTestProvisioner(t, zfs.PoolMode, zf, ops)

		err := p.StopCloneForRewind(context.Background(), session, clone)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to stop Postgres, the clone keeps running")
		assert.False(t, stopContainerCalled)
	})

	t.Run("start failure is wrapped", func(t *testing.T) {
		zf := &fakeZFSRunner{}
		ops := &checkpointOps{
			startContainer: func(_ runners.Runner, _ *resources.AppConfig) error {
				return errors.New("docker run failed")
			},
		}

		p, _ := newCheckpointTestProvisioner(t, zfs.PoolMode, zf, ops)

		err := p.StartCloneAfterRewind(session, clone)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to start the clone container")
	})
}

func TestRewindPendingMarkerLifecycle(t *testing.T) {
	session := &resources.Session{Pool: "dblab_pool", Port: 6001}
	cloneR0 := &models.Clone{ID: "c1", Branch: "main", Revision: 0}
	cloneR1 := &models.Clone{ID: "c1", Branch: "main", Revision: 1}

	zf := &fakeZFSRunner{}
	p, fsPool := newCheckpointTestProvisioner(t, zfs.PoolMode, zf, nil)

	assert.False(t, p.HasPendingRewind(session, cloneR0))

	require.NoError(t, p.MarkPendingRewind(session, cloneR0, "cp_before"))
	assert.True(t, p.HasPendingRewind(session, cloneR0))
	assert.False(t, p.HasPendingRewind(session, cloneR1), "markers must be scoped per revision")

	// Marker must live outside the clone's revision directory so zfs rollback cannot delete it.
	markerPath := pendingRewindPath(fsPool, cloneR0)
	revisionDir := fsPool.CloneLocation(cloneR0.Branch, cloneR0.ID, cloneR0.Revision)
	rel, err := filepath.Rel(revisionDir, markerPath)
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(rel, ".."), "marker path %q must be outside revision dir %q", markerPath, revisionDir)

	state, err := readPendingRewindFile(fsPool, cloneR0)
	require.NoError(t, err)
	assert.Equal(t, "cp_before", state.CheckpointName)
	assert.Equal(t, "c1", state.CloneID)
	assert.Equal(t, "dblab_pool/branch/main/c1/r0", state.Dataset)
	assert.NotEmpty(t, state.StartedAt)

	require.NoError(t, p.ClearPendingRewind(session, cloneR0))
	assert.False(t, p.HasPendingRewind(session, cloneR0))

	// Clearing twice is idempotent.
	require.NoError(t, p.ClearPendingRewind(session, cloneR0))

	// Nil safety.
	var nilProv *Provisioner
	assert.False(t, nilProv.HasPendingRewind(session, cloneR0))
	assert.False(t, p.HasPendingRewind(nil, cloneR0))
	assert.False(t, p.HasPendingRewind(session, nil))
	assert.False(t, p.HasPendingRewind(&resources.Session{Pool: "unknown"}, cloneR0))
}

func TestRewindRecoveryKeepsCloneAlive(t *testing.T) {
	session := &resources.Session{Pool: "dblab_pool", Port: 6001}
	clone := &models.Clone{ID: "c1", Branch: "main", Revision: 0}

	t.Run("running container with stopped or stopping postgres is restarted before clearing marker", func(t *testing.T) {
		var calls []string

		zf := &fakeZFSRunner{}
		ops := &checkpointOps{
			isCloneRunning: func(_ context.Context, _ string) bool { return true },
			stopPostgres: func(_ context.Context, containerName, _ string) error {
				calls = append(calls, "stop_pg:"+containerName)
				return nil
			},
			stopContainer: func(_ runners.Runner, _ *resources.Pool, name, port string) error {
				calls = append(calls, "stop:"+name+":"+port)
				return nil
			},
			startContainer: func(_ runners.Runner, c *resources.AppConfig) error {
				calls = append(calls, "start:"+c.CloneName)
				return nil
			},
		}

		p, _ := newCheckpointTestProvisioner(t, zfs.PoolMode, zf, ops)
		require.NoError(t, p.MarkPendingRewind(session, clone, "before"))

		require.NoError(t, p.RecoverRewind(context.Background(), session, clone))
		assert.Equal(t, []string{"stop_pg:c1", "stop:c1:6001", "start:c1"}, calls)
		assert.False(t, p.HasPendingRewind(session, clone))
	})

	t.Run("running container where postgres already exited still removes and restarts container", func(t *testing.T) {
		var calls []string

		zf := &fakeZFSRunner{}
		ops := &checkpointOps{
			isCloneRunning: func(_ context.Context, _ string) bool { return true },
			stopPostgres: func(_ context.Context, containerName, _ string) error {
				calls = append(calls, "stop_pg:"+containerName)
				return errors.New("pg_ctl: PID file does not exist")
			},
			stopContainer: func(_ runners.Runner, _ *resources.Pool, name, port string) error {
				calls = append(calls, "stop:"+name+":"+port)
				return nil
			},
			startContainer: func(_ runners.Runner, c *resources.AppConfig) error {
				calls = append(calls, "start:"+c.CloneName)
				return nil
			},
		}

		p, _ := newCheckpointTestProvisioner(t, zfs.PoolMode, zf, ops)
		require.NoError(t, p.MarkPendingRewind(session, clone, "before"))

		require.NoError(t, p.RecoverRewind(context.Background(), session, clone))
		assert.Equal(t, []string{"stop_pg:c1", "stop:c1:6001", "start:c1"}, calls)
		assert.False(t, p.HasPendingRewind(session, clone))
	})

	t.Run("stopped clone is cleaned up, restarted and marker cleared", func(t *testing.T) {
		var calls []string

		zf := &fakeZFSRunner{}
		ops := &checkpointOps{
			isCloneRunning: func(_ context.Context, _ string) bool { return false },
			stopContainer: func(_ runners.Runner, _ *resources.Pool, name, port string) error {
				calls = append(calls, "stop:"+name+":"+port)
				return nil
			},
			startContainer: func(_ runners.Runner, c *resources.AppConfig) error {
				calls = append(calls, "start:"+c.CloneName)
				return nil
			},
		}

		p, _ := newCheckpointTestProvisioner(t, zfs.PoolMode, zf, ops)
		require.NoError(t, p.MarkPendingRewind(session, clone, "before"))

		require.NoError(t, p.RecoverRewind(context.Background(), session, clone))
		assert.Equal(t, []string{"stop:c1:6001", "start:c1"}, calls)
		assert.False(t, p.HasPendingRewind(session, clone))
	})

	t.Run("restart failure preserves pending marker so clone dataset is never destroyed", func(t *testing.T) {
		zf := &fakeZFSRunner{}
		ops := &checkpointOps{
			isCloneRunning: func(_ context.Context, _ string) bool { return false },
			stopContainer:  func(_ runners.Runner, _ *resources.Pool, _, _ string) error { return nil },
			startContainer: func(_ runners.Runner, _ *resources.AppConfig) error {
				return errors.New("docker daemon unavailable")
			},
		}

		p, _ := newCheckpointTestProvisioner(t, zfs.PoolMode, zf, ops)
		require.NoError(t, p.MarkPendingRewind(session, clone, "before"))

		err := p.RecoverRewind(context.Background(), session, clone)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "docker daemon unavailable")
		assert.True(t, p.HasPendingRewind(session, clone),
			"pending marker must stay on disk when recovery fails to start the clone")
	})
}

func TestRewindStopPostgresFastMissingPGVersion(t *testing.T) {
	p := &Provisioner{}
	err := p.stopPostgresFast(context.Background(), "c1", t.TempDir())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to detect PostgreSQL version")
}
