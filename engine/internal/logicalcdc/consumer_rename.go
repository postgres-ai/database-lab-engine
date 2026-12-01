/*
2026 © Postgres.ai
*/

package logicalcdc

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/jackc/pglogrepl"
	"github.com/jackc/pgx/v5"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

// temporaryNamePrefix names tables and columns between the two phases of a rename, so that names can
// be swapped.
const temporaryNamePrefix = "dblab_cdc_renaming_"

const relationExistsQuery = `select pg_catalog.to_regclass($1) is not null`

const targetColumnNamesQuery = `
select a.attname::text
from pg_catalog.pg_attribute a
where a.attrelid = pg_catalog.to_regclass($1) and a.attnum > 0 and not a.attisdropped
`

// sourceIdentity names the source database: the system identifier of its cluster and the oid of the
// database. Table oids, by which renames are told, are comparable only within it.
func (c *Consumer) sourceIdentity(ctx context.Context) (string, error) {
	system, err := pglogrepl.IdentifySystem(ctx, c.replConn)
	if err != nil {
		return "", fmt.Errorf("identify the source cluster: %w", err)
	}

	return sourceDatabaseID(ctx, c.sourceCtrlConn, system.SystemID)
}

// sourceDatabaseID names the database conn is connected to, in the cluster with system identifier systemID.
func sourceDatabaseID(ctx context.Context, conn *pgx.Conn, systemID string) (string, error) {
	var database string

	const query = `select oid::text from pg_catalog.pg_database where datname = pg_catalog.current_database()`
	if err := conn.QueryRow(ctx, query).Scan(&database); err != nil {
		return "", fmt.Errorf("identify the source database: %w", err)
	}

	return systemID + "/" + database, nil
}

// followRenames brings the target, the masking state and the cached relations to the names the
// source renamed tables, columns and schemas to, comparing schema with what the pipeline knew. The
// state moves only once the target is renamed. With a transaction of the stream open the target is
// renamed inside it, otherwise in one of its own together with the state.
func (c *Consumer) followRenames(ctx context.Context, tx pgx.Tx, schema *models.DatabaseSchema) error {
	renames, err := c.pipeline.planRenames(schema)
	if err != nil || len(renames) == 0 {
		return err
	}

	move := func() {
		for _, warning := range c.pipeline.moveRenamed(schema, renames) {
			c.recordWarning(warning)
		}

		c.renameCachedDivergence(renames)
	}

	if tx == nil {
		if err := c.commitRenames(ctx, c.pipeline, move, renames); err != nil {
			return err
		}

		return c.remapRelations()
	}

	if err := c.renameTarget(ctx, tx, renames); err != nil {
		return err
	}

	c.txRenames = append(c.txRenames, renames)

	move()

	return c.remapRelations()
}

// commitRenames renames the target and saves the masking state of pipe in one transaction. move,
// when set, moves the state of pipe once the target is renamed.
func (c *Consumer) commitRenames(ctx context.Context, pipe *Pipeline, move func(), batches ...[]tableRename) error {
	var tx pgx.Tx

	if c.targetOverride == nil {
		started, err := c.targetConn.Begin(ctx)
		if err != nil {
			return fmt.Errorf("begin target rename: %w", err)
		}

		defer func() { _ = started.Rollback(context.Background()) }()

		tx = started
	}

	for _, renames := range batches {
		if err := c.renameTarget(ctx, tx, renames); err != nil {
			return err
		}
	}

	if move != nil {
		move()
	}

	if err := saveMaskingState(ctx, c.targetExec(tx), pipe.ExportState()); err != nil {
		return err
	}

	if tx == nil {
		return nil
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit target rename: %w", err)
	}

	return nil
}

// restoreTxRenames applies again, in a transaction of their own, the renames a rolled back
// transaction applied: the masking state in memory already names what they renamed.
func (c *Consumer) restoreTxRenames(ctx context.Context) error {
	batches := c.txRenames
	c.txRenames = nil

	if len(batches) == 0 {
		return nil
	}

	return c.commitRenames(ctx, c.pipeline, nil, batches...)
}

