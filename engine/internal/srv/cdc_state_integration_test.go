//go:build integration
// +build integration

/*
2026 © Postgres.ai
*/

package srv

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/gorilla/mux"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/mw"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const cdcStopTestImage = "postgres:17-alpine"

func startCDCStopPostgres(ctx context.Context, t *testing.T) string {
	t.Helper()

	logStrategy := wait.NewLogStrategy("database system is ready to accept connections")
	logStrategy.Occurrence = 2

	pg, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        cdcStopTestImage,
			ExposedPorts: []string{"5432/tcp"},
			Cmd:          []string{"postgres", "-c", "wal_level=logical"},
			Env:          map[string]string{"POSTGRES_PASSWORD": "cdc-stop-test-pw"},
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

	return fmt.Sprintf("host=%s port=%s user=postgres dbname=postgres sslmode=disable", host, port.Port())
}

func TestCDCStopTearsDownFromTheStoredStart_Integration(t *testing.T) {
	ctx := context.Background()
	dsn := startCDCStopPostgres(ctx, t)
	t.Setenv("DBLAB_CDC_SOURCE_PASSWORD", "cdc-stop-test-pw")

	conn, err := pgx.Connect(ctx, dsn+" password=cdc-stop-test-pw")
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close(context.Background()) })

	for _, stmt := range []string{
		"select pg_create_logical_replication_slot('dblab_cdc_slot', 'pgoutput')",
		"create publication dblab_cdc_pub for all tables",
	} {
		_, err := conn.Exec(ctx, stmt)
		require.NoError(t, err, stmt)
	}

	count := func() (n int) {
		require.NoError(t, conn.QueryRow(ctx, "select (select count(*) from pg_replication_slots) + "+
			"(select count(*) from pg_publication)").Scan(&n))

		return n
	}

	// the engine restarted and did not resume: no consumer exists, only the stored start does.
	s, router, token := newCDCStateTestServer(t)
	require.NoError(t, writeCDCDesiredState(s.cdcStatePath, cdcDesiredState{
		Running: true, OmittedSecrets: []string{"masking_salt", "target_dsn"},
		Start: cdcStartRequest{SourceDSN: dsn, SourcePasswordEnv: "DBLAB_CDC_SOURCE_PASSWORD"},
	}))
	s.resumeCDC()

	rr := stopCDCRequest(t, router, token, `{"drop_slot":true,"drop_publication":true,"uninstall_ddl_trigger":true}`)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Zero(t, count(), "the slot and the publication are gone")

	_, ok, err := loadCDCDesiredState(s.cdcStatePath)
	require.NoError(t, err)
	assert.False(t, ok, "a completed teardown forgets the stored start")

	require.NoError(t, writeCDCDesiredState(s.cdcStatePath, cdcDesiredState{
		Start: cdcStartRequest{SourceDSN: dsn, SourcePasswordEnv: "DBLAB_CDC_SOURCE_PASSWORD"},
	}))
	rr = stopCDCRequest(t, router, token, `{"drop_slot":true,"drop_publication":true}`)
	assert.Equal(t, http.StatusOK, rr.Code, "what is already gone counts as removed: %s", rr.Body.String())
}

func TestCDCStopNeverDropsASlotTheStartRefused_Integration(t *testing.T) {
	ctx := context.Background()
	dsn := startCDCStopPostgres(ctx, t) + " password=cdc-stop-test-pw"
	t.Setenv("DBLAB_CDC_STATE_SALT", "env-salt")

	conn, err := pgx.Connect(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close(context.Background()) })

	// another consumer owns the slot.
	_, err = conn.Exec(ctx, "select pg_create_logical_replication_slot('taken_slot', 'pgoutput')")
	require.NoError(t, err)

	start := cdcStartRequest{
		SourceDSN: dsn, TargetDSN: dsn, SlotName: "taken_slot", CreateSlot: true,
		MaskingConfig: &models.MaskingConfig{Version: "1", SaltEnv: "DBLAB_CDC_STATE_SALT"},
	}
	cfg, err := cdcConsumerConfig(start)
	require.NoError(t, err)

	s, router, token := newCDCStateTestServer(t)
	_, err = s.CDCRunner().Start(cfg)
	require.NoError(t, err)
	// the test DSN carries a password, which the engine would not store.
	require.NoError(t, writeCDCDesiredState(s.cdcStatePath, cdcDesiredState{Running: true, Start: start}))
	require.Eventually(t, func() bool { return s.CDCRunner().Status().State == "failed" }, time.Minute, 100*time.Millisecond)

	rr := stopCDCRequest(t, router, token, `{"drop_slot":true}`)
	assert.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())

	// after an engine restart the same request must not drop it either.
	restarted := &Server{Config: s.Config, cdcStatePath: s.cdcStatePath}
	restartedRouter := mux.NewRouter()
	restarted.registerMaskingRoutes(restartedRouter, mw.NewAuth(func() string { return token }, nil))
	restarted.resumeCDC()

	rr = stopCDCRequest(t, restartedRouter, token, `{"drop_slot":true}`)
	assert.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())

	var slots int

	require.NoError(t, conn.QueryRow(ctx, "select count(*) from pg_replication_slots where slot_name = 'taken_slot'").Scan(&slots))
	assert.Equal(t, 1, slots)
}
