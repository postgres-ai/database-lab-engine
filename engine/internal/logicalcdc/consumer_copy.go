/*
2026 © Postgres.ai
*/

package logicalcdc

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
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

const (
	initialCopyBatchSize = 1000
	copyFloat32BitSize   = 32
	copyFloat64BitSize   = 64
)

// copyStreamTarget abstracts pgconn.PgConn.CopyFrom so batched COPY FROM STDIN
// formatting and flushing can be unit-tested without a live PostgreSQL server.
type copyStreamTarget interface {
	CopyFrom(ctx context.Context, r io.Reader, sql string) (pgconn.CommandTag, error)
}

// runInitialCopy copies every table from the snapshot a newly created slot exported using batched
// COPY FROM STDIN, committing per table on multi-table copies so no giant target transaction is
// held open, releasing source snapshot locks as soon as reads finish, and finally committing the
// slot's consistent LSN checkpoint, cleared pending-copy mark, cleared divergence and masking state.
func (c *Consumer) runInitialCopy(
	ctx context.Context,
	snapshotName string,
	consistentLSN pglogrepl.LSN,
) error {
	// rows read outside the slot's snapshot would not match the position the checkpoint records.
	if strings.TrimSpace(snapshotName) == "" || consistentLSN == 0 {
		return fmt.Errorf("initial copy needs the exported snapshot and consistent point of a newly created slot %q",
			c.cfg.SlotName)
	}

	srcTx, err := c.sourceCtrlConn.BeginTx(ctx, pgx.TxOptions{
		IsoLevel:   pgx.RepeatableRead,
		AccessMode: pgx.ReadOnly,
	})
	if err != nil {
		return fmt.Errorf("begin source snapshot tx: %w", err)
	}

	srcOpen := true
	releaseSrc := func() {
		if !srcOpen {
			return
		}

		srcOpen = false
		_ = srcTx.Rollback(context.Background())
	}

	defer releaseSrc()

	setSnap := fmt.Sprintf("set transaction snapshot '%s'", strings.ReplaceAll(snapshotName, "'", "''"))
	if _, err := srcTx.Exec(ctx, setSnap); err != nil {
		return snapshotImportError(snapshotName, err)
	}

	// the schema is read on the connection of the snapshot transaction, inside the snapshot, so
	// the tables and columns copied are exactly those of the rows copied.
	snapSchema, snapExtras, err := IntrospectSchemaWithExtras(ctx, srcTx.Conn())
	if err != nil {
		return fmt.Errorf("introspect source schema in the copy snapshot: %w", err)
	}

	if err := c.lockCopiedTables(ctx, srcTx, snapSchema); err != nil {
		return err
	}

	// what was renamed since Prepare read the schema is renamed before the target is read.
	c.indexSchemaWithExtras(snapSchema, snapExtras)

	if err := c.followRenames(ctx, nil, snapSchema); err != nil {
		return err
	}

	targetSchema, err := IntrospectSchema(ctx, c.targetConn)
	if err != nil {
		return fmt.Errorf("introspect target schema for the initial copy: %w", err)
	}

	dstTx, err := c.targetConn.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin target initial copy tx: %w", err)
	}

	dstOpen := true
	rollbackDst := func() {
		if !dstOpen {
			return
		}

		dstOpen = false
		_ = dstTx.Rollback(context.Background())
	}

	defer rollbackDst()

	plan, err := c.copyPlanFromSnapshot(ctx, dstTx, snapSchema, targetSchema)
	if err != nil {
		return err
	}

	if c.truncateBeforeCopy && len(plan.members) > 0 {
		if err := truncateCopiedTables(ctx, dstTx, plan.members); err != nil {
			return err
		}
	} else if !c.truncateBeforeCopy && len(plan.tables) > 0 {
		if err := checkTargetTablesEmpty(ctx, dstTx, plan.tables, plan.addedTables); err != nil {
			rollbackDst()

			if !c.copyPendingAtStart {
				_ = clearCopyPending(context.Background(), c.targetConn, c.cfg.SlotName)
				c.tracker.SetCopyPending(false)
			}

			return err
		}
	}

	if err := c.suspendDeferredChecks(ctx, dstTx, plan, targetSchema); err != nil {
		return err
	}

	totalRows, err := c.executeInitialCopyPlan(ctx, srcTx, dstTx, &dstOpen, releaseSrc, plan, targetSchema, snapSchema, consistentLSN)
	if err != nil {
		return err
	}

	c.copyCommitted(consistentLSN, totalRows, plan)

	return nil
}

