/*
2026 © Postgres.ai
*/

package logicalcdc

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pglogrepl"
	"github.com/jackc/pgx/v5"

	"gitlab.com/postgres-ai/database-lab/v3/internal/masking"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

func (c *Consumer) applyLogicalMessage(
	ctx context.Context,
	tx pgx.Tx,
	msg *pglogrepl.LogicalDecodingMessage,
) error {
	if msg.Prefix != DDLMessagePrefix {
		return nil
	}

	if _, err := c.pipeline.HandleDDLMessage(msg.Prefix, string(msg.Content)); err != nil {
		c.recordWarning(fmt.Sprintf("ignore malformed DDL logical message: %v", err))

		return nil
	}

	now := time.Now().UTC().Truncate(time.Second)

	c.mu.Lock()
	c.ddlEventsSeen++
	c.lastEventAt = &now
	c.mu.Unlock()

	return c.syncSchemaDeltaToTarget(ctx, tx)
}

func (c *Consumer) syncSchemaDeltaToTarget(ctx context.Context, tx pgx.Tx) error {
	c.sourceCtrlMu.Lock()
	currSchema, err := IntrospectSchema(ctx, c.sourceCtrlConn)

	if err == nil {
		c.checkReplicaIdentity(ctx, c.sourceCtrlConn)
	}

	c.sourceCtrlMu.Unlock()

	if err != nil {
		return fmt.Errorf("refresh source schema after DDL: %w", err)
	}

	return c.applySchemaDelta(ctx, tx, currSchema)
}

// applySchemaDelta applies to the target the DDL that took the source from the schema the
// pipeline last knew to currSchema. Drops and type changes come only from that source-to-source
// diff, so they always match something the source had, and an object that exists only on the
// target is never touched.
func (c *Consumer) applySchemaDelta(ctx context.Context, tx pgx.Tx, currSchema *models.DatabaseSchema) error {
	c.indexSchema(currSchema)

	// renames come first, so what follows compares the new names with the new names.
	if err := c.followRenames(ctx, tx, currSchema); err != nil {
		return err
	}

	diff, drifts, err := c.pipeline.HandleSchemaSnapshot(currSchema)
	if err != nil {
		return err
	}

	if err := c.checkHierarchy(ctx); err != nil {
		return err
	}

	if err := heldDriftError(drifts); err != nil {
		return err
	}

	addedTables, err := c.applyCreateTables(ctx, tx, diff.Changes)
	if err != nil {
		return err
	}

	for _, ch := range diff.Changes {
		if err := c.applyNonAdditiveChange(ctx, tx, ch); err != nil {
			return err
		}
	}

	if err := c.applyAddColumns(ctx, tx, diff.NewColumns, addedTables); err != nil {
		return err
	}

	// keys come last: they can name columns added just now.
	if err := c.applyKeyChanges(ctx, tx, diff.Changes, true); err != nil {
		return err
	}

	if err := c.forgetTargetMetadata(ctx, tx); err != nil {
		return err
	}

	if tx == nil && c.targetConn != nil && c.pipeline != nil {
		if err := saveMaskingState(ctx, c.targetConn, c.pipeline.ExportState()); err != nil {
			return err
		}
	}

	return nil
}

