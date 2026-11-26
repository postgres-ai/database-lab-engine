/*
2026 © Postgres.ai
*/

package upgrade

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// PgxExecutor adapts a pgx connection to PGExecutor. Statements run over the extended protocol
// (QueryExecModeExec) with text-formatted parameters and results so that string parameters take
// the type the server infers for them while PostgreSQL strictly rejects multi-statement strings.
type PgxExecutor struct {
	Conn *pgx.Conn
}

// Exec runs a statement and discards its result.
func (p PgxExecutor) Exec(ctx context.Context, sql string, args ...any) error {
	_, err := p.Conn.Exec(ctx, sql, extended(args)...)
	return err
}

// QueryStrings returns every row with each column in text form.
// NULL becomes an empty string.
func (p PgxExecutor) QueryStrings(ctx context.Context, sql string, args ...any) ([][]string, error) {
	rows, err := p.Conn.Query(ctx, sql, extended(args)...)
	if err != nil {
		return nil, err
	}

	defer rows.Close()

	var out [][]string

	for rows.Next() {
		raw := rows.RawValues()
		row := make([]string, len(raw))

		for i, v := range raw {
			row[i] = string(v)
		}

		out = append(out, row)
	}

	return out, rows.Err()
}

func extended(args []any) []any {
	return append([]any{pgx.QueryExecModeExec}, args...)
}
