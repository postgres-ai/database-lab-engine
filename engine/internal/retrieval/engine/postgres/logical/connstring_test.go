/*
2026 © Postgres.ai
*/

package logical

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/engine/postgres/tools/db"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/config/global"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/log"
)

func TestWithDatabase(t *testing.T) {
	tests := []struct {
		name    string
		connStr string
		dbName  string
		want    string
	}{
		{name: "uri overrides dbname", connStr: "postgres://alice@db.example.com:5433/shop", dbName: "other", want: "postgres://alice@db.example.com:5433/other"},
		{name: "uri preserves query params", connStr: "postgres://alice@db.example.com:5433/shop?sslmode=require&connect_timeout=5", dbName: "other", want: "postgres://alice@db.example.com:5433/other?sslmode=require&connect_timeout=5"},
		{name: "uri ipv6 host", connStr: "postgres://alice@[::1]:5433/shop", dbName: "other", want: "postgres://alice@[::1]:5433/other"},
		{name: "uri missing dbname gets one", connStr: "postgres://alice@db.example.com:5433", dbName: "other", want: "postgres://alice@db.example.com:5433/other"},
		{name: "uri postgresql scheme alias", connStr: "postgresql://alice@db.example.com/shop", dbName: "other", want: "postgresql://alice@db.example.com/other"},
		{name: "kv appends dbname last-wins", connStr: "host=db.example.com port=5433 user=alice dbname=shop", dbName: "other", want: "host=db.example.com port=5433 user=alice dbname=shop dbname='other'"},
		{name: "kv preserves extra params", connStr: "host=db sslmode=require dbname=shop", dbName: "other", want: "host=db sslmode=require dbname=shop dbname='other'"},
		{name: "kv missing dbname gets one", connStr: "host=db.example.com user=alice", dbName: "other", want: "host=db.example.com user=alice dbname='other'"},
		{name: "kv escapes single quote", connStr: "host=db user=alice", dbName: "a'b", want: `host=db user=alice dbname='a\'b'`},
		{name: "kv trailing space trimmed", connStr: "host=db ", dbName: "other", want: "host=db dbname='other'"},
		{name: "empty dbName leaves uri untouched", connStr: "postgres://alice@db:5432/orig?sslmode=require", dbName: "", want: "postgres://alice@db:5432/orig?sslmode=require"},
		{name: "empty dbName leaves kv untouched", connStr: "host=db dbname=orig sslmode=require", dbName: "", want: "host=db dbname=orig sslmode=require"},
		{name: "empty dbName leaves pathless uri untouched", connStr: "postgres://alice@db:5432/?sslmode=require", dbName: "", want: "postgres://alice@db:5432/?sslmode=require"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := withDatabase(tc.connStr, tc.dbName)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestWithDatabase_ResultParsesToTargetDB(t *testing.T) {
	// isolate from host env so pgx default lookups are deterministic
	t.Setenv("PGHOST", "")
	t.Setenv("PGPORT", "")
	t.Setenv("PGUSER", "")
	t.Setenv("PGDATABASE", "")
	t.Setenv("PGPASSWORD", "")

	inputs := []string{
		"postgres://alice@db.example.com:5433/shop?sslmode=require",
		"host=db.example.com port=5433 user=alice dbname=shop sslmode=require",
	}

	for _, in := range inputs {
		t.Run(in, func(t *testing.T) {
			out, err := withDatabase(in, "target")
			require.NoError(t, err)

			cfg, err := pgx.ParseConfig(out)
			require.NoError(t, err)
			assert.Equal(t, "target", cfg.Database, "withDatabase output must resolve to the requested database")
		})
	}
}

func TestApplySourceConnectionString(t *testing.T) {
	t.Setenv("PGHOST", "")
	t.Setenv("PGPORT", "")
	t.Setenv("PGUSER", "")
	t.Setenv("PGDATABASE", "")
	t.Setenv("PGPASSWORD", "")

	t.Run("connection string wins over discrete fields, password preserved", func(t *testing.T) {
		d := &DumpJob{DumpOptions: DumpOptions{Source: Source{
			ConnectionString: "postgres://alice@db.example.com:5433/shop",
			Connection:       Connection{Host: "ignored", Port: 1111, Username: "ignored", DBName: "ignored", Password: "secret"},
		}}}

		require.NoError(t, d.applySourceConnectionString())

		assert.Equal(t, "db.example.com", d.DumpOptions.Source.Connection.Host)
		assert.Equal(t, 5433, d.DumpOptions.Source.Connection.Port)
		assert.Equal(t, "alice", d.DumpOptions.Source.Connection.Username)
		assert.Equal(t, "shop", d.DumpOptions.Source.Connection.DBName)
		assert.Equal(t, "secret", d.DumpOptions.Source.Connection.Password)
	})

	t.Run("empty connection string leaves discrete fields untouched", func(t *testing.T) {
		conn := Connection{Host: "keep", Port: 2222, Username: "keep", DBName: "keep"}
		d := &DumpJob{DumpOptions: DumpOptions{Source: Source{Connection: conn}}}

		require.NoError(t, d.applySourceConnectionString())
		assert.Equal(t, conn, d.DumpOptions.Source.Connection)
	})

	t.Run("embedded password is rejected", func(t *testing.T) {
		d := &DumpJob{DumpOptions: DumpOptions{Source: Source{
			ConnectionString: "postgres://alice:secret@db.example.com/shop",
		}}}

		require.Error(t, d.applySourceConnectionString())
	})
}

func TestReload_ConnectionStringPrecedence(t *testing.T) {
	t.Setenv("PGHOST", "")
	t.Setenv("PGPORT", "")
	t.Setenv("PGUSER", "")
	t.Setenv("PGDATABASE", "")
	t.Setenv("PGPASSWORD", "")

	d := &DumpJob{}
	cfg := map[string]interface{}{
		"source": map[string]interface{}{
			"connectionString": "postgres://alice@db.example.com:5433/shop",
			"connection": map[string]interface{}{
				"host":     "ignored",
				"port":     1111,
				"dbname":   "ignored",
				"username": "ignored",
			},
		},
	}

	require.NoError(t, d.Reload(cfg))

	assert.Equal(t, "postgres://alice@db.example.com:5433/shop", d.DumpOptions.Source.ConnectionString)
	assert.Equal(t, "db.example.com", d.config.db.Host)
	assert.Equal(t, 5433, d.config.db.Port)
	assert.Equal(t, "alice", d.config.db.Username)
	assert.Equal(t, "shop", d.config.db.DBName)
}

func TestDumpConnectionArgs(t *testing.T) {
	t.Run("discrete fields, password not emitted", func(t *testing.T) {
		d := &DumpJob{config: dumpJobConfig{db: Connection{Host: "h", Port: 5432, Username: "u", Password: "secret"}}}

		args, err := d.dumpConnectionArgs("shop", false)
		require.NoError(t, err)
		assert.Equal(t, []string{"-d", "host='h' port='5432' user='u' dbname='shop'"}, args)
		assert.NotContains(t, strings.Join(args, " "), "secret")
	})

	t.Run("connection string overrides db per call, preserves params", func(t *testing.T) {
		d := &DumpJob{DumpOptions: DumpOptions{Source: Source{ConnectionString: "postgres://u@h:5432/orig?sslmode=require"}}}

		shopArgs, err := d.dumpConnectionArgs("shop", false)
		require.NoError(t, err)
		assert.Equal(t, []string{"-d", "postgres://u@h:5432/shop?sslmode=require"}, shopArgs)

		blogArgs, err := d.dumpConnectionArgs("blog", false)
		require.NoError(t, err)
		assert.Equal(t, []string{"-d", "postgres://u@h:5432/blog?sslmode=require"}, blogArgs)
	})

	t.Run("keyword/value connection string appends dbname", func(t *testing.T) {
		d := &DumpJob{DumpOptions: DumpOptions{Source: Source{ConnectionString: "host=h user=u sslmode=require"}}}

		args, err := d.dumpConnectionArgs("shop", false)
		require.NoError(t, err)
		assert.Equal(t, []string{"-d", "host=h user=u sslmode=require dbname='shop'"}, args)
	})

	t.Run("for shell, keyword/value connection string is single-quoted", func(t *testing.T) {
		d := &DumpJob{DumpOptions: DumpOptions{Source: Source{ConnectionString: "host=h dbname='shop' sslmode=require"}}}

		args, err := d.dumpConnectionArgs("blog", true)
		require.NoError(t, err)
		require.Len(t, args, 2)
		assert.Equal(t, "-d", args[0])
		assert.Equal(t, `'host=h dbname='\''shop'\'' sslmode=require dbname='\''blog'\'''`, args[1])
	})

}

func TestShellQuote(t *testing.T) {
	testCases := []struct {
		name string
		in   string
		want string
	}{
		{name: "plain value", in: "host=h", want: "'host=h'"},
		{name: "spaces preserved inside quotes", in: "host=h dbname=shop", want: "'host=h dbname=shop'"},
		{name: "metacharacters are literal", in: "x=$(touch pwned)`id`&|", want: "'x=$(touch pwned)`id`&|'"},
		{name: "embedded single quote escaped", in: "dbname='shop'", want: `'dbname='\''shop'\'''`},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, shellQuote(tc.in))
		})
	}
}

