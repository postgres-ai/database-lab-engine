/*
2026 © Postgres.ai
*/

package runners

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStreamRunner_PipesStdinToStdoutWithProgress(t *testing.T) {
	runner := NewLocalStreamRunner(false)

	payload := bytes.Repeat([]byte("zfs-stream-chunk-0123456789abcdef"), 4096)
	var out bytes.Buffer

	var (
		mu       sync.Mutex
		reported []int64
	)

	res, err := runner.RunStream(context.Background(), "cat", nil, StreamOptions{
		Stdin:            bytes.NewReader(payload),
		Stdout:           &out,
		ProgressInterval: 16 * 1024,
		OnProgress: func(n int64) {
			mu.Lock()
			reported = append(reported, n)
			mu.Unlock()
		},
	})
	require.NoError(t, err)
	assert.Equal(t, payload, out.Bytes())
	assert.Equal(t, int64(len(payload)), res.BytesIn)
	assert.Equal(t, int64(len(payload)), res.BytesOut)
	assert.Empty(t, res.Stderr)

	mu.Lock()
	defer mu.Unlock()
	require.NotEmpty(t, reported)
	assert.Equal(t, int64(len(payload)), reported[len(reported)-1])

	for i := 1; i < len(reported); i++ {
		assert.Greater(t, reported[i], reported[i-1], "progress must be strictly monotonic")
	}
}

func TestStreamRunner_StdinOnlyProgress(t *testing.T) {
	runner := NewLocalStreamRunner(false)

	payload := bytes.Repeat([]byte("receive-payload-"), 2048)
	var last int64

	res, err := runner.RunStream(context.Background(), "wc", []string{"-c"}, StreamOptions{
		Stdin: bytes.NewReader(payload),
		OnProgress: func(n int64) {
			last = n
		},
	})
	require.NoError(t, err)
	assert.Equal(t, int64(len(payload)), res.BytesIn)
	assert.Equal(t, int64(0), res.BytesOut)
	assert.Equal(t, int64(len(payload)), last)
}

func TestStreamRunner_CapturesStderrOnFailure(t *testing.T) {
	runner := NewLocalStreamRunner(false)

	var extraStderr bytes.Buffer
	res, err := runner.RunStream(context.Background(), "/bin/sh", []string{"-c", "echo 'boom stderr' >&2; exit 7"}, StreamOptions{
		Stderr:      &extraStderr,
		LogsEnabled: true,
	})
	require.Error(t, err)
	require.NotNil(t, res)
	assert.Equal(t, "boom stderr", res.Stderr)
	assert.Contains(t, extraStderr.String(), "boom stderr")

	var runnerErr RunnerError
	require.True(t, errors.As(err, &runnerErr))
	assert.Equal(t, 7, runnerErr.ExitStatus)
	assert.Equal(t, "boom stderr", runnerErr.Stderr)
}

func TestStreamRunner_ContextCancellation(t *testing.T) {
	runner := NewLocalStreamRunner(false)

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := runner.RunStream(ctx, "sleep", []string{"30"}, StreamOptions{})
	elapsed := time.Since(start)

	require.Error(t, err)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, elapsed, 5*time.Second)
}

func TestStreamRunner_PreCancelledContext(t *testing.T) {
	runner := NewLocalStreamRunner(false)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := runner.RunStream(ctx, "echo", []string{"hi"}, StreamOptions{Stdout: io.Discard})
	require.ErrorIs(t, err, context.Canceled)
}

func TestStreamRunner_RejectsEmptyCommand(t *testing.T) {
	runner := NewLocalStreamRunner(false)

	_, err := runner.RunStream(context.Background(), "   ", nil, StreamOptions{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "empty command")
}

func TestStreamRunner_BoundsStderrBuffer(t *testing.T) {
	buf := newLimitedBuffer(32)
	_, err := buf.Write([]byte(strings.Repeat("x", 100)))
	require.NoError(t, err)
	assert.Len(t, buf.String(), 32)
}
