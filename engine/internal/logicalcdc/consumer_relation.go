/*
2026 © Postgres.ai
*/

package logicalcdc

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pglogrepl"
	"github.com/jackc/pgx/v5"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

// relationColumnsQuery reads the live columns of one relation with their attnum, type and whether
// its primary key has them.
const relationColumnsQuery = `
select a.attname, a.attnum::int, pg_catalog.format_type(a.atttypid, a.atttypmod), exists (
    select 1 from pg_catalog.pg_constraint con
    where con.conrelid = a.attrelid and con.contype = 'p' and a.attnum = any(con.conkey)
)
from pg_catalog.pg_attribute a
where a.attrelid = $1 and a.attnum > 0 and not a.attisdropped
`

// handleRelation caches a pgoutput RelationMessage. pgoutput sends one for a relation before its
// first change in a session and again after every invalidation of the relation, which every DDL on
// it causes, so the message precedes the first row written after a column was dropped and added
// again, even inside the transaction that did it. The source schema is read and applied before any
// row of the relation when syncForRelation finds it changed. A relation the source renamed since is
// handled under its current names (currentRelation). A relation id the live source no longer has is
// marked stale and its changes are skipped.
func (c *Consumer) handleRelation(ctx context.Context, tx pgx.Tx, msg *pglogrepl.RelationMessage) error {
	qn := models.NormalizeTableName(msg.Namespace, msg.RelationName)

	if c.sourceCtrlConn != nil {
		if err := c.syncForRelation(ctx, tx, qn, msg); err != nil {
			return err
		}
	}

	rel, err := c.relationOf(msg)
	if err != nil {
		return err
	}

	c.relations[msg.RelationID] = rel
	qn = rel.QualifiedName

	if !rel.Stale || c.engine.IsTableExcluded(qn) {
		return nil
	}

	if rel.Recreated {
		c.recordWarning(fmt.Sprintf("changes written to source table %s before it was dropped and created again are "+
			"skipped and counted; resync the table", qn))

		return nil
	}

	c.recordWarning(fmt.Sprintf("changes written to source table %s before it was dropped are skipped; the target "+
		"table is left as it is (informational)", qn))

	return nil
}

// syncForRelation reads and applies the source schema when the cached one no longer describes the
// relation of msg. Without a schema change the publication may still name partitions differently,
// so the hierarchy is checked again.
func (c *Consumer) syncForRelation(ctx context.Context, tx pgx.Tx, qn string, msg *pglogrepl.RelationMessage) error {
	changed, err := c.relationChanged(ctx, qn, msg)
	if err != nil {
		return err
	}

	if changed {
		return c.syncSchemaDeltaToTarget(ctx, tx)
	}

	return c.checkHierarchy(ctx)
}

// relationChanged reports whether msg names something the cached schema lacks or has another oid
// than it, the relation or a table above it has other parents, or the live columns of the relation
// no longer have their cached attnums. The attnums are compared on every message, the first one of
// a session included: a column dropped and added again keeps its name.
func (c *Consumer) relationChanged(ctx context.Context, qn string, msg *pglogrepl.RelationMessage) (bool, error) {
	if c.relationRequiresSchemaSync(qn, msg) {
		return true, nil
	}

	reparented, err := c.relationReparented(ctx, qn, msg.RelationID)
	if err != nil || reparented || c.engine.IsTableExcluded(qn) {
		return reparented, err
	}

	return c.relationColumnsRenewed(ctx, qn, msg.RelationID)
}

// relationColumnsRenewed reports whether the live columns of relation relID differ in name, attnum,
// type or primary key membership from the cached schema of qn. Without event triggers this is what
// shows a type or key change before the first row written after it.
func (c *Consumer) relationColumnsRenewed(ctx context.Context, qn string, relID uint32) (bool, error) {
	tbl, ok := c.getTableSchema(qn)
	if !ok {
		return true, nil
	}

	c.sourceCtrlMu.Lock()
	defer c.sourceCtrlMu.Unlock()

	rows, err := c.sourceCtrlConn.Query(ctx, relationColumnsQuery, relID)
	if err != nil {
		return false, fmt.Errorf("read live columns of %s: %w", qn, err)
	}

	live := make(map[string]int)
	types := make(map[string]string)

	var (
		name, dataType string
		attNum         int
		inKey          bool
		key            []string
	)

	if _, err := pgx.ForEachRow(rows, []any{&name, &attNum, &dataType, &inKey}, func() error {
		live[strings.ToLower(name)] = attNum
		types[strings.ToLower(name)] = dataType

		if inKey {
			key = append(key, strings.ToLower(name))
		}

		return nil
	}); err != nil {
		return false, fmt.Errorf("read live columns of %s: %w", qn, err)
	}

	return attnumsDiffer(tbl, live) || typesDiffer(tbl, types) || keyColumnsDiffer(tbl.PrimaryKey, key), nil
}

// typesDiffer reports whether a column of tbl has another type than live gives it by lowercase name.
func typesDiffer(tbl models.TableSchema, live map[string]string) bool {
	return slices.ContainsFunc(tbl.Columns, func(col models.ColumnSchema) bool {
		return !strings.EqualFold(col.DataType, live[strings.ToLower(strings.TrimSpace(col.Name))])
	})
}

// keyColumnsDiffer reports whether the primary key of the cached schema has other columns than the
// live one, given in any order and lowercased.
func keyColumnsDiffer(cached, live []string) bool {
	if len(cached) != len(live) {
		return true
	}

	return slices.ContainsFunc(cached, func(col string) bool { return !slices.Contains(live, strings.ToLower(col)) })
}

// attnumsDiffer reports whether live, the attnum of each live column by lowercase name, differs
// from the columns of tbl: a column added, dropped, or dropped and added again under its name.
// Columns of tbl without a known attnum are compared by name only.
func attnumsDiffer(tbl models.TableSchema, live map[string]int) bool {
	if len(live) != len(tbl.Columns) {
		return true
	}

	for _, col := range tbl.Columns {
		at, ok := live[strings.ToLower(strings.TrimSpace(col.Name))]
		if !ok || (col.AttNum != 0 && at != col.AttNum) {
			return true
		}
	}

	return false
}

// relationStaleness reports whether relation relID is not a live source table under qn, and
// whether the live source has another table under that name.
func (c *Consumer) relationStaleness(qn string, relID uint32) (bool, bool) {
	tbl, ok := c.getTableSchema(qn)
	if !ok {
		return true, false
	}

	if tbl.OID == 0 || tbl.OID == relID {
		return false, false
	}

	return true, true
}

// skipStaleChange skips a change of a relation the live source no longer has. Its rows are never
// evaluated by the masking pipeline: the columns and the table they belong to are gone, so no rule
// can be inferred and no hold recorded from them. A change of a table dropped and created again is
// counted in the divergence of the target table with the transaction it belongs to; one of a table
// that is gone is not, as that table exists only on the target.
func (c *Consumer) skipStaleChange(ctx context.Context, tx pgx.Tx, rel *relationInfo) error {
	if !rel.Recreated || c.engine.IsTableExcluded(rel.QualifiedName) {
		return nil
	}

	return c.recordTxDivergence(ctx, tx, rel.QualifiedName, tableDivergence{SkippedChanges: 1})
}
