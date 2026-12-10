//go:build integration
// +build integration

/*
2026 © Postgres.ai
*/

package logicalcdc

import (
	"context"
	"fmt"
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

const (
	cdcTestImage    = "postgres:17"
	cdcTestPassword = "cdc-test-pw"
	cdcTestSalt     = "cdc-test-salt"
	cdcTestWait     = 30 * time.Second
	cdcTestTick     = 100 * time.Millisecond
)

// cdcCluster is a PostgreSQL with logical WAL; every test uses its own databases and slots in it.
type cdcCluster struct{ host, port string }

// cdcDB is one database of the cluster with a superuser connection.
type cdcDB struct {
	t    *testing.T
	dsn  string
	conn *pgx.Conn
}

// runningCDC is a prepared consumer streaming in the background.
type runningCDC struct {
	consumer *Consumer
	cancel   context.CancelFunc
	done     chan struct{}
	err      error
}

func startCDCPostgres(ctx context.Context, t *testing.T) cdcCluster {
	t.Helper()

	logStrategy := wait.NewLogStrategy("database system is ready to accept connections")
	logStrategy.Occurrence = 2

	pg, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        cdcTestImage,
			ExposedPorts: []string{"5432/tcp"},
			Cmd:          []string{"postgres", "-c", "wal_level=logical", "-c", "max_replication_slots=32", "-c", "max_wal_senders=32"},
			Env:          map[string]string{"POSTGRES_PASSWORD": cdcTestPassword},
			WaitingFor:   logStrategy.WithStartupTimeout(time.Minute),
		},
		Started: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = pg.Terminate(context.Background()) })

	host, err := pg.Host(ctx)
	require.NoError(t, err)

	port, err := pg.MappedPort(ctx, "5432/tcp")
	require.NoError(t, err)

	return cdcCluster{host: host, port: port.Port()}
}

func (c cdcCluster) dsn(db string) string {
	return fmt.Sprintf("host=%s port=%s user=postgres password=%s dbname=%s sslmode=disable", c.host, c.port, cdcTestPassword, db)
}

func (c cdcCluster) connect(ctx context.Context, t *testing.T, dsn string) *pgx.Conn {
	t.Helper()

	conn, err := pgx.Connect(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close(context.Background()) })

	return conn
}

func (c cdcCluster) connectConfig(ctx context.Context, t *testing.T, cfg *pgx.ConnConfig) *pgx.Conn {
	t.Helper()

	conn, err := pgx.ConnectConfig(ctx, cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close(context.Background()) })

	return conn
}

// createDB creates a database, runs settings on it as the postgres database user and only then
// connects, so database-level settings apply to the returned connection too.
func (c cdcCluster) createDB(ctx context.Context, t *testing.T, name string, settings ...string) *cdcDB {
	t.Helper()

	admin := c.connect(ctx, t, c.dsn("postgres"))

	for _, stmt := range append([]string{"create database " + name}, settings...) {
		_, err := admin.Exec(ctx, stmt)
		require.NoError(t, err, stmt)
	}

	dsn := c.dsn(name)

	return &cdcDB{t: t, dsn: dsn, conn: c.connect(ctx, t, dsn)}
}

func (d *cdcDB) exec(statements ...string) {
	d.t.Helper()

	for _, stmt := range statements {
		_, err := d.conn.Exec(context.Background(), stmt)
		require.NoError(d.t, err, stmt)
	}
}

// values returns the single text column of query, one entry per row.
func (d *cdcDB) values(query string) ([]string, error) {
	rows, err := d.conn.Query(context.Background(), query)
	if err != nil {
		return nil, err
	}

	return pgx.CollectRows(rows, pgx.RowTo[string])
}

func (d *cdcDB) list(query string) []string {
	d.t.Helper()

	got, err := d.values(query)
	require.NoError(d.t, err, query)

	return got
}

func (d *cdcDB) scalar(query string) string {
	d.t.Helper()

	got := d.list(query)
	require.Len(d.t, got, 1, query)

	return got[0]
}

func cdcTestConfig(src, dst *cdcDB, slot string) ConsumerConfig {
	return ConsumerConfig{
		SourceDSN: src.dsn, TargetDSN: dst.dsn, SlotName: slot, PublicationName: slot + "_pub",
		CreatePublication: true, CreateSlot: true, RunInitialCopy: true, InstallDDLEventTrigger: true,
		MaskingConfig: &models.MaskingConfig{Version: "1", SaltEnv: "SALT"}, MaskingSalt: cdcTestSalt,
	}
}

// prepareCDC runs Prepare and closes the consumer's connections when the test ends.
func prepareCDC(ctx context.Context, t *testing.T, cfg ConsumerConfig) (*Consumer, error) {
	t.Helper()

	consumer, err := NewConsumer(cfg, nil)
	require.NoError(t, err)
	t.Cleanup(func() { consumer.closeConnections(context.Background()) })

	return consumer, consumer.Prepare(ctx)
}

