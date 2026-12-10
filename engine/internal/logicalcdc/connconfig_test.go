/*
2026 © Postgres.ai
*/

package logicalcdc

import (
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

func TestReadConnSecretsFindsEverySpelling(t *testing.T) {
	cases := []struct {
		name    string
		connStr string
		want    connSecrets
	}{
		{"uri userinfo password", "postgres://app:s3cret@db/app", connSecrets{password: true}},
		{"uri password parameter", "postgres://app@db/app?password=s3cret", connSecrets{password: true}},
		{"uri upper-case parameter", "postgres://app@db/app?PASSWORD=s3cret", connSecrets{password: true}},
		{"uri second occurrence", "postgres://app@db/app?password=&password=s3cret", connSecrets{password: true}},
		{"uri sslpassword", "postgresql://app@db/app?SSLPassword=k3y", connSecrets{sslPassword: true}},
		{"uri empty password is no secret", "postgres://app@db/app?password=", connSecrets{}},
		{"uri without secrets", "postgres://app@db:5432/app?sslmode=require", connSecrets{}},
		{"uri that cannot be read", "postgres://app@db/app?password=%zz", connSecrets{password: true, sslPassword: true}},
		{"keyword password", "host=db user=app password=s3cret", connSecrets{password: true}},
		{"keyword quoted with spaces", "host=db password = 'with space' dbname=app", connSecrets{password: true}},
		{"keyword upper-case", "host=db PASSWORD=s3cret", connSecrets{password: true}},
		{"keyword sslpassword", "host=db sslpassword=k3y", connSecrets{sslPassword: true}},
		{"keyword password inside another value", "host=db application_name='password=x'", connSecrets{}},
		{"keyword without secrets", "host=db user=app dbname=app", connSecrets{}},
		{"keyword unterminated quote", "host=db password='s3cret", connSecrets{password: true, sslPassword: true}},
		{"keyword without value separator", "host=db password", connSecrets{password: true, sslPassword: true}},
		{"vertical tab separates pairs", "host=h\vpassword=secret", connSecrets{password: true}},
		{"form feed separates pairs", "host=h\fpassword=secret", connSecrets{password: true}},
		{"vertical tab before the equals sign", "password\v=secret host=h", connSecrets{password: true}},
		{"form feed around a quoted value", "host=h\fsslpassword\f=\f'k 3y'", connSecrets{sslPassword: true}},
		{"leading whitespace before a uri", " \tpostgres://app:s3cret@db/app", connSecrets{password: true, sslPassword: true}},
		{"upper-case scheme read both ways", "POSTGRES://app:s3cret@db/app", connSecrets{password: true, sslPassword: true}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, readConnSecrets(tc.connStr))
			assert.Equal(t, tc.want.any(), ConnStringCarriesSecret(tc.connStr))
		})
	}
}

func TestResolveConnConfigInjectsReferencedPasswords(t *testing.T) {
	t.Setenv("DBLAB_CDC_SOURCE_TEST_PASSWORD", "from-env")

	cfg, err := resolveConnConfig(connSideSource, "postgres://app@db:5432/app?sslmode=disable",
		connRefs{passwordEnv: "DBLAB_CDC_SOURCE_TEST_PASSWORD"})
	require.NoError(t, err)
	assert.Equal(t, "from-env", cfg.Password)
	assert.Equal(t, "postgres://app@db:5432/app?sslmode=disable", cfg.ConnString(), "the password is never written into the string")

	cases := []struct {
		name    string
		connStr string
		refs    connRefs
		wantMsg string
	}{
		{"embedded password and a reference", "postgres://app:pw@db/app", connRefs{passwordEnv: "DBLAB_CDC_SOURCE_TEST_PASSWORD"},
			"source_dsn embeds a password and source_password_env is set"},
		{"embedded sslpassword and a reference", "host=db sslpassword=k", connRefs{sslPasswordEnv: "DBLAB_CDC_SOURCE_TEST_PASSWORD"},
			"source_dsn embeds an sslpassword and source_sslpassword_env is set"},
		{"missing variable", "postgres://app@db/app", connRefs{passwordEnv: "DBLAB_CDC_SOURCE_TEST_UNSET"},
			`environment variable "DBLAB_CDC_SOURCE_TEST_UNSET" for the source password is not set or empty`},
		{"missing sslpassword variable", "postgres://app@db/app", connRefs{sslPasswordEnv: "DBLAB_CDC_SOURCE_TEST_UNSET"},
			`environment variable "DBLAB_CDC_SOURCE_TEST_UNSET" for the source sslpassword is not set or empty`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := resolveConnConfig(connSideSource, tc.connStr, tc.refs)
			require.ErrorIs(t, err, ErrInvalidConfig)
			assert.Contains(t, err.Error(), tc.wantMsg)
			assert.True(t, isPermanentError(err))
		})
	}
}

