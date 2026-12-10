/*
2026 © Postgres.ai
*/

package logicalcdc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pglogrepl"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"gitlab.com/postgres-ai/database-lab/v3/internal/masking"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

type startAction string

const (
	startActionResume            startAction = "resume"
	startActionCreateAndCopy     startAction = "create_and_copy"
	startActionCreateNoCopy      startAction = "create_no_copy"
	startActionRecreateCopy      startAction = "recreate_and_copy"
	startActionRecreateNoCopy    startAction = "recreate_no_copy"
	startActionUseExistingRaw    startAction = "use_existing_no_checkpoint"
	startActionFailSlotLost      startAction = "fail_slot_lost"
	startActionFailNoSlot        startAction = "fail_slot_missing"
	startActionFailCopyNeedsSlot startAction = "fail_copy_needs_new_slot"
	startActionFailStartLSN      startAction = "fail_start_lsn_with_pending_copy"
	startActionExplicitLSN       startAction = "explicit_start_lsn"
	startActionFailOtherSlot     startAction = "fail_target_follows_another_slot"
	startActionFailUnrecorded    startAction = "fail_slot_not_recorded"
)

// ErrTargetFollowsAnotherSlot is returned when the target wrote a checkpoint of another replication
// slot after anything it holds for this one: starting would copy over that data or skip the changes
// in between.
var ErrTargetFollowsAnotherSlot = errors.New(
	"the target was last written through another replication slot; explicit resync (force_resync) required",
)

// ErrSlotNotRecorded is returned instead of dropping or taking over a replication slot the target
// has no checkpoint and no pending copy for: it may belong to another consumer.
var ErrSlotNotRecorded = errors.New("the replication slot exists but this target has no record of it")

// ErrMaskingAlgorithmChanged is returned when the target holds rows masked by another version of the
// masking algorithm: rows masked now would not match them, so keys would collide or stop matching.
var ErrMaskingAlgorithmChanged = errors.New("the target was masked by another version of the masking algorithm")

// ErrTargetNotEmpty is returned when starting a fresh initial copy without force_resync (truncate=false)
// against target tables that already contain rows, preventing key collisions or silent keyless duplicates.
var ErrTargetNotEmpty = errors.New(
	"target tables already contain rows; empty them or start with force_resync=true and run_initial_copy=true",
)

// checkMaskingAlgorithm refuses a start into a target whose rows the masking algorithm version
// stored masked, when that is not this build's version and the start does not empty every copied
// table and copy it again (recopies). A state that records no version counts as another version.
func checkMaskingAlgorithm(stored int, recopies bool) error {
	if stored == masking.AlgorithmVersion || recopies {
		return nil
	}

	return fmt.Errorf("%w: the target records version %d and this engine masks with version %d; start once with "+
		"force_resync and run_initial_copy, without start_lsn, to copy every table again", ErrMaskingAlgorithmChanged,
		stored, masking.AlgorithmVersion)
}

// errStartLSNWithPendingCopy refuses start_lsn while a copy for the slot never committed: the copy
// has to be redone from a new snapshot, and a position chosen by hand would skip it.
var errStartLSNWithPendingCopy = fmt.Errorf(
	"%w: an initial copy for this slot never committed, so start_lsn cannot be used; start without it to copy again",
	ErrInvalidConfig,
)

// copies reports whether the action runs an initial copy from the snapshot of a new slot.
func (a startAction) copies() bool {
	return a == startActionCreateAndCopy || a == startActionRecreateCopy
}

// startInputs is what decideStartAction decides on: what the target and the source hold for the
// slot, and what the start request allows. copyPending means a copy was started for this slot
// and never committed; explicitStartLSN means the request names the position to stream from;
// followsOtherSlot means the target was written through another slot since (followedSlot).
type startInputs struct {
	hasCheckpoint    bool
	slotExists       bool
	createSlot       bool
	runInitialCopy   bool
	forceResync      bool
	copyPending      bool
	explicitStartLSN bool
	followsOtherSlot bool
}

