/*
2026 © Postgres.ai
*/

package logicalcdc

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pglogrepl"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"gitlab.com/postgres-ai/database-lab/v3/internal/masking"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const (
	defaultSlotName            = "dblab_cdc_slot"
	defaultPublicationName     = "dblab_cdc_pub"
	defaultSlotPollInterval    = 5 * time.Second
	defaultCatalogPollInterval = 15 * time.Second
	defaultStandbyInterval     = 10 * time.Second
	defaultReceiveTimeout      = 1 * time.Second
	pgoutputPluginName         = "pgoutput"
	pgDuplicateObjectSQLSTATE  = "42710"
	pgVersionPartitionRoot     = 130000
	pgVersionLogicalMessages   = 140000

	cdcStateStreaming   = "streaming"
	cdcStateStopped     = "stopped"
	cdcStateHeld        = "held"
	cdcStateWarning     = "warning"
	cdcStateCritical    = "critical"
	cdcStateInitialCopy = "initial_copy"
	cdcStateStarting    = "starting"
	cdcStateError       = "error"
	cdcStateFailed      = "failed"
)

// ErrSlotLostResyncRequired is returned when a saved checkpoint exists on target but the
// corresponding source replication slot is missing, preventing a silent WAL gap.
var ErrSlotLostResyncRequired = errors.New(
	"replication slot is missing while target checkpoint exists; explicit resync (force_resync) required",
)

// ErrSlotMissing is returned when the replication slot does not exist and the consumer is not
// allowed to create it; retrying cannot fix it.
var ErrSlotMissing = errors.New("replication slot does not exist and create_slot is false")

// ErrInvalidConfig marks a consumer configuration value that cannot be used; retrying cannot fix it.
var ErrInvalidConfig = errors.New("invalid CDC configuration")

// ErrCopyNeedsNewSlot is returned when an initial copy is required (requested, or pending from a
// start that did not commit it) but create_slot is false: only a newly created slot exports the
// snapshot a copy must read, so retrying cannot fix it.
var ErrCopyNeedsNewSlot = errors.New(
	"an initial copy needs a newly created replication slot to export its snapshot; start with create_slot",
)

// ErrNoRowIdentity is returned when the key the source sends for an UPDATE or DELETE cannot find
// one row on the target; retrying cannot fix it.
var ErrNoRowIdentity = errors.New("replica identity cannot identify the target row")

// ErrKeyCollision is returned when a masked row cannot be written because the target already has a
// row with the same unique value; retrying cannot fix it.
var ErrKeyCollision = errors.New("a masked row collides with a row on the target")

// ErrSubsettingNotSupported is returned when a row-filtering subsetting mode is requested
// with continuous logical CDC.
var ErrSubsettingNotSupported = errors.New(
	"subsetting modes time_window and tenant_sample are not supported with continuous CDC; use mode none",
)

// ErrConsumerAlreadyRunning is returned by Runner.Start when a consumer is already active.
var ErrConsumerAlreadyRunning = errors.New("logical CDC consumer is already running")

// ErrConsumerNotPrepared is returned by ApproveColumn before the consumer has loaded the masking state
// of its target; the same request succeeds once a start that is still preparing has loaded it.
var ErrConsumerNotPrepared = errors.New("CDC is starting and has not loaded the masking state of the target yet")

// TeardownOptions controls optional cleanup actions performed when stopping CDC.
type TeardownOptions struct {
	DropSlot            bool
	DropPublication     bool
	UninstallDDLTrigger bool
}

func (o TeardownOptions) requested() bool {
	return o.DropSlot || o.DropPublication || o.UninstallDDLTrigger
}

// ConsumerConfig configures a production PostgreSQL pgoutput logical replication consumer
// and masked target applier.
type ConsumerConfig struct {
	SourceDSN              string
	TargetDSN              string
	SourcePasswordEnv      string
	TargetPasswordEnv      string
	SourceSSLPasswordEnv   string
	TargetSSLPasswordEnv   string
	SlotName               string
	PublicationName        string
	CreatePublication      bool
	CreateSlot             bool
	TemporarySlot          bool
	ForceResync            bool
	InstallDDLEventTrigger bool
	RunInitialCopy         bool
	StartLSN               string
	SlotPollInterval       time.Duration
	CatalogPollInterval    time.Duration
	StandbyStatusInterval  time.Duration
	DDLCaptureMode         string
	MaskingConfig          *models.MaskingConfig
	MaskingSalt            string
	GuardConfig            SlotGuardConfig
	LockRetryConfig        LockTimeoutRetryConfig

	// OnResyncRecorded is called once a force_resync start has recorded the resync on the target:
	// the pending-copy mark is committed, or the slot was recreated for a resync without a copy.
	// Until then the request has to survive retries and engine restarts.
	OnResyncRecorded func()
}

