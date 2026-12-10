/*
2026 © Postgres.ai
*/

package logicalcdc

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pglogrepl"
	"github.com/jackc/pgx/v5/pgconn"

	"gitlab.com/postgres-ai/database-lab/v3/internal/masking"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const (
	defaultReconnectInitial = 1 * time.Second
	defaultReconnectMax     = 30 * time.Second
	reconnectBackoffFactor  = 2

	// maxAttemptsWithoutProgress stops supervision after this many consecutive failed attempts
	// that applied nothing. With the 1s..30s backoff the attempts span about five minutes
	// (1+2+4+8+16 s, then 30 s for each of the other nine gaps), plus the attempts themselves.
	maxAttemptsWithoutProgress = 15

	// healthyRunBackoffMultiple makes an attempt whose Run streamed without error for this many
	// times the backoff ceiling count as progress (5 minutes with the default 30 s ceiling): a quiet
	// source applies nothing between disconnects, and an attempt that crash-loops fails within
	// seconds, far below it.
	healthyRunBackoffMultiple = 10

	sqlStateClassLen                = 2
	sqlStateObjectNotInPrerequisite = "55000"
)

// permanentSQLStateClasses lists PostgreSQL error classes that a replay of the same position
// reproduces: feature not supported (0A), data exception (22), integrity constraint violation (23),
// invalid authorization (28), invalid catalog or schema name (3D, 3F), and syntax error or access
// rule violation (42), which covers undefined objects and insufficient privilege.
var permanentSQLStateClasses = map[string]bool{"0A": true, "22": true, "23": true, "28": true, "3D": true, "3F": true, "42": true}

// isPermanentError reports whether err comes from a condition retrying cannot fix: an invalid
// configuration value, a replication slot the consumer may not create, a copy that needs a new
// slot, a target that follows another slot, a slot the target has no record of, a publication that
// would break writes on the source, a masking rule that cannot be applied to the source table
// hierarchy, a replica identity that cannot find the target row, a copy or stream TRUNCATE that
// cannot empty exactly its tables, a column type the target lacks, an exact key that matched several
// target rows, a masked row that collides with another, a value its masked type cannot hold, a target
// masked by another version of the masking algorithm, a rename that cannot be followed, a DSN that
// cannot be parsed, or a PostgreSQL error of a permanent class. 55000
// (object not in prerequisite state) counts as permanent: it is what the source answers when
// wal_level is below logical or the slot was invalidated. Connection, resource and
// transaction-rollback errors stay retryable.
func isPermanentError(err error) bool {
	for _, permanent := range []error{ErrSlotMissing, ErrInvalidConfig, ErrCopyNeedsNewSlot, ErrNoRowIdentity, ErrTruncateBlocked,
		ErrStreamTruncateBlocked, ErrMissingTargetType, ErrKeyNotUnique, ErrNoReplicaIdentity, ErrTargetFollowsAnotherSlot,
		ErrSlotNotRecorded, ErrRuleNotEnforceable, ErrRenameNotApplicable, ErrKeyCollision, ErrMaskingAlgorithmChanged,
		ErrTargetNotEmpty, masking.ErrValueOutOfRange} {
		if errors.Is(err, permanent) {
			return true
		}
	}

	var parseErr *pgconn.ParseConfigError
	if errors.As(err, &parseErr) {
		return true
	}

	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return false
	}

	if pgErr.Code == sqlStateObjectNotInPrerequisite {
		return true
	}

	return len(pgErr.Code) >= sqlStateClassLen && permanentSQLStateClasses[strings.ToUpper(pgErr.Code[:sqlStateClassLen])]
}

// appliedLSNOf returns the applied LSN the worker reports, 0 when it reports none.
func appliedLSNOf(worker Worker) pglogrepl.LSN {
	return parseStatusLSN(worker.Status().AppliedLSN)
}