func (c *Consumer) renameTarget(ctx context.Context, tx pgx.Tx, renames []tableRename) error {
	exec := c.targetExec(tx)
	depth := func(r tableRename) int { return len(c.engine.Ancestors(r.to())) }

	if err := renameTargetTables(ctx, exec, renames); err != nil {
		return err
	}

	// a column renamed on a parent is renamed on its inheritance children with it, so parents go first.
	ordered := slices.Clone(renames)
	slices.SortStableFunc(ordered, func(a, b tableRename) int { return cmp.Compare(depth(a), depth(b)) })

	for _, r := range ordered {
		if err := renameTargetColumns(ctx, exec, r); err != nil {
			return err
		}
	}

	if err := renameDivergence(ctx, exec, renames); err != nil {
		return err
	}

	return c.forgetTargetMetadata(ctx, tx)
}

// renameTargetTables renames and moves the target tables. A table the target does not have under its
// former name is left alone. A new name another target table has stops CDC: nothing is dropped.
func renameTargetTables(ctx context.Context, exec targetExecutor, renames []tableRename) error {
	pending, err := targetTableRenames(ctx, exec, renames)
	if err != nil {
		return err
	}

	var statements []string

	for _, r := range pending {
		statements = append(statements, fmt.Sprintf("alter table %s rename to %s",
			quoteQualifiedTable(r.fromSchema, r.fromName), quoteIdent(temporaryTableName(r))))
	}

	for _, r := range pending {
		statements = append(statements, setSchemaStatements(r)...)
		statements = append(statements, fmt.Sprintf("alter table %s rename to %s",
			quoteQualifiedTable(r.toSchema, temporaryTableName(r)), quoteIdent(r.toName)))
	}

	return execRenames(ctx, exec, statements)
}

// targetTableRenames returns the renames of the tables the target has under their former names, and
// fails when another target relation has a new name. It changes nothing.
func targetTableRenames(ctx context.Context, exec targetExecutor, renames []tableRename) ([]tableRename, error) {
	var pending []tableRename

	leaving := make(map[string]bool, len(renames))

	for _, r := range renames {
		if !r.moved() {
			continue
		}

		exists, err := targetRelationExists(ctx, exec, quoteQualifiedTable(r.fromSchema, r.fromName))
		if err != nil {
			return nil, err
		}

		if exists {
			pending = append(pending, r)
			leaving[quoteQualifiedTable(r.fromSchema, r.fromName)] = true
		}
	}

	for _, r := range pending {
		name := quoteQualifiedTable(r.toSchema, r.toName)

		taken, err := targetRelationExists(ctx, exec, name)
		if err != nil {
			return nil, err
		}

		if taken && !leaving[name] {
			return nil, fmt.Errorf("%w: the source renamed %s to %s, and the target has another relation named %s; drop "+
				"or rename it on the target, then start again", ErrRenameNotApplicable, r.from(), r.to(), r.to())
		}
	}

	return pending, nil
}

// setSchemaStatements moves a temporarily named table to its new schema.
func setSchemaStatements(r tableRename) []string {
	if r.fromSchema == r.toSchema {
		return nil
	}

	move := fmt.Sprintf("alter table %s set schema %s",
		quoteQualifiedTable(r.fromSchema, temporaryTableName(r)), quoteIdent(r.toSchema))

	if create := buildCreateSchemaSQL(r.toSchema); create != "" {
		return []string{create, move}
	}

	return []string{move}
}

func temporaryTableName(r tableRename) string {
	return fmt.Sprintf("%s%d", temporaryNamePrefix, r.oid)
}