func (c ConsumerConfig) withDefaults() ConsumerConfig {
	if strings.TrimSpace(c.SlotName) == "" {
		c.SlotName = defaultSlotName
	}

	if strings.TrimSpace(c.PublicationName) == "" {
		c.PublicationName = defaultPublicationName
	}

	if c.SlotPollInterval <= 0 {
		c.SlotPollInterval = defaultSlotPollInterval
	}

	if c.CatalogPollInterval <= 0 {
		c.CatalogPollInterval = defaultCatalogPollInterval
	}

	if c.StandbyStatusInterval <= 0 {
		c.StandbyStatusInterval = defaultStandbyInterval
	}

	if strings.TrimSpace(c.GuardConfig.SlotName) == "" {
		c.GuardConfig.SlotName = c.SlotName
	}

	if strings.TrimSpace(c.DDLCaptureMode) == "" {
		c.DDLCaptureMode = DDLCaptureModeEventTrigger
	}

	return c
}

// Validate checks ConsumerConfig before connecting to source or target PostgreSQL.
func (c ConsumerConfig) Validate() error {
	if strings.TrimSpace(c.SourceDSN) == "" {
		return fmt.Errorf("source_dsn is required")
	}

	if strings.TrimSpace(c.TargetDSN) == "" {
		return fmt.Errorf("target_dsn is required")
	}

	if err := validatePasswordEnvNames(c); err != nil {
		return err
	}

	if c.MaskingConfig == nil {
		return fmt.Errorf("masking_config is required")
	}

	if c.MaskingConfig.Subsetting != nil {
		mode := strings.TrimSpace(c.MaskingConfig.Subsetting.Mode)
		if mode != "" && mode != models.SubsettingModeNone {
			return fmt.Errorf("%w (got %q)", ErrSubsettingNotSupported, mode)
		}
	}

	return nil
}

// targetExecutor abstracts SQL execution on the target database so stream application can be
// tested deterministically with fakes in unit tests as well as against real PostgreSQL.
type targetExecutor interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// Consumer streams PostgreSQL logical replication WAL (pgoutput) from a source database,
// transforms every initial-copy and CDC row through Pipeline, reports SlotGuard lag, stops on
// slot loss, enforces C6 drift policy, and applies masked changes transactionally to the target.
type Consumer struct {
	cfg      ConsumerConfig
	tracker  *StatusTracker
	pipeline *Pipeline
	engine   *masking.Engine
	guard    *SlotGuard

	sourceConnCfg *pgx.ConnConfig
	targetConnCfg *pgx.ConnConfig

	sourceCtrlMu    sync.Mutex
	sourceCtrlConn  *pgx.Conn
	replConn        *pgconn.PgConn
	targetConn      *pgx.Conn
	targetOverride  targetExecutor
	sourceVerNum    int
	schemaRefreshCh chan struct{}

	relations    map[uint32]*relationInfo
	tableMetas   map[string]tableMeta
	schemaByQN   map[string]models.TableSchema
	schemaExtras *SchemaExtras
	txEventCnt   int64
	txDivergence map[string]tableDivergence
	// announced is the relation of a RelationMessage no row change has followed yet.
	announced uint32
	// txRenames are the renames applied in the open transaction of the stream.
	txRenames [][]tableRename
	// hasChildren is set with schemaByQN when one of its tables is a classic inheritance child.
	hasChildren bool

	// truncateBeforeCopy is set by resolveStartPoint and read by runInitialCopy, both in Prepare.
	truncateBeforeCopy bool
	// copyPendingAtStart records whether copy_pending already existed before resolveStartPoint ran.
	copyPendingAtStart bool
	// slotUnrecorded is set when decideStart refuses a start and read by Teardown.
	slotUnrecorded bool

	mu                   sync.RWMutex
	phase                string
	running              bool
	ddlCaptureMode       string
	appliedLSN           pglogrepl.LSN
	flushedLSN           pglogrepl.LSN
	initialCopyCompleted bool
	initialRowsApplied   int64
	eventsApplied        int64
	divergence           map[string]tableDivergence
	ddlEventsSeen        int64
	lastEventAt          *time.Time
	lastError            string
	unidentifiedTables   []string
}