// executeInitialCopyPlan copies all planned tables via batched COPY FROM STDIN. Single-table copies
// commit atomically with DDL, keys, and checkpoint state; multi-table copies commit each table in
// its own transaction and release source snapshot locks before building target keys and committing
// the final checkpoint.
func (c *Consumer) executeInitialCopyPlan(
	ctx context.Context,
	srcTx pgx.Tx,
	firstTx pgx.Tx,
	firstTxOpen *bool,
	releaseSrc func(),
	plan copyPlan,
	targetSchema, snapSchema *models.DatabaseSchema,
	consistentLSN pglogrepl.LSN,
) (int64, error) {
	var totalRows int64

	if len(plan.tables) <= 1 {
		if len(plan.tables) == 1 {
			copied, copyErr := c.copySingleTable(ctx, srcTx, firstTx, plan.tables[0])
			if copyErr != nil {
				return 0, copyErr
			}

			totalRows += copied
		}

		// release source snapshot locks before building target keys and committing.
		releaseSrc()

		if err := c.finalizeInitialCopyTx(ctx, firstTx, targetSchema, snapSchema, consistentLSN, plan); err != nil {
			return 0, err
		}

		if err := firstTx.Commit(ctx); err != nil {
			return 0, fmt.Errorf("commit initial copy: %w", err)
		}

		*firstTxOpen = false

		return totalRows, nil
	}

	copied, copyErr := c.copySingleTable(ctx, srcTx, firstTx, plan.tables[0])
	if copyErr != nil {
		return 0, copyErr
	}

	totalRows += copied

	// mark truncate_target so any retry after a later table fails truncates already-committed tables.
	if err := markCopyPending(ctx, firstTx, c.cfg.SlotName, true); err != nil {
		return 0, err
	}

	if err := firstTx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit initial copy table %s: %w", plan.tables[0].QualifiedName(), err)
	}

	*firstTxOpen = false

	for _, tbl := range plan.tables[1:] {
		n, err := c.copyTableInTx(ctx, srcTx, tbl)
		if err != nil {
			return 0, err
		}

		totalRows += n
	}

	// release source snapshot locks before building target keys and committing final copy state.
	releaseSrc()

	finalTx, err := c.targetConn.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin target initial copy finalize tx: %w", err)
	}

	defer func() { _ = finalTx.Rollback(context.Background()) }()

	if err := c.finalizeInitialCopyTx(ctx, finalTx, targetSchema, snapSchema, consistentLSN, plan); err != nil {
		return 0, err
	}

	if err := finalTx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit initial copy state: %w", err)
	}

	return totalRows, nil
}

func (c *Consumer) finalizeInitialCopyTx(
	ctx context.Context,
	dstTx pgx.Tx,
	targetSchema, snapSchema *models.DatabaseSchema,
	consistentLSN pglogrepl.LSN,
	plan copyPlan,
) error {
	// a key the target lacks is added over the copied rows: before the truncate it could fail on old ones.
	if err := c.applyKeyChanges(ctx, dstTx, CatalogDiffFallback(targetSchema, snapSchema).Changes, false); err != nil {
		return err
	}

	// foreign keys are applied idempotently (via constraintExists) for every copied table, not
	// only plan.addedTables, so retries after a mid-copy failure still create all missing FKs.
	fkTables := make(map[string]bool, len(plan.names)+len(plan.addedTables))
	for _, qn := range plan.names {
		fkTables[qn] = true
	}

	for qn, ok := range plan.addedTables {
		if ok {
			fkTables[qn] = true
		}
	}

	if err := c.applyDeferredChecks(ctx, dstTx, fkTables); err != nil {
		return err
	}

	if err := c.applyForeignKeys(ctx, dstTx, fkTables); err != nil {
		return err
	}

	return c.commitCopyState(ctx, c.targetExec(dstTx), consistentLSN, plan)
}