// madeProgress reports whether an attempt that started at fromLSN applied anything.
func madeProgress(worker Worker, fromLSN pglogrepl.LSN) bool {
	st := worker.Status()

	return st.InitialCopyCompleted || parseStatusLSN(st.AppliedLSN) > fromLSN
}

func parseStatusLSN(raw string) pglogrepl.LSN {
	lsn, err := pglogrepl.ParseLSN(raw)
	if err != nil {
		return 0
	}

	return lsn
}

// Worker is the lifecycle interface driven by Runner. Consumer is the production Worker; tests
// inject deterministic fake workers for start/stop/cancel/reconnect races.
type Worker interface {
	Prepare(ctx context.Context) error
	Run(ctx context.Context) error
	Status() models.CDCStatus
	ApproveColumn(ctx context.Context, table, column string) error
	Teardown(ctx context.Context, opts TeardownOptions) error
}

// columnRuleApprover is optionally implemented by workers that support approving a held column
// with an explicit masking rule or explicit unmasked pass-through.
type columnRuleApprover interface {
	ApproveColumnWithOptions(ctx context.Context, table, column string, opts ApproveColumnOptions) error
}

// Runner manages the lifecycle of an active production logical CDC Consumer inside dblab-server,
// running Prepare and continuous WAL streaming on a runner-owned context with automatic
// exponential-backoff reconnect on errors that can heal. A permanent error, or
// maxAttemptsWithoutProgress consecutive attempts that applied nothing, ends supervision in the
// terminal "failed" state; the replication slot is left in place and keeps retaining WAL until
// CDC is started again or stopped with drop_slot. A fail_closed hold ends supervision too, but the
// held consumer keeps one source connection to check the replica identity of the published tables
// until the hold is released, the next Start or a Stop.
type Runner struct {
	mu                 sync.Mutex
	tracker            *StatusTracker
	worker             Worker
	workerFactory      func(ConsumerConfig, *StatusTracker) (Worker, error)
	reconnectInitial   time.Duration
	reconnectMax       time.Duration
	maxStalledAttempts int
	lastCfg            *ConsumerConfig
	cancel             context.CancelFunc
	done               chan struct{}
	failure            string
	notice             string
	stopped            bool
	endedOnHold        bool
}

// NewRunner creates a Runner backed by the given StatusTracker.
func NewRunner(tracker *StatusTracker) *Runner {
	if tracker == nil {
		tracker = NewStatusTracker(SlotGuardConfig{}, DDLCaptureModeEventTrigger)
	}

	return &Runner{
		tracker:            tracker,
		reconnectInitial:   defaultReconnectInitial,
		reconnectMax:       defaultReconnectMax,
		maxStalledAttempts: maxAttemptsWithoutProgress,
		workerFactory: func(cfg ConsumerConfig, tr *StatusTracker) (Worker, error) {
			return NewConsumer(cfg, tr)
		},
	}
}

// NewRunnerWithWorkers creates a Runner whose starts and retries run the workers that newWorker
// returns instead of a Consumer.
func NewRunnerWithWorkers(tracker *StatusTracker, newWorker func(ConsumerConfig, *StatusTracker) (Worker, error)) *Runner {
	r := NewRunner(tracker)
	r.workerFactory = newWorker

	return r
}

// Start validates cfg synchronously and launches Prepare + continuous WAL streaming in the
// background on a runner-owned context so Stop and Server.Shutdown can cancel in-flight copies.
func (r *Runner) Start(cfg ConsumerConfig) (models.CDCStatus, error) {
	r.mu.Lock()
	if r.supervisingLocked() {
		r.mu.Unlock()

		return models.CDCStatus{}, ErrConsumerAlreadyRunning
	}

	r.cancelRunLocked()
	r.done = nil

	resyncDone := &atomic.Bool{}
	cfg = trackResync(cfg, resyncDone)

	worker, err := r.workerFactory(cfg, r.tracker)
	if err != nil {
		r.mu.Unlock()

		return models.CDCStatus{}, err
	}

	runCtx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})

	cfgCopy := cfg
	r.worker = worker
	r.lastCfg = &cfgCopy
	r.cancel = cancel
	r.done = done
	r.failure = ""
	r.notice = ""
	r.stopped = false
	r.endedOnHold = false
	r.mu.Unlock()

	go r.supervise(runCtx, done, cfg, worker, resyncDone)

	return r.Status(), nil
}

