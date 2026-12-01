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
	"strings"
	"time"

	"github.com/jackc/pglogrepl"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

func (c *Consumer) startReplicationStream(ctx context.Context, startLSN pglogrepl.LSN) error {
	argsWithMessages := []string{
		"proto_version '1'",
		fmt.Sprintf("publication_names '%s'", strings.ReplaceAll(c.cfg.PublicationName, "'", "''")),
		"messages 'true'",
	}

	if c.sourceVerNum > 0 && c.sourceVerNum < pgVersionLogicalMessages {
		return c.startReplicationLegacy(ctx, startLSN, argsWithMessages[:2])
	}

	err := pglogrepl.StartReplication(ctx, c.replConn, c.cfg.SlotName, startLSN, pglogrepl.StartReplicationOptions{
		PluginArgs: argsWithMessages,
	})
	if err == nil {
		return nil
	}

	// fallback for servers that reject the pgoutput messages option.
	if strings.Contains(strings.ToLower(err.Error()), "unrecognized pgoutput option") {
		return c.startReplicationLegacy(ctx, startLSN, argsWithMessages[:2])
	}

	return fmt.Errorf("start replication: %w", err)
}

func (c *Consumer) startReplicationLegacy(
	ctx context.Context,
	startLSN pglogrepl.LSN,
	pluginArgs []string,
) error {
	if err := pglogrepl.StartReplication(ctx, c.replConn, c.cfg.SlotName, startLSN, pglogrepl.StartReplicationOptions{
		PluginArgs: pluginArgs,
	}); err != nil {
		return fmt.Errorf("start replication (legacy pgoutput): %w", err)
	}

	return nil
}

func (c *Consumer) streamLoop(ctx context.Context) error {
	nextStandbyDeadline := time.Now().Add(c.cfg.StandbyStatusInterval)

	var activeTx pgx.Tx

	defer func() {
		if activeTx != nil {
			_ = activeTx.Rollback(context.Background())
		}
	}()

	for {
		if err := ctx.Err(); err != nil {
			return err
		}

		// slot lag is only reported; a lost slot is the one guard condition that stops the stream.
		if lost, reason := c.guard.SlotLost(); lost {
			c.setPhase(cdcStateCritical)

			return fmt.Errorf("%w: %s", ErrSlotLostResyncRequired, reason)
		}

		if activeTx == nil {
			select {
			case <-c.schemaRefreshCh:
				if err := c.syncSchemaDeltaToTarget(ctx, nil); err != nil {
					if errors.Is(err, ErrSnapshotPromotionHeld) {
						c.persistHoldState(ctx)

						return err
					}

					return err
				}
			default:
			}
		}

		if time.Now().After(nextStandbyDeadline) {
			if err := c.sendStandbyStatus(ctx); err != nil {
				return fmt.Errorf("send periodic standby status: %w", err)
			}

			nextStandbyDeadline = time.Now().Add(c.cfg.StandbyStatusInterval)
		}

		recvCtx, cancelRecv := context.WithTimeout(ctx, defaultReceiveTimeout)
		rawMsg, err := c.replConn.ReceiveMessage(recvCtx)

		cancelRecv()

		if err != nil {
			if pgconn.Timeout(err) || errors.Is(err, context.DeadlineExceeded) {
				continue
			}

			if errors.Is(err, context.Canceled) {
				return ctx.Err()
			}

			return fmt.Errorf("receive replication message: %w", err)
		}

		if errMsg, ok := rawMsg.(*pgproto3.ErrorResponse); ok {
			return fmt.Errorf("postgres replication error: %w", pgconn.ErrorResponseToPgError(errMsg))
		}

		copyData, ok := rawMsg.(*pgproto3.CopyData)
		if !ok || len(copyData.Data) == 0 {
			continue
		}

		switch copyData.Data[0] {
		case pglogrepl.PrimaryKeepaliveMessageByteID:
			pkm, parseErr := pglogrepl.ParsePrimaryKeepaliveMessage(copyData.Data[1:])
			if parseErr != nil {
				return fmt.Errorf("parse keepalive: %w", parseErr)
			}

			// when no transaction is open, advance flushedLSN to ServerWALEnd so unrelated WAL
			// does not pin restart_lsn and bloat the slot.
			if activeTx == nil && pkm.ServerWALEnd > 0 {
				c.mu.Lock()
				if pkm.ServerWALEnd > c.flushedLSN {
					c.flushedLSN = pkm.ServerWALEnd
				}
				c.mu.Unlock()
			}

			if pkm.ReplyRequested {
				if err := c.sendStandbyStatus(ctx); err != nil {
					return fmt.Errorf("reply to keepalive: %w", err)
				}

				nextStandbyDeadline = time.Now().Add(c.cfg.StandbyStatusInterval)
			}

		case pglogrepl.XLogDataByteID:
			xld, parseErr := pglogrepl.ParseXLogData(copyData.Data[1:])
			if parseErr != nil {
				return fmt.Errorf("parse xlog data: %w", parseErr)
			}

			var handleErr error

			activeTx, handleErr = c.handleWALData(ctx, activeTx, xld)

			if handleErr != nil {
				if activeTx != nil {
					_ = activeTx.Rollback(ctx)
					activeTx = nil
					c.txEventCnt = 0
				}

				if err := c.restoreTxRenames(ctx); err != nil {
					c.recordWarning(fmt.Sprintf("follow source renames on the target: %v", err))

					return handleErr
				}

				if errors.Is(handleErr, ErrSnapshotPromotionHeld) {
					c.persistHoldState(ctx)

					return handleErr
				}

				return handleErr
			}
		}
	}
}