// suspendDeferredChecks lets a full re-copy load old rows despite a NOT VALID
// check that was installed by a prior copy. Only matching source checks on
// tables covered by this copy are suspended. The final copy transaction reinstalls them.
func (c *Consumer) suspendDeferredChecks(ctx context.Context, tx pgx.Tx, plan copyPlan, target *models.DatabaseSchema) error {
	byName := indexSchemaTables(target)

	for _, tbl := range plan.members {
		qn := tbl.QualifiedName()
		for _, sourceCheck := range c.deferredChecks(qn, tbl) {
			for _, targetCheck := range byName[qn].CheckConstraints {
				if targetCheck.Name != sourceCheck.Name || !targetCheck.NotValid || targetCheck.Expression != sourceCheck.Expression {
					continue
				}

				stmt := fmt.Sprintf("alter table %s drop constraint %s",
					quoteQualifiedTable(tbl.Schema, tbl.Name), quoteIdent(sourceCheck.Name))
				if err := c.execTarget(ctx, tx, stmt); err != nil {
					return fmt.Errorf("suspend CHECK %s on target %s: %w", sourceCheck.Name, qn, err)
				}
			}
		}
	}

	return nil
}

// checkTargetTablesEmpty probes pre-existing target tables before a non-truncating initial copy
// and refuses to proceed with ErrTargetNotEmpty if any table already holds rows.
func checkTargetTablesEmpty(
	ctx context.Context,
	exec targetExecutor,
	tables []models.TableSchema,
	addedTables map[string]bool,
) error {
	var nonEmpty []string

	for _, tbl := range tables {
		qn := tbl.QualifiedName()
		if addedTables[qn] {
			continue
		}

		q := fmt.Sprintf("select exists (select 1 from only %s limit 1)", quoteQualifiedTable(tbl.Schema, tbl.Name))

		hasRows, err := queryBool(ctx, exec, q)
		if err != nil {
			return fmt.Errorf("check whether target table %s is empty before initial copy: %w", qn, err)
		}

		if hasRows {
			nonEmpty = append(nonEmpty, qn)
		}
	}

	if len(nonEmpty) > 0 {
		return fmt.Errorf("%w: %s", ErrTargetNotEmpty, namedTables(nonEmpty))
	}

	return nil
}

func (c *Consumer) copyTableInTx(ctx context.Context, srcTx pgx.Tx, tbl models.TableSchema) (int64, error) {
	tx, err := c.targetConn.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin target copy tx for %s: %w", tbl.QualifiedName(), err)
	}

	defer func() { _ = tx.Rollback(context.Background()) }()

	copied, err := c.copySingleTable(ctx, srcTx, tx, tbl)
	if err != nil {
		return 0, err
	}

	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit initial copy table %s: %w", tbl.QualifiedName(), err)
	}

	return copied, nil
}

// errSourceChangedDuringCopy marks a source table that was rewritten, replaced or altered between
// the snapshot of the copy and the lock on it: the snapshot cannot read it anymore. The copy is
// pending, so the retry takes a new snapshot.
var errSourceChangedDuringCopy = errors.New("a source table changed while the initial copy started")

// changedSinceSnapshotQuery lists the tables of $1, as the transaction snapshot has them, whose name
// now means another relation or whose rows were rewritten into another file. The functions read the
// current catalog, not the snapshot.
const changedSinceSnapshotQuery = `
select n.nspname || '.' || c.relname
from pg_catalog.pg_class c
join pg_catalog.pg_namespace n on n.oid = c.relnamespace
where c.oid = any($1::pg_catalog.oid[])
  and (
      pg_catalog.to_regclass(pg_catalog.format('%I.%I', n.nspname, c.relname))::pg_catalog.oid is distinct from c.oid
      or pg_catalog.pg_relation_filenode(c.oid) is distinct from nullif(c.relfilenode, 0)
  )
order by 1
`

