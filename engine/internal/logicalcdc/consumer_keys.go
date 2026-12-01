/*
2026 © Postgres.ai
*/

package logicalcdc

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
)

// targetPrimaryKeyQuery lists the primary key constraint of the target table $1 and its columns.
const targetPrimaryKeyQuery = `
select con.conname::text, a.attname::text
from pg_catalog.pg_constraint con
join pg_catalog.unnest(con.conkey) with ordinality as k(attnum, ord) on true
join pg_catalog.pg_attribute a on a.attrelid = con.conrelid and a.attnum = k.attnum
where con.contype = 'p' and con.conrelid = pg_catalog.to_regclass($1)
order by k.ord
`

// uniqueIndexOnQuery tells whether the target table $1 has a unique index on exactly the columns $2,
// given sorted.
const uniqueIndexOnQuery = `
select exists (
    select 1
    from pg_catalog.pg_index i
    where i.indrelid = pg_catalog.to_regclass($1) and i.indisunique and i.indpred is null and i.indexprs is null
      and (
          select pg_catalog.array_agg(a.attname::text order by a.attname::text)
          from pg_catalog.pg_attribute a
          where a.attrelid = i.indrelid and a.attnum = any(i.indkey)
      ) = $2::text[]
)
`

// applyKeyChanges brings the primary keys of the target to those of the source. inStream allows
// dropping a key the source dropped; otherwise a key is only added.
func (c *Consumer) applyKeyChanges(ctx context.Context, tx pgx.Tx, changes []DDLChange, inStream bool) error {
	for _, ch := range changes {
		if ch.Kind != ddlKindAlterPrimaryKey || c.engine.IsTableExcluded(ch.Table) || c.inheritsKey(ch.Table) {
			continue
		}

		if err := c.applyPrimaryKey(ctx, tx, ch, inStream); err != nil {
			return err
		}
	}

	return nil
}

// inheritsKey reports whether the table is a partition whose key is that of the partitioned table.
func (c *Consumer) inheritsKey(table string) bool {
	tbl, ok := c.getTableSchema(table)
	if !ok || !tbl.IsPartition {
		return false
	}

	root, ok := c.getTableSchema(tbl.ParentTable)

	return ok && len(root.PrimaryKey) > 0
}

func (c *Consumer) applyPrimaryKey(ctx context.Context, tx pgx.Tx, ch DDLChange, inStream bool) error {
	exec := c.targetExec(tx)
	schema, name := originalSchemaTable(ch.OriginalSchema, ch.OriginalTable, ch.Table)
	table := quoteQualifiedTable(schema, name)

	exists, err := targetRelationExists(ctx, exec, table)
	if err != nil || !exists {
		return err
	}

	constraint, current, err := targetPrimaryKey(ctx, exec, table)
	if err != nil {
		return fmt.Errorf("read primary key of target %s: %w", ch.Table, err)
	}

	switch {
	case sameStringSliceCI(current, ch.KeyColumns):
		return nil
	// a key the source did not have is not the engine's to drop.
	case len(current) > 0 && (!inStream || !sameStringSliceCI(current, ch.PreviousKeyColumns)):
		return nil
	case len(current) > 0:
		if err := c.execTarget(ctx, tx, fmt.Sprintf("alter table %s drop constraint %s", table, quoteIdent(constraint))); err != nil {
			return fmt.Errorf("apply drop primary key on target %s: %w", ch.Table, err)
		}
	}

	masked := slices.ContainsFunc(ch.KeyColumns, func(col string) bool { return c.engine.IsColumnDropped(ch.Table, col) })
	if len(ch.KeyColumns) == 0 || masked {
		return nil
	}

	return c.addTargetKey(ctx, tx, ch, table)
}

// addTargetKey adds the primary key of ch to the target table. Rows written before a key column
// existed have no value in it, which a source rewrite gave them without any row change: the table
// then gets a unique index, which still refuses rows that collide, and is listed for a resync.
func (c *Consumer) addTargetKey(ctx context.Context, tx pgx.Tx, ch DDLChange, table string) error {
	quoted := make([]string, len(ch.KeyColumns))
	nulls := make([]string, len(ch.KeyColumns))

	for i, col := range ch.KeyColumns {
		quoted[i] = quoteIdent(col)
		nulls[i] = quoted[i] + " is null"
	}

	exec := c.targetExec(tx)
	columns := strings.Join(quoted, ", ")

	unfilled := fmt.Sprintf("select exists (select 1 from %s where %s)", table, strings.Join(nulls, " or "))

	missing, err := queryBool(ctx, exec, unfilled)
	if err != nil {
		return fmt.Errorf("check key values of target %s: %w", ch.Table, err)
	}

	if !missing {
		if err := c.execTarget(ctx, tx, fmt.Sprintf("alter table %s add primary key (%s)", table, columns)); err != nil {
			return rowWriteError(err, "apply add primary key", ch.Table)
		}

		return nil
	}

	c.recordWarning(fmt.Sprintf("the primary key (%s) of %s is not created: rows written before it have no value in it; "+
		"a unique index takes its place, resync the table", strings.Join(ch.KeyColumns, ", "), ch.Table))
	c.pipeline.MarkPendingResync(ch.Table)

	sorted := slices.Clone(ch.KeyColumns)
	slices.Sort(sorted)

	indexed, err := queryBool(ctx, exec, uniqueIndexOnQuery, table, sorted)
	if err != nil || indexed {
		return err
	}

	if err := c.execTarget(ctx, tx, fmt.Sprintf("create unique index on %s (%s)", table, columns)); err != nil {
		return rowWriteError(err, "apply unique index for the primary key", ch.Table)
	}

	return nil
}

func targetPrimaryKey(ctx context.Context, exec targetExecutor, table string) (string, []string, error) {
	rows, err := exec.Query(ctx, targetPrimaryKeyQuery, table)
	if err != nil {
		return "", nil, err
	}

	var (
		constraint, column string
		columns            []string
	)

	if _, err := pgx.ForEachRow(rows, []any{&constraint, &column}, func() error {
		columns = append(columns, column)

		return nil
	}); err != nil {
		return "", nil, err
	}

	return constraint, columns, nil
}

func queryBool(ctx context.Context, exec targetExecutor, query string, args ...any) (bool, error) {
	rows, err := exec.Query(ctx, query, args...)
	if err != nil {
		return false, err
	}

	var result bool

	if _, err := pgx.ForEachRow(rows, []any{&result}, func() error { return nil }); err != nil {
		return false, err
	}

	return result, nil
}
