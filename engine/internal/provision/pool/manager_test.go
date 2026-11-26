package pool

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/resources"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/thinclones/zfs"
)

func TestNewManager_ZFSAndLVMRejection(t *testing.T) {
	t.Run("accepts ZFS pool mode", func(t *testing.T) {
		p := &resources.Pool{Name: "dblab_pool", Mode: zfs.PoolMode, MountDir: "/var/lib/dblab", DataSubDir: "data"}

		fsm, err := NewManager(nil, ManagerConfig{Pool: p, PreSnapshotSuffix: "_pre"})
		require.NoError(t, err)
		require.NotNil(t, fsm)
		assert.Equal(t, zfs.PoolMode, fsm.Pool().Mode)
		assert.Equal(t, "dblab_pool", fsm.Pool().Name)
	})

	for _, mode := range []string{"lvm", "LVM", " lvm "} {
		t.Run("rejects LVM mode "+mode, func(t *testing.T) {
			p := &resources.Pool{Name: "dblab_vg-dblab_lv", Mode: mode}

			fsm, err := NewManager(nil, ManagerConfig{Pool: p})
			assert.Nil(t, fsm)
			require.Error(t, err)
			assert.ErrorIs(t, err, ErrLVMRemoved)
			assert.Equal(t, "LVM thin cloning was removed in DBLab 5; migrate to ZFS (see docs/v5-agent-quickstart.md)", err.Error())
		})
	}

	t.Run("rejects unsupported filesystem mode", func(t *testing.T) {
		p := &resources.Pool{Name: "p1", Mode: "btrfs"}

		fsm, err := NewManager(nil, ManagerConfig{Pool: p})
		assert.Nil(t, fsm)
		require.Error(t, err)
		assert.NotErrorIs(t, err, ErrLVMRemoved)
		assert.Contains(t, err.Error(), `unsupported thin-clone manager specified: "btrfs"`)
	})

	t.Run("rejects nil pool config", func(t *testing.T) {
		fsm, err := NewManager(nil, ManagerConfig{})
		assert.Nil(t, fsm)
		require.Error(t, err)
	})
}

func TestValidateFSType(t *testing.T) {
	assert.NoError(t, ValidateFSType(zfs.PoolMode))
	assert.NoError(t, ValidateFSType(" ZFS "))
	assert.ErrorIs(t, ValidateFSType("lvm"), ErrLVMRemoved)
	assert.ErrorIs(t, ValidateFSType("LVM"), ErrLVMRemoved)

	err := ValidateFSType("ext4")
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrLVMRemoved)
}

func TestBuildFromExistingManager_ServesReloadedPool(t *testing.T) {
	reloadedDSA := time.Date(2026, 10, 8, 11, 55, 58, 0, time.UTC)

	t.Run("zfs", func(t *testing.T) {
		startupPool := &resources.Pool{Name: "dblab_pool", Mode: zfs.PoolMode, MountDir: "/var/lib/dblab", DataSubDir: "data"}
		startupPool.SetStatus(resources.ActivePool)

		reloadedPool := &resources.Pool{
			Name: "dblab_pool", Mode: zfs.PoolMode, MountDir: "/var/lib/dblab", DataSubDir: "pgdata", DSA: reloadedDSA,
		}
		reloadedPool.SetStatus(resources.EmptyPool)

		fsm := zfs.NewFSManager(nil, zfs.Config{Pool: startupPool})

		reloaded, err := BuildFromExistingManager(fsm, ManagerConfig{Pool: reloadedPool})
		require.NoError(t, err)

		assert.Same(t, fsm, reloaded)
		assert.Same(t, reloadedPool, reloaded.Pool())
		assert.Equal(t, "pgdata", reloaded.Pool().DataSubDir)
		assert.Equal(t, reloadedDSA, reloaded.Pool().DSA)
		assert.Equal(t, resources.EmptyPool, reloaded.Pool().Status())
		assert.Equal(t, "data", startupPool.DataSubDir)
		assert.Equal(t, resources.ActivePool, startupPool.Status())
	})

	t.Run("rejects LVM mode on reload", func(t *testing.T) {
		startupPool := &resources.Pool{Name: "dblab_pool", Mode: zfs.PoolMode}
		fsm := zfs.NewFSManager(nil, zfs.Config{Pool: startupPool})

		_, err := BuildFromExistingManager(fsm, ManagerConfig{Pool: &resources.Pool{Name: "dblab_pool", Mode: "lvm"}})
		require.ErrorIs(t, err, ErrLVMRemoved)
	})
}

func TestBuildFromExistingManager_ReloadRacesWithPoolReaders(t *testing.T) {
	t.Run("zfs", func(t *testing.T) {
		t.Parallel()

		fsm := zfs.NewFSManager(nil, zfs.Config{
			Pool: &resources.Pool{Name: "dblab_pool", Mode: zfs.PoolMode, DataSubDir: "data"},
		})

		const iterations = 200

		var wg sync.WaitGroup

		wg.Add(3)

		go func() {
			defer wg.Done()

			for i := 0; i < iterations; i++ {
				reloadedPool := &resources.Pool{Name: "dblab_pool", Mode: zfs.PoolMode, DataSubDir: fmt.Sprintf("data_%d", i)}

				_, err := BuildFromExistingManager(fsm, ManagerConfig{Pool: reloadedPool})
				assert.NoError(t, err)
			}
		}()

		go func() {
			defer wg.Done()

			for i := 0; i < iterations; i++ {
				fsm.Pool().SetDSA(time.Now())
			}
		}()

		go func() {
			defer wg.Done()

			for i := 0; i < iterations; i++ {
				pool := fsm.Pool()
				_ = pool.Name
				_ = pool.DataDir()
				_ = pool.DataStateAt()
				_ = fsm.SnapshotList()
			}
		}()

		wg.Wait()
	})
}
