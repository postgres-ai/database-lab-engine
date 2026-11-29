/*
2026 © Postgres.ai
*/

package zfscmd

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/runners"
)

type call struct {
	name string
	args []string
	opts runners.StreamOptions
}

type fakeRunner struct {
	calls  []call
	stdout string
	stderr string
	err    error
	reads  bool     // the command reads its input
	inputs [][]byte // what each command read
}

func (f *fakeRunner) RunStream(_ context.Context, name string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
	f.calls = append(f.calls, call{name: name, args: args, opts: opts})

	var read int64

	if f.reads && opts.Stdin != nil {
		// a command sees a broken input only as its end.
		input, _ := io.ReadAll(opts.Stdin)
		f.inputs = append(f.inputs, input)
		read = int64(len(input))
	}

	if f.err != nil {
		return &runners.StreamResult{Stderr: f.stderr, BytesIn: read}, f.err
	}

	if opts.OnProgress != nil && read > 0 {
		opts.OnProgress(read)
	}

	if opts.Stdout != nil {
		_, _ = io.WriteString(opts.Stdout, f.stdout)
	}

	return &runners.StreamResult{BytesIn: read}, nil
}

func (f *fakeRunner) lastArgs(t *testing.T) []string {
	t.Helper()
	require.NotEmpty(t, f.calls)

	return f.calls[len(f.calls)-1].args
}

func TestClient_RunsZFSWithPinnedLocale(t *testing.T) {
	runner := &fakeRunner{}

	require.NoError(t, New(runner).Destroy(context.Background(), "pool/ds", DestroyTarget))
	require.Len(t, runner.calls, 1)
	assert.Equal(t, "zfs", runner.calls[0].name)
	assert.Equal(t, []string{"LC_ALL=C"}, runner.calls[0].opts.Env)
	assert.True(t, runner.calls[0].opts.LogsEnabled)
}

func TestClient_WithoutRunner(t *testing.T) {
	var nilClient *Client

	for name, client := range map[string]*Client{"nil runner": New(nil), "nil client": nilClient} {
		t.Run(name, func(t *testing.T) {
			_, err := client.List(context.Background(), ListOptions{Columns: []string{"name"}})
			require.ErrorIs(t, err, errNoRunner)
		})
	}
}

func TestClient_WriteCommands(t *testing.T) {
	ctx := context.Background()
	props := map[string]string{"dle:b": "two words", "dle:a": "$(id)"}

	tests := []struct {
		name string
		run  func(c *Client) error
		want []string
	}{
		{name: "create", run: func(c *Client) error { return c.Create(ctx, "pool/ds", CreateOptions{}) }, want: []string{"create", "pool/ds"}},
		{name: "create with parents", run: func(c *Client) error { return c.Create(ctx, "pool/a/b", CreateOptions{Parents: true}) },
			want: []string{"create", "-p", "pool/a/b"}},
		{name: "clone with properties", run: func(c *Client) error {
			return c.Clone(ctx, "pool@s", "pool/c", CreateOptions{Parents: true, Properties: map[string]string{"mountpoint": "/mnt/my clone"}})
		}, want: []string{"clone", "-p", "-o", "mountpoint=/mnt/my clone", "pool@s", "pool/c"}},
		{name: "snapshot with sorted properties", run: func(c *Client) error { return c.Snapshot(ctx, "pool/ds@s", props) },
			want: []string{"snapshot", "-o", "dle:a=$(id)", "-o", "dle:b=two words", "pool/ds@s"}},
		{name: "snapshot without properties", run: func(c *Client) error { return c.Snapshot(ctx, "pool/ds@s", nil) },
			want: []string{"snapshot", "pool/ds@s"}},
		{name: "set", run: func(c *Client) error { return c.Set(ctx, "pool/ds@s", props) },
			want: []string{"set", "dle:a=$(id)", "dle:b=two words", "pool/ds@s"}},
		{name: "set empty value", run: func(c *Client) error { return c.Set(ctx, "pool/ds", map[string]string{"dle:a": ""}) },
			want: []string{"set", "dle:a=", "pool/ds"}},
		{name: "inherit", run: func(c *Client) error { return c.Inherit(ctx, "pool/ds", "dle:a") }, want: []string{"inherit", "dle:a", "pool/ds"}},
		{name: "destroy", run: func(c *Client) error { return c.Destroy(ctx, "pool/ds@s", DestroyTarget) }, want: []string{"destroy", "pool/ds@s"}},
		{name: "destroy children", run: func(c *Client) error { return c.Destroy(ctx, "pool/ds", DestroyChildren) },
			want: []string{"destroy", "-r", "pool/ds"}},
		{name: "destroy dependents", run: func(c *Client) error { return c.Destroy(ctx, "pool/ds", DestroyDependents) },
			want: []string{"destroy", "-R", "pool/ds"}},
		{name: "rollback", run: func(c *Client) error { return c.Rollback(ctx, "pool/ds@s", false) }, want: []string{"rollback", "pool/ds@s"}},
		{name: "rollback destroying newer", run: func(c *Client) error { return c.Rollback(ctx, "pool/ds@s", true) },
			want: []string{"rollback", "-r", "pool/ds@s"}},
		{name: "hold", run: func(c *Client) error { return c.Hold(ctx, "tag", "pool/ds@s") }, want: []string{"hold", "tag", "pool/ds@s"}},
		{name: "release", run: func(c *Client) error { return c.Release(ctx, "tag", "pool/ds@s") }, want: []string{"release", "tag", "pool/ds@s"}},
		{name: "bookmark", run: func(c *Client) error { return c.Bookmark(ctx, "pool/ds@s", "pool/ds#b") },
			want: []string{"bookmark", "pool/ds@s", "pool/ds#b"}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			runner := &fakeRunner{}

			require.NoError(t, tc.run(New(runner)))
			assert.Equal(t, tc.want, runner.lastArgs(t))
		})
	}
}

