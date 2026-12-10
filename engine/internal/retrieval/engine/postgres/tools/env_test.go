/*
2026 © Postgres.ai
*/

package tools

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestFilterEnv(t *testing.T) {
	environ := []string{
		"PATH=/usr/local/bin:/usr/bin",
		"HOME=/root",
		"TZ=UTC",
		"LANG=C.UTF-8",
		"LC_ALL=C.UTF-8",
		"HTTP_PROXY=http://proxy.internal:3128",
		"HTTPS_PROXY=https://proxy.internal:3128",
		"NO_PROXY=localhost,127.0.0.1",
		"http_proxy=http://proxy.internal:3128",
		"https_proxy=https://proxy.internal:3128",
		"no_proxy=localhost",
		"SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt",
		"SSL_CERT_DIR=/etc/ssl/certs",
		"OS_AUTH_URL=https://swift.internal/v3",
		"OS_USERNAME=walg-swift",
		"SSH_AUTH_SOCK=/tmp/ssh-agent.sock",
		"PGPASSWORD=pg-secret",
		"PGSSLMODE=verify-full",
		"AWS_ACCESS_KEY_ID=AKIA123",
		"WALG_S3_PREFIX=s3://bucket",
		"DBLAB_REMOTE_CLOUD_TOKEN=super-secret-remote-token",
		"DBLAB_CDC_SOURCE_PASSWORD=cdc-secret",
		"DBLAB_VERIFICATION_TOKEN=admin-token",
		"OPENAI_API_KEY=sk-secret",
		"MALFORMED_ENTRY",
	}

	t.Run("base allowlist only drops secrets and job-specific vars", func(t *testing.T) {
		got := FilterEnv(environ)
		assert.Equal(t, []string{
			"PATH=/usr/local/bin:/usr/bin",
			"HOME=/root",
			"TZ=UTC",
			"LANG=C.UTF-8",
			"LC_ALL=C.UTF-8",
			"HTTP_PROXY=http://proxy.internal:3128",
			"HTTPS_PROXY=https://proxy.internal:3128",
			"NO_PROXY=localhost,127.0.0.1",
			"http_proxy=http://proxy.internal:3128",
			"https_proxy=https://proxy.internal:3128",
			"no_proxy=localhost",
			"SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt",
			"SSL_CERT_DIR=/etc/ssl/certs",
			"OS_AUTH_URL=https://swift.internal/v3",
			"OS_USERNAME=walg-swift",
			"SSH_AUTH_SOCK=/tmp/ssh-agent.sock",
		}, got)
	})

	t.Run("extra prefixes include PG and AWS while dropping DBLAB secrets", func(t *testing.T) {
		got := FilterEnv(environ, "PG", "AWS_")
		assert.Contains(t, got, "PATH=/usr/local/bin:/usr/bin")
		assert.Contains(t, got, "PGPASSWORD=pg-secret")
		assert.Contains(t, got, "PGSSLMODE=verify-full")
		assert.Contains(t, got, "AWS_ACCESS_KEY_ID=AKIA123")
		assert.NotContains(t, got, "WALG_S3_PREFIX=s3://bucket")
		assert.NotContains(t, got, "DBLAB_REMOTE_CLOUD_TOKEN=super-secret-remote-token")
		assert.NotContains(t, got, "DBLAB_CDC_SOURCE_PASSWORD=cdc-secret")
		assert.NotContains(t, got, "DBLAB_VERIFICATION_TOKEN=admin-token")
		assert.NotContains(t, got, "OPENAI_API_KEY=sk-secret")
	})
}