func TestConnStringSSLMode(t *testing.T) {
	testCases := []struct{ name, connStr, want string }{
		{name: "no sslmode", connStr: "postgresql://h/db", want: ""},
		{name: "last keyword wins", connStr: "host=h sslmode=verify-full sslmode=disable", want: "disable"},
		{name: "escaped space and spaces around =", connStr: `host=h application_name=a\ sslmode=disable sslmode = verify-full`,
			want: "verify-full"},
		{name: "keyword requiressl=1", connStr: "host=h sslmode='verify-full' requiressl=1", want: "require"},
		{name: "keyword requiressl=0", connStr: "host=h sslmode=verify-full requiressl=0", want: "prefer"},
		{name: "uri requiressl=1", connStr: "postgresql://h/db?sslmode=verify-full&requiressl=1", want: "require"},
		{name: "uri ssl=true", connStr: "postgresql://h/db?sslmode=verify-full&ssl=true", want: "require"},
		{name: "uri has no fragment", connStr: "postgresql://h/db?sslmode=verify-full&sslrootcert=/ca.pem#&sslmode=disable",
			want: "disable"},
		{name: "uri percent-encoded key", connStr: "postgresql://h/db?sslmode=verify-full&ss%6Cmode=disable", want: "disable"},
		{name: "uri ? in the user name", connStr: "postgresql://u?sslmode=disable@h/db?sslmode=verify-full", want: "verify-full"},
		{name: "uri ? in a bracketed host", connStr: "postgresql://[h?sslmode=verify-full&x=]/db?sslmode=disable", want: "disable"},
		{name: "uri host list", connStr: "postgresql://h1,[::1]:5432,h3:5/db?sslmode=verify-full", want: "verify-full"},
		{name: "uri raw space after a key", connStr: "postgresql://h/db?sslmode=verify-full&sslmode =disable", want: "unknown"},
		{name: "uri raw space before a key", connStr: "postgresql://h/db?sslmode=verify-full& sslmode=disable", want: "unknown"},
		{name: "uri raw space before a value", connStr: "postgresql://h/db?sslmode=verify-full&ssl= true", want: "unknown"},
		{name: "uri raw space after ssl", connStr: "postgresql://h/db?sslmode=verify-full&ssl =true", want: "unknown"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, connStringSSLMode(tc.connStr))
		})
	}
}