func (r *Runner) supervise(
	ctx context.Context,
	done chan struct{},
	cfg ConsumerConfig,
	initialWorker Worker,
	resyncDone *atomic.Bool,
) {
	defer close(done)

	initialBackoff := r.reconnectInitial
	if initialBackoff <= 0 {
		initialBackoff = defaultReconnectInitial
	}

	backoff := initialBackoff

	maxBackoff := r.reconnectMax
	if maxBackoff <= 0 {
		maxBackoff = defaultReconnectMax
	}

	maxStalled := r.maxStalledAttempts
	if maxStalled <= 0 {
		maxStalled = maxAttemptsWithoutProgress
	}

	healthyRun := healthyRunBackoffMultiple * maxBackoff

	worker := initialWorker
	attempt := 0
	stalled := 0

	for {
		if ctx.Err() != nil {
			return
		}

		if attempt > 0 {
			// a force_resync is repeated until a start has recorded it on the target; from then on
			// the pending-copy mark (or the recreated slot) carries it.
			nextCfg := cfg
			nextCfg.ForceResync = cfg.ForceResync && !resyncDone.Load()

			nextWorker, err := r.workerFactory(nextCfg, r.tracker)
			if err != nil {
				r.fail(fmt.Errorf("create CDC consumer for retry: %w", err))

				return
			}

			r.mu.Lock()
			r.worker = nextWorker
			r.mu.Unlock()

			worker = nextWorker
		}

		attempt++

		err := worker.Prepare(ctx)
		if err != nil {
			if cons, ok := worker.(*Consumer); ok {
				cons.setLastError(err)
			}
		}

		// Prepare leaves the worker at its resume point; a completed initial copy, what Run commits
		// past that point, or a Run that streamed long enough counts as progress.
		fromLSN := appliedLSNOf(worker)

		var ranFor time.Duration

		if err == nil {
			runStarted := time.Now()
			err = worker.Run(ctx)
			ranFor = time.Since(runStarted)
		}

		// a held consumer keeps checking the replica identity of the published tables until the next
		// Start or a Stop cancels ctx.
		if errors.Is(err, ErrSnapshotPromotionHeld) && ctx.Err() == nil {
			r.mu.Lock()
			if r.done == done && !r.stopped {
				r.endedOnHold = true
			}
			r.mu.Unlock()

			if cons, ok := worker.(*Consumer); ok {
				go cons.watchReplicaIdentityWhileHeld(ctx)
			}

			return
		}

		if err == nil ||
			ctx.Err() != nil ||
			errors.Is(err, context.Canceled) ||
			errors.Is(err, ErrSlotLostResyncRequired) {
			return
		}

		if isPermanentError(err) {
			r.fail(err)

			return
		}

		// the backoff restarts only after progress, so attempts that fail right after a successful
		// Prepare still back off and the retry limit spans the minutes described at the constant.
		stalled++
		if madeProgress(worker, fromLSN) || ranFor >= healthyRun {
			stalled = 0
			backoff = initialBackoff
		}

		if stalled >= maxStalled {
			r.fail(fmt.Errorf("%d consecutive attempts applied nothing; last error: %w", stalled, err))

			return
		}

		if sleepErr := sleepWithContext(ctx, backoff); sleepErr != nil {
			return
		}

		backoff *= reconnectBackoffFactor
		if backoff > maxBackoff {
			backoff = maxBackoff
		}
	}
}

// ErrNoConsumer is returned by Runner.Stop when a teardown is requested and there is no consumer to
// perform it: this process has started none.
var ErrNoConsumer = errors.New("no CDC consumer has been started by this engine process")

