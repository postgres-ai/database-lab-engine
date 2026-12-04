//go:build integration
// +build integration

/*
2026 © Postgres.ai
*/

package zfscmd

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/runners"
)

const (
	// integrationPoolEnv names an imported pool the test may create a scratch dataset in.
	integrationPoolEnv = "ZFSCMD_TEST_POOL"
	// integrationSudoEnv makes the test run zfs through sudo when it is set.
	integrationSudoEnv = "ZFSCMD_TEST_SUDO"
)

func TestClient_AgainstRealZFS(t *testing.T) {
	pool := os.Getenv(integrationPoolEnv)
	if pool == "" {
		t.Skipf("%s is not set", integrationPoolEnv)
	}

	ctx := context.Background()
	client := New(runners.NewLocalStreamRunner(os.Getenv(integrationSudoEnv) != ""))

	root := fmt.Sprintf("%s/zfscmd_it_%d", pool, os.Getpid())
	source := root + "/source"
	first, second := source+"@s1", source+"@s2"

	require.NoError(t, client.Create(ctx, root, CreateOptions{Properties: map[string]string{"mountpoint": "none"}}))
	t.Cleanup(func() {
		for _, hold := range mustHolds(t, client, root) {
			_ = client.Release(ctx, hold.Tag, hold.Snapshot)
		}

		assert.NoError(t, client.Destroy(ctx, root, DestroyDependents))
	})

	t.Run("create, exists and classified failures", func(t *testing.T) {
		require.NoError(t, client.Create(ctx, source+"/nested", CreateOptions{Parents: true}))

		exists, err := client.Exists(ctx, source)
		require.NoError(t, err)
		assert.True(t, exists)

		exists, err = client.Exists(ctx, root+"/sourc")
		require.NoError(t, err)
		assert.False(t, exists, "a name that is a prefix of an existing dataset does not exist")

		assert.Error(t, client.Create(ctx, source, CreateOptions{}))
		assert.ErrorIs(t, client.Destroy(ctx, root+"/missing", DestroyTarget), ErrNotFound)
		assert.Error(t, client.Destroy(ctx, source, DestroyTarget))

		_, err = client.GetValue(ctx, root+"/missing", "origin")
		assert.ErrorIs(t, err, ErrNotFound)
	})

	t.Run("snapshot properties round-trip exactly", func(t *testing.T) {
		properties := map[string]string{"dle:branch": "-dev-,feature-", "dle:message": "two words = one value"}
		require.NoError(t, client.Snapshot(ctx, first, properties))
		assert.Error(t, client.Snapshot(ctx, first, nil))

		for name, want := range properties {
			value, err := client.GetValue(ctx, first, name)
			require.NoError(t, err)
			assert.Equal(t, want, value, name)
		}
	})

	t.Run("unset and cleared properties read as empty", func(t *testing.T) {
		value, err := client.GetValue(ctx, first, "dle:parent")
		require.NoError(t, err)
		assert.Empty(t, value)

		require.NoError(t, client.Set(ctx, first, map[string]string{"dle:parent": Unset, "dle:child": "pool@a b"}))

		local, err := client.Get(ctx, GetOptions{
			Scope: Scope{Targets: []string{first}}, Properties: []string{"dle:parent", "dle:child", "dle:root"}, Sources: []string{"local"},
		})
		require.NoError(t, err)

		values := map[string]string{}
		for _, property := range local {
			values[property.Name] = property.Value()
		}

		assert.Equal(t, map[string]string{"dle:parent": "", "dle:child": "pool@a b"}, values, "an unset property has no local row")
	})

	t.Run("list returns exact numbers and sorts", func(t *testing.T) {
		require.NoError(t, client.Snapshot(ctx, second, nil))

		records, err := client.List(ctx, ListOptions{
			Scope:   Scope{Targets: []string{source}, Types: []DatasetType{TypeSnapshot}, Depth: 1},
			Columns: []string{"name", "creation", "used", "guid", "dle:branch"},
			Sort:    []SortKey{{Property: "createtxg", Descending: true}},
		})
		require.NoError(t, err)
		require.Len(t, records, 2)
		newest, oldest := records[0].Reader(), records[1].Reader()

		assert.Equal(t, second, newest.Raw("name"))
		assert.Equal(t, first, oldest.Raw("name"))
		assert.Equal(t, "-dev-,feature-", oldest.Value("dle:branch"))
		assert.Empty(t, newest.Value("dle:branch"))
		assert.Regexp(t, `^[0-9]+$`, newest.Raw("creation"))
		assert.Regexp(t, `^[0-9]+$`, newest.Raw("used"))
		assert.Regexp(t, `^[0-9]+$`, newest.Raw("guid"))
		require.NoError(t, newest.Err())
		require.NoError(t, oldest.Err())
	})

	t.Run("clone, rollback and dependents", func(t *testing.T) {
		clone := root + "/clones/c1"
		require.NoError(t, client.Clone(ctx, first, clone, CreateOptions{Parents: true}))

		origin, err := client.GetValue(ctx, clone, "origin")
		require.NoError(t, err)
		assert.Equal(t, first, origin)

		assert.Error(t, client.Destroy(ctx, first, DestroyTarget))
		assert.Error(t, client.Rollback(ctx, first, false))
		require.NoError(t, client.Rollback(ctx, first, true))

		exists, err := client.Exists(ctx, second)
		require.NoError(t, err)
		assert.False(t, exists)

		require.NoError(t, client.Destroy(ctx, clone, DestroyTarget))
	})

	t.Run("holds and bookmarks", func(t *testing.T) {
		const tag = "zfscmd_it"

		require.NoError(t, client.Hold(ctx, tag, first))
		assert.ErrorIs(t, client.Hold(ctx, tag, first), ErrHoldExists)

		holds, err := client.Holds(ctx, first)
		require.NoError(t, err)
		require.Len(t, holds, 1)
		assert.Equal(t, Hold{Snapshot: first, Tag: tag, CreatedAt: holds[0].CreatedAt}, holds[0])
		assert.WithinDuration(t, time.Now(), holds[0].CreatedAt, time.Hour)

		assert.Error(t, client.Destroy(ctx, first, DestroyTarget))

		require.NoError(t, client.Release(ctx, tag, first))
		assert.ErrorIs(t, client.Release(ctx, tag, first), ErrHoldNotFound)

		bookmark := source + "#b1"
		require.NoError(t, client.Bookmark(ctx, first, bookmark))
		assert.ErrorIs(t, client.Bookmark(ctx, first, bookmark), ErrBookmarkExists)

		bookmarks, err := client.List(ctx, ListOptions{
			Scope: Scope{Targets: []string{source}, Types: []DatasetType{TypeBookmark}, Recursive: true}, Columns: []string{"name", "guid"},
		})
		require.NoError(t, err)
		require.Len(t, bookmarks, 1)
		assert.Equal(t, bookmark, bookmarks[0].Reader().Raw("name"))

		require.NoError(t, client.Destroy(ctx, bookmark, DestroyTarget))
	})

	t.Run("send and receive keep the snapshot guid", func(t *testing.T) {
		received := root + "/received"

		var stream bytes.Buffer

		sent, err := client.Send(ctx, SendOptions{Snapshot: first, Compressed: true}, &stream, Progress{})
		require.NoError(t, err)
		assert.Equal(t, int64(stream.Len()), sent.BytesOut)
		assert.Positive(t, stream.Len())

		opts := ReceiveOptions{Target: received, Resumable: true, NoMount: true, ExcludeProperties: []string{"mountpoint"}}

		got, err := client.Receive(ctx, opts, &stream, Progress{})
		require.NoError(t, err)
		assert.Equal(t, sent.BytesOut, got.BytesIn)

		sourceGUID, err := client.GetValue(ctx, first, "guid")
		require.NoError(t, err)

		receivedGUID, err := client.GetValue(ctx, received+"@s1", "guid")
		require.NoError(t, err)
		assert.Equal(t, sourceGUID, receivedGUID)

		token, err := client.GetValue(ctx, received, "receive_resume_token")
		require.NoError(t, err)
		assert.Empty(t, token)

		_, err = client.Send(ctx, SendOptions{Snapshot: source + "@missing"}, &bytes.Buffer{}, Progress{})
		assert.ErrorIs(t, err, ErrNotFound)
	})

	t.Run("a replication stream is recognised and refused, plain and -I streams are not", func(t *testing.T) {
		var plain bytes.Buffer

		_, err := client.Send(ctx, SendOptions{Snapshot: first}, &plain, Progress{})
		require.NoError(t, err)
		assert.False(t, isReplicationStreamHeader(plain.Bytes()[:streamHeaderLen]))

		require.NoError(t, client.Snapshot(ctx, second, nil))

		var inc bytes.Buffer

		_, err = client.Send(ctx, SendOptions{Snapshot: second, From: first}, &inc, Progress{})
		require.NoError(t, err)
		assert.False(t, isReplicationStreamHeader(inc.Bytes()[:streamHeaderLen]))

		copied := root + "/incremental"

		_, err = client.Receive(ctx, ReceiveOptions{Target: copied, NoMount: true}, bytes.NewReader(plain.Bytes()), Progress{})
		require.NoError(t, err)

		third := second + "_next"
		require.NoError(t, client.Snapshot(ctx, third, nil))

		var both bytes.Buffer

		_, err = client.Send(ctx, SendOptions{Snapshot: third, From: first}, &both, Progress{})
		require.NoError(t, err)

		_, err = client.Receive(ctx, ReceiveOptions{Target: copied, NoMount: true, Force: true}, &both, Progress{})
		require.NoError(t, err, "every stream of a real -I package is received")

		for _, snapshot := range []string{second, third} {
			_, name, _ := strings.Cut(snapshot, "@")

			exists, err := client.Exists(ctx, copied+"@"+name)
			require.NoError(t, err)
			assert.True(t, exists, name)
		}

		// zfs send -R needs the snapshot on every descendant, and source has a child without it.
		replicated := root + "/replicated@r1"
		require.NoError(t, client.Create(ctx, root+"/replicated", CreateOptions{}))
		require.NoError(t, client.Snapshot(ctx, replicated, nil))

		for _, flag := range []string{"-R", "-p"} {
			var replication bytes.Buffer

			_, err = client.stream(ctx, zfsBinary, []string{"send", flag, replicated}, runners.StreamOptions{Stdout: &replication})
			require.NoError(t, err, flag)
			assert.True(t, isReplicationStreamHeader(replication.Bytes()[:streamHeaderLen]), flag)

			// the opening and closing records of the -I package around the replication stream.
			wrapped := slices.Concat(inc.Bytes()[:2*streamRecordLen], replication.Bytes(), inc.Bytes()[inc.Len()-streamRecordLen:])

			for name, stream := range map[string][]byte{flag: replication.Bytes(), "wrapped " + flag: wrapped} {
				target := root + "/refused"

				_, err = client.Receive(ctx, ReceiveOptions{Target: target, NoMount: true, Force: true}, bytes.NewReader(stream), Progress{})
				require.ErrorIs(t, err, ErrReplicationStream, name)

				exists, err := client.Exists(ctx, target)
				require.NoError(t, err)
				assert.False(t, exists, name)
			}
		}
	})

	t.Run("pool properties and version", func(t *testing.T) {
		rootPool, _, _ := strings.Cut(pool, "/")

		health, err := client.PoolHealth(ctx, rootPool)
		require.NoError(t, err)
		assert.NotEmpty(t, health)

		features, err := client.PoolGet(ctx, rootPool, "all")
		require.NoError(t, err)
		assert.NotEmpty(t, features)

		_, err = client.PoolGet(ctx, rootPool+"_missing", "health")
		assert.ErrorIs(t, err, ErrNotFound)

		version, err := client.Version(ctx)
		require.NoError(t, err)
		assert.Contains(t, version, "zfs-")
	})
}

func mustHolds(t *testing.T, client *Client, root string) []Hold {
	t.Helper()

	records, err := client.List(context.Background(), ListOptions{
		Scope: Scope{Targets: []string{root}, Types: []DatasetType{TypeSnapshot}, Recursive: true}, Columns: []string{"name"},
	})
	if err != nil {
		return nil
	}

	names := make([]string, 0, len(records))
	for _, record := range records {
		names = append(names, record.Reader().Raw("name"))
	}

	holds, err := client.Holds(context.Background(), names...)
	if err != nil {
		return nil
	}

	return holds
}