func TestSourcePgxConfig(t *testing.T) {
	t.Setenv("PGHOST", "")
	t.Setenv("PGPORT", "")
	t.Setenv("PGUSER", "")
	t.Setenv("PGDATABASE", "")
	t.Setenv("PGPASSWORD", "")
	t.Setenv("PGSSLMODE", "")
	t.Setenv("PGCONNECT_TIMEOUT", "")

	t.Run("discrete fields build the target connection", func(t *testing.T) {
		conn := Connection{Host: "db.example.com", Port: 5433, Username: "alice", DBName: "ignored", Password: "secret"}

		cfg, err := sourcePgxConfig("", conn, "shop")
		require.NoError(t, err)
		assert.Equal(t, "db.example.com", cfg.Host)
		assert.Equal(t, uint16(5433), cfg.Port)
		assert.Equal(t, "alice", cfg.User)
		assert.Equal(t, "shop", cfg.Database)
		assert.Equal(t, "secret", cfg.Password)
		assert.Zero(t, cfg.ConnectTimeout, "discrete path carries no connect_timeout")
	})

	t.Run("raw string preserves params, injects password, overrides db", func(t *testing.T) {
		conn := Connection{Password: "secret"}

		cfg, err := sourcePgxConfig("postgres://alice@db.example.com:5433/orig?sslmode=require&connect_timeout=7", conn, "shop")
		require.NoError(t, err)
		assert.Equal(t, "db.example.com", cfg.Host)
		assert.Equal(t, uint16(5433), cfg.Port)
		assert.Equal(t, "alice", cfg.User)
		assert.Equal(t, "shop", cfg.Database, "withDatabase must override the target db")
		assert.Equal(t, "secret", cfg.Password, "password is injected separately, not parsed from the string")
		assert.Equal(t, 7*time.Second, cfg.ConnectTimeout, "connect_timeout must survive")
		assert.NotNil(t, cfg.TLSConfig, "sslmode=require must produce a TLS config")
	})

	t.Run("invalid connection string errors", func(t *testing.T) {
		_, err := sourcePgxConfig("host=h port=notaport", Connection{}, "shop")
		require.Error(t, err)
	})
}