// reconcileTargetSchema brings the target up to sourceSchema additively, on resume, on reconnect
// and inside the copy transaction (tx) before a copy truncates or inserts: the tables and columns
// the target lacks are created once the new-column policy has given every new column a rule, a
// dynamic rule or a hold, as for a mid-stream addition; a hold stops it before any DDL. A primary
// key the target lacks is added. Nothing is dropped and no type is changed. A difference that is not
// additive is reported in alerts and its table in pending_resync_tables; drops and type changes are
// applied only when their DDL arrives in the stream (applySchemaDelta). It returns the tables it
// created. Outside a transaction it adds the keys and saves the masking state; inside one the caller
// does both.
func (c *Consumer) reconcileTargetSchema(
	ctx context.Context,
	tx pgx.Tx,
	targetSchema, sourceSchema *models.DatabaseSchema,
) (map[string]bool, error) {
	diff := CatalogDiffFallback(targetSchema, sourceSchema)

	for _, ch := range diff.Changes {
		alert := c.resumeDifferenceAlert(ch)
		if alert == "" {
			continue
		}

		c.recordWarning(alert)

		// a table only the target has is not a divergence a resync could fix: it is reported, never pending.
		// so is a primary key the target has differently: rows are found by the key the source sends.
		if ch.Kind != ddlKindDropTable && ch.Kind != ddlKindAlterPrimaryKey {
			c.pipeline.MarkPendingResync(ch.Table)
		}
	}

	if err := heldDriftError(c.pipeline.ApplyNewColumnPolicy(diff.NewColumns)); err != nil {
		return nil, err
	}

	addedTables, err := c.applyCreateTables(ctx, tx, diff.Changes)
	if err != nil {
		return nil, err
	}

	if err := c.applyAddColumns(ctx, tx, diff.NewColumns, addedTables); err != nil {
		return nil, err
	}

	// inside the copy transaction keys are added once the copy has written the rows.
	if tx != nil {
		return addedTables, c.forgetTargetMetadata(ctx, tx)
	}

	if err := c.applyKeyChanges(ctx, nil, diff.Changes, false); err != nil {
		return nil, err
	}

	if err := c.forgetTargetMetadata(ctx, nil); err != nil {
		return nil, err
	}

	if c.targetConn == nil {
		return addedTables, nil
	}

	return addedTables, saveMaskingState(ctx, c.targetConn, c.pipeline.ExportState())
}

// resumeDifferenceAlert describes a target-to-source difference that reconciliation leaves alone. It
// returns "" for additive changes, for excluded tables, and for column differences a partition
// inherits from its parent or that concern a column the masking policy drops.
func (c *Consumer) resumeDifferenceAlert(ch DDLChange) string {
	if c.engine.IsTableExcluded(ch.Table) {
		return ""
	}

	// a key the target lacks is added, and a partition has the key of its partitioned table.
	if ch.Kind == ddlKindAlterPrimaryKey && (len(ch.PreviousKeyColumns) == 0 || c.isPartitionTable(ch.Table)) {
		return ""
	}

	columnLevel := ch.Kind == ddlKindDropColumn || ch.Kind == ddlKindAlterColumnType
	if columnLevel && (c.engine.IsColumnDropped(ch.Table, ch.Column) || c.isPartitionTable(ch.Table)) {
		return ""
	}

	switch ch.Kind {
	case ddlKindAlterPrimaryKey:
		if len(ch.KeyColumns) == 0 {
			return fmt.Sprintf("the target has a primary key (%s) on %s that the source does not have; left unchanged, rows "+
				"that repeat it fail", strings.Join(ch.PreviousKeyColumns, ", "), ch.Table)
		}

		return fmt.Sprintf("the primary key of %s is (%s) on the target and (%s) on the source; left unchanged (informational)",
			ch.Table, strings.Join(ch.PreviousKeyColumns, ", "), strings.Join(ch.KeyColumns, ", "))
	case ddlKindDropTable:
		return fmt.Sprintf("table %s exists on the target but not on the source; left unchanged (informational)", ch.Table)
	case ddlKindDropColumn:
		return fmt.Sprintf(
			"column %s.%s exists on the target but not on the source; left unchanged", ch.Table, ch.Column,
		)
	case ddlKindAlterColumnType:
		return fmt.Sprintf(
			"column %s.%s has a different type on the target than on the source (%s); left unchanged",
			ch.Table, ch.Column, ch.ColumnDataType,
		)
	default:
		return ""
	}
}

