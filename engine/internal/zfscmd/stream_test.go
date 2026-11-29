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
	"slices"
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
		in := bytes.NewReader(append(streamHeader(binary.LittleEndian, streamCompound, 128), "payload"...))

		_, err := New(runner).Receive(context.Background(), ReceiveOptions{Target: "pool/ds", Force: true}, in, Progress{})
		require.ErrorIs(t, err, ErrReplicationStream)
		assert.Empty(t, runner.calls)
	})

	t.Run("receive runs zfs receive once for each stream of an incremental package", func(t *testing.T) {
		runner := &fakeRunner{reads: true, stdout: testGUIDRow}
		order := binary.ByteOrder(binary.LittleEndian)
		first, second := testStream(order, "src/data@s2", testRecords(order)), testStream(order, "src/data@s3", testRecords(order))
		raw := slices.Concat(testPackageHeader(order), first, second, testEnd(order))

		var reported []int64

		progress := Progress{OnProgress: func(n int64) { reported = append(reported, n) }, Interval: 1}

		res, err := New(runner).Receive(context.Background(), ReceiveOptions{Target: "pool/ds", Resumable: true},
			bytes.NewReader(raw), progress)
		require.NoError(t, err)
		require.Len(t, runner.inputs, 2)
		assert.True(t, bytes.Equal(first, runner.inputs[0]), "the first stream alone")
		assert.True(t, bytes.Equal(second, runner.inputs[1]), "the second stream alone")
		assert.Equal(t, [][]string{{"receive", "-s", "pool/ds"}, {"receive", "-s", "pool/ds"}}, receiveArgs(runner))
		assert.Equal(t, int64(len(first)+len(second)), res.BytesIn)
		assert.Equal(t, []int64{int64(len(first)), int64(len(first) + len(second))}, reported)
	})

	t.Run("receive stops a package where it goes wrong", func(t *testing.T) {
		order := binary.ByteOrder(binary.LittleEndian)
		head, end := testPackageHeader(order), testEnd(order)
		stream := testStream(order, "src/data@s2", testRecords(order))

		tests := []struct {
			name    string
			input   []byte
			zfsErr  error
			runs    int
			refused bool
			message string
		}{
			{name: "a package inside the package", input: slices.Concat(head, head, end), refused: true, message: "another package"},
			{name: "a package after a stream", input: slices.Concat(head, stream, head, end), runs: 1, refused: true,
				message: "another package"},
			{name: "a record zfs does not know", input: slices.Concat(head, testStream(order, "src/data@s2",
				testRecord(order, 11, 0, nil)), end), zfsErr: errors.New("exit status 1"), runs: 1, refused: true, message: "record type 11"},
			{name: "a stream zfs fails", input: slices.Concat(head, stream, stream, end), zfsErr: errors.New("exit status 1"), runs: 1,
				message: "zfs receive failed"},
			{name: "cut inside a stream that zfs takes", input: slices.Concat(head, stream[:500]), runs: 1, message: "cut short"},
			{name: "cut between streams", input: slices.Concat(head, stream), runs: 1, message: "cut short"},
			{name: "no stream", input: slices.Concat(head, end), message: "holds no stream"},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				runner := &fakeRunner{reads: true, stdout: testGUIDRow, err: tc.zfsErr}

				_, err := New(runner).Receive(context.Background(), ReceiveOptions{Target: "pool/ds", Force: true},
					bytes.NewReader(tc.input), Progress{})
				require.ErrorContains(t, err, tc.message)
				assert.Equal(t, tc.refused, errors.Is(err, ErrReplicationStream))
				assert.Len(t, receiveArgs(runner), tc.runs)
			})
		}
	})

	t.Run("receive fails when zfs reports success without the snapshot of the stream", func(t *testing.T) {
		order := binary.ByteOrder(binary.LittleEndian)
		stream := testStream(order, "src/data@s2")
		pkg := slices.Concat(testPackageHeader(order), stream, testEnd(order))

		for name, input := range map[string][]byte{"single stream": stream, "package": pkg} {
			for answer, message := range map[string]string{"": "cannot be read", "pool/ds@s2\tguid\t7\t-\n": "is not the snapshot"} {
				runner := &fakeRunner{reads: true, stdout: answer}

				_, err := New(runner).Receive(context.Background(), ReceiveOptions{Target: "pool/ds"}, bytes.NewReader(input), Progress{})
				require.ErrorContains(t, err, message, name)
				assert.Contains(t, runner.lastArgs(t), "pool/ds@s2", name)
			}
		}
	})

	t.Run("a stream refused part way leaves nothing to resume", func(t *testing.T) {
		order := binary.ByteOrder(binary.LittleEndian)
		input := slices.Concat(testPackageHeader(order), testStream(order, "src/data@s2", testRecord(order, 11, 0, nil)), testEnd(order))

		for _, resumable := range []bool{true, false} {
			runner := &fakeRunner{reads: true}

			_, err := New(runner).Receive(context.Background(), ReceiveOptions{Target: "pool/ds", Resumable: resumable},
				bytes.NewReader(input), Progress{})
			require.ErrorIs(t, err, ErrReplicationStream)
			assert.Equal(t, resumable, slices.Equal([]string{"receive", "-A", "pool/ds"}, runner.lastArgs(t)))
		}
	})

	t.Run("a refusal keeps the resume state an earlier receive left", func(t *testing.T) {
		order := binary.ByteOrder(binary.LittleEndian)
		input := slices.Concat(testPackageHeader(order), testStream(order, "src/data@s2", testRecord(order, 11, 0, nil)), testEnd(order))
		runner := &fakeRunner{reads: true, err: errors.New("exit status 1"),
			stderr: `cannot receive: destination pool/ds contains partially-complete state from "zfs receive -s".`}

		_, err := New(runner).Receive(context.Background(), ReceiveOptions{Target: "pool/ds", Resumable: true},
			bytes.NewReader(input), Progress{})
		require.ErrorIs(t, err, ErrReplicationStream)
		assert.Equal(t, [][]string{{"receive", "-s", "pool/ds"}}, receiveArgs(runner))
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

// testGUIDRow is what zfs get answers for the guid of a received snapshot of the test streams.
const testGUIDRow = "pool/ds@s\tguid\t0\t-\n"

// receiveArgs returns the arguments of the zfs receive commands among the calls.
func receiveArgs(runner *fakeRunner) [][]string {
	var args [][]string

	for _, c := range runner.calls {
		if c.args[0] == "receive" {
			args = append(args, c.args)
		}
	}

	return args
}

// streamHeader builds the start of a send stream's begin record with the given header type and payload length.
func streamHeader(order binary.ByteOrder, headerType uint64, payloadLen uint32) []byte {
	header := make([]byte, streamHeaderLen)
	order.PutUint32(header[streamPayloadLenPos:], payloadLen)
	order.PutUint64(header[streamMagicPos:], streamMagic)
	order.PutUint64(header[streamInfoPos:], 17<<2|headerType)

	return header
}

func TestRejectReplicationStream(t *testing.T) {
	const (
		substream          uint64 = 0x1
		packagePayloadSize uint32 = 128
	)

	tests := []struct {
		name    string
		input   []byte
		refused bool
	}{
		{name: "plain stream", input: append(streamHeader(binary.LittleEndian, substream, 0), "data"...)},
		{name: "plain stream from a big-endian sender", input: append(streamHeader(binary.BigEndian, substream, 0), "data"...)},
		{name: "incremental with intermediates (-I)", input: append(streamHeader(binary.LittleEndian, streamCompound, 0), "data"...)},
		{name: "incremental with intermediates (-I) big-endian", input: append(streamHeader(binary.BigEndian, streamCompound, 0), "data"...)},
		{name: "replication stream", input: streamHeader(binary.LittleEndian, streamCompound, packagePayloadSize), refused: true},
		{
			name:    "replication stream from a big-endian sender",
			input:   streamHeader(binary.BigEndian, streamCompound, packagePayloadSize),
			refused: true,
		},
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
			require.Nil(t, out.pkg)

			passed, err := io.ReadAll(out.single)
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