// lockCopiedTables takes ACCESS SHARE on every table the copy reads before it reads the first one,
// so none is rewritten while the copy runs: a rewriting ALTER TABLE or a TRUNCATE is not MVCC-safe,
// and leaves an older snapshot an empty table. A table rewritten between the snapshot and its lock
// fails the copy with errSourceChangedDuringCopy.
func (c *Consumer) lockCopiedTables(ctx context.Context, srcTx pgx.Tx, schema *models.DatabaseSchema) error {
	// exclusions reach partitions and children through the hierarchy of this schema.
	c.engine.SetSchema(schema)

	var oids []uint32

	for _, tbl := range schema.Tables {
		qn := tbl.QualifiedName()
		if tbl.IsPartitioned || c.engine.IsTableExcluded(qn) {
			continue
		}

		if len(filterWritableColumns(c.engine.FilterActiveColumns(qn, tbl.Columns))) == 0 {
			continue
		}

		// reading no row takes the lock and needs no privilege beyond those of the copy itself.
		query := fmt.Sprintf("select from only %s limit 0", quoteQualifiedTable(tbl.Schema, tbl.Name))
		if _, err := srcTx.Exec(ctx, query); err != nil {
			return sourceReadError(err, qn)
		}

		oids = append(oids, tbl.OID)
	}

	rows, err := srcTx.Query(ctx, changedSinceSnapshotQuery, oids)
	if err != nil {
		return fmt.Errorf("check the locked source tables: %w", err)
	}

	changed, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return fmt.Errorf("check the locked source tables: %w", err)
	}

	if len(changed) > 0 {
		return fmt.Errorf("%w: %s", errSourceChangedDuringCopy, namedTables(changed))
	}

	return nil
}

const (
	sqlStateInsufficientPrivilege = "42501"
	sqlStateUndefinedTable        = "42P01"
	sqlStateUndefinedColumn       = "42703"
)

// sourceReadError explains why the copy could not read table. A table or column the snapshot has and
// the source does not anymore is retried with a new snapshot, so the PgError is not kept in the chain.
// A row-level security refusal is permanent.
func sourceReadError(err error, table string) error {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return fmt.Errorf("select initial copy rows from %s: %w", table, err)
	}

	switch pgErr.Code {
	case sqlStateUndefinedTable, sqlStateUndefinedColumn, sqlStateInvalidSchemaName:
		return fmt.Errorf("%w: %s: %s", errSourceChangedDuringCopy, table, pgErr.Message)
	case sqlStateInsufficientPrivilege:
		if strings.Contains(pgErr.Message, "row-level security") {
			return fmt.Errorf("select initial copy rows from %s: %w; the copy would run the policy functions and leave out "+
				"the rows they filter. Give the source role BYPASSRLS, use a role the policy does not apply to, or "+
				"exclude the table", table, err)
		}
	}

	return fmt.Errorf("select initial copy rows from %s: %w", table, err)
}

// copyCommitted brings the in-memory view up to a committed copy: it is complete, the stream starts
// at its consistent LSN, and the divergence of the copied tables, cleared on the target by
// commitCopyState, is gone.
func (c *Consumer) copyCommitted(consistentLSN pglogrepl.LSN, totalRows int64, plan copyPlan) {
	now := time.Now().UTC().Truncate(time.Second)

	c.mu.Lock()
	defer c.mu.Unlock()

	c.initialCopyCompleted = true
	c.initialRowsApplied = totalRows
	c.appliedLSN = consistentLSN
	c.flushedLSN = consistentLSN
	c.lastEventAt = &now

	for _, name := range plan.names {
		delete(c.divergence, name)
	}

	c.tracker.SetCopyPending(false)
}

// errExportedSnapshotGone marks a slot snapshot that no longer exists when the copy imports it: the
// replication connection that exported it closed in between (SQLSTATE 22023, "invalid snapshot
// identifier"). The copy is pending, so the retry recreates the slot and exports a new snapshot;
// unlike other class-22 errors this one heals, so the PgError is not kept in the chain.
var errExportedSnapshotGone = errors.New("the snapshot exported by the new slot is gone")

const sqlStateInvalidParameterValue = "22023"

func snapshotImportError(snapshotName string, err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == sqlStateInvalidParameterValue {
		return fmt.Errorf("%w: set transaction snapshot %q: %s", errExportedSnapshotGone, snapshotName, pgErr.Message)
	}

	return fmt.Errorf("set transaction snapshot %q: %w", snapshotName, err)
}

// copyPlan is what an initial copy does on the target, all taken from the snapshot schema.
type copyPlan struct {
	tables      []models.TableSchema // copied, in FK load order
	members     []models.TableSchema // every table the copy rewrites, partitioned tables included
	names       []string             // qualified names of members, whose divergence the copy clears
	addedTables map[string]bool      // tables created on target during copy planning (for deferred FKs)
}

