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
	"github.com/jackc/pgx/v5/pgconn"

	"gitlab.com/postgres-ai/database-lab/v3/internal/masking"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

// runInitialCopy copies every table from the snapshot a newly created slot exported and commits
// the rows, the slot's consistent LSN as checkpoint, the cleared pending-copy mark, the cleared
// divergence of the copied tables and the masking state in one target transaction.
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

	defer func() { _ = srcTx.Rollback(context.Background()) }()

	setSnap := fmt.Sprintf("set transaction snapshot '%s'", strings.ReplaceAll(snapshotName, "'", "''"))
	if _, err := srcTx.Exec(ctx, setSnap); err != nil {
		return snapshotImportError(snapshotName, err)
	}

	// the schema is read on the connection of the snapshot transaction, inside the snapshot, so
	// the tables and columns copied are exactly those of the rows copied.
	snapSchema, err := IntrospectSchema(ctx, srcTx.Conn())
	if err != nil {
		return fmt.Errorf("introspect source schema in the copy snapshot: %w", err)
	}

	if err := c.lockCopiedTables(ctx, srcTx, snapSchema); err != nil {
		return err
	}

	// what was renamed since Prepare read the schema is renamed before the target is read.
	c.indexSchema(snapSchema)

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

	defer func() { _ = dstTx.Rollback(context.Background()) }()

	plan, err := c.copyPlanFromSnapshot(ctx, dstTx, snapSchema, targetSchema)
	if err != nil {
		return err
	}

	if c.truncateBeforeCopy && len(plan.members) > 0 {
		if err := truncateCopiedTables(ctx, dstTx, plan.members); err != nil {
			return err
		}
	}

	var totalRows int64

	for _, tbl := range plan.tables {
		copied, copyErr := c.copySingleTable(ctx, srcTx, dstTx, tbl)
		if copyErr != nil {
			return copyErr
		}

		totalRows += copied
	}

	// a key the target lacks is added over the copied rows: before the truncate it could fail on old ones.
	if err := c.applyKeyChanges(ctx, dstTx, CatalogDiffFallback(targetSchema, snapSchema).Changes, false); err != nil {
		return err
	}

	if err := c.commitCopyState(ctx, dstTx, consistentLSN, plan); err != nil {
		return err
	}

	if err := dstTx.Commit(ctx); err != nil {
		return fmt.Errorf("commit initial copy: %w", err)
	}

	c.copyCommitted(consistentLSN, totalRows, plan)

	return nil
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
	tables  []models.TableSchema // copied, in FK load order
	members []models.TableSchema // every table the copy rewrites, partitioned tables included
	names   []string             // qualified names of members, whose divergence the copy clears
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
	c.indexSchema(snapSchema)

	_, drifts, err := c.pipeline.HandleSchemaSnapshot(snapSchema)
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

	onTarget, err := c.reconcileTargetSchema(ctx, dstTx, targetSchema, snapSchema)
	if err != nil {
		return copyPlan{}, err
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

	var plan copyPlan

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

	meta := buildTableMeta(tbl)

	var count int64

	for rows.Next() {
		rowMap := textRow(colNames, rows.RawValues())

		res, maskErr := c.pipeline.ProcessInitialRow(qn, rowMap)
		if maskErr != nil {
			return count, maskErr
		}

		if res.Excluded || len(res.MaskedNewRow) == 0 {
			continue
		}

		insertSQL, args, buildErr := buildInsertSQL(
			tbl.Schema,
			tbl.Name,
			res.MaskedNewRow,
			meta.GeneratedCols,
			meta.AlwaysIdentityCols,
		)
		if buildErr != nil {
			return count, buildErr
		}

		if _, execErr := dstTx.Exec(ctx, insertSQL, args...); execErr != nil {
			return count, rowWriteError(execErr, "insert initial masked row", qn)
		}

		count++
	}

	if err := rows.Err(); err != nil {
		return count, sourceReadError(err, qn)
	}

	return count, nil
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