func TestConnStringParseErrorsNeverEchoTheString(t *testing.T) {
	cases := []struct {
		name    string
		side    string
		connStr string
		wantMsg string
	}{
		{"uri with a password parameter and a bad port", connSideSource, "postgres://app@db:notaport/app?password=topsecret", "source_dsn cannot be parsed"},
		{"uri with userinfo and a bad port", connSideTarget, "postgres://app:topsecret@db:notaport/app", "target_dsn cannot be parsed"},
		{"keyword form with a bad port", connSideSource, "host=db port=abc password=topsecret", "source_dsn cannot be parsed"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := resolveConnConfig(tc.side, tc.connStr, connRefs{})
			require.ErrorIs(t, err, ErrInvalidConfig)
			assert.Contains(t, err.Error(), tc.wantMsg)
			assert.NotContains(t, err.Error(), "topsecret")
			assert.NotContains(t, err.Error(), "db:notaport")
		})
	}

	_, err := NewConsumer(ConsumerConfig{
		SourceDSN: "postgres://app@db:notaport/app?password=topsecret", TargetDSN: "postgres://dst",
		MaskingConfig: &models.MaskingConfig{Version: "1", SaltEnv: "SALT"}, MaskingSalt: "s",
	}, nil)
	require.ErrorIs(t, err, ErrInvalidConfig)
	assert.NotContains(t, err.Error(), "topsecret")
}

func TestConsumerConfigAllowsOnlyRoleSpecificPasswordReferences(t *testing.T) {
	const (
		sourcePattern = "^DBLAB_CDC_SOURCE_[A-Z0-9_]+$"
		targetPattern = "^DBLAB_CDC_TARGET_[A-Z0-9_]+$"
	)

	fields := []struct {
		field   string
		pattern string
		valid   string
		other   string
		set     func(*ConsumerConfig, string)
	}{
		{"source_password_env", sourcePattern, "DBLAB_CDC_SOURCE_PASSWORD", "DBLAB_CDC_TARGET_PASSWORD",
			func(c *ConsumerConfig, v string) { c.SourcePasswordEnv = v }},
		{"target_password_env", targetPattern, "DBLAB_CDC_TARGET_PASSWORD", "DBLAB_CDC_SOURCE_PASSWORD",
			func(c *ConsumerConfig, v string) { c.TargetPasswordEnv = v }},
		{"source_sslpassword_env", sourcePattern, "DBLAB_CDC_SOURCE_SSLPASSWORD", "DBLAB_CDC_TARGET_SSLPASSWORD",
			func(c *ConsumerConfig, v string) { c.SourceSSLPasswordEnv = v }},
		{"target_sslpassword_env", targetPattern, "DBLAB_CDC_TARGET_SSLPASSWORD", "DBLAB_CDC_SOURCE_SSLPASSWORD",
			func(c *ConsumerConfig, v string) { c.TargetSSLPasswordEnv = v }},
	}

	for _, f := range fields {
		cases := []struct {
			name    string
			envName string
			wantErr bool
		}{
			{"own role prefix", f.valid, false},
			{"empty means no reference", "", false},
			{"other role prefix", f.other, true},
			{"shared prefix only", "DBLAB_CDC_PASSWORD", true},
			{"bare role prefix", f.valid[:len("DBLAB_CDC_SOURCE_")], true},
			{"salt variable", "DBLAB_MASKING_SALT_CI", true},
			{"wrong prefix", "DBLAB_REMOTE_TOKEN", true},
			{"engine secret", "AWS_SECRET_ACCESS_KEY", true},
			{"libpq password variable", "PGPASSWORD", true},
			{"lowercase", strings.ToLower(f.valid), true},
			{"name with equals sign", f.valid + "=Y", true},
			{"name with space", f.valid + " Y", true},
		}

		for _, tc := range cases {
			t.Run(f.field+"/"+tc.name, func(t *testing.T) {
				cfg := ConsumerConfig{
					SourceDSN: "postgres://app@src/app", TargetDSN: "postgres://app@dst/app",
					MaskingConfig: &models.MaskingConfig{Version: "1", SaltEnv: "ANY_SALT_VARIABLE"},
				}
				f.set(&cfg, tc.envName)

				err := cfg.Validate()
				if !tc.wantErr {
					assert.NoError(t, err)

					return
				}

				require.Error(t, err)
				assert.Contains(t, err.Error(), "invalid "+f.field+" name")
				assert.Contains(t, err.Error(), f.pattern)
			})
		}
	}
}

