/*
2026 © Postgres.ai
*/

package logicalcdc

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pglogrepl"
	"github.com/jackc/pgx/v5"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

// relationColumnsQuery reads the live columns of one relation with their attnum.
const relationColumnsQuery = `
select a.attname, a.attnum::int
from pg_catalog.pg_attribute a
where a.attrelid = $1 and a.attnum > 0 and not a.attisdropped
`

// handleRelation caches a pgoutput RelationMessage. pgoutput sends one for a relation before its
// first change in a session and again after every invalidation of the relation, which every DDL on
// it causes, so the message precedes the first row written after a column was dropped and added
// again, even inside the transaction that did it. When the message names something the cached
// schema lacks, has another oid than it, or repeats in the session and the relation's live columns
// no longer have their cached attnums, the source schema is read and applied before any row of
// the relation, so the new-column policy sees a recreated column before its first value. A relation
// id the live source no longer has is marked stale and its changes are skipped.
func (c *Consumer) handleRelation(ctx context.Context, tx pgx.Tx, msg *pglogrepl.RelationMessage) error {
	qn := models.NormalizeTableName(msg.Namespace, msg.RelationName)
	_, repeated := c.relations[msg.RelationID]

	if c.sourceCtrlConn != nil {
		sync := c.relationRequiresSchemaSync(qn, msg)

		if !sync && repeated && !c.engine.IsTableExcluded(qn) {
			renewed, err := c.relationColumnsRenewed(ctx, qn, msg.RelationID)
			if err != nil {
				return err
			}

			sync = renewed
		}

		if sync {
			if err := c.syncSchemaDeltaToTarget(ctx, tx); err != nil {
				return err
			}
		}
	}

	meta, _ := c.getTableMeta(qn)
	rel := buildRelationInfo(msg, meta)
	rel.Stale, rel.Recreated = c.relationStaleness(qn, msg.RelationID)
	c.relations[msg.RelationID] = rel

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

// relationColumnsRenewed reports whether the live columns of relation relID differ in name or
// attnum from the cached schema of qn.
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

	var (
		name   string
		attNum int
	)

	if _, err := pgx.ForEachRow(rows, []any{&name, &attNum}, func() error {
		live[strings.ToLower(name)] = attNum

		return nil
	}); err != nil {
		return false, fmt.Errorf("read live columns of %s: %w", qn, err)
	}

	return attnumsDiffer(tbl, live), nil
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
