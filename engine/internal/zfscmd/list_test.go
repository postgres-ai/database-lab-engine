/*
2026 © Postgres.ai
*/

package zfscmd

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestClient_ListArguments(t *testing.T) {
	tests := []struct {
		name string
		opts ListOptions
		want []string
	}{
		{name: "all datasets", opts: ListOptions{Columns: []string{"name"}}, want: []string{"list", "-H", "-p", "-o", "name"}},
		{name: "recursive snapshots of a pool", opts: ListOptions{
			Scope: Scope{Targets: []string{"pool"}, Types: []DatasetType{TypeSnapshot}, Recursive: true}, Columns: []string{"name", "dle:branch"},
		}, want: []string{"list", "-H", "-p", "-r", "-t", "snapshot", "-o", "name,dle:branch", "pool"}},
		{name: "depth, several types and sorting", opts: ListOptions{
			Scope:   Scope{Targets: []string{"pool/a", "pool/b"}, Types: []DatasetType{TypeFilesystem, TypeBookmark}, Depth: 1},
			Columns: []string{"name", "creation"},
			Sort:    []SortKey{{Property: "dle:dsa", Descending: true}, {Property: "createtxg"}},
		}, want: []string{"list", "-H", "-p", "-d", "1", "-t", "filesystem,bookmark", "-S", "dle:dsa", "-s", "createtxg",
			"-o", "name,creation", "pool/a", "pool/b"}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			runner := &fakeRunner{}

			_, err := New(runner).List(context.Background(), tc.opts)
			require.NoError(t, err)
			assert.Equal(t, tc.want, runner.lastArgs(t))
			assert.False(t, runner.calls[0].opts.LogsEnabled)
		})
	}
}

func TestClient_ListParsesRecords(t *testing.T) {
	columns := []string{"name", "used", "mountpoint", "dle:branch", "dle:msg"}

	t.Run("values keep spaces, hyphens and empty fields", func(t *testing.T) {
		out := "pool/a@s1\t1024\t/mnt/my pool\tfeature-\t\n" +
			"pool/a@s2\t0\t-\t-\t-x-\n"

		records, err := New(&fakeRunner{stdout: out}).List(context.Background(), ListOptions{Columns: columns})
		require.NoError(t, err)
		require.Len(t, records, 2)

		first, second := records[0].Reader(), records[1].Reader()

		assert.Equal(t, "pool/a@s1", first.Value("name"))
		assert.Equal(t, "1024", first.Value("used"))
		assert.Equal(t, "/mnt/my pool", first.Value("mountpoint"))
		assert.Equal(t, "feature-", first.Value("dle:branch"))
		assert.Equal(t, "", first.Value("dle:msg"))
		require.NoError(t, first.Err())

		assert.Equal(t, "", second.Value("mountpoint"))
		assert.Equal(t, "-", second.Raw("mountpoint"))
		assert.Equal(t, "", second.Value("dle:branch"))
		assert.Equal(t, "-x-", second.Value("dle:msg"))
		require.NoError(t, second.Err())
	})

	t.Run("a column that was not requested is an error", func(t *testing.T) {
		records, err := New(&fakeRunner{stdout: "pool\t1\t/\t-\t-\n"}).List(context.Background(), ListOptions{Columns: columns})
		require.NoError(t, err)
		require.Len(t, records, 1)

		_, err = records[0].Raw("origin")
		require.ErrorContains(t, err, `"origin"`)

		_, err = records[0].Value("origin")
		require.Error(t, err)

		name, err := records[0].Value("name")
		require.NoError(t, err)
		assert.Equal(t, "pool", name)
	})

	t.Run("a reader keeps the first failed read", func(t *testing.T) {
		records, err := New(&fakeRunner{stdout: "pool\t1\t/\t-\t-\n"}).List(context.Background(), ListOptions{Columns: columns})
		require.NoError(t, err)
		require.Len(t, records, 1)

		row := records[0].Reader()
		assert.Equal(t, "pool", row.Raw("name"))
		require.NoError(t, row.Err())

		assert.Equal(t, "", row.Value("origin"))
		assert.Equal(t, "", row.Raw("clones"))
		assert.Equal(t, "1", row.Raw("used"))
		require.ErrorContains(t, row.Err(), `"origin"`)
	})

	t.Run("no output is no records", func(t *testing.T) {
		for _, out := range []string{"", "\n"} {
			records, err := New(&fakeRunner{stdout: out}).List(context.Background(), ListOptions{Columns: columns})
			require.NoError(t, err)
			assert.Empty(t, records)
		}
	})

	t.Run("a malformed line fails the whole listing", func(t *testing.T) {
		for _, out := range []string{
			"pool/a@s1\t1024\t/mnt\t-\t-\npool/a@s2\t0\n",
			"pool/a@s1\t1024\t/mnt\t-\t-\textra\n",
			"NAME   USED   MOUNTPOINT\n",
		} {
			_, err := New(&fakeRunner{stdout: out}).List(context.Background(), ListOptions{Columns: columns})
			require.ErrorContains(t, err, "unexpected zfs output")
		}
	})

	t.Run("a failed command is an error, not an empty listing", func(t *testing.T) {
		runner := &fakeRunner{stderr: "cannot open 'pool': dataset does not exist", err: errors.New("exit status 1")}

		records, err := New(runner).List(context.Background(), ListOptions{Scope: Scope{Targets: []string{"pool"}}, Columns: columns})
		require.ErrorIs(t, err, ErrNotFound)
		assert.Nil(t, records)
	})
}