// NewConsumer constructs a Consumer backed by tracker.
func NewConsumer(cfg ConsumerConfig, tracker *StatusTracker) (*Consumer, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	c := cfg.withDefaults()

	engine, err := buildMaskingEngine(c.MaskingConfig, c.MaskingSalt)
	if err != nil {
		return nil, err
	}

	sourceConnCfg, err := resolveConnConfig(connSideSource, c.SourceDSN, connRefs{
		passwordEnv: c.SourcePasswordEnv, sslPasswordEnv: c.SourceSSLPasswordEnv,
	})
	if err != nil {
		return nil, err
	}

	targetConnCfg, err := resolveConnConfig(connSideTarget, c.TargetDSN, connRefs{
		passwordEnv: c.TargetPasswordEnv, sslPasswordEnv: c.TargetSSLPasswordEnv,
	})
	if err != nil {
		return nil, err
	}

	if tracker == nil {
		tracker = NewStatusTracker(c.GuardConfig, c.DDLCaptureMode)
	}

	if tracker != nil {
		tracker.ConfigureGuard(c.GuardConfig)
	}

	return &Consumer{
		cfg:             c,
		tracker:         tracker,
		engine:          engine,
		guard:           tracker.Guard(),
		sourceConnCfg:   sourceConnCfg,
		targetConnCfg:   targetConnCfg,
		txDivergence:    make(map[string]tableDivergence),
		divergence:      make(map[string]tableDivergence),
		schemaRefreshCh: make(chan struct{}, 1),
		relations:       make(map[uint32]*relationInfo),
		tableMetas:      make(map[string]tableMeta),
		schemaByQN:      make(map[string]models.TableSchema),
		phase:           "stopped",
		ddlCaptureMode:  c.DDLCaptureMode,
	}, nil
}

// Pipeline returns the masking Pipeline initialized by Prepare.
func (c *Consumer) Pipeline() *Pipeline {
	return c.pipeline
}