// decideStartAction encodes the start-LSN / slot / checkpoint state machine so all combinations
// are deterministic and unit-testable without a live database. A target that follows another slot
// needs force_resync for anything but a named start_lsn. A pending copy outranks every remaining
// input: its checkpoint, if any, belongs to a slot that is gone, so the only safe start is a new
// slot and a copy from its snapshot. Every copy reads the snapshot a slot exports when it is
// created, so a copy never runs on an existing slot. An existing slot the target has no checkpoint
// and no pending copy for is never dropped, and is streamed only when create_slot is false or
// start_lsn names the position.
func decideStartAction(in startInputs) (startAction, error) {
	wantsCopy := in.runInitialCopy && (in.forceResync || !in.hasCheckpoint)

	switch {
	case in.copyPending && in.explicitStartLSN:
		return startActionFailStartLSN, errStartLSNWithPendingCopy
	case in.explicitStartLSN:
		return startActionExplicitLSN, nil
	case in.followsOtherSlot && !in.forceResync:
		return startActionFailOtherSlot, ErrTargetFollowsAnotherSlot
	case in.copyPending && !in.createSlot:
		return startActionFailCopyNeedsSlot, ErrCopyNeedsNewSlot
	case in.copyPending && in.slotExists:
		return startActionRecreateCopy, nil
	case in.copyPending:
		return startActionCreateAndCopy, nil
	case in.hasCheckpoint && !in.slotExists && !in.forceResync:
		return startActionFailSlotLost, ErrSlotLostResyncRequired
	case !in.slotExists && !in.createSlot:
		return startActionFailNoSlot, ErrSlotMissing
	case wantsCopy && !in.createSlot:
		return startActionFailCopyNeedsSlot, ErrCopyNeedsNewSlot
	case !in.slotExists && in.runInitialCopy:
		return startActionCreateAndCopy, nil
	case !in.slotExists:
		return startActionCreateNoCopy, nil
	case in.createSlot && !in.hasCheckpoint:
		return startActionFailUnrecorded, ErrSlotNotRecorded
	case in.forceResync && in.createSlot && in.runInitialCopy:
		return startActionRecreateCopy, nil
	case in.forceResync && in.createSlot:
		return startActionRecreateNoCopy, nil
	case in.forceResync:
		return startActionUseExistingRaw, nil
	case in.hasCheckpoint:
		return startActionResume, nil
	default:
		return startActionUseExistingRaw, nil
	}
}

// slotRecord is what the target and the source hold for the slot of a start.
type slotRecord struct {
	inputs          startInputs
	savedLSN        pglogrepl.LSN
	pendingTruncate bool
	otherSlot       string
}

// readSlotRecord reads the slot record of the configured slot. It changes nothing.
func (c *Consumer) readSlotRecord(ctx context.Context) (slotRecord, error) {
	copyPending, pendingTruncate, err := loadCopyPending(ctx, c.targetConn, c.cfg.SlotName)
	if err != nil {
		return slotRecord{}, err
	}

	c.tracker.SetCopyPending(copyPending)

	savedLSN, hasCheckpoint, err := loadCheckpoint(ctx, c.targetConn, c.cfg.SlotName)
	if err != nil {
		return slotRecord{}, err
	}

	slotPresent, err := c.slotExists(ctx)
	if err != nil {
		return slotRecord{}, err
	}

	otherSlot, err := followedSlot(ctx, c.targetConn, c.cfg.SlotName)
	if err != nil {
		return slotRecord{}, err
	}

	return slotRecord{
		inputs: startInputs{
			hasCheckpoint:    hasCheckpoint,
			slotExists:       slotPresent,
			createSlot:       c.cfg.CreateSlot,
			runInitialCopy:   c.cfg.RunInitialCopy,
			forceResync:      c.cfg.ForceResync,
			copyPending:      copyPending,
			explicitStartLSN: strings.TrimSpace(c.cfg.StartLSN) != "",
			followsOtherSlot: otherSlot != "",
		},
		savedLSN:        savedLSN,
		pendingTruncate: pendingTruncate,
		otherSlot:       otherSlot,
	}, nil
}

// recopies reports whether action empties every copied table of the target and copies it again: a
// force_resync, or the retry of a truncating copy one started.
func (r slotRecord) recopies(action startAction) bool {
	return action.copies() && (r.inputs.forceResync || r.pendingTruncate)
}

// decideStart runs decideStartAction on rec. A refusal records a lost slot for the status, marks a
// slot the target has no record of so a stop does not drop it, and names the slot in its error. An
// action it allows is still refused for a target that pipe restored as masked by another version of
// the masking algorithm, unless the action recopies the target.
func (c *Consumer) decideStart(pipe *Pipeline, rec slotRecord) (startAction, error) {
	action, err := decideStartAction(rec.inputs)
	if err == nil {
		return action, pipe.checkAlgorithm(rec.recopies(action))
	}

	if errors.Is(err, ErrSlotLostResyncRequired) {
		c.tracker.RecordSample(SlotLagSnapshot{
			SlotName:   c.cfg.SlotName,
			SlotLost:   true,
			ObservedAt: time.Now().UTC().Truncate(time.Second),
		})
	}

	// a stop must not drop what this start would not.
	c.slotUnrecorded = rec.inputs.slotExists && !rec.inputs.hasCheckpoint && !rec.inputs.copyPending

	return action, startError(err, c.cfg.SlotName, rec.otherSlot)
}

// checkStartRefusal returns the error resolveStartPoint would refuse the start of pipe with, before
// Prepare renames the target or saves its state. A held pipeline is not refused: it does not stream.
func (c *Consumer) checkStartRefusal(ctx context.Context, pipe *Pipeline) error {
	if pipe.IsHeld() {
		return nil
	}

	rec, err := c.readSlotRecord(ctx)
	if err != nil {
		return err
	}

	_, err = c.decideStart(pipe, rec)

	return err
}