func (c *Consumer) persistHoldState(ctx context.Context) {
	c.setPhase("held")

	if c.targetConn != nil && c.pipeline != nil {
		_ = saveMaskingState(ctx, c.targetConn, c.pipeline.ExportState())
	}
}

func (c *Consumer) handleWALData(
	ctx context.Context,
	tx pgx.Tx,
	xld pglogrepl.XLogData,
) (pgx.Tx, error) {
	logicalMsg, err := pglogrepl.Parse(xld.WALData)
	if err != nil {
		return tx, fmt.Errorf("parse pgoutput message: %w", err)
	}

	stale, err := c.checkAnnouncedPartition(logicalMsg)
	if err != nil {
		return tx, err
	}

	if stale != nil {
		return tx, c.skipStaleChange(ctx, tx, stale)
	}

	switch msg := logicalMsg.(type) {
	case *pglogrepl.RelationMessage:
		if err := c.handleRelation(ctx, tx, msg); err != nil {
			return tx, err
		}

	case *pglogrepl.BeginMessage:
		if tx != nil {
			_ = tx.Rollback(ctx)
		}

		c.txEventCnt = 0
		c.txRenames = nil
		clear(c.txDivergence)

		if c.targetOverride != nil {
			return nil, nil
		}

		newTx, beginErr := c.targetConn.Begin(ctx)
		if beginErr != nil {
			return nil, fmt.Errorf("begin target transaction: %w", beginErr)
		}

		return newTx, c.syncReparented(ctx, newTx)

	case *pglogrepl.InsertMessage:
		if err := c.applyInsert(ctx, tx, msg, xld.WALStart); err != nil {
			return tx, err
		}

	case *pglogrepl.UpdateMessage:
		if err := c.applyUpdate(ctx, tx, msg, xld.WALStart); err != nil {
			return tx, err
		}

	case *pglogrepl.DeleteMessage:
		if err := c.applyDelete(ctx, tx, msg, xld.WALStart); err != nil {
			return tx, err
		}

	case *pglogrepl.TruncateMessage:
		if err := c.applyTruncate(ctx, tx, msg); err != nil {
			return tx, err
		}

	case *pglogrepl.LogicalDecodingMessage:
		if err := c.applyLogicalMessage(ctx, tx, msg); err != nil {
			return tx, err
		}

	case *pglogrepl.CommitMessage:
		return c.handleCommitMessage(ctx, tx, msg)
	}

	return tx, nil
}