func streamCDC(ctx context.Context, t *testing.T, cfg ConsumerConfig) *runningCDC {
	t.Helper()

	consumer, err := prepareCDC(ctx, t, cfg)
	require.NoError(t, err)

	return runCDC(ctx, t, consumer)
}

// runCDC runs a prepared consumer in the background until the test ends.
func runCDC(ctx context.Context, t *testing.T, consumer *Consumer) *runningCDC {
	t.Helper()

	runCtx, cancel := context.WithCancel(ctx)
	running := &runningCDC{consumer: consumer, cancel: cancel, done: make(chan struct{})}

	go func() {
		defer close(running.done)

		running.err = consumer.Run(runCtx)
	}()

	t.Cleanup(running.stop)

	return running
}

func (r *runningCDC) stop() {
	r.cancel()
	<-r.done
}

// waitFor polls query on db until it returns want, failing at once when the stream has ended.
func (r *runningCDC) waitFor(t *testing.T, db *cdcDB, query string, want ...string) {
	t.Helper()

	deadline := time.Now().Add(cdcTestWait)

	for {
		got, err := db.values(query)
		if err == nil && assert.ObjectsAreEqual(want, got) {
			return
		}

		select {
		case <-r.done:
			require.FailNowf(t, "the stream ended", "error: %v; %s returned %q (%v)", r.err, query, got, err)
		default:
		}

		if time.Now().After(deadline) {
			require.FailNowf(t, "timed out", "%s returned %q (%v), want %q", query, got, err, want)
		}

		time.Sleep(cdcTestTick)
	}
}

func TestCDCCopiesAndStreams_Integration(t *testing.T) {
	ctx := context.Background()
	cluster := startCDCPostgres(ctx, t)
	src := cluster.createDB(ctx, t, "base_src")
	dst := cluster.createDB(ctx, t, "base_dst")

	src.exec("create table items (id int primary key, note text)", "insert into items values (1, 'copied')")

	running := streamCDC(ctx, t, cdcTestConfig(src, dst, "base_slot"))
	src.exec("insert into items values (2, 'streamed')", "update items set note = 'changed' where id = 1")

	running.waitFor(t, dst, "select id || ':' || note from items order by id", "1:changed", "2:streamed")
}

func TestTargetExpressionsDuringCopyAndStream_Integration(t *testing.T) {
	ctx := context.Background()
	cluster := startCDCPostgres(ctx, t)
	src, dst := newPair(ctx, t, cluster, "expressions",
		"create schema auth",
		"create function auth.uid() returns int language sql immutable as 'select 42'",
		"create table items (id int primary key, score int default abs(-10), owner int default auth.uid(), created_at timestamptz default now(), serial_id serial)",
		"insert into items values (1, -2, 42)",
		"alter table items add constraint score_positive check (score > 0) not valid",
		"alter table items add constraint owner_valid check (owner = auth.uid())",
	)

	cfg := cdcTestConfig(src, dst, "expressions_slot")
	running := streamCDC(ctx, t, cfg)
	assert.Equal(t, "-2", dst.scalar("select score::text from items"))
	assert.Equal(t, []string{"score_positive:false"}, dst.list(
		"select conname || ':' || convalidated::text from pg_constraint where conrelid='items'::regclass and contype='c'"))
	assert.Equal(t, []string{"score"}, dst.list(
		"select column_name::text from information_schema.columns where table_name='items' and column_default is not null"))
	assert.Contains(t, dst.scalar("select column_default from information_schema.columns where table_name='items' and column_name='score'"), "abs(")

	src.exec(
		"alter table items alter column score set default auth.uid()",
		"alter table items add constraint id_positive check (id > 0)",
		"insert into items (id) values (2)",
	)
	running.waitFor(t, dst, "select score::text from items where id=2", "42")
	alerts := strings.Join(running.consumer.Status().Alerts, "\n")
	assert.Contains(t, alerts, "skipped DEFAULT on public.items.owner")
	assert.Contains(t, alerts, "skipped DEFAULT on public.items.created_at")
	assert.Contains(t, alerts, "skipped DEFAULT on public.items.serial_id")
	assert.Contains(t, alerts, "skipped DEFAULT on public.items.score")
	assert.Contains(t, alerts, "skipped CHECK owner_valid on public.items")
	assert.Contains(t, alerts, "CHECK id_positive on public.items changed on the source")

	running.stop()
	cfg.ForceResync = true
	_, err := prepareCDC(ctx, t, cfg)
	require.NoError(t, err)
	assert.Equal(t, []string{"-2", "42"}, dst.list("select score::text from items order by id"))
	assert.Equal(t, "false", dst.scalar("select convalidated::text from pg_constraint where conrelid='items'::regclass and conname='score_positive'"))
}