func TestClient_Get(t *testing.T) {
	t.Run("arguments", func(t *testing.T) {
		runner := &fakeRunner{}

		_, err := New(runner).Get(context.Background(), GetOptions{
			Scope:      Scope{Targets: []string{"pool"}, Types: []DatasetType{TypeSnapshot}, Recursive: true},
			Properties: []string{"dle:protected_till", "dle:delete_at"},
			Sources:    []string{"local"},
		})
		require.NoError(t, err)
		assert.Equal(t, []string{"get", "-H", "-p", "-o", "name,property,value,source", "-r", "-t", "snapshot", "-s", "local",
			"dle:protected_till,dle:delete_at", "pool"}, runner.lastArgs(t))
	})

	t.Run("parses properties", func(t *testing.T) {
		out := "pool/a@s\tdle:branch\tfeature-\tlocal\n" +
			"pool/a@s\torigin\t-\t-\n" +
			"pool/a\tcompression\tlz4\tinherited from pool\n"

		properties, err := New(&fakeRunner{stdout: out}).Get(context.Background(), GetOptions{
			Scope: Scope{Targets: []string{"pool/a"}}, Properties: []string{"dle:branch", "origin", "compression"},
		})
		require.NoError(t, err)
		require.Len(t, properties, 3)

		assert.Equal(t, Property{Dataset: "pool/a@s", Name: "dle:branch", Raw: "feature-", Source: "local"}, properties[0])
		assert.Equal(t, "feature-", properties[0].Value())
		assert.Equal(t, "", properties[1].Value())
		assert.Equal(t, "inherited from pool", properties[2].Source)
	})
}

func TestClient_GetValue(t *testing.T) {
	tests := []struct {
		name    string
		stdout  string
		want    string
		wantErr string
	}{
		{name: "set value", stdout: "pool/a@s\tused\t4096\t-\n", want: "4096"},
		{name: "value with hyphens", stdout: "pool/a@s\tdle:branch\t-dev-\tlocal\n", want: "-dev-"},
		{name: "unset value", stdout: "pool/a@s\torigin\t-\t-\n", want: ""},
		{name: "no value", stdout: "", wantErr: "returned 0 values"},
		{name: "several values", stdout: "pool/a\tused\t1\t-\npool/b\tused\t2\t-\n", wantErr: "returned 2 values"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			runner := &fakeRunner{stdout: tc.stdout}

			value, err := New(runner).GetValue(context.Background(), "pool/a@s", "used")
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}

			require.NoError(t, err)
			assert.Equal(t, tc.want, value)
			assert.Equal(t, []string{"get", "-H", "-p", "-o", "name,property,value,source", "used", "pool/a@s"}, runner.lastArgs(t))
		})
	}
}

func TestClient_Exists(t *testing.T) {
	failed := errors.New("exit status 1")

	tests := []struct {
		name    string
		runner  *fakeRunner
		want    bool
		wantErr bool
	}{
		{name: "listed dataset exists", runner: &fakeRunner{stdout: "pool/a\n"}, want: true},
		{name: "missing dataset", runner: &fakeRunner{err: failed, stderr: "cannot open 'pool/a': dataset does not exist"}},
		{name: "other failure is an error", runner: &fakeRunner{err: failed, stderr: "permission denied"}, wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			exists, err := New(tc.runner).Exists(context.Background(), "pool/a")
			assert.Equal(t, tc.wantErr, err != nil)
			assert.Equal(t, tc.want, exists)
			assert.Equal(t, []string{"list", "-H", "-p", "-o", "name", "pool/a"}, tc.runner.lastArgs(t))
		})
	}
}