// resolveStartPoint decides where streaming starts and creates, recreates or keeps the slot. A held
// pipeline returns ErrSnapshotPromotionHeld before it reads or changes anything: a force_resync
// waiting on a hold must not leave a new slot behind the checkpoint of the old one. The slot record
// is read again rather than taken from checkStartRefusal: it can change while Prepare waits on locks.
func (c *Consumer) resolveStartPoint(
	ctx context.Context,
) (pglogrepl.LSN, string, bool, bool, error) {
	if c.pipeline != nil && c.pipeline.IsHeld() {
		return 0, "", false, false, ErrSnapshotPromotionHeld
	}

	rec, err := c.readSlotRecord(ctx)
	if err != nil {
		return 0, "", false, false, err
	}

	action, err := c.decideStart(c.pipeline, rec)
	if err != nil {
		return 0, "", false, false, err
	}

	if err := c.markCopyStart(ctx, c.targetConn, action, rec.pendingTruncate); err != nil {
		return 0, "", false, false, err
	}

	c.copyPendingAtStart = rec.inputs.copyPending
	if !rec.inputs.copyPending && !action.copies() {
		c.tracker.SetCopyPending(false)
	}

	switch action {
	case startActionExplicitLSN:
		lsn, err := pglogrepl.ParseLSN(strings.TrimSpace(c.cfg.StartLSN))
		if err != nil {
			return 0, "", false, false, fmt.Errorf("%w: parse start_lsn %q: %w", ErrInvalidConfig, c.cfg.StartLSN, err)
		}

		return lsn, "", false, false, nil

	case startActionResume:
		return rec.savedLSN, "", false, false, nil

	case startActionRecreateCopy, startActionRecreateNoCopy:
		if dropErr := pglogrepl.DropReplicationSlot(
			ctx, c.replConn, c.cfg.SlotName, pglogrepl.DropReplicationSlotOptions{Wait: false},
		); dropErr != nil {
			return 0, "", false, false, fmt.Errorf("drop stale slot %q before resync: %w", c.cfg.SlotName, dropErr)
		}

		return c.createLogicalSlot(ctx, action.copies())

	case startActionCreateAndCopy:
		return c.createLogicalSlot(ctx, true)

	case startActionCreateNoCopy:
		return c.createLogicalSlot(ctx, false)

	default:
		return 0, "", false, false, nil
	}
}

const slotExistsQuery = `select exists(select 1 from pg_catalog.pg_replication_slots where slot_name = $1)`

// startError adds to a refused start the slot it is about and what to do.
func startError(err error, slot, otherSlot string) error {
	switch {
	case errors.Is(err, ErrTargetFollowsAnotherSlot):
		return fmt.Errorf("slot %q: %w (the other slot is %q)", slot, err, otherSlot)
	case errors.Is(err, ErrSlotNotRecorded):
		return fmt.Errorf("slot %q: %w, so it may belong to another consumer: drop it on the source if it is yours, "+
			"start with another slot_name, or stream it as it is with create_slot false and no initial copy", slot, err)
	default:
		return fmt.Errorf("slot %q: %w", slot, err)
	}
}

// recordNewSlot writes the consistent point of a slot created without a copy as its checkpoint, so
// later starts know the slot as this target's and resume from there. It runs once Prepare is done:
// a start that fails drops the slot it created and leaves no record of it.
func (c *Consumer) recordNewSlot(ctx context.Context, created bool, consistentLSN pglogrepl.LSN) error {
	if !created {
		return nil
	}

	if err := upsertCheckpoint(ctx, c.targetConn, c.cfg.SlotName, consistentLSN); err != nil {
		return err
	}

	c.resyncRecorded()

	return nil
}

// markCopyStart records, for an action that copies, that the copy is pending. exec must commit
// before the slot is created or recreated: until the copy commits together with its checkpoint,
// every later start finds the copy pending and never resumes.
func (c *Consumer) markCopyStart(ctx context.Context, exec targetExecutor, action startAction, pendingTruncate bool) error {
	if !action.copies() {
		return nil
	}

	truncate := c.cfg.ForceResync || pendingTruncate
	if err := markCopyPending(ctx, exec, c.cfg.SlotName, truncate); err != nil {
		return err
	}

	c.tracker.SetCopyPending(true)
	c.truncateBeforeCopy = truncate
	c.resyncRecorded()

	return nil
}

// resyncRecorded reports a force_resync as recorded on the target, so it is not repeated.
func (c *Consumer) resyncRecorded() {
	if c.cfg.ForceResync && c.cfg.OnResyncRecorded != nil {
		c.cfg.OnResyncRecorded()
	}
}