// Prepare connects to source and target PostgreSQL, ensures _dblab_cdc state tables, restores
// any persisted dynamic masking rules and fail_closed holds, configures publication/slot/DDL
// capture, and optionally executes the consistent FK-ordered masked initial copy. A start the slot
// record or the publication refuses returns before the target follows what the source renamed and
// before the restored state is saved; a held start still does both.
func (c *Consumer) Prepare(ctx context.Context) error {
	c.setPhase("initial_copy")

	var (
		err           error
		createdSlot   bool
		cleanupOnFail = true
	)

	defer func() {
		if !cleanupOnFail {
			return
		}

		c.setPhase("error")

		if createdSlot && c.replConn != nil {
			_ = pglogrepl.DropReplicationSlot(
				context.Background(),
				c.replConn,
				c.cfg.SlotName,
				pglogrepl.DropReplicationSlotOptions{Wait: false},
			)
		}

		c.closeConnections(context.Background())
	}()

	c.sourceCtrlConn, err = pgx.ConnectConfig(ctx, c.sourceConnCfg.Copy())
	if err != nil {
		return c.connectError(connSideSource, "source control DB", err)
	}

	c.sourceVerNum = queryServerVersionNum(ctx, c.sourceCtrlConn)

	c.targetConn, err = pgx.ConnectConfig(ctx, c.targetConnCfg.Copy())
	if err != nil {
		return c.connectError(connSideTarget, "target DB", err)
	}

	c.replConn, err = pgconn.ConnectConfig(ctx, replicationConfig(c.sourceConnCfg))
	if err != nil {
		return c.connectError(connSideSource, "source replication stream", err)
	}

	if err := ensureTargetStateTables(ctx, c.targetConn); err != nil {
		return err
	}

	// A held start skips readSlotRecord. Load the copy marker before attaching any new
	// masking state, so the server never replaces a recorded hold with a false live hold.
	copyPending, _, err := loadCopyPending(ctx, c.targetConn, c.cfg.SlotName)
	if err != nil {
		return err
	}

	c.tracker.SetCopyPending(copyPending)

	schema, extras, err := IntrospectSchemaWithExtras(ctx, c.sourceCtrlConn)
	if err != nil {
		return fmt.Errorf("introspect source schema: %w", err)
	}

	c.indexSchemaWithExtras(schema, extras)

	sourceID, err := c.sourceIdentity(ctx)
	if err != nil {
		return err
	}

	effectiveDDLMode := c.configureDDLCapture(ctx)

	c.mu.Lock()
	c.ddlCaptureMode = effectiveDDLMode
	c.mu.Unlock()

	pipe, err := NewPipeline(c.cfg.MaskingConfig, c.engine, schema, c.guard, effectiveDDLMode)
	if err != nil {
		return fmt.Errorf("create masking pipeline: %w", err)
	}

	pipe.sourceID = sourceID
	pipe.SetKnownExtras(extras)

	// refused before the state, the publication and the slot are touched.
	if err := c.checkHierarchy(ctx); err != nil {
		return err
	}

	// the masking state belongs to the target, not to the slot: force_resync and a new slot name
	// reset only the replication position, so the state is restored whenever the target has one.
	savedState, hasSavedState, err := loadMaskingState(ctx, c.targetConn)
	if err != nil {
		return err
	}

	restored, err := restoreTargetState(pipe, savedState, hasSavedState, schema)
	if err != nil {
		return err
	}

	// a start the slot record or the publication refuses leaves the target as it was: nothing on it
	// is renamed and the restored masking state is not saved.
	if err := c.checkStartRefusal(ctx, pipe); err != nil {
		return err
	}

	if c.cfg.CreatePublication {
		if err := c.ensurePublication(ctx); err != nil {
			return err
		}
	}

	c.checkReplicaIdentity(ctx, c.sourceCtrlConn)

	if err := c.persistRestoredState(ctx, pipe, restored); err != nil {
		return err
	}

	divergence, err := loadDivergence(ctx, c.targetConn)
	if err != nil {
		return err
	}

	c.mu.Lock()
	c.divergence = divergence
	c.mu.Unlock()

	// the pipeline is the consumer's only once the target follows it: ApproveColumn saves its state.
	c.attachPipeline(pipe)

	startLSN, snapshotName, slotCreated, runCopy, err := c.resolveStartPoint(ctx)
	if errors.Is(err, ErrSnapshotPromotionHeld) {
		c.holdAtStart(ctx)

		cleanupOnFail = false

		return nil
	}

	if err != nil {
		return err
	}

	createdSlot = slotCreated

	if runCopy {
		if err := c.runInitialCopy(ctx, snapshotName, startLSN); err != nil {
			// a row held by fail_closed stops the copy as it stops the stream; the hold outlives it.
			if errors.Is(err, ErrSnapshotPromotionHeld) {
				c.persistHoldState(ctx)
			}

			return err
		}

		_ = c.pollSlotLagOnce(ctx)
		cleanupOnFail = false

		return nil
	}

	// without a copy, add the tables and columns the target lacks (offline DDL, or DDL held earlier
	// and approved since) before WAL replay; differences that are not additive are only reported.
	if hasSavedState {
		targetSchema, tgtErr := IntrospectSchema(ctx, c.targetConn)
		if tgtErr != nil {
			return fmt.Errorf("introspect target schema for resume reconciliation: %w", tgtErr)
		}

		if _, syncErr := c.reconcileTargetSchema(ctx, nil, targetSchema, schema); syncErr != nil {
			if errors.Is(syncErr, ErrSnapshotPromotionHeld) {
				c.persistHoldState(ctx)

				c.mu.Lock()
				c.appliedLSN = startLSN
				c.flushedLSN = startLSN
				c.mu.Unlock()

				if err := c.recordNewSlot(ctx, createdSlot, startLSN); err != nil {
					return err
				}

				_ = c.pollSlotLagOnce(ctx)
				cleanupOnFail = false

				return nil
			}

			return syncErr
		}
	}

	if !hasSavedState || c.cfg.ForceResync {
		if err := saveMaskingState(ctx, c.targetConn, pipe.ExportState()); err != nil {
			return err
		}
	}

	if startLSN > 0 {
		c.mu.Lock()
		c.appliedLSN = startLSN
		c.flushedLSN = startLSN
		c.mu.Unlock()
	}

	if err := c.recordNewSlot(ctx, createdSlot, startLSN); err != nil {
		return err
	}

	_ = c.pollSlotLagOnce(ctx)
	cleanupOnFail = false

	return nil
}

