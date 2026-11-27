/*
2026 © Postgres.ai
*/

package runners

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pkg/errors"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/log"
)

const (
	// maxCapturedStderrBytes bounds stderr buffering so a noisy process cannot exhaust memory.
	maxCapturedStderrBytes = 64 * 1024

	// streamWaitDelay bounds how long cmd.Wait waits for I/O goroutines after context cancellation kills the process.
	streamWaitDelay = 2 * time.Second
)

// ProgressFunc reports cumulative bytes transferred by a streaming command.
type ProgressFunc func(bytesTransferred int64)

// StreamOptions configures I/O pipes and callbacks for a streaming command.
type StreamOptions struct {
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
	// Env holds "NAME=value" entries added to the environment the command inherits.
	Env              []string
	OnProgress       ProgressFunc
	ProgressInterval int64
	LogsEnabled      bool
}

// StreamResult summarizes a completed streaming command.
type StreamResult struct {
	BytesIn  int64
	BytesOut int64
	Stderr   string
}

// StreamRunner executes commands with streaming stdin/stdout pipes instead of buffering output in RAM.
type StreamRunner interface {
	RunStream(ctx context.Context, name string, args []string, opts StreamOptions) (*StreamResult, error)
}

// CommandRunner runs both shell command lines and argument vectors.
type CommandRunner interface {
	Runner
	StreamRunner
}

// LocalStreamRunner implements StreamRunner using local OS processes via exec.CommandContext.
// Commands are executed directly without a shell so arguments cannot be interpreted as shell syntax.
type LocalStreamRunner struct {
	UseSudo bool
}

// NewLocalStreamRunner creates a new LocalStreamRunner.
func NewLocalStreamRunner(useSudo bool) *LocalStreamRunner {
	return &LocalStreamRunner{UseSudo: useSudo}
}

// RunStream executes name with args using streaming stdin and stdout pipes.
func (r *LocalStreamRunner) RunStream(
	ctx context.Context,
	name string,
	args []string,
	opts StreamOptions,
) (*StreamResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	name = strings.TrimSpace(name)
	if name == "" {
		return nil, errors.New("empty command")
	}

	if runtime.GOOS == "windows" {
		return nil, errors.New("Windows is not supported")
	}

	execName := name
	execArgs := make([]string, len(args))
	copy(execArgs, args)

	if r.UseSudo && execName != sudoCmd {
		execArgs = append([]string{sudoParams, execName}, execArgs...)
		execName = sudoCmd
	}

	logCommand := Hidden
	if opts.LogsEnabled {
		logCommand = formatStreamCommand(execName, execArgs)
		log.Dbg(fmt.Sprintf(`RunStream(Local): "%s"`, logCommand))
	}

	cmd := exec.CommandContext(ctx, execName, execArgs...)
	cmd.WaitDelay = streamWaitDelay

	if len(opts.Env) > 0 {
		cmd.Env = append(os.Environ(), opts.Env...)
	}

	var (
		inCounter  *countingReader
		outCounter *countingWriter
	)

	// When both stdin and stdout are configured, progress follows stdout (transferred output).
	// When only stdin is configured (e.g. zfs receive), progress follows stdin.
	if opts.Stdin != nil {
		var inProgress ProgressFunc
		if opts.Stdout == nil {
			inProgress = opts.OnProgress
		}

		inCounter = newCountingReader(opts.Stdin, inProgress, opts.ProgressInterval)
		cmd.Stdin = inCounter
	}

	if opts.Stdout != nil {
		outCounter = newCountingWriter(opts.Stdout, opts.OnProgress, opts.ProgressInterval)
		cmd.Stdout = outCounter
	}

	stderrBuf := newLimitedBuffer(maxCapturedStderrBytes)
	if opts.Stderr != nil {
		cmd.Stderr = io.MultiWriter(stderrBuf, opts.Stderr)
	} else {
		cmd.Stderr = stderrBuf
	}

	runErr := cmd.Run()

	if inCounter != nil {
		inCounter.flushProgress()
	}

	if outCounter != nil {
		outCounter.flushProgress()
	}

	res := &StreamResult{
		Stderr: strings.TrimSpace(stderrBuf.String()),
	}
	if inCounter != nil {
		res.BytesIn = inCounter.Count()
	}

	if outCounter != nil {
		res.BytesOut = outCounter.Count()
	}

	if runErr != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return res, fmt.Errorf("%w: %v", ctxErr, NewRunnerError(logCommand, res.Stderr, runErr))
		}

		return res, NewRunnerError(logCommand, res.Stderr, runErr)
	}

	if res.Stderr != "" && opts.LogsEnabled {
		log.Dbg("RunStream(Local): stderr", res.Stderr)
	}

	return res, nil
}