func (c *Consumer) createLogicalSlot(
	ctx context.Context,
	exportSnapshot bool,
) (pglogrepl.LSN, string, bool, bool, error) {
	snapAction := "NOEXPORT_SNAPSHOT"
	if exportSnapshot {
		snapAction = "EXPORT_SNAPSHOT"
	}

	res, err := pglogrepl.CreateReplicationSlot(
		ctx,
		c.replConn,
		c.cfg.SlotName,
		pgoutputPluginName,
		pglogrepl.CreateReplicationSlotOptions{
			Temporary:      c.cfg.TemporarySlot,
			SnapshotAction: snapAction,
		},
	)
	if err != nil {
		return 0, "", false, false, fmt.Errorf("create replication slot %q: %w", c.cfg.SlotName, err)
	}

	consistentLSN, parseErr := pglogrepl.ParseLSN(res.ConsistentPoint)
	if parseErr != nil {
		return 0, "", true, false, fmt.Errorf("parse slot consistent point %q: %w", res.ConsistentPoint, parseErr)
	}

	return consistentLSN, res.SnapshotName, true, exportSnapshot, nil
}

func (c *Consumer) slotExists(ctx context.Context) (bool, error) {
	var exists bool

	if err := c.sourceCtrlConn.QueryRow(ctx, slotExistsQuery, c.cfg.SlotName).Scan(&exists); err != nil {
		return false, fmt.Errorf("check replication slot %q: %w", c.cfg.SlotName, err)
	}

	return exists, nil
}

func (c *Consumer) ensurePublication(ctx context.Context) error {
	var exists bool

	if err := c.sourceCtrlConn.QueryRow(
		ctx,
		`select exists(select 1 from pg_catalog.pg_publication where pubname = $1)`,
		c.cfg.PublicationName,
	).Scan(&exists); err != nil {
		return fmt.Errorf("check publication %q: %w", c.cfg.PublicationName, err)
	}

	if exists {
		return nil
	}

	// for all tables covers every table, so each needs a replica identity before it exists.
	unidentified, err := listUnidentifiedTables(ctx, c.sourceCtrlConn, c.cfg.PublicationName, true)
	if err != nil {
		return err
	}

	if len(unidentified) > 0 {
		return noReplicaIdentityError(c.cfg.PublicationName, unidentified)
	}

	pubOptions := "publish = 'insert, update, delete, truncate'"
	if c.sourceVerNum >= pgVersionPartitionRoot {
		pubOptions += ", publish_via_partition_root = true"
	}

	_, err = RunWithLockTimeoutRetry(ctx, c.cfg.LockRetryConfig, func(rCtx context.Context, lt time.Duration) error {
		tx, txErr := c.sourceCtrlConn.Begin(rCtx)
		if txErr != nil {
			return txErr
		}

		defer func() { _ = tx.Rollback(context.Background()) }()

		setLT := fmt.Sprintf("set local lock_timeout = '%dms'", lt.Milliseconds())
		if _, err := tx.Exec(rCtx, setLT); err != nil {
			return err
		}

		stmt := fmt.Sprintf(
			"create publication %s for all tables with (%s)",
			quoteIdent(c.cfg.PublicationName),
			pubOptions,
		)

		if _, err := tx.Exec(rCtx, stmt); err != nil {
			var pgErr *pgconn.PgError

			if errors.As(err, &pgErr) && pgErr.Code == pgDuplicateObjectSQLSTATE {
				return nil
			}

			return err
		}

		return tx.Commit(rCtx)
	})
	if err != nil {
		return fmt.Errorf("create publication %q: %w", c.cfg.PublicationName, err)
	}

	return nil
}

func (c *Consumer) configureDDLCapture(ctx context.Context) string {
	if c.sourceVerNum > 0 && c.sourceVerNum < pgVersionLogicalMessages {
		c.recordWarning("source PostgreSQL < 14 does not support pgoutput logical messages; using catalog_diff")

		return DDLCaptureModeCatalogDiff
	}

	if c.cfg.InstallDDLEventTrigger {
		if err := verifySchemaOwnership(ctx, c.sourceCtrlConn, "_dblab_cdc"); err != nil {
			c.recordWarning(fmt.Sprintf("DDL event trigger install aborted (schema ownership): %v; using catalog_diff", err))

			return DDLCaptureModeCatalogDiff
		}

		if err := c.installDDLEventTrigger(ctx); err != nil {
			c.recordWarning(fmt.Sprintf("DDL event trigger install fell back to catalog_diff: %v", err))

			return DDLCaptureModeCatalogDiff
		}

		return DDLCaptureModeEventTrigger
	}

	if c.cfg.DDLCaptureMode == DDLCaptureModeCatalogDiff {
		return DDLCaptureModeCatalogDiff
	}

	if c.hasDDLEventTrigger(ctx) {
		c.reportOutdatedDDLCapture(ctx)

		return DDLCaptureModeEventTrigger
	}

	c.recordWarning("dblab_ddl_capture event trigger not found on source; falling back to catalog_diff")

	return DDLCaptureModeCatalogDiff
}