func isolateLibpqEnv(t *testing.T) {
	t.Helper()

	for _, env := range []string{"PGHOST", "PGPORT", "PGUSER", "PGDATABASE", "PGPASSWORD", "PGSSLMODE", "PGSSLROOTCERT",
		"PGSERVICE", "PGSERVICEFILE"} {
		t.Setenv(env, "")
		require.NoError(t, os.Unsetenv(env))
	}
}

type testCA struct {
	cert    *x509.Certificate
	key     *ecdsa.PrivateKey
	certPEM []byte
}

func newTestCA(t *testing.T) *testCA {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test ca"}, IsCA: true, BasicConstraintsValid: true,
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageCertSign,
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)

	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)

	return &testCA{cert: cert, key: key, certPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
}

func (ca *testCA) issue(t *testing.T, host string) tls.Certificate {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: host}, DNSNames: []string{host},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	require.NoError(t, err)

	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func writeTestFile(t *testing.T, name string, data []byte) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.WriteFile(path, data, 0o600))

	return path
}

// tlsHandshake runs a tls handshake between clientCfg and a local server that presents cert.
func tlsHandshake(t *testing.T, clientCfg *tls.Config, cert tls.Certificate) error {
	t.Helper()

	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
	require.NoError(t, err)

	defer func() { _ = ln.Close() }()

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}

		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		_ = conn.(*tls.Conn).Handshake()
		_ = conn.Close()
	}()

	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", ln.Addr().String(), clientCfg)
	if err != nil {
		return err
	}

	return conn.Close()
}

// envValue returns the value of key in envs, so that a failed assertion prints only that key.
func envValue(envs []string, key string) string {
	for _, env := range envs {
		if k, v, ok := strings.Cut(env, "="); ok && k == key {
			return v
		}
	}

	return ""
}