// Run streams logical WAL changes until ctx is cancelled, a fail_closed hold triggers,
// a replication slot is lost, or a fatal error occurs.
func (c *Consumer) Run(ctx context.Context) error {
	defer c.closeConnections(context.Background())

	if c.pipeline != nil && c.pipeline.IsHeld() {
		c.setPhase("held")

		return ErrSnapshotPromotionHeld
	}

	// an invalidated slot fails start_replication itself, so the loss seen by the last poll of
	// Prepare is acted on before the stream starts, not only inside streamLoop.
	if lost, reason := c.guard.SlotLost(); lost {
		c.setPhase(cdcStateCritical)

		err := fmt.Errorf("%w: %s", ErrSlotLostResyncRequired, reason)
		c.setLastError(err)

		return err
	}

	c.mu.Lock()
	c.running = true
	c.phase = cdcStateStreaming
	startLSN := c.appliedLSN
	c.mu.Unlock()

	defer func() {
		c.mu.Lock()
		c.running = false

		if c.phase == cdcStateStreaming {
			c.phase = cdcStateStopped
		}

		c.mu.Unlock()
	}()

	if err := c.startReplicationStream(ctx, startLSN); err != nil {
		c.setLastError(err)

		return err
	}

	pollCtx, cancelPolls := context.WithCancel(ctx)
	defer cancelPolls()

	var wg sync.WaitGroup

	wg.Add(1)

	go func() {
		defer wg.Done()
		c.runSlotPoller(pollCtx)
	}()

	wg.Add(1)

	go func() {
		defer wg.Done()
		c.runCatalogPoller(pollCtx)
	}()

	streamErr := c.streamLoop(ctx)

	cancelPolls()
	wg.Wait()

	if streamErr != nil && !errors.Is(streamErr, context.Canceled) {
		c.setLastError(streamErr)

		return streamErr
	}

	return nil
}

// ApproveColumn marks a held column approved for pass-through in the pipeline and persists the
// updated state into _dblab_cdc.masking_state on the target database. Before Prepare has loaded
// the masking state of the target it returns ErrConsumerNotPrepared.
func (c *Consumer) ApproveColumn(ctx context.Context, table, column string) error {
	return c.ApproveColumnWithOptions(ctx, table, column, ApproveColumnOptions{AllowUnmasked: true})
}

// ApproveColumnWithOptions approves a held column either with an explicit masking rule or with
// explicit unmasked pass-through, and persists the updated state into _dblab_cdc.masking_state.
func (c *Consumer) ApproveColumnWithOptions(
	ctx context.Context,
	table, column string,
	opts ApproveColumnOptions,
) error {
	c.mu.RLock()
	pipe := c.pipeline
	c.mu.RUnlock()

	if pipe == nil {
		return fmt.Errorf("approve column %s of %s: %w", column, table, ErrConsumerNotPrepared)
	}

	if err := pipe.ApproveColumnWithOptions(table, column, opts); err != nil {
		return err
	}

	if !pipe.IsHeld() {
		c.mu.Lock()
		if c.phase == cdcStateHeld {
			c.phase = cdcStateStopped
		}

		c.lastError = ""
		c.mu.Unlock()
	}

	conn, err := pgx.ConnectConfig(ctx, c.targetConnCfg.Copy())
	if err != nil {
		return fmt.Errorf("connect target DB to persist approval: %w", err)
	}

	defer func() { _ = conn.Close(context.Background()) }()

	if err := ensureTargetStateTables(ctx, conn); err != nil {
		return err
	}

	return saveMaskingState(ctx, conn, pipe.ExportState())
}

// attachPipeline makes pipe the pipeline of the consumer and the one the tracker reports. Status and
// ApproveColumn read the pipeline under c.mu, as they run while Prepare does.
func (c *Consumer) attachPipeline(pipe *Pipeline) {
	c.mu.Lock()
	c.pipeline = pipe
	c.mu.Unlock()

	c.tracker.AttachPipeline(pipe)
}

// holdAtStart reports a fail_closed hold restored from the masking state without touching the
// replication slot. The applied LSN shown is the saved checkpoint of the slot, when there is one.
// The slot is not polled: a held pipeline does not stream, so a missing slot is not a lost one.
func (c *Consumer) holdAtStart(ctx context.Context) {
	// display only: a checkpoint that cannot be read leaves applied_lsn empty.
	lsn, _, _ := loadCheckpoint(ctx, c.targetConn, c.cfg.SlotName)

	c.mu.Lock()
	c.appliedLSN = lsn
	c.flushedLSN = lsn
	c.phase = cdcStateHeld
	c.mu.Unlock()
}