func TestClient_SetWithoutPropertiesRunsNothing(t *testing.T) {
	runner := &fakeRunner{}

	require.NoError(t, New(runner).Set(context.Background(), "pool/ds", nil))
	assert.Empty(t, runner.calls)
}

func TestClient_RejectsArgumentsThatAreNotNames(t *testing.T) {
	ctx := context.Background()

	tests := []struct {
		name string
		run  func(c *Client) error
	}{
		{name: "empty dataset", run: func(c *Client) error { return c.Create(ctx, "", CreateOptions{}) }},
		{name: "dataset that looks like an option", run: func(c *Client) error { return c.Destroy(ctx, "-R", DestroyTarget) }},
		{name: "clone target that looks like an option", run: func(c *Client) error { return c.Clone(ctx, "pool@s", "-o", CreateOptions{}) }},
		{name: "snapshot that looks like an option", run: func(c *Client) error { return c.Rollback(ctx, "-r", false) }},
		{name: "hold tag that looks like an option", run: func(c *Client) error { return c.Hold(ctx, "-r", "pool@s") }},
		{name: "release tag that looks like an option", run: func(c *Client) error { return c.Release(ctx, "-r", "pool@s") }},
		{name: "bookmark that looks like an option", run: func(c *Client) error { return c.Bookmark(ctx, "pool@s", "-x") }},
		{name: "property name with assignment", run: func(c *Client) error { return c.Set(ctx, "pool", map[string]string{"a=b": "c"}) }},
		{name: "property name with space", run: func(c *Client) error { return c.Snapshot(ctx, "pool@s", map[string]string{"a b": "c"}) }},
		{name: "empty property name", run: func(c *Client) error { return c.Set(ctx, "pool", map[string]string{"": "c"}) }},
		{name: "property value with a tab", run: func(c *Client) error { return c.Set(ctx, "pool", map[string]string{"dle:a": "b\tc"}) }},
		{name: "property value with a line break", run: func(c *Client) error {
			return c.Snapshot(ctx, "pool@s", map[string]string{"dle:a": "b\nc"})
		}},
		{name: "list column with separator", run: func(c *Client) error {
			_, err := c.List(ctx, ListOptions{Columns: []string{"name,used"}})
			return err
		}},
		{name: "list target that looks like an option", run: func(c *Client) error {
			_, err := c.List(ctx, ListOptions{Scope: Scope{Targets: []string{"-r"}}, Columns: []string{"name"}})
			return err
		}},
		{name: "list sort key that looks like an option", run: func(c *Client) error {
			_, err := c.List(ctx, ListOptions{Columns: []string{"name"}, Sort: []SortKey{{Property: "-x"}}})
			return err
		}},
		{name: "list without columns", run: func(c *Client) error {
			_, err := c.List(ctx, ListOptions{})
			return err
		}},
		{name: "negative depth", run: func(c *Client) error {
			_, err := c.List(ctx, ListOptions{Scope: Scope{Depth: -1}, Columns: []string{"name"}})
			return err
		}},
		{name: "get without properties", run: func(c *Client) error {
			_, err := c.Get(ctx, GetOptions{Scope: Scope{Targets: []string{"pool"}}})
			return err
		}},
		{name: "get without targets", run: func(c *Client) error {
			_, err := c.Get(ctx, GetOptions{Properties: []string{"used"}})
			return err
		}},
		{name: "get source that looks like an option", run: func(c *Client) error {
			_, err := c.Get(ctx, GetOptions{Scope: Scope{Targets: []string{"pool"}}, Properties: []string{"used"}, Sources: []string{"-r"}})
			return err
		}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			runner := &fakeRunner{}

			require.Error(t, tc.run(New(runner)))
			assert.Empty(t, runner.calls, "an invalid argument must not reach zfs")
		})
	}
}