func (c *Consumer) handleCommitMessage(
	ctx context.Context,
	tx pgx.Tx,
	msg *pglogrepl.CommitMessage,
) (pgx.Tx, error) {
	commitLSN := msg.TransactionEndLSN
	if commitLSN == 0 {
		commitLSN = msg.CommitLSN
	}

	committedInTx := false

	if tx != nil {
		if commitLSN > 0 {
			if err := upsertCheckpoint(ctx, tx, c.cfg.SlotName, commitLSN); err != nil {
				return tx, err
			}
		}

		if c.pipeline != nil {
			if err := saveMaskingState(ctx, tx, c.pipeline.ExportState()); err != nil {
				return tx, err
			}
		}

		if err := tx.Commit(ctx); err != nil {
			return tx, fmt.Errorf("commit target transaction at %s: %w", commitLSN, err)
		}

		tx = nil
		committedInTx = true
		c.txRenames = nil
	}

	if !committedInTx && c.targetOverride == nil && c.targetConn != nil && commitLSN > 0 {
		if err := upsertCheckpoint(ctx, c.targetConn, c.cfg.SlotName, commitLSN); err != nil {
			return nil, err
		}
	}

	appliedCount := c.txEventCnt
	c.txEventCnt = 0
	now := time.Now().UTC().Truncate(time.Second)

	c.mu.Lock()
	if appliedCount > 0 {
		c.eventsApplied += appliedCount
		c.lastEventAt = &now
	}

	for table, d := range c.txDivergence {
		c.divergence[table] = c.divergence[table].add(d)
	}

	clear(c.txDivergence)

	if commitLSN > c.appliedLSN {
		c.appliedLSN = commitLSN
	}

	if commitLSN > c.flushedLSN {
		c.flushedLSN = commitLSN
	}

	c.lastError = ""
	c.mu.Unlock()

	if commitLSN > 0 && c.replConn != nil {
		if err := c.sendStandbyStatus(ctx); err != nil {
			return nil, fmt.Errorf("ack committed LSN %s: %w", commitLSN, err)
		}
	}

	return nil, nil
}

func (c *Consumer) applyInsert(
	ctx context.Context,
	tx pgx.Tx,
	msg *pglogrepl.InsertMessage,
	walStart pglogrepl.LSN,
) error {
	rel, ok := c.relations[msg.RelationID]
	if !ok {
		return fmt.Errorf("unknown relation OID %d on insert", msg.RelationID)
	}

	if rel.Stale {
		return c.skipStaleChange(ctx, tx, rel)
	}

	decoded, err := decodeTupleData(rel, msg.Tuple)
	if err != nil {
		return err
	}

	res, err := c.pipeline.ProcessCDCEvent(CDCEvent{
		Operation: OpInsert,
		Table:     rel.QualifiedName,
		NewRow:    c.filterCurrentTargetColumns(rel.QualifiedName, decoded.Values),
		LSN:       walStart.String(),
	})
	if err != nil {
		return err
	}

	if res.Excluded || len(res.MaskedNewRow) == 0 {
		return nil
	}

	rowToWrite := c.filterCurrentTargetColumns(rel.QualifiedName, res.MaskedNewRow)
	if len(rowToWrite) == 0 {
		return nil
	}

	query, args, err := buildInsertSQL(
		rel.Schema,
		rel.Table,
		rowToWrite,
		rel.GeneratedCols,
		rel.AlwaysIdentityCols,
	)
	if err != nil {
		return err
	}

	if err := c.execTarget(ctx, tx, query, args...); err != nil {
		return rowWriteError(err, "apply masked insert", rel.QualifiedName)
	}

	c.txEventCnt++

	return nil
}