// copyPlanFromSnapshot brings the pipeline and the target up to the snapshot schema inside the copy
// transaction, before anything is truncated or copied. Tables and columns created after Prepare
// read the schema go through new_column_policy like mid-stream additions, and the target gets every
// table and column it lacks through the same policy-then-DDL path as a resume (reconcileTargetSchema);
// a fail_closed hold stops the copy before any DDL. The plan holds only tables that exist on the
// target once that is done.
func (c *Consumer) copyPlanFromSnapshot(
	ctx context.Context,
	dstTx pgx.Tx,
	snapSchema, targetSchema *models.DatabaseSchema,
) (copyPlan, error) {
	snapExtras := c.getSchemaExtras()
	c.indexSchemaWithExtras(snapSchema, snapExtras)

	_, drifts, err := c.pipeline.HandleSchemaSnapshotWithExtras(snapSchema, snapExtras)
	if err != nil {
		return copyPlan{}, err
	}

	// a partition or child added since Prepare read the schema is checked before any of its rows.
	if err := c.checkHierarchy(ctx); err != nil {
		return copyPlan{}, err
	}

	if err := heldDriftError(drifts); err != nil {
		return copyPlan{}, err
	}

	addedTables, err := c.reconcileTargetSchema(ctx, dstTx, targetSchema, snapSchema)
	if err != nil {
		return copyPlan{}, err
	}

	onTarget := make(map[string]bool, len(addedTables)+len(targetSchema.Tables))

	for qn, ok := range addedTables {
		if ok {
			onTarget[qn] = true
		}
	}

	for _, t := range targetSchema.Tables {
		onTarget[t.QualifiedName()] = true
	}

	order, err := masking.BuildSubsetPlan(c.cfg.MaskingConfig.Subsetting, snapSchema, c.engine.ExcludedTables())
	if err != nil {
		return copyPlan{}, fmt.Errorf("build initial copy order: %w", err)
	}

	tableByQN := make(map[string]models.TableSchema, len(snapSchema.Tables))
	for _, t := range snapSchema.Tables {
		tableByQN[t.QualifiedName()] = t
	}

	plan := copyPlan{addedTables: addedTables}

	for _, qn := range order.LoadOrder {
		tbl, ok := tableByQN[qn]
		if !ok || !onTarget[qn] || c.engine.IsTableExcluded(qn) {
			continue
		}

		plan.members = append(plan.members, tbl)
		plan.names = append(plan.names, qn)

		if !tbl.IsPartitioned {
			plan.tables = append(plan.tables, tbl)
		}
	}

	return plan, nil
}

// commitCopyState writes, through exec (the copy transaction), the slot's consistent LSN as its
// checkpoint, removes the pending-copy mark and the divergence of the copied tables, and saves the
// masking state with this build's masking algorithm version, so all of it commits or rolls back with
// the copied rows. A start into a target of another version only copies after truncating.
func (c *Consumer) commitCopyState(ctx context.Context, exec targetExecutor, consistentLSN pglogrepl.LSN, plan copyPlan) error {
	if err := upsertCheckpoint(ctx, exec, c.cfg.SlotName, consistentLSN); err != nil {
		return err
	}

	if err := clearCopyPending(ctx, exec, c.cfg.SlotName); err != nil {
		return err
	}

	if err := clearDivergence(ctx, exec, plan.names); err != nil {
		return err
	}

	c.pipeline.ClearRecreated(plan.names)
	c.pipeline.recordCopiedAlgorithm()

	return saveMaskingState(ctx, exec, c.pipeline.ExportState())
}

// ErrTruncateBlocked is returned when a truncating copy cannot empty exactly the tables it fills: a
// target table outside the copy references a copied table by foreign key, or a partition or
// inheritance child only the target has, under a copied table, has rows; retrying cannot fix it.
var ErrTruncateBlocked = errors.New("force_resync cannot truncate the copied tables")

// ErrStreamTruncateBlocked is returned when a TRUNCATE from the stream cannot be applied because a
// target table the stream does not truncate references a truncated table by foreign key; retrying
// cannot fix it.
var ErrStreamTruncateBlocked = errors.New("a source TRUNCATE cannot be applied on the target")

// foreignKeyRef is a target foreign key from a table outside a truncate to a truncated table.
type foreignKeyRef struct {
	referencing string
	referenced  string
}

