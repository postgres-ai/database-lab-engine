/*
2026 © Postgres.ai
*/

package zfscmd

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestClient_Holds(t *testing.T) {
	t.Run("lists holds with exact creation time", func(t *testing.T) {
		runner := &fakeRunner{stdout: "pool/ds@s1\tdle_pull_cloud\t1700000100\npool/ds@s2\tkeep\t1700000200\n"}

		holds, err := New(runner).Holds(context.Background(), "pool/ds@s1", "pool/ds@s2")
		require.NoError(t, err)
		assert.Equal(t, []Hold{
			{Snapshot: "pool/ds@s1", Tag: "dle_pull_cloud", CreatedAt: time.Unix(1700000100, 0).UTC()},
			{Snapshot: "pool/ds@s2", Tag: "keep", CreatedAt: time.Unix(1700000200, 0).UTC()},
		}, holds)
		assert.Equal(t, []string{"holds", "-H", "-p", "pool/ds@s1", "pool/ds@s2"}, runner.lastArgs(t))
	})

	t.Run("no snapshots runs nothing", func(t *testing.T) {
		runner := &fakeRunner{}

		holds, err := New(runner).Holds(context.Background())
		require.NoError(t, err)
		assert.Empty(t, holds)
		assert.Empty(t, runner.calls)
	})

	t.Run("unexpected output is an error", func(t *testing.T) {
		for _, out := range []string{"pool/ds@s1\tkeep\n", "pool/ds@s1\tkeep\tMon Nov 27 2026\n"} {
			_, err := New(&fakeRunner{stdout: out}).Holds(context.Background(), "pool/ds@s1")
			assert.ErrorContains(t, err, "unexpected zfs output", out)
		}
	})

	t.Run("snapshot that reads as an option runs nothing", func(t *testing.T) {
		runner := &fakeRunner{}

		_, err := New(runner).Holds(context.Background(), "-r")
		require.Error(t, err)
		assert.Empty(t, runner.calls)
	})
}

func TestClient_Version(t *testing.T) {
	runner := &fakeRunner{stdout: "zfs-2.3.1-1\nzfs-kmod-2.3.1-1\n"}

	version, err := New(runner).Version(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "zfs-2.3.1-1\nzfs-kmod-2.3.1-1", version)
	assert.Equal(t, []string{"version"}, runner.lastArgs(t))
}

func TestClient_PoolHealthImportAndMount(t *testing.T) {
	t.Run("health is the value zpool prints", func(t *testing.T) {
		runner := &fakeRunner{stdout: "pool\thealth\tDEGRADED\t-\n"}

		health, err := New(runner).PoolHealth(context.Background(), "pool")
		require.NoError(t, err)
		assert.Equal(t, "DEGRADED", health)
		assert.Equal(t, []string{"get", "-H", "-p", "-o", "name,property,value,source", "health", "pool"}, runner.lastArgs(t))
	})

	t.Run("health without a value is an error", func(t *testing.T) {
		_, err := New(&fakeRunner{}).PoolHealth(context.Background(), "pool")
		assert.ErrorContains(t, err, "returned 0 values")
	})

	t.Run("import does not mount", func(t *testing.T) {
		runner := &fakeRunner{}

		require.NoError(t, New(runner).PoolImport(context.Background(), "pool"))
		assert.Equal(t, "zpool", runner.calls[0].name)
		assert.Equal(t, []string{"import", "-f", "-N", "pool"}, runner.lastArgs(t))
		assert.True(t, runner.calls[0].opts.LogsEnabled)
	})

	t.Run("import of a name that reads as an option runs nothing", func(t *testing.T) {
		runner := &fakeRunner{}

		require.Error(t, New(runner).PoolImport(context.Background(), "-a"))
		assert.Empty(t, runner.calls)
	})

	t.Run("mount all", func(t *testing.T) {
		runner := &fakeRunner{}

		require.NoError(t, New(runner).MountAll(context.Background()))
		assert.Equal(t, "zfs", runner.calls[0].name)
		assert.Equal(t, []string{"mount", "-a"}, runner.lastArgs(t))
	})
}

func TestClient_PoolGet(t *testing.T) {
	t.Run("reads pool properties with zpool", func(t *testing.T) {
		runner := &fakeRunner{stdout: "pool\tfeature@block_cloning\tactive\tlocal\npool\thealth\tONLINE\t-\n"}

		properties, err := New(runner).PoolGet(context.Background(), "pool", "feature@block_cloning", "health")
		require.NoError(t, err)
		assert.Equal(t, []Property{
			{Dataset: "pool", Name: "feature@block_cloning", Raw: "active", Source: "local"},
			{Dataset: "pool", Name: "health", Raw: "ONLINE", Source: "-"},
		}, properties)
		assert.Equal(t, "zpool", runner.calls[0].name)
		assert.Equal(t, []string{"get", "-H", "-p", "-o", "name,property,value,source", "feature@block_cloning,health", "pool"}, runner.lastArgs(t))
		assert.Equal(t, []string{"LC_ALL=C"}, runner.calls[0].opts.Env)
	})

	t.Run("a failure names zpool and is classified", func(t *testing.T) {
		runner := &fakeRunner{err: errors.New("exit status 1"), stderr: "cannot open 'nope': no such pool"}

		_, err := New(runner).PoolGet(context.Background(), "nope", "health")
		require.ErrorIs(t, err, ErrNotFound)
		assert.EqualError(t, err, "zpool get failed: cannot open 'nope': no such pool")
	})

	t.Run("invalid input runs nothing", func(t *testing.T) {
		runner := &fakeRunner{}
		client := New(runner)

		_, err := client.PoolGet(context.Background(), "pool")
		require.Error(t, err)

		_, err = client.PoolGet(context.Background(), "-a", "health")
		require.Error(t, err)

		_, err = client.PoolGet(context.Background(), "pool", "health size")
		require.Error(t, err)
		assert.Empty(t, runner.calls)
	})
}
