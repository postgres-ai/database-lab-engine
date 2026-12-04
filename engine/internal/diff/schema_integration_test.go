//go:build integration
// +build integration

/*
2026 © Postgres.ai
*/

package diff

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const baseSchemaSQL = `
create type public.status as enum ('new', 'done');
create table public.users (id bigserial primary key, email varchar(100) not null, name text, age integer);
create table public.legacy (id int primary key);
create index users_name_idx on public.users (name);
alter table public.users enable row level security;
create policy users_read on public.users for select to public using (true);
create view public.active_users as select id, email, name from public.users;
create function public.user_count(min_age integer) returns bigint language sql as $$ select count(*) from public.users where age >= min_age $$;
`

const changedSchemaSQL = `
alter type public.status add value 'archived';
drop view public.active_users;
alter table public.users alter column email type varchar(50);
alter table public.users alter column name set not null;
alter table public.users alter column age set default 18;
alter table public.users add column created_at timestamptz not null default now();
alter table public.users add constraint users_email_key unique (email);
drop index public.users_name_idx;
create index users_email_lower_idx on public.users (lower(email)) where age > 0;
drop policy users_read on public.users;
create policy users_read_own on public.users as restrictive for select to public using (id > 0);
create policy users_read_all on public.users for select to public using (true);
create view public.active_users as select id, email from public.users;
drop function public.user_count(integer);
create function public.user_count(min_age bigint) returns bigint language sql as $$ select count(*) from public.users where age >= min_age $$;
drop table public.legacy;
create schema app;
create table app.orders (id int generated always as identity primary key, user_id bigint references public.users (id), total numeric(10,2) check (total >= 0));
create table public.open_table (id int);
create table public.tags (id serial primary key, label text);
`

const diffTestPassword = "diff-test-pw"

// diffTestDSN points the test at DIFF_TEST_DSN when it is set, and otherwise at a disposable
// PostgreSQL 17 container.
func diffTestDSN(ctx context.Context, t *testing.T) string {
	t.Helper()

	if dsn := os.Getenv("DIFF_TEST_DSN"); dsn != "" {
		return dsn
	}

	pg, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        "postgres:17",
			ExposedPorts: []string{"5432/tcp"},
			Env:          map[string]string{"POSTGRES_PASSWORD": diffTestPassword},
			WaitingFor: wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).
				WithStartupTimeout(time.Minute),
		},
		Started: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = pg.Terminate(context.Background()) })

	host, err := pg.Host(ctx)
	require.NoError(t, err)

	port, err := pg.MappedPort(ctx, "5432/tcp")
	require.NoError(t, err)

	return fmt.Sprintf("host=%s port=%s user=postgres password=%s dbname=postgres sslmode=disable",
		host, port.Port(), diffTestPassword)
}

func connectDB(t *testing.T, dsn, dbName string) *pgx.Conn {
	cfg, err := pgx.ParseConfig(dsn)
	require.NoError(t, err)

	cfg.Database = dbName

	conn, err := pgx.ConnectConfig(context.Background(), cfg)
	require.NoError(t, err)

	t.Cleanup(func() { _ = conn.Close(context.Background()) })

	return conn
}

func freshDB(t *testing.T, admin *pgx.Conn, dsn, name, setup string) *pgx.Conn {
	ctx := context.Background()

	_, err := admin.Exec(ctx, "drop database if exists "+name)
	require.NoError(t, err)
	_, err = admin.Exec(ctx, "create database "+name)
	require.NoError(t, err)

	t.Cleanup(func() { _, _ = admin.Exec(context.Background(), "drop database if exists "+name+" with (force)") })

	conn := connectDB(t, dsn, name)
	_, err = conn.Exec(ctx, setup)
	require.NoError(t, err)

	return conn
}

func applyMigration(t *testing.T, conn *pgx.Conn, migration string) {
	for _, stmt := range splitStatements(migration) {
		_, err := conn.Exec(context.Background(), stmt)
		require.NoError(t, err, stmt)
	}
}

var dollarTagRegexp = regexp.MustCompile(`\$(?:function|dblab(?:_\d+)?)\$`)

// splitStatements cuts the migration at statement-ending lines; every statement the generator
// emits ends a line with a semicolon outside of a function or do body.
func splitStatements(migration string) []string {
	var stmts []string

	var current strings.Builder

	activeTag := ""

	for _, line := range strings.Split(migration, "\n") {
		if strings.HasPrefix(line, "--") && current.Len() == 0 {
			continue
		}

		current.WriteString(line + "\n")

		for _, tag := range dollarTagRegexp.FindAllString(line, -1) {
			switch {
			case activeTag == "":
				activeTag = tag
			case activeTag == tag:
				activeTag = ""
			}
		}

		if activeTag == "" && strings.HasSuffix(strings.TrimSpace(line), ";") {
			stmts = append(stmts, current.String())
			current.Reset()
		}
	}

	return stmts
}

func TestDiffIntegration_MigrationConverges(t *testing.T) {
	ctx := context.Background()
	dsn := diffTestDSN(ctx, t)
	admin := connectDB(t, dsn, "postgres")

	src := freshDB(t, admin, dsn, "dblab_diff_it_src", baseSchemaSQL)
	dst := freshDB(t, admin, dsn, "dblab_diff_it_dst", baseSchemaSQL+changedSchemaSQL)

	_, err := dst.Exec(ctx, "insert into public.users (email, name) select 'u' || g, 'n' from generate_series(1, 25) g; analyze")
	require.NoError(t, err)

	req := models.DiffRequest{SourceCloneID: "src", TargetCloneID: "dst", IncludeData: true, IncludePostgREST: true}
	opts := InspectOptions{IncludeData: true, Stats: DefaultStatsOptions()}

	srcInspection, err := Inspect(ctx, src, opts)
	require.NoError(t, err)
	dstInspection, err := Inspect(ctx, dst, opts)
	require.NoError(t, err)

	resp := BuildResponse(req, srcInspection, dstInspection)
	require.True(t, resp.HasSchemaChanges)
	assert.True(t, resp.HasBreakingPostgREST)
	assert.Equal(t, 1, resp.Summary.TablesDropped)
	assert.Equal(t, 3, resp.Summary.TablesAdded)

	codes := map[string]bool{}
	for _, w := range resp.PostgRESTWarnings {
		codes[w.Code] = true
	}

	for _, code := range []string{CodeTableDropped, CodeColumnTypeNarrowed, CodeColumnDropped, CodeRPCSignatureChanged, CodePolicyRemoved,
		CodePolicyTightened, CodeRLSDisabled, CodeColumnNotNull} {
		assert.True(t, codes[code], code)
	}

	usersDelta := findDelta(resp.DataDeltas, "public", "users")
	require.NotNil(t, usersDelta)
	assert.Equal(t, int64(25), usersDelta.RowDelta)
	assert.True(t, usersDelta.Exact)

	t.Log(resp.MigrationSQL)

	applyMigration(t, src, resp.MigrationSQL)
	applyMigration(t, src, resp.MigrationSQL)

	migrated, err := Inspect(ctx, src, InspectOptions{})
	require.NoError(t, err)

	remaining := DiffSchemas(migrated.Schema, dstInspection.Schema)
	assert.True(t, remaining.IsEmpty(), "%+v", remaining)
}

func findDelta(deltas []models.TableDataDelta, schema, table string) *models.TableDataDelta {
	for i := range deltas {
		if deltas[i].Schema == schema && deltas[i].Table == table {
			return &deltas[i]
		}
	}

	return nil
}