const outsideReferencesQuery = `
select distinct rn.nspname, rc.relname, fn.nspname, fc.relname
from pg_catalog.pg_constraint con
join pg_catalog.pg_class rc on rc.oid = con.conrelid
join pg_catalog.pg_namespace rn on rn.oid = rc.relnamespace
join pg_catalog.pg_class fc on fc.oid = con.confrelid
join pg_catalog.pg_namespace fn on fn.oid = fc.relnamespace
where con.contype = 'f'
  and (fn.nspname, fc.relname) in (select s, t from unnest($1::text[], $2::text[]) as m(s, t))
  and (rn.nspname, rc.relname) not in (select s, t from unnest($1::text[], $2::text[]) as m(s, t))
order by 1, 2, 3, 4
`

func (c *Consumer) copySingleTable(
	ctx context.Context,
	srcTx pgx.Tx,
	dstTx pgx.Tx,
	tbl models.TableSchema,
) (int64, error) {
	qn := tbl.QualifiedName()
	activeCols := filterWritableColumns(c.engine.FilterActiveColumns(qn, tbl.Columns))

	if len(activeCols) == 0 {
		return 0, nil
	}

	selectCols := make([]string, len(activeCols))
	colNames := make([]string, len(activeCols))

	for i, col := range activeCols {
		colNames[i] = col.Name
		selectCols[i] = quoteIdent(col.Name)
	}

	// use ONLY so partitioned parents and classic-inheritance parents never duplicate child rows.
	query := fmt.Sprintf(
		"select %s from only %s",
		strings.Join(selectCols, ", "),
		quoteQualifiedTable(tbl.Schema, tbl.Name),
	)

	// the values are read in text format and not cast: that is what the output function of the type
	// writes, which pgoutput sends too, so copy and stream mask the same text. A cast to text can
	// write something else, and can be a function of the type owner that would run as the CDC role.
	rows, err := srcTx.Query(ctx, query, pgx.QueryResultFormats{pgx.TextFormatCode})
	if err != nil {
		return 0, sourceReadError(err, qn)
	}
	defer rows.Close()

	return c.streamMaskedCopyRows(ctx, rows, dstTx.Conn().PgConn(), tbl, colNames, initialCopyBatchSize)
}

func (c *Consumer) streamMaskedCopyRows(
	ctx context.Context,
	rows pgx.Rows,
	target copyStreamTarget,
	tbl models.TableSchema,
	colNames []string,
	batchSize int,
) (int64, error) {
	if batchSize <= 0 {
		batchSize = initialCopyBatchSize
	}

	qn := tbl.QualifiedName()
	meta := buildTableMeta(tbl)

	var (
		count     int64
		batchRows int
		batchCols []string
		copySQL   string
		buf       bytes.Buffer
	)

	flush := func() error {
		if batchRows == 0 {
			return nil
		}

		if _, copyErr := target.CopyFrom(ctx, &buf, copySQL); copyErr != nil {
			return rowWriteError(copyErr, "copy initial masked rows", qn)
		}

		count += int64(batchRows)
		batchRows = 0

		buf.Reset()

		return nil
	}

	for rows.Next() {
		rowMap := textRow(colNames, rows.RawValues())

		res, maskErr := c.pipeline.ProcessInitialRow(qn, rowMap)
		if maskErr != nil {
			return count, maskErr
		}

		if res.Excluded || len(res.MaskedNewRow) == 0 {
			continue
		}

		rowCols := writableRowColumns(res.MaskedNewRow, meta.GeneratedCols)
		if len(rowCols) == 0 {
			continue
		}

		if len(batchCols) == 0 {
			batchCols = rowCols
			copySQL = buildCopyFromSQL(tbl.Schema, tbl.Name, batchCols)
		}

		if !slices.Equal(batchCols, rowCols) {
			if err := flush(); err != nil {
				return count, err
			}

			batchCols = rowCols
			copySQL = buildCopyFromSQL(tbl.Schema, tbl.Name, batchCols)
		}

		writeCopyTextRow(&buf, batchCols, res.MaskedNewRow)

		batchRows++

		if batchRows >= batchSize {
			if err := flush(); err != nil {
				return count, err
			}
		}
	}

	if err := rows.Err(); err != nil {
		return count, sourceReadError(err, qn)
	}

	if err := flush(); err != nil {
		return count, err
	}

	return count, nil
}