// renameTargetColumns renames the columns of a target table that has them under their former names.
// The columns of a partition follow the partitioned table.
func renameTargetColumns(ctx context.Context, exec targetExecutor, r tableRename) error {
	if r.partition || len(r.columns) == 0 {
		return nil
	}

	table := quoteQualifiedTable(r.toSchema, r.toName)

	pending, err := targetColumnRenames(ctx, exec, table, r)
	if err != nil {
		return err
	}

	var statements []string

	temporary := func(col columnRename) string { return fmt.Sprintf("%s%d", temporaryNamePrefix, col.attNum) }

	for _, col := range pending {
		statements = append(statements, buildRenameColumnSQL(table, col.from, temporary(col)))
	}

	for _, col := range pending {
		statements = append(statements, buildRenameColumnSQL(table, temporary(col), col.to))
	}

	return execRenames(ctx, exec, statements)
}

// targetColumnRenames returns the column renames of r that the target table, named table, has under
// their former names, and fails when another of its columns has a new name. It changes nothing.
func targetColumnRenames(ctx context.Context, exec targetExecutor, table string, r tableRename) ([]columnRename, error) {
	rows, err := exec.Query(ctx, targetColumnNamesQuery, table)
	if err != nil {
		return nil, fmt.Errorf("read target columns of %s: %w", r.to(), err)
	}

	existing := make(map[string]bool)

	var name string

	if _, err := pgx.ForEachRow(rows, []any{&name}, func() error {
		existing[name] = true

		return nil
	}); err != nil {
		return nil, fmt.Errorf("read target columns of %s: %w", r.to(), err)
	}

	pending := slices.DeleteFunc(slices.Clone(r.columns), func(col columnRename) bool { return !existing[col.from] })

	for _, col := range pending {
		leaving := slices.ContainsFunc(pending, func(other columnRename) bool { return other.from == col.to })
		if existing[col.to] && !leaving {
			return nil, fmt.Errorf("%w: the source renamed column %s of %s to %s, and the target table has another column "+
				"of that name; drop or rename it on the target, then start again",
				ErrRenameNotApplicable, col.from, r.to(), col.to)
		}
	}

	return pending, nil
}

func buildRenameColumnSQL(quotedTable, from, to string) string {
	return fmt.Sprintf("alter table %s rename column %s to %s", quotedTable, quoteIdent(from), quoteIdent(to))
}

func execRenames(ctx context.Context, exec targetExecutor, statements []string) error {
	for _, stmt := range statements {
		if _, err := exec.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("apply rename on target (%s): %w", stmt, err)
		}
	}

	return nil
}

func targetRelationExists(ctx context.Context, exec targetExecutor, quoted string) (bool, error) {
	rows, err := exec.Query(ctx, relationExistsQuery, quoted)
	if err != nil {
		return false, fmt.Errorf("look up target relation %s: %w", quoted, err)
	}

	var exists bool

	if _, err := pgx.ForEachRow(rows, []any{&exists}, func() error { return nil }); err != nil {
		return false, fmt.Errorf("look up target relation %s: %w", quoted, err)
	}

	return exists, nil
}

// renameDivergence moves the persisted divergence of renamed tables to their new names.
func renameDivergence(ctx context.Context, exec targetExecutor, renames []tableRename) error {
	from, to := renamedTableNames(renames)
	if len(from) == 0 {
		return nil
	}

	statements := []struct {
		sql  string
		args []any
	}{
		// what is left under a new name belongs to a table the source no longer has.
		{sql: `delete from _dblab_cdc.divergence where table_name = any($1) and not table_name = any($2)`, args: []any{to, from}},
		{sql: `update _dblab_cdc.divergence as d set table_name = ' ' || m.new_name
from unnest($1::text[], $2::text[]) as m(old_name, new_name) where d.table_name = m.old_name`, args: []any{from, to}},
		{sql: `update _dblab_cdc.divergence set table_name = pg_catalog.ltrim(table_name) where table_name like ' %'`},
	}

	for _, s := range statements {
		if _, err := exec.Exec(ctx, s.sql, s.args...); err != nil {
			return fmt.Errorf("rename the recorded divergence: %w", err)
		}
	}

	return nil
}

// renamedTableNames returns the former and new qualified names of the renamed tables.
func renamedTableNames(renames []tableRename) ([]string, []string) {
	var from, to []string

	for _, r := range renames {
		if r.from() != r.to() {
			from = append(from, r.from())
			to = append(to, r.to())
		}
	}

	return from, to
}

