/*
2026 © Postgres.ai
*/

package zfscmd

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSendOptions_Args(t *testing.T) {
	tests := []struct {
		name    string
		opts    SendOptions
		want    []string
		wantErr bool
	}{
		{name: "full stream", opts: SendOptions{Snapshot: "pool/ds@s2"}, want: []string{"send", "pool/ds@s2"}},
		{name: "compressed full stream", opts: SendOptions{Snapshot: "pool/ds@s2", Compressed: true}, want: []string{"send", "-c", "pool/ds@s2"}},
		{name: "incremental with intermediates", opts: SendOptions{Snapshot: "pool/ds@s2", From: "pool/ds@s1", Compressed: true},
			want: []string{"send", "-c", "-I", "pool/ds@s1", "pool/ds@s2"}},
		{name: "incremental without intermediates", opts: SendOptions{Snapshot: "pool/ds@s2", From: "pool/ds#b1", SkipIntermediates: true},
			want: []string{"send", "-i", "pool/ds#b1", "pool/ds@s2"}},
		{name: "resume token replaces everything else", opts: SendOptions{ResumeToken: "1-abc", Snapshot: "pool/ds@s2", Compressed: true},
			want: []string{"send", "-t", "1-abc"}},
		{name: "missing snapshot", opts: SendOptions{}, wantErr: true},
		{name: "snapshot that reads as an option", opts: SendOptions{Snapshot: "-R"}, wantErr: true},
		{name: "base that reads as an option", opts: SendOptions{Snapshot: "pool/ds@s2", From: "-R"}, wantErr: true},
		{name: "token that reads as an option", opts: SendOptions{ResumeToken: "-n"}, wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			args, err := tc.opts.Args()
			assert.Equal(t, tc.wantErr, err != nil)
			assert.Equal(t, tc.want, args)
		})
	}
}

func TestReceiveOptions_Args(t *testing.T) {
	tests := []struct {
		name    string
		opts    ReceiveOptions
		want    []string
		wantErr bool
	}{
		{name: "plain receive", opts: ReceiveOptions{Target: "pool/ds"}, want: []string{"receive", "pool/ds"}},
		{name: "resumable, unmounted, forced, with excluded properties", opts: ReceiveOptions{
			Target: "pool/ds", Resumable: true, NoMount: true, Force: true, ExcludeProperties: []string{"mountpoint", "exec"},
		}, want: []string{"receive", "-s", "-u", "-F", "-x", "mountpoint", "-x", "exec", "pool/ds"}},
		{name: "missing target", opts: ReceiveOptions{}, wantErr: true},
		{name: "target that reads as an option", opts: ReceiveOptions{Target: "-d"}, wantErr: true},
		{name: "property that reads as an option", opts: ReceiveOptions{Target: "pool/ds", ExcludeProperties: []string{"-o"}}, wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			args, err := tc.opts.Args()
			assert.Equal(t, tc.wantErr, err != nil)
			assert.Equal(t, tc.want, args)
		})
	}
}

func TestClient_SendAndReceiveConnectTheStream(t *testing.T) {
	t.Run("send writes to the given writer and reports progress settings", func(t *testing.T) {
		runner := &fakeRunner{stdout: "STREAM"}

		var out bytes.Buffer

		progress := Progress{OnProgress: func(int64) {}, Interval: 42}

		_, err := New(runner).Send(context.Background(), SendOptions{Snapshot: "pool/ds@s"}, &out, progress)
		require.NoError(t, err)
		assert.Equal(t, "STREAM", out.String())
		assert.Equal(t, []string{"send", "pool/ds@s"}, runner.lastArgs(t))
		assert.Nil(t, runner.calls[0].opts.Stdin)
		assert.NotNil(t, runner.calls[0].opts.OnProgress)
		assert.Equal(t, int64(42), runner.calls[0].opts.ProgressInterval)
		assert.Equal(t, []string{"LC_ALL=C"}, runner.calls[0].opts.Env)
	})

	t.Run("receive reads from the given reader", func(t *testing.T) {
		runner := &fakeRunner{}
		in := strings.NewReader("STREAM")

		_, err := New(runner).Receive(context.Background(), ReceiveOptions{Target: "pool/ds", Resumable: true}, in, Progress{})
		require.NoError(t, err)
		assert.Equal(t, []string{"receive", "-s", "pool/ds"}, runner.lastArgs(t))
		received, err := io.ReadAll(runner.calls[0].opts.Stdin)
		require.NoError(t, err)
		assert.Equal(t, "STREAM", string(received), "the stream reaches zfs receive from its first byte")
		assert.Nil(t, runner.calls[0].opts.Stdout)
	})

	t.Run("receive refuses a replication stream before running zfs", func(t *testing.T) {
		runner := &fakeRunner{}
		in := bytes.NewReader(append(streamHeader(binary.LittleEndian, streamCompound), "payload"...))

		_, err := New(runner).Receive(context.Background(), ReceiveOptions{Target: "pool/ds", Force: true}, in, Progress{})
		require.ErrorIs(t, err, ErrReplicationStream)
		assert.Empty(t, runner.calls)
	})

	t.Run("a failed transfer is a classified error", func(t *testing.T) {
		runner := &fakeRunner{err: errors.New("exit status 1"), stderr: "cannot open 'pool/ds@s': dataset does not exist"}

		_, err := New(runner).Send(context.Background(), SendOptions{Snapshot: "pool/ds@s"}, &bytes.Buffer{}, Progress{})
		require.ErrorIs(t, err, ErrNotFound)
		assert.ErrorContains(t, err, "zfs send failed")
	})

	t.Run("a missing stream runs nothing", func(t *testing.T) {
		runner := &fakeRunner{}

		_, err := New(runner).Send(context.Background(), SendOptions{Snapshot: "pool/ds@s"}, nil, Progress{})
		require.Error(t, err)

		_, err = New(runner).Receive(context.Background(), ReceiveOptions{Target: "pool/ds"}, nil, Progress{})
		require.Error(t, err)
		assert.Empty(t, runner.calls)
	})
}