func (c *Consumer) hasDDLEventTrigger(ctx context.Context) bool {
	var exists bool

	err := c.sourceCtrlConn.QueryRow(
		ctx,
		`select exists(select 1 from pg_catalog.pg_event_trigger where evtname = 'dblab_ddl_capture')`,
	).Scan(&exists)

	return err == nil && exists
}

const ddlCaptureBodyQuery = `
select prosrc from pg_catalog.pg_proc where oid = pg_catalog.to_regprocedure('_dblab_cdc.emit_ddl_message()')`

// reportOutdatedDDLCapture alerts when the installed DDL capture function is not the one this build
// installs, such as one from an earlier build that does not warn sessions about tables without a
// replica identity. Only a start with install_ddl_trigger replaces it.
func (c *Consumer) reportOutdatedDDLCapture(ctx context.Context) {
	var body string

	err := c.sourceCtrlConn.QueryRow(ctx, ddlCaptureBodyQuery).Scan(&body)
	if err != nil || body == emitDDLMessageBody {
		return
	}

	c.recordWarning("the DDL capture function _dblab_cdc.emit_ddl_message() on the source differs from the one this " +
		"engine installs and may not warn sessions that create tables without a replica identity; start once with " +
		"install_ddl_trigger to replace it")
}

func (c *Consumer) installDDLEventTrigger(ctx context.Context) error {
	sqlText := BuildDDLEventTriggerSQL()

	_, err := RunWithLockTimeoutRetry(ctx, c.cfg.LockRetryConfig, func(rCtx context.Context, lt time.Duration) error {
		tx, txErr := c.sourceCtrlConn.Begin(rCtx)
		if txErr != nil {
			return txErr
		}

		defer func() { _ = tx.Rollback(context.Background()) }()

		setLT := fmt.Sprintf("set local lock_timeout = '%dms'", lt.Milliseconds())
		if _, err := tx.Exec(rCtx, setLT); err != nil {
			return err
		}

		if _, err := tx.Exec(rCtx, sqlText); err != nil {
			return err
		}

		return tx.Commit(rCtx)
	})

	return err
}

func queryServerVersionNum(ctx context.Context, conn *pgx.Conn) int {
	var raw string

	if err := conn.QueryRow(ctx, `show server_version_num`).Scan(&raw); err != nil {
		return 0
	}

	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		return 0
	}

	return n
}

func verifySchemaOwnership(ctx context.Context, conn *pgx.Conn, schemaName string) error {
	var owner, currentUser string

	err := conn.QueryRow(
		ctx,
		`select pg_catalog.pg_get_userbyid(nspowner), current_user
		 from pg_catalog.pg_namespace where nspname = $1`,
		schemaName,
	).Scan(&owner, &currentUser)

	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}

	if err != nil {
		return fmt.Errorf("verify ownership of schema %q: %w", schemaName, err)
	}

	return verifySchemaOwnerRole(schemaName, owner, currentUser)
}

func verifySchemaOwnerRole(schemaName, owner, currentUser string) error {
	if _, err := VerifyBootstrapOwnership(currentUser, owner, KnownPlatformTriggerOwners); err != nil {
		return fmt.Errorf(
			"schema %q is owned by %q instead of current_user %q; refusing to execute DDL: %w",
			schemaName, owner, currentUser, err,
		)
	}

	return nil
}

func ensureTargetStateTables(ctx context.Context, conn *pgx.Conn) error {
	if err := verifySchemaOwnership(ctx, conn, "_dblab_cdc"); err != nil {
		return err
	}

	// the checkpoint is a replication position and belongs to one slot; the masking state belongs
	// to the target, so masking_state holds a single row whatever slot writes into the target.
	// copy_pending marks a slot whose initial copy was started and has not committed. divergence
	// records, per target table, what the target missed (tableDivergence); like the masking state it
	// belongs to the target and outlives reconnects, restarts and slots, until a copy of the table
	// commits.
	const ddl = `
create schema if not exists _dblab_cdc;
create table if not exists _dblab_cdc.checkpoint (
    slot_name text primary key,
    applied_lsn text not null,
    updated_at timestamptz not null default pg_catalog.now()
);
create table if not exists _dblab_cdc.copy_pending (
    slot_name text primary key,
    truncate_target boolean not null,
    requested_at timestamptz not null default pg_catalog.now()
);
create table if not exists _dblab_cdc.divergence (
    table_name text primary key,
    rows_not_found bigint not null,
    updated_at timestamptz not null default pg_catalog.now()
);
alter table _dblab_cdc.divergence add column if not exists skipped_changes bigint not null default 0;
create table if not exists _dblab_cdc.masking_state (
    id boolean primary key default true check (id),
    state_json jsonb not null,
    updated_at timestamptz not null default pg_catalog.now()
);
`

	if _, err := conn.Exec(ctx, ddl); err != nil {
		return fmt.Errorf("ensure _dblab_cdc state tables: %w", err)
	}

	return nil
}