func (c *Consumer) renameCachedDivergence(renames []tableRename) {
	from, to := renamedTableNames(renames)

	c.mu.Lock()
	defer c.mu.Unlock()

	for _, counts := range []map[string]tableDivergence{c.divergence, c.txDivergence} {
		moved := make(map[string]tableDivergence, len(from))

		for i, name := range from {
			if d, ok := counts[name]; ok {
				moved[to[i]] = d
			}
		}

		for _, name := range from {
			delete(counts, name)
		}

		maps.Copy(counts, moved)
	}
}

// tableByOID returns the source table with oid as the source schema was last read.
func (c *Consumer) tableByOID(oid uint32) (models.TableSchema, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	for _, tbl := range c.schemaByQN {
		if tbl.OID != 0 && tbl.OID == oid {
			return tbl, true
		}
	}

	return models.TableSchema{}, false
}

// currentRelation returns msg naming the table and columns its values belong to now. A change written
// before a rename names the table and columns as they were then, while the target and the masking
// rules already follow the new names: the relation id tells the table, mapColumnNames the columns.
func (c *Consumer) currentRelation(msg *pglogrepl.RelationMessage) (*pglogrepl.RelationMessage, error) {
	tbl, ok := c.tableByOID(msg.RelationID)
	if !ok {
		return msg, nil
	}

	current := *msg
	current.Namespace, current.RelationName = tbl.Schema, tbl.Name

	if c.pipeline == nil || c.engine.IsTableExcluded(tbl.QualifiedName()) {
		return &current, nil
	}

	names := make([]string, len(msg.Columns))
	for i, col := range msg.Columns {
		names[i] = col.Name
	}

	mapped, err := mapColumnNames(names, tbl.Columns, c.pipeline.formerColumns(msg.RelationID))
	if err != nil {
		return nil, fmt.Errorf("%w: changes of %s.%s written before its columns were renamed cannot be applied: %w; "+
			"resync with force_resync and run_initial_copy", ErrRenameNotApplicable, msg.Namespace,
			strings.TrimSpace(msg.RelationName), err)
	}

	current.Columns = make([]*pglogrepl.RelationMessageColumn, len(msg.Columns))

	for i, col := range msg.Columns {
		renamed := *col
		renamed.Name = mapped[i]
		current.Columns[i] = &renamed
	}

	return &current, nil
}

// relationOf describes the relation of msg by what the source schema says about it now.
func (c *Consumer) relationOf(msg *pglogrepl.RelationMessage) (*relationInfo, error) {
	current, err := c.currentRelation(msg)
	if err != nil {
		return nil, err
	}

	qn := models.NormalizeTableName(current.Namespace, current.RelationName)
	meta, _ := c.getTableMeta(qn)
	rel := buildRelationInfo(current, meta)
	rel.wire = msg
	rel.Stale, rel.Recreated = c.relationStaleness(qn, msg.RelationID)

	return rel, nil
}

// remapRelations builds the cached relations again after a rename.
func (c *Consumer) remapRelations() error {
	for id, rel := range c.relations {
		if rel.wire == nil {
			continue
		}

		next, err := c.relationOf(rel.wire)
		if err != nil {
			return err
		}

		c.relations[id] = next
	}

	return nil
}

// forgetTargetMetadata drops what is cached about the target, which DDL changes: column types and
// operators, and the prepared statements whose parameter types they decided.
func (c *Consumer) forgetTargetMetadata(ctx context.Context, tx pgx.Tx) error {
	for _, rel := range c.relations {
		rel.TargetColumns = nil
	}

	if c.targetOverride != nil {
		return nil
	}

	conn := c.targetConn
	if tx != nil {
		conn = tx.Conn()
	}

	if conn == nil {
		return nil
	}

	if err := conn.DeallocateAll(ctx); err != nil {
		return fmt.Errorf("discard prepared statements of the target: %w", err)
	}

	return nil
}