// Stop cancels the running Consumer (including any in-flight Prepare/initial copy), waits for
// goroutine exit until ctx expires, and optionally tears down slot/publication/triggers.
func (r *Runner) Stop(ctx context.Context, opts TeardownOptions) (models.CDCStatus, error) {
	r.mu.Lock()
	done := r.done
	worker := r.worker

	if worker == nil && opts.requested() {
		r.mu.Unlock()

		return r.Status(), ErrNoConsumer
	}

	r.cancelRunLocked()
	r.notice = ""
	r.mu.Unlock()

	if done != nil {
		select {
		case <-done:
			r.mu.Lock()
			if r.done == done {
				r.done = nil
			}
			r.mu.Unlock()
		case <-ctx.Done():
			return r.Status(), ctx.Err()
		}
	}

	// supervision is over: an explicit stop ends a failed run too, and the state reads stopped.
	r.mu.Lock()
	r.failure = ""
	r.stopped = done != nil || worker != nil
	r.endedOnHold = false
	r.mu.Unlock()

	if worker != nil {
		if err := worker.Teardown(ctx, opts); err != nil {
			return r.Status(), err
		}
	}

	return r.Status(), nil
}

// HoldLoaded reports whether a consumer of this process has loaded the masking state of its target,
// so that Status reports the snapshot promotion hold the target records.
func (r *Runner) HoldLoaded() bool {
	return r.tracker.HasPipeline()
}

// CopyPending reports whether an initial copy is pending or in progress on the target.
func (r *Runner) CopyPending() bool {
	return r.tracker.CopyPending()
}

// PolicySHAMismatched reports whether the target holds rows from a previous masking policy SHA.
func (r *Runner) PolicySHAMismatched() bool {
	return r.tracker.PolicySHAMismatched()
}

// RecordAlert appends an operational alert once to the underlying status tracker.
func (r *Runner) RecordAlert(alert string) {
	r.tracker.RecordAlert(alert)
}

// EndedOnHold reports whether supervision last exited specifically due to ErrSnapshotPromotionHeld
// and has not been explicitly stopped since.
func (r *Runner) EndedOnHold() bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	return r.endedOnHold && !r.stopped
}

// ResumeConfig returns a copy of the last started ConsumerConfig prepared for resuming from a hold
// (with ForceResync=false and StartLSN="") if the runner ended on ErrSnapshotPromotionHeld.
func (r *Runner) ResumeConfig() (ConsumerConfig, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if !r.endedOnHold || r.stopped || r.lastCfg == nil {
		return ConsumerConfig{}, false
	}

	cp := *r.lastCfg
	cp.ForceResync = false
	cp.StartLSN = ""

	return cp, true
}

// Active reports whether a started pipeline is still supervised: not yet ended by Stop, a permanent
// error or the retry limit.
func (r *Runner) Active() bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	return r.supervisingLocked()
}

// ReportNotStarted records why a pipeline expected to run was not started; until the next Start
// or Stop the status reports state "stopped" with notice as its last error.
func (r *Runner) ReportNotStarted(notice string) {
	r.mu.Lock()
	r.notice = notice
	r.mu.Unlock()
}

// trackResync makes cfg report into done when its force_resync has been recorded on the target,
// still calling the hook the caller set.
func trackResync(cfg ConsumerConfig, done *atomic.Bool) ConsumerConfig {
	callerHook := cfg.OnResyncRecorded
	cfg.OnResyncRecorded = func() {
		done.Store(true)

		if callerHook != nil {
			callerHook()
		}
	}

	return cfg
}

// fail ends supervision in the terminal failed state with err as the reported last error.
func (r *Runner) fail(err error) {
	r.mu.Lock()
	r.failure = err.Error()
	worker := r.worker
	r.mu.Unlock()

	if cons, ok := worker.(*Consumer); ok {
		cons.setLastError(err)
	}
}

// HoldYAMLDiffs returns the GitOps YAML diff snippets for all currently held columns.
func (r *Runner) HoldYAMLDiffs() []string {
	return r.tracker.HoldYAMLDiffs()
}