// RunStream executes name with args directly, without a shell, using the sudo setting of the runner.
func (r *LocalRunner) RunStream(ctx context.Context, name string, args []string, opts StreamOptions) (*StreamResult, error) {
	return NewLocalStreamRunner(r.UseSudo).RunStream(ctx, name, args, opts)
}

func formatStreamCommand(name string, args []string) string {
	if len(args) == 0 {
		return name
	}

	return name + " " + strings.Join(args, " ")
}

type progressTracker struct {
	total        atomic.Int64
	interval     int64
	cb           ProgressFunc
	mu           sync.Mutex
	lastReported int64
}

func newProgressTracker(cb ProgressFunc, interval int64) *progressTracker {
	return &progressTracker{
		interval: interval,
		cb:       cb,
	}
}

func (p *progressTracker) add(n int64) {
	if n <= 0 {
		return
	}

	total := p.total.Add(n)

	if p.cb == nil {
		return
	}

	p.mu.Lock()

	shouldReport := p.interval <= 0 || total-p.lastReported >= p.interval
	if shouldReport {
		p.lastReported = total
	}

	p.mu.Unlock()

	if shouldReport {
		p.cb(total)
	}
}

func (p *progressTracker) flush() {
	if p.cb == nil {
		return
	}

	total := p.total.Load()

	p.mu.Lock()

	shouldReport := total > p.lastReported
	if shouldReport {
		p.lastReported = total
	}

	p.mu.Unlock()

	if shouldReport {
		p.cb(total)
	}
}

type countingReader struct {
	r       io.Reader
	tracker *progressTracker
}

func newCountingReader(r io.Reader, cb ProgressFunc, interval int64) *countingReader {
	return &countingReader{
		r:       r,
		tracker: newProgressTracker(cb, interval),
	}
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if n > 0 {
		c.tracker.add(int64(n))
	}

	return n, err
}

func (c *countingReader) Count() int64 {
	return c.tracker.total.Load()
}

func (c *countingReader) flushProgress() {
	c.tracker.flush()
}

type countingWriter struct {
	w       io.Writer
	tracker *progressTracker
}

func newCountingWriter(w io.Writer, cb ProgressFunc, interval int64) *countingWriter {
	return &countingWriter{
		w:       w,
		tracker: newProgressTracker(cb, interval),
	}
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	if n > 0 {
		c.tracker.add(int64(n))
	}

	return n, err
}

func (c *countingWriter) Count() int64 {
	return c.tracker.total.Load()
}

func (c *countingWriter) flushProgress() {
	c.tracker.flush()
}

// limitedBuffer captures up to maxBytes of output without growing unboundedly.
type limitedBuffer struct {
	mu       sync.Mutex
	buf      bytes.Buffer
	maxBytes int
}

func newLimitedBuffer(maxBytes int) *limitedBuffer {
	return &limitedBuffer{maxBytes: maxBytes}
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	remaining := b.maxBytes - b.buf.Len()
	if remaining > 0 {
		if len(p) <= remaining {
			_, _ = b.buf.Write(p)
		} else {
			_, _ = b.buf.Write(p[:remaining])
		}
	}

	return len(p), nil
}

func (b *limitedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}