func loadCheckpoint(ctx context.Context, conn *pgx.Conn, slotName string) (pglogrepl.LSN, bool, error) {
	var lsnText string

	err := conn.QueryRow(
		ctx,
		`select applied_lsn from _dblab_cdc.checkpoint where slot_name = $1`,
		slotName,
	).Scan(&lsnText)

	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}

	if err != nil {
		return 0, false, fmt.Errorf("load checkpoint for slot %q: %w", slotName, err)
	}

	lsn, parseErr := pglogrepl.ParseLSN(strings.TrimSpace(lsnText))
	if parseErr != nil {
		return 0, false, fmt.Errorf("parse saved checkpoint LSN %q: %w", lsnText, parseErr)
	}

	return lsn, true, nil
}

// followedSlotQuery names the slot whose checkpoint the target wrote after everything it holds for
// the slot $1, or the newest other one when it holds nothing for $1: the slot its data follows.
const followedSlotQuery = `
select slot_name
from _dblab_cdc.checkpoint
where slot_name <> $1
  and updated_at > coalesce(greatest(
      (select updated_at from _dblab_cdc.checkpoint where slot_name = $1),
      (select requested_at from _dblab_cdc.copy_pending where slot_name = $1)
  ), '-infinity')
order by updated_at desc
limit 1
`

// followedSlot returns the slot followedSlotQuery names, empty when the target follows no other one.
func followedSlot(ctx context.Context, conn *pgx.Conn, slotName string) (string, error) {
	var other string

	err := conn.QueryRow(ctx, followedSlotQuery, slotName).Scan(&other)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}

	if err != nil {
		return "", fmt.Errorf("find the slot the target follows: %w", err)
	}

	return other, nil
}

// loadCopyPending reports whether an initial copy for slotName was started and never committed,
// and whether that copy truncates the target tables first.
func loadCopyPending(ctx context.Context, conn *pgx.Conn, slotName string) (bool, bool, error) {
	var truncate bool

	err := conn.QueryRow(
		ctx,
		`select truncate_target from _dblab_cdc.copy_pending where slot_name = $1`,
		slotName,
	).Scan(&truncate)

	if errors.Is(err, pgx.ErrNoRows) {
		return false, false, nil
	}

	if err != nil {
		return false, false, fmt.Errorf("load pending initial copy for slot %q: %w", slotName, err)
	}

	return true, truncate, nil
}

// markCopyPending records that an initial copy for slotName starts. It must be committed before
// the slot is created or recreated. A truncating copy stays truncating until it commits.
func markCopyPending(ctx context.Context, exec targetExecutor, slotName string, truncate bool) error {
	const q = `
insert into _dblab_cdc.copy_pending (slot_name, truncate_target, requested_at)
values ($1, $2, pg_catalog.now())
on conflict (slot_name) do update set
    truncate_target = _dblab_cdc.copy_pending.truncate_target or excluded.truncate_target,
    requested_at = pg_catalog.now()
`

	if _, err := exec.Exec(ctx, q, slotName, truncate); err != nil {
		return fmt.Errorf("mark initial copy pending for slot %q: %w", slotName, err)
	}

	return nil
}

// clearCopyPending removes the pending mark; only the transaction that commits the copy and its
// checkpoint calls it.
func clearCopyPending(ctx context.Context, exec targetExecutor, slotName string) error {
	if _, err := exec.Exec(ctx, `delete from _dblab_cdc.copy_pending where slot_name = $1`, slotName); err != nil {
		return fmt.Errorf("clear pending initial copy for slot %q: %w", slotName, err)
	}

	return nil
}

// tableDivergence is what the target table missed since its last copy. Any of it lists the table
// in pending_resync_tables.
type tableDivergence struct {
	// RowsNotFound counts the update and delete changes that matched no row and were skipped.
	RowsNotFound int64
	// SkippedChanges counts the changes of a source table that no longer exists under that name
	// with that identity: they were written before the table was dropped and created again.
	SkippedChanges int64
}

func (d tableDivergence) add(o tableDivergence) tableDivergence {
	return tableDivergence{
		RowsNotFound:   d.RowsNotFound + o.RowsNotFound,
		SkippedChanges: d.SkippedChanges + o.SkippedChanges,
	}
}

// loadDivergence returns, per target table, what it missed since its last copy.
func loadDivergence(ctx context.Context, conn *pgx.Conn) (map[string]tableDivergence, error) {
	rows, err := conn.Query(ctx, `select table_name, rows_not_found, skipped_changes from _dblab_cdc.divergence`)
	if err != nil {
		return nil, fmt.Errorf("load target divergence: %w", err)
	}
	defer rows.Close()

	out := make(map[string]tableDivergence)

	for rows.Next() {
		var (
			table string
			d     tableDivergence
		)

		if err := rows.Scan(&table, &d.RowsNotFound, &d.SkippedChanges); err != nil {
			return nil, fmt.Errorf("scan target divergence: %w", err)
		}

		out[table] = d
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate target divergence: %w", err)
	}

	return out, nil
}