func TestClient_ClassifiesFailures(t *testing.T) {
	tests := []struct {
		stderr string
		want   error
	}{
		{stderr: "cannot open 'pool/ds': dataset does not exist", want: ErrNotFound},
		{stderr: "cannot open 'nopool': no such pool 'nopool'", want: ErrNotFound},
		{stderr: "could not find any snapshots to destroy; check snapshot names.", want: ErrNotFound},
		{stderr: "cannot hold snapshot 'pool/ds@s': tag already exists on this dataset", want: ErrHoldExists},
		{stderr: "cannot release hold from snapshot 'pool/ds@s': no such tag on this dataset", want: ErrHoldNotFound},
		{stderr: "cannot create bookmark 'pool/ds#b': bookmark exists", want: ErrBookmarkExists},
	}

	kinds := []error{ErrNotFound, ErrHoldExists, ErrHoldNotFound, ErrBookmarkExists}

	for _, tc := range tests {
		t.Run(tc.stderr, func(t *testing.T) {
			cause := errors.New("exit status 1")
			runner := &fakeRunner{stderr: tc.stderr + "\n", err: cause}

			err := New(runner).Destroy(context.Background(), "pool/ds", DestroyTarget)

			for _, kind := range kinds {
				assert.Equal(t, kind == tc.want, errors.Is(err, kind), "kind %v", kind)
			}

			require.ErrorIs(t, err, cause)

			var zfsErr *Error

			require.ErrorAs(t, err, &zfsErr)
			assert.Equal(t, tc.stderr, zfsErr.Stderr)
			assert.Equal(t, []string{"destroy", "pool/ds"}, zfsErr.Args)
			assert.Equal(t, "zfs destroy failed: "+tc.stderr, err.Error())
		})
	}
}

func TestClient_UnrecognizedFailureHasNoKind(t *testing.T) {
	kinds := []error{ErrNotFound, ErrHoldExists, ErrHoldNotFound, ErrBookmarkExists}

	for _, stderr := range []string{"", "internal error: out of memory", "no appropriate redaction bookmark exists"} {
		t.Run(stderr, func(t *testing.T) {
			cause := errors.New("exit status 1")

			err := New(&fakeRunner{stderr: stderr, err: cause}).Destroy(context.Background(), "pool/ds", DestroyTarget)
			require.ErrorIs(t, err, cause)

			for _, kind := range kinds {
				assert.NotErrorIs(t, err, kind)
			}
		})
	}

	t.Run("message falls back to the runner error", func(t *testing.T) {
		err := New(&fakeRunner{err: errors.New("exec: zfs not found")}).Destroy(context.Background(), "pool/ds", DestroyTarget)
		assert.EqualError(t, err, "zfs destroy failed: exec: zfs not found")
	})
}