func heldDriftError(drifts []*masking.NewColumnDriftResult) error {
	for _, d := range drifts {
		if d.HoldSnapshotPromotion {
			return fmt.Errorf("%w: %s", ErrSnapshotPromotionHeld, d.Warning)
		}
	}

	return nil
}

// applyCreateTables creates the tables of the add_table changes and returns their names.
func (c *Consumer) applyCreateTables(ctx context.Context, tx pgx.Tx, changes []DDLChange) (map[string]bool, error) {
	var addTableChanges []DDLChange

	for _, ch := range changes {
		if ch.Kind == ddlKindAddTable && !c.engine.IsTableExcluded(ch.Table) {
			addTableChanges = append(addTableChanges, ch)
		}
	}

	addedTables := make(map[string]bool, len(addTableChanges))

	// create parent/non-partition tables before child partitions so PARTITION OF succeeds.
	for _, ch := range orderAddTableChanges(addTableChanges, c.getTableSchema) {
		addedTables[ch.Table] = true

		tbl, ok := c.getTableSchema(ch.Table)
		if !ok {
			continue
		}

		if schemaStmt := buildCreateSchemaSQL(tbl.Schema); schemaStmt != "" {
			if err := c.execTarget(ctx, tx, schemaStmt); err != nil {
				return nil, fmt.Errorf("apply create schema on target %s: %w", tbl.Schema, err)
			}
		}

		stmt := buildCreateTableSQL(tbl, c.engine.DroppedColumns(ch.Table))
		if err := c.execTarget(ctx, tx, stmt); err != nil {
			return nil, targetDDLError(err, "apply create table", ch.Table)
		}

		if err := c.createKeyIndexes(ctx, tx, tbl); err != nil {
			return nil, err
		}
	}

	return addedTables, nil
}

// applyNonAdditiveChange applies an in-stream drop_table, drop_column or alter_column_type change.
func (c *Consumer) applyNonAdditiveChange(ctx context.Context, tx pgx.Tx, ch DDLChange) error {
	if c.engine.IsTableExcluded(ch.Table) {
		return nil
	}

	schemaName, tableName := originalSchemaTable(ch.OriginalSchema, ch.OriginalTable, ch.Table)
	columnSkipped := c.engine.IsColumnDropped(ch.Table, ch.Column) || c.isPartitionTable(ch.Table)

	switch {
	case ch.Kind == ddlKindDropTable:
		if err := c.execTarget(ctx, tx, buildDropTableSQL(schemaName, tableName)); err != nil {
			return fmt.Errorf("apply drop table on target %s: %w", ch.Table, err)
		}

	case ch.Kind == ddlKindDropColumn && !columnSkipped:
		if err := c.execTarget(ctx, tx, buildDropColumnSQL(schemaName, tableName, ch.Column)); err != nil {
			return fmt.Errorf("apply drop column on target %s.%s: %w", ch.Table, ch.Column, err)
		}

	case ch.Kind == ddlKindAlterColumnType && !columnSkipped:
		stmt := buildAlterColumnTypeSQL(schemaName, tableName, ch.Column, ch.ColumnDataType)
		if err := c.execTarget(ctx, tx, stmt); err != nil {
			return targetDDLError(err, "apply alter column type "+ch.Column, ch.Table)
		}
	}

	return nil
}

// applyAddColumns adds new columns to existing tables (new tables already have all columns from
// CREATE TABLE; child partitions inherit columns automatically from their partitioned parent).
func (c *Consumer) applyAddColumns(
	ctx context.Context,
	tx pgx.Tx,
	newCols []NewColumnChange,
	addedTables map[string]bool,
) error {
	for _, nc := range newCols {
		if addedTables[nc.Table] || nc.Column.Generated || c.isPartitionTable(nc.Table) {
			continue
		}

		if c.engine.IsTableExcluded(nc.Table) || c.engine.IsColumnDropped(nc.Table, nc.Column.Name) {
			continue
		}

		schemaName, tableName := originalSchemaTable(nc.OriginalSchema, nc.OriginalTable, nc.Table)
		stmt := buildAddColumnSQL(schemaName, tableName, nc.Column)

		if err := c.execTarget(ctx, tx, stmt); err != nil {
			return targetDDLError(err, "apply add column "+nc.Column.Name, nc.Table)
		}
	}

	return nil
}