func (c *Consumer) applyUpdate(
	ctx context.Context,
	tx pgx.Tx,
	msg *pglogrepl.UpdateMessage,
	walStart pglogrepl.LSN,
) error {
	rel, ok := c.relations[msg.RelationID]
	if !ok {
		return fmt.Errorf("unknown relation OID %d on update", msg.RelationID)
	}

	if rel.Stale {
		return c.skipStaleChange(ctx, tx, rel)
	}

	decodedNew, err := decodeTupleData(rel, msg.NewTuple)
	if err != nil {
		return err
	}

	var oldValues map[string]any

	if msg.OldTuple != nil {
		decodedOld, decErr := decodeTupleData(rel, msg.OldTuple)
		if decErr != nil {
			return decErr
		}

		oldValues = c.filterCurrentTargetColumns(rel.QualifiedName, decodedOld.Values)
	}

	res, err := c.pipeline.ProcessCDCEvent(CDCEvent{
		Operation: OpUpdate,
		Table:     rel.QualifiedName,
		OldRow:    oldValues,
		NewRow:    c.filterCurrentTargetColumns(rel.QualifiedName, decodedNew.Values),
		LSN:       walStart.String(),
	})
	if err != nil {
		return err
	}

	if res.Excluded {
		return nil
	}

	newRowToWrite := c.filterCurrentTargetColumns(rel.QualifiedName, res.MaskedNewRow)
	oldRowToMatch := c.filterCurrentTargetColumns(rel.QualifiedName, res.MaskedOldRow)

	columns, err := c.targetColumns(ctx, tx, rel)
	if err != nil {
		return err
	}

	query, args, err := buildUpdateSQL(
		rel.Schema,
		rel.Table,
		newRowToWrite,
		oldRowToMatch,
		rel.IdentityColumns,
		decodedNew.UnchangedToast,
		rel.GeneratedCols,
		rel.AlwaysIdentityCols,
		rel.NonComparableCols,
		columns,
		rel.SingleRow,
	)
	if err != nil {
		return err
	}

	if query == "" {
		return nil
	}

	affected, err := c.execTargetRows(ctx, tx, query, args...)
	if err != nil {
		return rowWriteError(err, "apply masked update", rel.QualifiedName)
	}

	if affected > 1 {
		return keyNotUniqueError("update", rel.QualifiedName, rel.IdentityColumns, affected)
	}

	if affected == 0 {
		return c.recordMissingRow(ctx, tx, rel.QualifiedName)
	}

	c.txEventCnt++

	return nil
}

func (c *Consumer) applyDelete(
	ctx context.Context,
	tx pgx.Tx,
	msg *pglogrepl.DeleteMessage,
	walStart pglogrepl.LSN,
) error {
	rel, ok := c.relations[msg.RelationID]
	if !ok {
		return fmt.Errorf("unknown relation OID %d on delete", msg.RelationID)
	}

	if rel.Stale {
		return c.skipStaleChange(ctx, tx, rel)
	}

	decodedOld, err := decodeTupleData(rel, msg.OldTuple)
	if err != nil {
		return err
	}

	res, err := c.pipeline.ProcessCDCEvent(CDCEvent{
		Operation: OpDelete,
		Table:     rel.QualifiedName,
		OldRow:    c.filterCurrentTargetColumns(rel.QualifiedName, decodedOld.Values),
		LSN:       walStart.String(),
	})
	if err != nil {
		return err
	}

	if res.Excluded {
		return nil
	}

	oldRowToMatch := c.filterCurrentTargetColumns(rel.QualifiedName, res.MaskedOldRow)

	columns, err := c.targetColumns(ctx, tx, rel)
	if err != nil {
		return err
	}

	query, args, err := buildDeleteSQL(
		rel.Schema,
		rel.Table,
		oldRowToMatch,
		rel.IdentityColumns,
		rel.NonComparableCols,
		columns,
		rel.SingleRow,
	)
	if err != nil {
		return err
	}

	affected, err := c.execTargetRows(ctx, tx, query, args...)
	if err != nil {
		return fmt.Errorf("apply masked delete on %s: %w", rel.QualifiedName, err)
	}

	if affected > 1 {
		return keyNotUniqueError("delete", rel.QualifiedName, rel.IdentityColumns, affected)
	}

	if affected == 0 {
		return c.recordMissingRow(ctx, tx, rel.QualifiedName)
	}

	c.txEventCnt++

	return nil
}