// restoredState is what restoring the masking state of the target changed.
type restoredState struct {
	// changed reports a state that differs from the stored one and must be persisted: entries were
	// forgotten or renewed, a hold was released, identities were recorded for the first time, or a
	// dynamic rule gave way to a configured one.
	changed bool
	// renames are what the source renamed while CDC was down; the target has to follow them in the
	// transaction that persists the state.
	renames appliedRenames
}

// restoreTargetState restores the target's masking state into pipe whenever the target has one,
// whatever force_resync or slot_name the start uses: those reset only the replication position.
// The state then follows what the source renamed (Pipeline.applyRenames) and is reconciled with the
// live source schema (Pipeline.ReconcileWithSource).
func restoreTargetState(
	pipe *Pipeline,
	saved PipelineStateSnapshot,
	hasSaved bool,
	live *models.DatabaseSchema,
) (restoredState, error) {
	if !hasSaved {
		return restoredState{}, nil
	}

	pipe.RestoreState(saved)

	renames, err := pipe.applyRenames(live)
	if err != nil {
		return restoredState{}, err
	}

	changed := pipe.ReconcileWithSource(live)
	current := pipe.ExportState()

	changed = changed || saved.HeldPromotion != current.HeldPromotion || !sameIdentities(saved.Identities, current.Identities) ||
		!sameDynamicColumns(saved.DynamicRules, current.DynamicRules)

	return restoredState{changed: changed, renames: renames}, nil
}

func sameDynamicColumns(a, b map[string]map[string]models.MaskingRule) bool {
	return maps.EqualFunc(a, b, func(x, y map[string]models.MaskingRule) bool {
		return maps.EqualFunc(x, y, func(models.MaskingRule, models.MaskingRule) bool { return true })
	})
}

func sameIdentities(a, b map[string]TableIdentity) bool {
	return maps.EqualFunc(a, b, func(x, y TableIdentity) bool {
		return x.OID == y.OID && maps.Equal(x.Columns, y.Columns) && slices.Equal(x.Parents, y.Parents)
	})
}

// Teardown optionally drops the replication slot, drops the publication, and uninstalls
// the pure-SQL DDL event triggers on the source database. It tears down nothing when asked to drop
// a slot the start refused because the target has no record of it.
func (c *Consumer) Teardown(ctx context.Context, opts TeardownOptions) error {
	if opts.DropSlot && c.slotUnrecorded {
		return fmt.Errorf("nothing is torn down, slot %q is not dropped: %w; drop it on the source if it is yours, "+
			"and stop again without drop_slot", c.cfg.SlotName, ErrSlotNotRecorded)
	}

	return teardownSource(ctx, c.sourceConnCfg, c.cfg.SlotName, c.cfg.PublicationName, opts)
}

// TeardownSource performs a requested teardown on the source without a consumer, for a pipeline an
// earlier engine process started. Only the source connection, slot and publication of cfg are used.
func TeardownSource(ctx context.Context, cfg ConsumerConfig, opts TeardownOptions) error {
	if strings.TrimSpace(cfg.SourceDSN) == "" {
		return fmt.Errorf("%w: source_dsn is required", ErrInvalidConfig)
	}

	if err := validatePasswordEnvNames(cfg); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidConfig, err)
	}

	c := cfg.withDefaults()

	connCfg, err := resolveConnConfig(connSideSource, c.SourceDSN, connRefs{
		passwordEnv: c.SourcePasswordEnv, sslPasswordEnv: c.SourceSSLPasswordEnv,
	})
	if err != nil {
		return err
	}

	return teardownSource(ctx, connCfg, c.SlotName, c.PublicationName, opts)
}