func (c *Consumer) runSlotPoller(ctx context.Context) {
	ticker := time.NewTicker(c.cfg.SlotPollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_ = c.pollSlotLagOnce(ctx)
		}
	}
}

func (c *Consumer) pollSlotLagOnce(ctx context.Context) error {
	c.sourceCtrlMu.Lock()
	defer c.sourceCtrlMu.Unlock()

	if c.sourceCtrlConn == nil {
		return nil
	}

	query := BuildSlotLagQuery(c.cfg.SlotName)

	var (
		slotName    string
		active      bool
		restartLSN  string
		slotLost    bool
		lagBytes    *int64
		maxKeepByte *int64
	)

	err := c.sourceCtrlConn.QueryRow(ctx, query).Scan(
		&slotName, &active, &restartLSN, &slotLost, &lagBytes, &maxKeepByte,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			c.tracker.RecordSample(SlotLagSnapshot{
				SlotName:   c.cfg.SlotName,
				SlotLost:   true,
				ObservedAt: time.Now().UTC().Truncate(time.Second),
			})
		}

		return err
	}

	snap := SlotLagSnapshot{
		SlotName:   slotName,
		Active:     active,
		RestartLSN: restartLSN,
		SlotLost:   slotLost,
		ObservedAt: time.Now().UTC().Truncate(time.Second),
	}

	if lagBytes != nil {
		snap.LagBytes = *lagBytes
	}

	if maxKeepByte != nil {
		snap.MaxSlotWALKeepBytes = *maxKeepByte
	}

	c.tracker.RecordSample(snap)

	return nil
}

// runCatalogPoller checks the replica identity of the published tables every catalog poll interval
// in every DDL capture mode, so a table created without one is reported however far the stream lags
// behind its DDL. In catalog_diff mode it also asks the stream to refresh the source schema.
func (c *Consumer) runCatalogPoller(ctx context.Context) {
	ticker := time.NewTicker(c.cfg.CatalogPollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			c.pollReplicaIdentity(ctx)

			c.mu.RLock()
			mode := c.ddlCaptureMode
			c.mu.RUnlock()

			if mode != DDLCaptureModeCatalogDiff {
				continue
			}

			select {
			case c.schemaRefreshCh <- struct{}{}:
			default:
			}
		}
	}
}

func (c *Consumer) isPartitionTable(qn string) bool {
	tbl, ok := c.getTableSchema(qn)

	return ok && tbl.IsPartition
}

func orderAddTableChanges(
	changes []DDLChange,
	lookup func(string) (models.TableSchema, bool),
) []DDLChange {
	if len(changes) <= 1 {
		return changes
	}

	// non-partitions first, then subpartitioned intermediates, then leaf partitions.
	var (
		roots  []DDLChange
		mids   []DDLChange
		leaves []DDLChange
	)

	for _, ch := range changes {
		tbl, ok := lookup(ch.Table)
		if !ok || !tbl.IsPartition {
			roots = append(roots, ch)
			continue
		}

		if tbl.IsPartitioned {
			mids = append(mids, ch)
			continue
		}

		leaves = append(leaves, ch)
	}

	out := make([]DDLChange, 0, len(changes))
	out = append(out, roots...)
	out = append(out, mids...)
	out = append(out, leaves...)

	return out
}

func originalSchemaTable(origSchema, origTable, fallbackQN string) (string, string) {
	if strings.TrimSpace(origTable) != "" {
		s := strings.TrimSpace(origSchema)
		if s == "" {
			s = "public"
		}

		return s, origTable
	}

	return models.SplitTableName(fallbackQN)
}