// recordDivergence adds d to the divergence of table. In the stream it runs in the transaction
// that applies the change, so a replay after a rollback neither loses nor repeats it.
func recordDivergence(ctx context.Context, exec targetExecutor, table string, d tableDivergence) error {
	const q = `
insert into _dblab_cdc.divergence (table_name, rows_not_found, skipped_changes, updated_at)
values ($1, $2, $3, pg_catalog.now())
on conflict (table_name) do update set
    rows_not_found = _dblab_cdc.divergence.rows_not_found + excluded.rows_not_found,
    skipped_changes = _dblab_cdc.divergence.skipped_changes + excluded.skipped_changes,
    updated_at = pg_catalog.now()
`

	if _, err := exec.Exec(ctx, q, table, d.RowsNotFound, d.SkippedChanges); err != nil {
		return fmt.Errorf("record divergence of %s: %w", table, err)
	}

	return nil
}

// clearDivergence forgets the divergence of tables a committing copy has just rewritten.
func clearDivergence(ctx context.Context, exec targetExecutor, tables []string) error {
	if len(tables) == 0 {
		return nil
	}

	if _, err := exec.Exec(ctx, `delete from _dblab_cdc.divergence where table_name = any($1)`, tables); err != nil {
		return fmt.Errorf("clear divergence of copied tables: %w", err)
	}

	return nil
}

func upsertCheckpoint(ctx context.Context, exec targetExecutor, slotName string, lsn pglogrepl.LSN) error {
	const q = `
insert into _dblab_cdc.checkpoint (slot_name, applied_lsn, updated_at)
values ($1, $2, pg_catalog.now())
on conflict (slot_name) do update set
    applied_lsn = excluded.applied_lsn,
    updated_at = pg_catalog.now()
`

	if _, err := exec.Exec(ctx, q, slotName, lsn.String()); err != nil {
		return fmt.Errorf("persist checkpoint LSN %s: %w", lsn, err)
	}

	return nil
}

// loadMaskingState returns the masking state of the target database: dynamic rules, holds and
// baseline columns, whatever slot wrote them. A target written before masking_state existed
// keeps one row per slot name in _dblab_cdc.pipeline_state; while masking_state has no row,
// every one of those rows is read and merged, and the next save writes the result to masking_state.
// It creates nothing: a target without the state tables has no state.
func loadMaskingState(ctx context.Context, conn *pgx.Conn) (PipelineStateSnapshot, bool, error) {
	snap, found, err := loadMaskingStateRow(ctx, conn)
	if err != nil || found {
		return snap, found, err
	}

	legacy, err := loadLegacyPipelineStates(ctx, conn)
	if err != nil {
		return PipelineStateSnapshot{}, false, err
	}

	if len(legacy) == 0 {
		return PipelineStateSnapshot{}, false, nil
	}

	return mergeLegacyPipelineStates(legacy), true, nil
}

// loadMaskingStateRow reads the single row of _dblab_cdc.masking_state, when the table and the row exist.
func loadMaskingStateRow(ctx context.Context, conn *pgx.Conn) (PipelineStateSnapshot, bool, error) {
	var exists bool

	const q = `select pg_catalog.to_regclass('_dblab_cdc.masking_state') is not null`

	if err := conn.QueryRow(ctx, q).Scan(&exists); err != nil {
		return PipelineStateSnapshot{}, false, fmt.Errorf("check masking state table: %w", err)
	}

	if !exists {
		return PipelineStateSnapshot{}, false, nil
	}

	var raw []byte

	err := conn.QueryRow(ctx, `select state_json from _dblab_cdc.masking_state where id`).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return PipelineStateSnapshot{}, false, nil
	}

	if err != nil {
		return PipelineStateSnapshot{}, false, fmt.Errorf("load masking state: %w", err)
	}

	snap, err := decodePipelineState(raw)
	if err != nil {
		return PipelineStateSnapshot{}, false, fmt.Errorf("decode masking state: %w", err)
	}

	return snap, true, nil
}