// teardownSource removes from the source what opts names; what is already gone counts as removed.
func teardownSource(ctx context.Context, connCfg *pgx.ConnConfig, slot, publication string, opts TeardownOptions) error {
	var errs []string

	if opts.DropSlot {
		rConn, err := pgconn.ConnectConfig(ctx, replicationConfig(connCfg))
		if err != nil {
			errs = append(errs, fmt.Sprintf("connect replication for slot drop: %v", err))
		}

		if err == nil {
			dropErr := pglogrepl.DropReplicationSlot(ctx, rConn, slot, pglogrepl.DropReplicationSlotOptions{Wait: false})
			if dropErr != nil && !isUndefinedObject(dropErr) {
				errs = append(errs, fmt.Sprintf("drop slot %q: %v", slot, dropErr))
			}

			_ = rConn.Close(ctx)
		}
	}

	if opts.DropPublication || opts.UninstallDDLTrigger {
		sConn, err := pgx.ConnectConfig(ctx, connCfg.Copy())
		if err != nil {
			errs = append(errs, fmt.Sprintf("connect source for teardown: %v", err))
		}

		if err == nil {
			if opts.DropPublication {
				stmt := fmt.Sprintf("drop publication if exists %s", quoteIdent(publication))
				if _, execErr := sConn.Exec(ctx, stmt); execErr != nil {
					errs = append(errs, fmt.Sprintf("drop publication %q: %v", publication, execErr))
				}
			}

			if opts.UninstallDDLTrigger {
				if _, execErr := sConn.Exec(ctx, BuildDDLEventTriggerUninstallSQL()); execErr != nil {
					errs = append(errs, fmt.Sprintf("uninstall DDL event trigger: %v", execErr))
				}
			}

			_ = sConn.Close(ctx)
		}
	}

	if len(errs) > 0 {
		return fmt.Errorf("CDC teardown errors: %s", strings.Join(errs, "; "))
	}

	return nil
}

// Status returns the consolidated live CDC status including tracker, pipeline, and consumer metrics.
// A running consumer reports "warning" or "critical" while slot lag is above the matching threshold.
func (c *Consumer) Status() models.CDCStatus {
	st := c.tracker.Status()
	lagState := st.State

	c.mu.RLock()
	defer c.mu.RUnlock()

	st.Running = c.running
	st.SlotName = c.cfg.SlotName
	st.Publication = c.cfg.PublicationName
	st.DDLCaptureMode = c.ddlCaptureMode

	if c.appliedLSN > 0 {
		st.AppliedLSN = c.appliedLSN.String()
	}

	st.InitialCopyCompleted = c.initialCopyCompleted
	st.InitialRowsApplied = c.initialRowsApplied
	st.EventsApplied = c.eventsApplied
	st.DDLEventsSeen = c.ddlEventsSeen
	st.LastEventAt = c.lastEventAt
	st.LastError = c.lastError

	applyDivergence(&st, c.divergence)

	if len(c.unidentifiedTables) > 0 {
		st.Alerts = append(st.Alerts, replicaIdentityAlert(c.cfg.PublicationName, c.unidentifiedTables))
	}

	// until Prepare attaches the pipeline of this consumer, the tracker reports the one of an earlier
	// start: its hold keeps gating promotion but is not the state of this consumer, which is starting.
	prepared := c.pipeline != nil

	// a hold is what a held pipeline shows, even when its slot is missing: it does not stream.
	switch {
	case (prepared && st.HeldPromotion) || c.phase == cdcStateHeld:
		st.State = cdcStateHeld
		st.HeldPromotion = true
	case st.SlotLost || st.Paused:
		st.State = cdcStateCritical
	case !prepared && c.phase == cdcStateInitialCopy:
		st.State = cdcStateStarting
	case c.phase == cdcStateInitialCopy || c.phase == cdcStateStarting:
		st.State = c.phase
	case c.running && (lagState == cdcStateWarning || lagState == cdcStateCritical):
		st.State = lagState
	case c.running:
		st.State = cdcStateStreaming
	case c.lastError != "" || c.phase == cdcStateError:
		st.State = cdcStateError
	default:
		st.State = cdcStateStopped
	}

	return st
}

// persistRestoredState saves a restored masking state that changed. What the source renamed while
// CDC was down is renamed on the target in the same transaction.
func (c *Consumer) persistRestoredState(ctx context.Context, pipe *Pipeline, restored restoredState) error {
	if len(restored.renames.renames) > 0 {
		for _, warning := range restored.renames.warnings {
			c.recordWarning(warning)
		}

		return c.commitRenames(ctx, pipe, nil, restored.renames.renames)
	}

	if !restored.changed {
		return nil
	}

	return saveMaskingState(ctx, c.targetConn, pipe.ExportState())
}