// recordMissingRow handles an UPDATE or DELETE that found no row on the target the way the
// PostgreSQL apply worker handles update_missing and delete_missing: the change is skipped and
// counted. The count goes into _dblab_cdc.divergence in the change's own transaction and joins
// the in-memory view only when that transaction commits; status derives rows_not_found,
// pending_resync_tables and the divergence alert from it.
func (c *Consumer) recordMissingRow(ctx context.Context, tx pgx.Tx, table string) error {
	return c.recordTxDivergence(ctx, tx, table, tableDivergence{RowsNotFound: 1})
}

// recordTxDivergence persists d for table with the change being applied and adds it to the
// in-memory view when that transaction commits.
func (c *Consumer) recordTxDivergence(ctx context.Context, tx pgx.Tx, table string, d tableDivergence) error {
	if err := recordDivergence(ctx, c.targetExec(tx), table, d); err != nil {
		return err
	}

	c.txDivergence[table] = c.txDivergence[table].add(d)

	return nil
}

// applyTruncate empties on the target exactly the tables the source TRUNCATE names: each one with
// ONLY, so a target-only inheritance child is left alone, and a partitioned table as its partitions
// the source has (planTruncate), so a target-only partition is left alone. pgoutput lists every
// relation the source truncated, cascaded ones included, so CASCADE is never used: on the target it
// could only empty tables outside replication. A target table outside the truncate that references
// a truncated one by foreign key is looked up first and stops the stream with a permanent error
// that names it, rather than a TRUNCATE that PostgreSQL refuses on every retry.
func (c *Consumer) applyTruncate(
	ctx context.Context,
	tx pgx.Tx,
	msg *pglogrepl.TruncateMessage,
) error {
	members := c.streamTruncateMembers(msg.RelationIDs)
	if len(members) == 0 {
		return nil
	}

	exec := c.targetExec(tx)
	set := planTruncate(members, nil)

	refs, err := loadOutsideReferences(ctx, exec, set.members)
	if err != nil {
		return err
	}

	if len(refs) > 0 {
		return streamTruncateBlockedError(refs)
	}

	children, err := loadTargetOnlyChildren(ctx, exec, set.members)
	if err != nil {
		return err
	}

	set = planTruncate(members, children)

	if err := c.execTarget(ctx, tx, buildTruncateSQL(set.targets, msg.Option&^truncateOptCascade)); err != nil {
		return fmt.Errorf("apply truncate: %w", err)
	}

	c.txEventCnt++

	return nil
}

// streamTruncateMembers returns the source tables a TRUNCATE message empties: the relations it
// names that are live and not excluded, and, under a partitioned one, every partition the source
// has. A relation missing from the cached schema is taken as a plain table.
func (c *Consumer) streamTruncateMembers(relIDs []uint32) []models.TableSchema {
	c.mu.RLock()
	defer c.mu.RUnlock()

	var members []models.TableSchema

	seen := make(map[string]bool)

	add := func(t models.TableSchema) {
		qn := t.QualifiedName()
		if seen[qn] {
			return
		}

		seen[qn] = true

		members = append(members, t)
	}

	for _, relID := range relIDs {
		rel, ok := c.relations[relID]
		if !ok || rel.Stale || c.engine.IsTableExcluded(rel.QualifiedName) {
			continue
		}

		tbl, known := c.schemaByQN[rel.QualifiedName]
		if !known {
			tbl = models.TableSchema{Schema: rel.Schema, Name: rel.Table}
		}

		add(tbl)

		if !tbl.IsPartitioned {
			continue
		}

		for _, qn := range sortedTableNames(c.schemaByQN) {
			if part := c.schemaByQN[qn]; part.IsPartition && part.ParentTable == rel.QualifiedName {
				add(part)
			}
		}
	}

	return members
}

