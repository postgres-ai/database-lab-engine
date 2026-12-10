/*
2026 © Postgres.ai
*/

package pgtool

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestPGControlDataConfig_FiltersHostSecrets(t *testing.T) {
	t.Setenv("DBLAB_REMOTE_PROD_TOKEN", "secret-remote-token")
	t.Setenv("DBLAB_CDC_SOURCE_PASSWORD", "secret-cdc-pass")
	t.Setenv("PGPASSWORD", "secret-pg-pass")
	t.Setenv("TZ", "UTC")

	cfg := pgControlDataConfig("/var/lib/dblab/data", 17)

	assert.Equal(t, []string{"/usr/lib/postgresql/17/bin/pg_controldata", "-D", "/var/lib/dblab/data"}, cfg.Cmd)
	assert.Contains(t, cfg.Env, "TZ=UTC")
	assert.NotContains(t, cfg.Env, "DBLAB_REMOTE_PROD_TOKEN=secret-remote-token")
	assert.NotContains(t, cfg.Env, "DBLAB_CDC_SOURCE_PASSWORD=secret-cdc-pass")
	assert.NotContains(t, cfg.Env, "PGPASSWORD=secret-pg-pass")
}