// applyDivergence reports the persisted divergence of the target: rows_not_found is the total,
// every table with a count is pending a resync, and each gets an alert. The alerts are derived from
// that state on every call, so a reconnect or an engine restart cannot drop one that is still true.
func applyDivergence(st *models.CDCStatus, divergence map[string]tableDivergence) {
	if len(divergence) == 0 {
		return
	}

	tables := make([]string, 0, len(divergence))
	for table := range divergence {
		tables = append(tables, table)
	}

	sort.Strings(tables)

	pending := make(map[string]bool, len(st.PendingResyncTables)+len(tables))
	for _, table := range st.PendingResyncTables {
		pending[table] = true
	}

	for _, table := range tables {
		d := divergence[table]
		st.RowsNotFound += d.RowsNotFound
		st.Alerts = append(st.Alerts, divergenceAlerts(table, d)...)

		if !pending[table] {
			st.PendingResyncTables = append(st.PendingResyncTables, table)
			pending[table] = true
		}
	}

	sort.Strings(st.PendingResyncTables)
}

func divergenceAlerts(table string, d tableDivergence) []string {
	var alerts []string

	if d.RowsNotFound > 0 {
		alerts = append(alerts, fmt.Sprintf("%d update or delete change(s) on %s matched no row on the target and were "+
			"skipped; the table diverged from the source, resync it", d.RowsNotFound, table))
	}

	if d.SkippedChanges > 0 {
		alerts = append(alerts, fmt.Sprintf("%d change(s) written to source table %s before it was dropped and created "+
			"again were skipped; the target diverged from the source, resync the table", d.SkippedChanges, table))
	}

	return alerts
}

func (c *Consumer) setPhase(phase string) {
	c.mu.Lock()
	c.phase = phase
	c.mu.Unlock()
}

func (c *Consumer) setLastError(err error) {
	if err == nil {
		return
	}

	c.mu.Lock()
	c.lastError = err.Error()
	c.mu.Unlock()
}

func (c *Consumer) recordWarning(msg string) {
	c.tracker.mu.Lock()
	c.tracker.recordAlertOnceLocked(msg)
	c.tracker.mu.Unlock()
}

func (c *Consumer) indexSchema(schema *models.DatabaseSchema) {
	c.indexSchemaWithExtras(schema, nil)
}

func (c *Consumer) indexSchemaWithExtras(schema *models.DatabaseSchema, extras *SchemaExtras) {
	if schema == nil {
		return
	}

	metas := make(map[string]tableMeta, len(schema.Tables))
	byQN := make(map[string]models.TableSchema, len(schema.Tables))
	hasChildren := false

	for _, t := range schema.Tables {
		qn := t.QualifiedName()
		metas[qn] = buildTableMeta(t)
		byQN[qn] = t
		hasChildren = hasChildren || (!t.IsPartition && len(t.InheritsFrom) > 0)
	}

	// the index is the source schema as last read, so a table dropped since is no longer in it.
	c.mu.Lock()
	c.tableMetas = metas
	c.schemaByQN = byQN
	c.schemaExtras = extras
	c.hasChildren = hasChildren
	c.mu.Unlock()
}

func (c *Consumer) getSchemaExtras() *SchemaExtras {
	c.mu.RLock()
	defer c.mu.RUnlock()

	return c.schemaExtras
}

func (c *Consumer) columnDefault(qn, col string) string {
	return c.getSchemaExtras().ColumnDefault(qn, col)
}

func (c *Consumer) tableSecondaryIndexes(qn string) []SecondaryIndex {
	return c.getSchemaExtras().TableSecondaryIndexes(qn)
}

func (c *Consumer) foreignKeyDef(qn, conName string) string {
	return c.getSchemaExtras().ForeignKeyDef(qn, conName)
}

func (c *Consumer) getTableMeta(qn string) (tableMeta, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	m, ok := c.tableMetas[qn]

	return m, ok
}

func (c *Consumer) getTableSchema(qn string) (models.TableSchema, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	t, ok := c.schemaByQN[qn]

	return t, ok
}

func (c *Consumer) closeConnections(ctx context.Context) {
	if c.replConn != nil {
		_ = c.replConn.Close(ctx)
		c.replConn = nil
	}

	c.sourceCtrlMu.Lock()

	if c.sourceCtrlConn != nil {
		_ = c.sourceCtrlConn.Close(ctx)
		c.sourceCtrlConn = nil
	}

	c.sourceCtrlMu.Unlock()

	if c.targetConn != nil {
		_ = c.targetConn.Close(ctx)
		c.targetConn = nil
	}
}

func buildMaskingEngine(cfg *models.MaskingConfig, explicitSalt string) (*masking.Engine, error) {
	if strings.TrimSpace(explicitSalt) != "" {
		return masking.NewEngine(cfg, explicitSalt)
	}

	return masking.NewEngineFromEnv(cfg)
}