func TestDumpConnectionArgs_DiscreteTLS(t *testing.T) {
	isolateLibpqEnv(t)

	caFile := writeTestFile(t, "ca.pem", newTestCA(t).certPEM)
	serviceFile := writeTestFile(t, "pg_service.conf", []byte("[src]\nhost=other.example.com\nport=6000\nsslmode=disable\n"))

	t.Setenv("PGSERVICEFILE", serviceFile)
	t.Setenv("PGSERVICE", "src")
	t.Setenv("PGSSLMODE", "disable")

	d := &DumpJob{config: dumpJobConfig{db: Connection{Host: "db.example.com", Port: 5432, Username: "alice",
		Password: "secret-password", SSLMode: "verify-full", SSLRootCert: caFile}}}

	for _, dbName := range []string{"shop", "host=other.example.com sslmode=disable"} {
		args, err := d.dumpConnectionArgs(dbName, false)
		require.NoError(t, err)
		require.Len(t, args, 2)
		assert.Equal(t, "-d", args[0])
		assert.NotContains(t, args[1], "password")

		cfg, err := pgconn.ParseConfig(args[1])
		require.NoError(t, err)
		assert.Equal(t, "db.example.com", cfg.Host)
		assert.Equal(t, uint16(5432), cfg.Port)
		assert.Equal(t, dbName, cfg.Database)
		assert.True(t, db.TLSVerified(cfg))
		require.NotNil(t, cfg.TLSConfig)
		assert.Equal(t, "db.example.com", cfg.TLSConfig.ServerName)
		assert.NotNil(t, cfg.TLSConfig.RootCAs, "sslrootcert must reach the conninfo")
	}
}

func TestBuildLogicalDumpCommand_ConnInfoStaysOutOfTheLog(t *testing.T) {
	isolateLibpqEnv(t)

	var buf bytes.Buffer

	log.SetOutput(&buf)
	log.SetDebug(true)

	defer func() {
		log.SetDebug(false)
		log.ResetOutput()
	}()

	d := &DumpJob{
		globalCfg: &global.Config{Database: global.Database{Username: "postgres"}},
		DumpOptions: DumpOptions{
			Source:  Source{ConnectionString: "host=db.example.com user=alice sslpassword=key-passphrase"},
			Restore: ImmediateRestore{Enabled: true},
		},
	}

	cmd, err := d.buildLogicalDumpCommand("shop", DumpDefinition{})
	require.NoError(t, err)
	require.Len(t, cmd, 3)

	dumpPart, restorePart, found := strings.Cut(cmd[2], "| pg_restore")
	require.True(t, found)
	assert.Contains(t, dumpPart, "sslpassword")
	assert.NotContains(t, restorePart, "ssl")
	assert.NotContains(t, buf.String(), "key-passphrase", "the conninfo must not reach the log")
}

func TestReload_ValidatesSourceTLS(t *testing.T) {
	isolateLibpqEnv(t)

	caFile := writeTestFile(t, "ca.pem", newTestCA(t).certPEM)
	const fieldsWithString = "set the TLS options inside source.connectionString"

	tests := []struct {
		name, connStr, mode, rootCert, srcType string
		wantErr                                []string
	}{
		{name: "verify-full without sslrootcert", mode: "verify-full", wantErr: []string{"sslrootcert", "dump container"}},
		{name: "verify-ca without sslrootcert", mode: "verify-ca", wantErr: []string{"sslrootcert", "dump container"}},
		{name: "sslrootcert system", mode: "verify-full", rootCert: "system", wantErr: []string{`"system"`, "CA bundle file"}},
		{name: "unknown sslmode", mode: "verify_full", rootCert: caFile, wantErr: []string{"invalid sslmode", "verify-full"}},
		{name: "sslmode with connectionString", connStr: "host=db.example.com user=alice sslpassword=key-passphrase", mode: "verify-full",
			wantErr: []string{fieldsWithString}},
		{name: "sslrootcert with connectionString does not read the file in the string",
			connStr: "postgres://alice@db.example.com/shop?sslmode=verify-full&sslrootcert=/retired/ca.pem", rootCert: caFile,
			wantErr: []string{fieldsWithString}},
		{name: "verify-full with sslrootcert", mode: "verify-full", rootCert: caFile},
		{name: "require without sslrootcert", mode: "require"},
		{name: "connectionString is not validated", connStr: "host=db.example.com user=alice sslmode=verify-full"},
		{name: "rds iam sets its own tls settings", mode: "verify-full", srcType: sourceTypeRDS},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d := &DumpJob{}
			err := d.Reload(map[string]interface{}{
				"source": map[string]interface{}{
					"type":             tc.srcType,
					"connectionString": tc.connStr,
					"connection":       map[string]interface{}{"host": "db.example.com", "sslmode": tc.mode, "sslrootcert": tc.rootCert},
				},
			})

			if len(tc.wantErr) == 0 {
				require.NoError(t, err)
				return
			}

			require.Error(t, err)
			assert.NotContains(t, err.Error(), "unable to read CA file")
			assert.NotContains(t, err.Error(), "key-passphrase")

			for _, want := range tc.wantErr {
				assert.Contains(t, err.Error(), want)
			}
		})
	}
}

