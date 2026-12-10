/*
2020 © Postgres.ai
*/

package physical

import (
	"bytes"
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/resources"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/config/global"
)

func TestInitParamsExtraction(t *testing.T) {
	controlDataOutput := bytes.NewBufferString(`
wal_level setting:                    logical
wal_log_hints setting:                on
max_connections setting:              500
max_worker_processes setting:         8
max_prepared_xacts setting:           3
max_locks_per_xact setting:           128
track_commit_timestamp setting:       off
max_wal_senders setting:              15
`)

	expectedSettings := map[string]string{
		"max_connections":           "500",
		"max_locks_per_transaction": "128",
		"max_prepared_transactions": "3",
		"max_worker_processes":      "8",
		"track_commit_timestamp":    "off",
		"max_wal_senders":           "15",
	}

	settings, err := extractControlDataParams(context.Background(), controlDataOutput)

	require.Nil(t, err)
	assert.EqualValues(t, settings, expectedSettings)
}

func TestInitParamsExtraction_EmptyInput(t *testing.T) {
	settings, err := extractControlDataParams(context.Background(), bytes.NewBufferString(""))
	require.NoError(t, err)
	assert.Empty(t, settings)
}

func TestInitParamsExtraction_PartialData(t *testing.T) {
	controlDataOutput := bytes.NewBufferString(`
wal_level setting:                    replica
max_connections setting:              100
`)

	settings, err := extractControlDataParams(context.Background(), controlDataOutput)
	require.NoError(t, err)
	assert.Equal(t, "100", settings["max_connections"])
	assert.Len(t, settings, 1)
}

func TestInitParamsExtraction_CancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	controlDataOutput := bytes.NewBufferString(`
max_connections setting:              500
max_worker_processes setting:         8
`)

	settings, err := extractControlDataParams(ctx, controlDataOutput)
	assert.ErrorIs(t, err, context.Canceled)
	assert.Empty(t, settings)
}

func TestInitParamsExtraction_NoMatchingParams(t *testing.T) {
	controlDataOutput := bytes.NewBufferString(`
wal_level setting:                    logical
wal_log_hints setting:                on
some_other_param setting:             value
`)

	settings, err := extractControlDataParams(context.Background(), controlDataOutput)
	require.NoError(t, err)
	assert.Empty(t, settings)
}

func TestBuildSyncInstanceConfig_HealthCheckTargetsLocalSocket(t *testing.T) {
	r := &RestoreJob{
		fsPool:      &resources.Pool{MountDir: "/", PoolDirName: "pgdata"},
		globalCfg:   &global.Config{},
		engineProps: &global.EngineProps{},
		CopyOptions: CopyOptions{Envs: map[string]string{"PGHOST": "source.example.com", "PGPORT": "7432"}},
	}

	cfg, err := r.buildSyncInstanceConfig()
	require.NoError(t, err)
	assert.Equal(t, []string{"CMD-SHELL", "pg_isready -h /var/run/postgresql -p 5432 -U postgres -d postgres"}, cfg.Healthcheck.Test)
}

func TestRestoreJobReload_CustomOptions(t *testing.T) {
	r := &RestoreJob{fsPool: &resources.Pool{MountDir: "/", PoolDirName: "pgdata"}}

	err := r.Reload(map[string]interface{}{
		"tool": walgTool,
		"walg": map[string]interface{}{
			"backupName":    "LATEST",
			"customOptions": []interface{}{"--mask", "'base/*'"},
		},
		"pgbackrest": map[string]interface{}{
			"stanza":        "main",
			"customOptions": []interface{}{"--db-include=mydb"},
		},
	})
	require.NoError(t, err)

	assert.Equal(t, []string{"--mask", "'base/*'"}, r.WALG.CustomOptions)
	assert.Equal(t, []string{"--db-include=mydb"}, r.PgBackRest.CustomOptions)

	walgRestorer, err := r.getRestorer(nil, walgTool)
	require.NoError(t, err)
	assert.Equal(t, "wal-g backup-fetch /pgdata LATEST --mask 'base/*'", walgRestorer.GetRestoreCommand())

	pgBackRestRestorer, err := r.getRestorer(nil, pgbackrestTool)
	require.NoError(t, err)
	assert.Equal(t, "sudo -Eu postgres pgbackrest --type=standby --pg1-path=${PGDATA} --stanza=main restore "+
		"--recovery-option=restore_command='pgbackrest --pg1-path=${PGDATA} --stanza=main archive-get %f %p' --db-include=mydb",
		pgBackRestRestorer.GetRestoreCommand())
}

func TestPhysicalGetEnvironmentVariables_FiltersEngineSecrets(t *testing.T) {
	t.Setenv("DBLAB_REMOTE_CLOUD_TOKEN", "remote-secret")
	t.Setenv("DBLAB_CDC_SOURCE_PASSWORD", "cdc-secret")
	t.Setenv("DBLAB_VERIFICATION_TOKEN", "admin-secret")
	t.Setenv("TZ", "UTC")
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIA123")
	t.Setenv("WALG_S3_PREFIX", "s3://bucket")

	r := &RestoreJob{
		fsPool:      &resources.Pool{MountDir: "/", PoolDirName: "pgdata"},
		CopyOptions: CopyOptions{Envs: map[string]string{"CUSTOM_TOOL_OPT": "1"}},
	}

	envs := r.getEnvironmentVariables("pg-pwd")

	assert.Contains(t, envs, "TZ=UTC")
	assert.Contains(t, envs, "AWS_ACCESS_KEY_ID=AKIA123")
	assert.Contains(t, envs, "WALG_S3_PREFIX=s3://bucket")
	assert.Contains(t, envs, "POSTGRES_PASSWORD=pg-pwd")
	assert.Contains(t, envs, "CUSTOM_TOOL_OPT=1")
	assert.NotContains(t, envs, "DBLAB_REMOTE_CLOUD_TOKEN=remote-secret")
	assert.NotContains(t, envs, "DBLAB_CDC_SOURCE_PASSWORD=cdc-secret")
	assert.NotContains(t, envs, "DBLAB_VERIFICATION_TOKEN=admin-secret")
}