func TestAuthenticationFailureOnAReferencedPasswordSaysWhereItIsRead(t *testing.T) {
	authFailed := &pgconn.PgError{Code: "28P01", Message: `password authentication failed for user "app"`}
	c := &Consumer{cfg: ConsumerConfig{SourcePasswordEnv: "DBLAB_CDC_SOURCE_PASSWORD"}}

	err := c.connectError(connSideSource, "source control DB", authFailed)
	assert.True(t, isPermanentError(err))
	assert.Contains(t, err.Error(), "connect source control DB")
	assert.Contains(t, err.Error(), "password authentication failed")
	assert.Contains(t, err.Error(), "engine environment variable DBLAB_CDC_SOURCE_PASSWORD (source_password_env)")
	assert.Contains(t, err.Error(), "restart the engine container")

	cases := []struct {
		name string
		side string
		err  error
	}{
		{"side without a reference", connSideTarget, authFailed},
		{"error that is not about authentication", connSideSource, &pgconn.PgError{Code: "3D000", Message: "database does not exist"}},
		{"error without a SQLSTATE", connSideSource, errors.New("dial tcp: connection refused")},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.NotContains(t, c.connectError(tc.side, "db", tc.err).Error(), "environment variable")
		})
	}
}

func TestResolveConnConfigPinsSessionSettings(t *testing.T) {
	const dsn = "host=db user=app dbname=app Search_Path=public datestyle=German application_name=cdc session_replication_role=origin"

	cases := []struct {
		side string
		want map[string]string
	}{
		{connSideSource, map[string]string{"search_path": "pg_catalog, pg_temp", "datestyle": "ISO", "intervalstyle": "postgres",
			"extra_float_digits": "3", "application_name": "cdc"}},
		{connSideTarget, map[string]string{"search_path": "pg_catalog, pg_temp", "datestyle": "German", "application_name": "cdc",
			"session_replication_role": "replica"}},
	}

	for _, tc := range cases {
		t.Run(tc.side, func(t *testing.T) {
			cfg, err := resolveConnConfig(tc.side, dsn, connRefs{})
			require.NoError(t, err)
			assert.Subset(t, cfg.RuntimeParams, tc.want)
			assert.NotContains(t, cfg.RuntimeParams, "Search_Path")
		})
	}

	cfg, err := resolveConnConfig(connSideSource, dsn, connRefs{})
	require.NoError(t, err)
	assert.Equal(t, "pg_catalog, pg_temp", replicationConfig(cfg).RuntimeParams["search_path"])
	assert.Equal(t, "ISO", replicationConfig(cfg).RuntimeParams["datestyle"])
}