func TestSourcePgxConfig_ErrorsDoNotContainThePassword(t *testing.T) {
	isolateLibpqEnv(t)

	const password = `pa'ss s3cr3t\' x`

	conn := Connection{Host: "db.example.com", Port: 5432, Username: "alice", Password: password,
		SSLMode: "verify-full", SSLRootCert: "/nonexistent/ca.pem"}

	_, err := sourcePgxConfig("", conn, "shop")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "/nonexistent/ca.pem")

	for _, part := range []string{"pa'ss", "s3cr3t", `\' x`} {
		assert.NotContains(t, err.Error(), part)
	}
}

func TestReportActivity_SkipsTheSourceBeforeSetup(t *testing.T) {
	isolateLibpqEnv(t)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	t.Cleanup(func() { _ = ln.Close() })

	accepted := make(chan struct{}, 1)

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}

		accepted <- struct{}{}
		_ = conn.Close()
	}()

	d := &DumpJob{DumpOptions: DumpOptions{Source: Source{Connection: Connection{
		Host: "127.0.0.1", Port: ln.Addr().(*net.TCPAddr).Port, Username: "alice", Password: "secret"}}}}
	d.setDefaults()

	act, err := d.ReportActivity(context.Background())
	require.NoError(t, err)
	assert.Empty(t, act.Source)

	select {
	case <-accepted:
		t.Fatal("activity polling connected to the source before the connection setup")
	case <-time.After(100 * time.Millisecond):
	}
}