// streamHeader builds the start of a send stream's begin record with the given header type.
func streamHeader(order binary.ByteOrder, headerType uint64) []byte {
	header := make([]byte, streamHeaderLen)
	order.PutUint64(header[streamMagicPos:], streamMagic)
	order.PutUint64(header[streamInfoPos:], 17<<2|headerType)

	return header
}

func TestRejectReplicationStream(t *testing.T) {
	const substream uint64 = 0x1

	tests := []struct {
		name    string
		input   []byte
		refused bool
	}{
		{name: "plain stream", input: append(streamHeader(binary.LittleEndian, substream), "data"...)},
		{name: "plain stream from a big-endian sender", input: append(streamHeader(binary.BigEndian, substream), "data"...)},
		{name: "replication stream", input: streamHeader(binary.LittleEndian, streamCompound), refused: true},
		{name: "replication stream from a big-endian sender", input: streamHeader(binary.BigEndian, streamCompound), refused: true},
		{name: "shorter than a header", input: []byte("short")},
		{name: "empty", input: nil},
		{name: "not a send stream", input: bytes.Repeat([]byte{0x2}, 64)},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			out, err := rejectReplicationStream(bytes.NewReader(tc.input))
			if tc.refused {
				require.ErrorIs(t, err, ErrReplicationStream)
				return
			}

			require.NoError(t, err)

			passed, err := io.ReadAll(out)
			require.NoError(t, err)
			assert.Equal(t, len(tc.input), len(passed))
			assert.True(t, bytes.Equal(tc.input, passed), "the stream passes through unchanged")
		})
	}
}

func TestClient_AbortReceive(t *testing.T) {
	t.Run("runs zfs receive -A on target dataset", func(t *testing.T) {
		runner := &fakeRunner{}
		require.NoError(t, New(runner).AbortReceive(context.Background(), "pool/ds"))
		assert.Equal(t, []string{"receive", "-A", "pool/ds"}, runner.lastArgs(t))
		assert.Equal(t, []string{"LC_ALL=C"}, runner.calls[0].opts.Env)
	})

	t.Run("rejects empty and option-prefixed targets before invoking zfs", func(t *testing.T) {
		runner := &fakeRunner{}
		require.Error(t, New(runner).AbortReceive(context.Background(), ""))
		require.Error(t, New(runner).AbortReceive(context.Background(), "-F"))
		assert.Empty(t, runner.calls)
	})

	t.Run("classifies missing resumable receive state", func(t *testing.T) {
		runner := &fakeRunner{
			err:    errors.New("exit status 1"),
			stderr: "cannot abort receive: 'pool/ds' does not have any resumable receive state",
		}
		err := New(runner).AbortReceive(context.Background(), "pool/ds")
		require.ErrorIs(t, err, ErrNoResumableReceive)
	})

	t.Run("classifies missing dataset", func(t *testing.T) {
		runner := &fakeRunner{
			err:    errors.New("exit status 1"),
			stderr: "cannot open 'pool/ds': dataset does not exist",
		}
		err := New(runner).AbortReceive(context.Background(), "pool/ds")
		require.ErrorIs(t, err, ErrNotFound)
	})
}
