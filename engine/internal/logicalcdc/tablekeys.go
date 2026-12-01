/*
2026 © Postgres.ai
*/

package logicalcdc

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

// ErrMissingTargetType is returned when the engine creates a table or a column whose type the target
// does not have in the schema the source has it in; retrying cannot fix it.
var ErrMissingTargetType = errors.New("a source column type does not exist on the target")

// ErrKeyNotUnique is returned when an UPDATE or DELETE that finds its row by an exact key matches
// more than one target row; the transaction is rolled back and retrying cannot fix it.
var ErrKeyNotUnique = errors.New("a row key matched more than one target row")

const (
	sqlStateUndefinedObject   = "42704"
	sqlStateInvalidSchemaName = "3F000"
	sqlStateUniqueViolation   = "23505"
)

// keyIndexStateQuery tells whether an index name is free in the table's schema ('free'), already an
// index of that table ('present'), or taken by another relation ('taken').
const keyIndexStateQuery = `
select case
    when pg_catalog.to_regclass($1) is null then 'free'
    when exists (
        select 1 from pg_catalog.pg_index i
        where i.indexrelid = pg_catalog.to_regclass($1) and i.indrelid = pg_catalog.to_regclass($2)
    ) then 'present'
    else 'taken'
end
`

// tableKeyIndexes returns the unique indexes of tbl that the apply relies on and that a table the
// engine creates must have: without a primary key, the first one, which refuses rows that collide
// after masking, and the one whose columns find the row of an UPDATE or DELETE (buildTableMeta).
// Only their key columns are used. A partition gets them from its partitioned table.
func tableKeyIndexes(tbl models.TableSchema) []models.UniqueConstraint {
	if len(tbl.PrimaryKey) > 0 || tbl.IsPartition {
		return nil
	}

	meta := buildTableMeta(tbl)

	var out []models.UniqueConstraint

	for _, cols := range [][]string{meta.UniqueCols, meta.KeyCols} {
		if len(cols) == 0 {
			continue
		}

		idx := slices.IndexFunc(tbl.UniqueConstraints, func(uc models.UniqueConstraint) bool { return slices.Equal(uc.Columns, cols) })
		if idx < 0 || slices.ContainsFunc(out, func(uc models.UniqueConstraint) bool { return slices.Equal(uc.Columns, cols) }) {
			continue
		}

		out = append(out, tbl.UniqueConstraints[idx])
	}

	return out
}

// createKeyIndexes creates, in the same transaction as the table, the unique indexes the apply
// relies on (tableKeyIndexes). An index keeps its source name when that name is free in the schema;
// when another relation has it, PostgreSQL picks a free one. An index of that name already on the
// table is left as it is.
func (c *Consumer) createKeyIndexes(ctx context.Context, tx pgx.Tx, tbl models.TableSchema) error {
	exec := c.targetExec(tx)
	table := quoteQualifiedTable(tbl.Schema, tbl.Name)

	for _, uc := range tableKeyIndexes(tbl) {
		state, err := keyIndexState(ctx, exec, quoteQualifiedTable(tbl.Schema, uc.Name), table)
		if err != nil {
			return fmt.Errorf("look up index name %s for %s: %w", uc.Name, tbl.QualifiedName(), err)
		}

		if state == "present" {
			continue
		}

		if err := c.execTarget(ctx, tx, buildKeyIndexSQL(tbl, uc, state == "free")); err != nil {
			return fmt.Errorf("create unique index %s on target %s: %w", uc.Name, tbl.QualifiedName(), err)
		}
	}

	return nil
}

func keyIndexState(ctx context.Context, exec targetExecutor, index, table string) (string, error) {
	rows, err := exec.Query(ctx, keyIndexStateQuery, index, table)
	if err != nil {
		return "", err
	}

	state := "taken"

	if _, err := pgx.ForEachRow(rows, []any{&state}, func() error { return nil }); err != nil {
		return "", err
	}

	return state, nil
}

func buildKeyIndexSQL(tbl models.TableSchema, uc models.UniqueConstraint, named bool) string {
	cols := make([]string, len(uc.Columns))
	for i, col := range uc.Columns {
		cols[i] = quoteIdent(col)
	}

	name := ""
	if named {
		name = "if not exists " + quoteIdent(uc.Name) + " "
	}

	return fmt.Sprintf("create unique index %son %s (%s)", name, quoteQualifiedTable(tbl.Schema, tbl.Name), strings.Join(cols, ", "))
}

func isUndefinedObject(err error) bool {
	var pgErr *pgconn.PgError

	return errors.As(err, &pgErr) && pgErr.Code == sqlStateUndefinedObject
}

// targetDDLError wraps an error of DDL the engine runs on the target for table. A type the target
// does not have (SQLSTATE 42704), or a type whose schema it does not have (3F000), is permanent and
// named.
func targetDDLError(err error, what, table string) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && (pgErr.Code == sqlStateUndefinedObject || pgErr.Code == sqlStateInvalidSchemaName) {
		return fmt.Errorf("%w: %s on target %s failed: %s; create the type (or install the extension that provides "+
			"it) on the target, in the same schema as on the source, then start again",
			ErrMissingTargetType, what, table, pgErr.Message)
	}

	return fmt.Errorf("%s on target %s: %w", what, table, err)
}

// rowWriteError wraps an error of writing a masked row into table. A unique violation is a collision:
// nothing is merged into the row the target has, and the operator has to resolve it.
func rowWriteError(err error, what, table string) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == sqlStateUniqueViolation {
		return fmt.Errorf("%w: %s on %s: %w; a masking rule on a key or unique column gives different source values "+
			"the same masked value, or the target already had the row. Give the column a transform that keeps values "+
			"distinct, then resync with force_resync and run_initial_copy", ErrKeyCollision, what, table, err)
	}

	return fmt.Errorf("%s on %s: %w", what, table, err)
}

// keyNotUniqueError reports an exact-key UPDATE or DELETE that matched more than one target row.
// Masking cannot tell reliably whether a rule on a key column maps distinct values to distinct
// values, so the apply checks what the statement did instead of refusing rules up front.
func keyNotUniqueError(op, table string, keyCols []string, affected int64) error {
	return fmt.Errorf("%w: masked %s on %s matched %d target rows by its key (%s); the transaction is rolled back. "+
		"The key is not unique on the target: give the table a unique index on those columns, or a masking rule on a "+
		"key column maps different source values to one; fix it and resync the table",
		ErrKeyNotUnique, op, table, affected, strings.Join(keyCols, ", "))
}
