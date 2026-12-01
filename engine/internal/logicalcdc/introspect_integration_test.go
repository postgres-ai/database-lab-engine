//go:build integration
// +build integration

/*
2026 © Postgres.ai
*/

package logicalcdc

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIntrospectionSeesOneSnapshot_Integration(t *testing.T) {
	ctx := context.Background()
	cluster := startCDCPostgres(ctx, t)
	src := cluster.createDB(ctx, t, "snapshot_src")
	src.exec("create table doomed (id int primary key, note text unique)", "create table kept (id int primary key)")

	hook := &queryHook{match: "a.attname as column_name", run: func() { src.exec("drop table doomed") }}

	cfg, err := pgx.ParseConfig(src.dsn)
	require.NoError(t, err)

	cfg.Tracer = hook

	conn, err := pgx.ConnectConfig(ctx, cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close(context.Background()) })

	schema, err := IntrospectSchema(ctx, conn)

	require.NoError(t, err)
	require.True(t, hook.fired)

	columns := make(map[string]int)
	keys := make(map[string][]string)

	for _, tbl := range schema.Tables {
		columns[tbl.QualifiedName()] = len(tbl.Columns)
		keys[tbl.QualifiedName()] = tbl.PrimaryKey
	}

	assert.Equal(t, map[string]int{"public.doomed": 2, "public.kept": 1}, columns)
	assert.Equal(t, []string{"id"}, keys["public.doomed"])
	assert.Equal(t, "idle", txState(conn), "the connection is left without a transaction")
}

func txState(conn *pgx.Conn) string {
	if conn.PgConn().TxStatus() == 'I' {
		return "idle"
	}

	return "in a transaction"
}