// ApproveColumn explicitly approves a held column for pass-through and persists the updated state.
// It returns ErrConsumerNotPrepared only while supervision runs: a consumer that is no longer
// supervised never loads the masking state of its target.
func (r *Runner) ApproveColumn(ctx context.Context, table, column string) (models.CDCStatus, error) {
	return r.ApproveColumnWithOptions(ctx, table, column, ApproveColumnOptions{AllowUnmasked: true}, false)
}

// ApproveColumnWithOptions approves a held column with an explicit masking rule or explicit
// unmasked pass-through, persists the updated state, and when resume is true automatically
// restarts supervision if approving released the hold on a stopped/held runner.
func (r *Runner) ApproveColumnWithOptions(
	ctx context.Context,
	table, column string,
	opts ApproveColumnOptions,
	resume bool,
) (models.CDCStatus, error) {
	r.mu.Lock()
	worker := r.worker
	supervising := r.supervisingLocked()
	canResumeFromHold := r.endedOnHold && !r.stopped

	var resumeCfg *ConsumerConfig

	if r.lastCfg != nil {
		cp := *r.lastCfg
		resumeCfg = &cp
	}

	r.mu.Unlock()

	if worker == nil {
		return models.CDCStatus{}, fmt.Errorf("no CDC consumer has been started")
	}

	var err error
	if approver, ok := worker.(columnRuleApprover); ok {
		err = approver.ApproveColumnWithOptions(ctx, table, column, opts)
	} else {
		err = worker.ApproveColumn(ctx, table, column)
	}

	if errors.Is(err, ErrConsumerNotPrepared) && !supervising {
		err = errors.New("no active CDC pipeline to approve column on")
	}

	if err != nil {
		return r.Status(), err
	}

	st := r.Status()
	if resume && canResumeFromHold && !st.HeldPromotion && !r.Active() && resumeCfg != nil {
		resumeCfg.ForceResync = false
		resumeCfg.StartLSN = ""

		resumed, startErr := r.Start(*resumeCfg)
		if startErr == nil {
			return resumed, nil
		}

		if !errors.Is(startErr, ErrConsumerAlreadyRunning) {
			return st, fmt.Errorf("column approved, but automatic CDC resume failed: %w", startErr)
		}
	}

	return st, nil
}

// Status returns live CDC status from the active Consumer if present, otherwise from StatusTracker.
// After supervision ended on a permanent error or on the retry limit, the state is "failed" with
// that error until the next Start or Stop; after a Stop it is "stopped". While supervision runs, a
// worker that reports "stopped" has not prepared yet or is between attempts, and reads "starting".
func (r *Runner) Status() models.CDCStatus {
	r.mu.Lock()
	worker := r.worker
	failure := r.failure
	notice := r.notice
	stopped := r.stopped
	supervising := r.supervisingLocked()
	r.mu.Unlock()

	statusOf := r.tracker.Status
	if worker != nil {
		statusOf = worker.Status
	}

	st := statusOf()

	switch {
	case failure != "":
		st.State = cdcStateFailed
		st.Running = false
		st.LastError = failure
	case notice != "":
		st.State = cdcStateStopped
		st.Running = false
		st.LastError = notice
	case stopped:
		st.State = cdcStateStopped
		st.Running = false
	case supervising && st.State == cdcStateStopped:
		st.State = cdcStateStarting
	}

	return st
}

// cancelRunLocked cancels the context of the last Start, once: it bounds the supervisor and what
// outlives it, such as the replica identity check of a held consumer. r.mu is held.
func (r *Runner) cancelRunLocked() {
	if r.cancel == nil {
		return
	}

	r.cancel()
	r.cancel = nil
}

// supervisingLocked reports whether the supervisor of the last Start is still running. r.mu is held.
func (r *Runner) supervisingLocked() bool {
	if r.done == nil {
		return false
	}

	select {
	case <-r.done:
		return false
	default:
		return true
	}
}