func writableRowColumns(row map[string]any, generatedCols map[string]bool) []string {
	cols := make([]string, 0, len(row))

	for _, col := range sortedKeys(row) {
		if generatedCols != nil && generatedCols[strings.ToLower(col)] {
			continue
		}

		cols = append(cols, col)
	}

	return cols
}

func buildCopyFromSQL(schema, table string, cols []string) string {
	quotedCols := make([]string, len(cols))
	for i, col := range cols {
		quotedCols[i] = quoteIdent(col)
	}

	return fmt.Sprintf(
		"copy %s (%s) from stdin",
		quoteQualifiedTable(schema, table),
		strings.Join(quotedCols, ", "),
	)
}

// writeCopyTextRow encodes one masked row in PostgreSQL COPY text format (\t-delimited, \N for NULL).
func writeCopyTextRow(buf *bytes.Buffer, cols []string, row map[string]any) {
	for i, col := range cols {
		if i > 0 {
			buf.WriteByte('\t')
		}

		val := row[col]
		if val == nil {
			buf.WriteString(`\N`)
			continue
		}

		writeCopyTextValue(buf, val)
	}

	buf.WriteByte('\n')
}

func writeCopyTextValue(buf *bytes.Buffer, val any) {
	switch v := val.(type) {
	case string:
		writeEscapedCopyText(buf, v)
	case []byte:
		buf.WriteString(`\\x`)
		buf.WriteString(hex.EncodeToString(v))
	case bool:
		if v {
			buf.WriteByte('t')

			return
		}

		buf.WriteByte('f')
	case int:
		buf.WriteString(strconv.FormatInt(int64(v), 10))
	case int8:
		buf.WriteString(strconv.FormatInt(int64(v), 10))
	case int16:
		buf.WriteString(strconv.FormatInt(int64(v), 10))
	case int32:
		buf.WriteString(strconv.FormatInt(int64(v), 10))
	case int64:
		buf.WriteString(strconv.FormatInt(v, 10))
	case uint:
		buf.WriteString(strconv.FormatUint(uint64(v), 10))
	case uint8:
		buf.WriteString(strconv.FormatUint(uint64(v), 10))
	case uint16:
		buf.WriteString(strconv.FormatUint(uint64(v), 10))
	case uint32:
		buf.WriteString(strconv.FormatUint(uint64(v), 10))
	case uint64:
		buf.WriteString(strconv.FormatUint(v, 10))
	case float32:
		buf.WriteString(strconv.FormatFloat(float64(v), 'g', -1, copyFloat32BitSize))
	case float64:
		buf.WriteString(strconv.FormatFloat(v, 'g', -1, copyFloat64BitSize))
	case time.Time:
		writeEscapedCopyText(buf, v.Format(time.RFC3339Nano))
	default:
		writeEscapedCopyText(buf, fmt.Sprint(val))
	}
}

// writeEscapedCopyText writes s escaped for PostgreSQL COPY text format.
func writeEscapedCopyText(buf *bytes.Buffer, s string) {
	start := 0

	for i := 0; i < len(s); i++ {
		var esc string

		switch s[i] {
		case '\\':
			esc = `\\`
		case '\b':
			esc = `\b`
		case '\f':
			esc = `\f`
		case '\n':
			esc = `\n`
		case '\r':
			esc = `\r`
		case '\t':
			esc = `\t`
		case '\v':
			esc = `\v`
		default:
			continue
		}

		if i > start {
			buf.WriteString(s[start:i])
		}

		buf.WriteString(esc)

		start = i + 1
	}

	if start < len(s) {
		buf.WriteString(s[start:])
	}
}

// textRow names the text format values of one row; a nil value is NULL. The bytes are copied: they
// belong to the connection until the next row is read.
func textRow(names []string, values [][]byte) map[string]any {
	row := make(map[string]any, len(names))

	for i, name := range names {
		if values[i] == nil {
			row[name] = nil
			continue
		}

		row[name] = string(values[i])
	}

	return row
}

func filterWritableColumns(cols []models.ColumnSchema) []models.ColumnSchema {
	out := make([]models.ColumnSchema, 0, len(cols))

	for _, col := range cols {
		if col.Generated {
			continue
		}

		out = append(out, col)
	}

	return out
}