func sortedTableNames(tables map[string]models.TableSchema) []string {
	return slices.Sorted(maps.Keys(tables))
}

func (c *Consumer) sendStandbyStatus(ctx context.Context) error {
	c.mu.RLock()
	applied := c.appliedLSN
	flushed := c.flushedLSN
	c.mu.RUnlock()

	if flushed < applied {
		flushed = applied
	}

	return pglogrepl.SendStandbyStatusUpdate(ctx, c.replConn, pglogrepl.StandbyStatusUpdate{
		WALWritePosition: flushed,
		WALFlushPosition: flushed,
		WALApplyPosition: applied,
		ClientTime:       time.Now(),
	})
}

// relationRequiresSchemaSync reports whether an incoming pgoutput RelationMessage describes
// a table or column layout that differs from the consumer's cached catalog, triggering an
// immediate target DDL sync + C6 drift evaluation (crucial for catalog_diff mode without triggers).
// A relation id that is not the cached oid of the table is another table under the same name.
func (c *Consumer) relationRequiresSchemaSync(qn string, msg *pglogrepl.RelationMessage) bool {
	if c.engine.IsTableExcluded(qn) {
		return false
	}

	tbl, ok := c.getTableSchema(qn)
	if !ok || (tbl.OID != 0 && tbl.OID != msg.RelationID) {
		return true
	}

	cachedCols := make(map[string]bool, len(tbl.Columns))
	for _, col := range tbl.Columns {
		cachedCols[strings.ToLower(strings.TrimSpace(col.Name))] = true
	}

	for _, col := range msg.Columns {
		if !cachedCols[strings.ToLower(strings.TrimSpace(col.Name))] {
			return true
		}
	}

	return false
}

// filterCurrentTargetColumns omits columns that were already dropped on the source in a later
// transaction before WAL replay reached this event. Applied to the decoded row before masking, a
// value of a dropped column is never evaluated as drift, so no rule is inferred and no hold is
// recorded for a column that no longer exists; applied to the masked row, it prevents 42703
// failures during rapid ADD COLUMN -> INSERT -> DROP COLUMN DDL sequences. The cached schema is the
// live catalog read when the RelationMessage named a column it lacked, so a column still missing
// from it is dropped, not new.
func (c *Consumer) filterCurrentTargetColumns(qn string, row map[string]any) map[string]any {
	if len(row) == 0 {
		return row
	}

	tbl, ok := c.getTableSchema(qn)
	if !ok || len(tbl.Columns) == 0 {
		return row
	}

	liveCols := make(map[string]bool, len(tbl.Columns))
	for _, col := range tbl.Columns {
		liveCols[strings.ToLower(strings.TrimSpace(col.Name))] = true
	}

	out := make(map[string]any, len(row))

	for k, v := range row {
		if !liveCols[strings.ToLower(strings.TrimSpace(k))] {
			continue
		}

		out[k] = v
	}

	return out
}

func (c *Consumer) execTarget(ctx context.Context, tx pgx.Tx, query string, args ...any) error {
	_, err := c.execTargetRows(ctx, tx, query, args...)

	return err
}

// execTargetRows executes query on the target and returns the number of rows it affected.
func (c *Consumer) execTargetRows(ctx context.Context, tx pgx.Tx, query string, args ...any) (int64, error) {
	tag, err := c.targetExec(tx).Exec(ctx, query, args...)
	if err != nil {
		return 0, err
	}

	return tag.RowsAffected(), nil
}

// targetExec returns where target statements run: the test override, the open transaction, or the
// target connection.
func (c *Consumer) targetExec(tx pgx.Tx) targetExecutor {
	switch {
	case c.targetOverride != nil:
		return c.targetOverride
	case tx != nil:
		return tx
	default:
		return c.targetConn
	}
}
