/*
2021 © Postgres.ai
*/

package zfs

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/resources"
	"gitlab.com/postgres-ai/database-lab/v3/internal/zfscmd"
)

func TestSnapshotFilterListOptions(t *testing.T) {
	sorting := snapshotSorting{{Property: "creation", Descending: true}}

	testCases := []struct {
		name   string
		filter snapshotFilter
		want   zfscmd.ListOptions
	}{
		{
			name:   "pool is listed recursively",
			filter: snapshotFilter{fields: []string{"name", "creation"}, sorting: sorting, dsType: snapshotType, pool: "test_pool"},
			want: zfscmd.ListOptions{
				Scope:   zfscmd.Scope{Targets: []string{"test_pool"}, Types: []zfscmd.DatasetType{zfscmd.TypeSnapshot}, Recursive: true},
				Columns: []string{"name", "creation"},
				Sort:    []zfscmd.SortKey{{Property: "creation", Descending: true}},
			},
		},
		{
			name:   "no pool covers every pool",
			filter: snapshotFilter{fields: []string{"name"}, dsType: fileSystemType},
			want:   zfscmd.ListOptions{Scope: zfscmd.Scope{Types: []zfscmd.DatasetType{zfscmd.TypeFilesystem}}, Columns: []string{"name"}},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.filter.listOptions())
		})
	}
}

func TestListDetails(t *testing.T) {
	const listCmd = "zfs list -H -p -r -t filesystem -S dblab:datastateat -S creation " +
		"-o name,used,mountpoint,compressratio,available,type,origin,creation,referenced,logicalreferenced,logicalused," +
		"usedbysnapshots,usedbychildren,dblab:datastateat,dle:branch,dle:message pool"

	t.Run("parses exact numbers and keeps a mount point with spaces", func(t *testing.T) {
		out := "pool\t4096\t/var/lib/dblab/my pool\t1.50\t8192\tfilesystem\t-\t1764000000\t2048\t1024\t512\t256\t128\t20261125000000\t-\t-\n" +
			"pool/branch\t0\tnone\t1.00\t8192\tfilesystem\t-\t1764000001\t0\t0\t0\t0\t0\t-\tmain\taGVsbG8=\n"

		m := NewFSManager(multiRunnerMock{outputs: map[string]string{listCmd: out}}, Config{Pool: resources.NewPool("pool")})

		entries, err := m.listFilesystems("pool")
		require.NoError(t, err)
		require.Len(t, entries, 2)

		assert.Equal(t, "pool", entries[0].Name)
		assert.Equal(t, uint64(4096), entries[0].Used)
		assert.Equal(t, "/var/lib/dblab/my pool", entries[0].MountPoint)
		assert.InDelta(t, 1.5, entries[0].CompressRatio, 0.001)
		assert.Equal(t, uint64(8192), entries[0].Available)
		assert.Equal(t, int64(1764000000), entries[0].Creation.Unix())
		assert.Equal(t, uint64(1024), entries[0].LogicalReferenced)
		assert.Equal(t, uint64(256), entries[0].UsedBySnapshots)
		assert.Equal(t, uint64(128), entries[0].UsedByChildren)
		assert.False(t, entries[0].DataStateAt.IsZero())
		assert.Equal(t, "-", entries[0].Branch)

		assert.True(t, entries[1].DataStateAt.IsZero())
		assert.Equal(t, "main", entries[1].Branch)
		assert.Equal(t, "hello", entries[1].Message)
	})

	t.Run("no datasets is an empty pool error", func(t *testing.T) {
		m := NewFSManager(multiRunnerMock{}, Config{Pool: resources.NewPool("pool")})

		_, err := m.listFilesystems("pool")

		var emptyErr *EmptyPoolError

		assert.ErrorAs(t, err, &emptyErr)
	})

	t.Run("a value that does not parse is an error", func(t *testing.T) {
		out := "pool\tlots\t/pool\t1.00\t8192\tfilesystem\t-\t1764000000\t2048\t1024\t512\t256\t128\t-\t-\t-\n"
		m := NewFSManager(multiRunnerMock{outputs: map[string]string{listCmd: out}}, Config{Pool: resources.NewPool("pool")})

		_, err := m.listFilesystems("pool")
		assert.ErrorContains(t, err, "cannot parse used")
	})
}