func TestSetupConnectionOptions_WarnsOncePerUnverifiedSource(t *testing.T) {
	isolateLibpqEnv(t)

	caFile := writeTestFile(t, "ca.pem", newTestCA(t).certPEM)
	const fieldsFix, stringFix = "source.connection.sslmode: verify-full", "sslmode=verify-full and sslrootcert in source.connectionString"

	tests := []struct {
		name, host, connStr, mode, envMode, rootCert, srcType, wantFix string
	}{
		{name: "no sslmode", wantFix: fieldsFix},
		{name: "prefer", mode: "prefer", wantFix: fieldsFix},
		{name: "require without sslrootcert", mode: "require", wantFix: fieldsFix},
		{name: "require with sslrootcert", mode: "require", rootCert: caFile, wantFix: fieldsFix},
		{name: "PGSSLMODE verify-full without sslmode", envMode: "verify-full", rootCert: caFile},
		{name: "PGSSLMODE require without sslmode", envMode: "require", rootCert: caFile, wantFix: fieldsFix},
		{name: "sslmode wins over PGSSLMODE", mode: "prefer", envMode: "verify-full", rootCert: caFile, wantFix: fieldsFix},
		{name: "verify-ca", mode: "verify-ca", rootCert: caFile},
		{name: "verify-full", mode: "verify-full", rootCert: caFile},
		{name: "connection string without sslmode", connStr: "postgres://alice@db.example.com:5433/shop", wantFix: stringFix},
		{name: "connection string with verify-full", connStr: "postgres://alice@db.example.com:5433/shop?sslmode=verify-full&sslrootcert=" + caFile},
		{name: "connection string with verify-ca", connStr: "host=db.example.com user=alice sslmode=verify-ca sslrootcert=" + caFile},
		{name: "connection string with require and sslrootcert", connStr: "host=db.example.com sslmode=require sslrootcert=" + caFile,
			wantFix: stringFix},
		{name: "connection string with sslmode in a value", wantFix: stringFix,
			connStr: `host=db.example.com sslmode=require sslrootcert=` + caFile + ` application_name=a\ sslmode=verify-full`},
		{name: "connection string with a uri fragment", wantFix: stringFix,
			connStr: "postgres://alice@db.example.com:5433/shop?sslmode=verify-full&sslrootcert=" + caFile +
				"&application_name=a#&sslmode=disable"},
		{name: "connection string with requiressl", wantFix: stringFix,
			connStr: "host=db.example.com sslmode=verify-full sslrootcert=" + caFile + " requiressl=1"},
		{name: "connection string with a raw space in a uri", wantFix: stringFix,
			connStr: "postgres://alice@db.example.com:5433/shop?sslmode=verify-full&sslrootcert=" + caFile + "&sslmode =disable"},
		{name: "connection string whose last value takes the database name", wantFix: stringFix,
			connStr: "host=db.example.com user=alice sslmode=verify-full sslrootcert=" + caFile + " application_name="},
		{name: "connection string whose last value ends in an escaped space", wantFix: stringFix,
			connStr: "host=db.example.com user=alice sslmode=verify-full sslrootcert=" + caFile + ` application_name=dle\ `},
		{name: "connection string with a tab after an empty last value", wantFix: stringFix,
			connStr: "host=db.example.com user=alice sslmode=verify-full sslrootcert=" + caFile + " application_name=\t"},
		{name: "connection string whose last value ends in =",
			connStr: "host=db.example.com user=alice sslmode=verify-full sslrootcert=" + caFile + " application_name=nightly="},
		{name: "connection string with ssl=true and an empty fragment", wantFix: stringFix,
			connStr: "postgres://alice@db.example.com:5433/shop?sslmode=verify-full&sslrootcert=" + caFile + "&ssl=true#"},
		{name: "local source on loopback", host: "127.0.0.1", srcType: sourceTypeLocal},
		{name: "local source on a socket", connStr: "host=/var/run/postgresql user=alice", srcType: sourceTypeLocal},
		{name: "local source on a remote host", srcType: sourceTypeLocal, wantFix: fieldsFix},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PGSSLMODE", tc.envMode)

			var buf bytes.Buffer

			log.SetOutput(&buf)
			defer log.ResetOutput()

			srcType, host := tc.srcType, tc.host
			if srcType == "" {
				srcType = sourceTypeRemote
			}

			if host == "" {
				host = "db.example.com"
			}

			d := &DumpJob{dumper: newDefaultDumper(), DumpOptions: DumpOptions{Source: Source{
				Type:             srcType,
				ConnectionString: tc.connStr,
				Connection: Connection{Host: host, Port: 5433, Username: "alice", Password: "secret-password",
					SSLMode: tc.mode, SSLRootCert: tc.rootCert},
			}}}

			require.NoError(t, d.setupConnectionOptions(context.Background(), "dump-container"))

			out := buf.String()
			require.False(t, strings.Contains(out, "secret-password"), "the log must not contain the password")

			if tc.wantFix == "" {
				assert.NotContains(t, out, "WARNING")
				return
			}

			assert.Equal(t, 1, strings.Count(out, "WARNING"), out)
			assert.Contains(t, out, tc.wantFix)
			assert.NotContains(t, out, "db.example.com")
		})
	}
}

func TestSourcePgxConfig_PasswordSource(t *testing.T) {
	isolateLibpqEnv(t)
	t.Setenv("PGPASSFILE", writeTestFile(t, "pgpass", []byte("db.example.com:5432:shop:alice:from-passfile\n")))

	conn := Connection{Host: "db.example.com", Port: 5432, Username: "alice"}

	cfg, err := sourcePgxConfig("", conn, "shop")
	require.NoError(t, err)
	assert.True(t, cfg.Password == "from-passfile", "the password file applies without a password")

	conn.Password = "configured"

	cfg, err = sourcePgxConfig("", conn, "shop")
	require.NoError(t, err)
	assert.True(t, cfg.Password == "configured", "a configured password wins")
}