// loadLegacyPipelineStates reads the per-slot rows of _dblab_cdc.pipeline_state, newest first.
func loadLegacyPipelineStates(ctx context.Context, conn *pgx.Conn) ([]PipelineStateSnapshot, error) {
	var exists bool

	const q = `select pg_catalog.to_regclass('_dblab_cdc.pipeline_state') is not null`

	if err := conn.QueryRow(ctx, q).Scan(&exists); err != nil {
		return nil, fmt.Errorf("check legacy pipeline state table: %w", err)
	}

	if !exists {
		return nil, nil
	}

	rows, err := conn.Query(ctx, `select slot_name, state_json from _dblab_cdc.pipeline_state order by updated_at desc, slot_name`)
	if err != nil {
		return nil, fmt.Errorf("load legacy pipeline state: %w", err)
	}
	defer rows.Close()

	var states []PipelineStateSnapshot

	for rows.Next() {
		var (
			slotName string
			raw      []byte
		)

		if err := rows.Scan(&slotName, &raw); err != nil {
			return nil, fmt.Errorf("scan legacy pipeline state: %w", err)
		}

		snap, decErr := decodePipelineState(raw)
		if decErr != nil {
			return nil, fmt.Errorf("decode legacy pipeline state of slot %q: %w", slotName, decErr)
		}

		states = append(states, snap)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate legacy pipeline state: %w", err)
	}

	return states, nil
}

func decodePipelineState(raw []byte) (PipelineStateSnapshot, error) {
	var snap PipelineStateSnapshot

	if err := json.Unmarshal(raw, &snap); err != nil {
		return PipelineStateSnapshot{}, err
	}

	return snap, nil
}

// mergeLegacyPipelineStates combines per-slot states, given newest first, into one target state.
// Every dynamic rule and hold survives (for the same column the newest rule wins). A column stays
// baseline only when every slot records it as baseline and none holds it or masks it with a
// dynamic rule: earlier builds reset a slot's baseline to the live schema on force_resync or a new
// slot, so a column that only some slots know may never have been reviewed. Such a column is
// treated as new and goes through new_column_policy on the next start. A hold that was approved
// under one slot but is still recorded under another comes back held: approving it again releases
// it, while dropping it could let an unreviewed column through.
func mergeLegacyPipelineStates(states []PipelineStateSnapshot) PipelineStateSnapshot {
	merged := PipelineStateSnapshot{
		BaselineColumns: make(map[string]map[string]bool),
		DynamicRules:    make(map[string]map[string]models.MaskingRule),
		HeldColumns:     make(map[string]map[string]bool),
	}

	if len(states) > 0 {
		merged.PolicySHA = states[0].PolicySHA
	}

	for i, st := range states {
		merged.HeldPromotion = merged.HeldPromotion || st.HeldPromotion
		intersectColumnSets(merged.BaselineColumns, st.BaselineColumns, i == 0)
		mergeColumnSets(merged.HeldColumns, st.HeldColumns)
		mergeDynamicRules(merged.DynamicRules, st.DynamicRules)

		for _, reason := range st.HoldReasons {
			if len(merged.HoldReasons) < MaxHoldReasons && !slices.Contains(merged.HoldReasons, reason) {
				merged.HoldReasons = append(merged.HoldReasons, reason)
			}
		}
	}

	for tbl, cols := range merged.BaselineColumns {
		for col := range cols {
			_, hasDynamic := merged.DynamicRules[tbl][col]
			if hasDynamic || merged.HeldColumns[tbl][col] {
				delete(cols, col)
			}
		}
	}

	return merged
}

// intersectColumnSets keeps in dst only the columns src also has; the first src seeds dst.
func intersectColumnSets(dst, src map[string]map[string]bool, first bool) {
	if first {
		mergeColumnSets(dst, src)

		return
	}

	for tbl, cols := range dst {
		for col := range cols {
			if !src[tbl][col] {
				delete(cols, col)
			}
		}

		if len(cols) == 0 {
			delete(dst, tbl)
		}
	}
}

func mergeColumnSets(dst, src map[string]map[string]bool) {
	for tbl, cols := range src {
		if dst[tbl] == nil {
			dst[tbl] = make(map[string]bool, len(cols))
		}

		for col, ok := range cols {
			if ok {
				dst[tbl][col] = true
			}
		}
	}
}

func mergeDynamicRules(dst, src map[string]map[string]models.MaskingRule) {
	for tbl, rules := range src {
		if dst[tbl] == nil {
			dst[tbl] = make(map[string]models.MaskingRule, len(rules))
		}

		for col, rule := range rules {
			if _, exists := dst[tbl][col]; !exists {
				dst[tbl][col] = rule
			}
		}
	}
}

// saveMaskingState writes the target's masking state into its single masking_state row.
func saveMaskingState(ctx context.Context, exec targetExecutor, snap PipelineStateSnapshot) error {
	raw, err := json.Marshal(snap)
	if err != nil {
		return fmt.Errorf("marshal masking state: %w", err)
	}

	const q = `
insert into _dblab_cdc.masking_state (id, state_json, updated_at)
values (true, $1::jsonb, pg_catalog.now())
on conflict (id) do update set
    state_json = excluded.state_json,
    updated_at = pg_catalog.now()
`

	if _, err := exec.Exec(ctx, q, string(raw)); err != nil {
		return fmt.Errorf("persist masking state: %w", err)
	}

	return nil
}
