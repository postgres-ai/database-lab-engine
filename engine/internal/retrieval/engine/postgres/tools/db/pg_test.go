/*
2021 © Postgres.ai
*/

package db

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

func TestBuildConnStrWithSpecialChars(t *testing.T) {
	tests := []struct {
		name     string
		host     string
		username string
		password string
		expected string
	}{
		{name: "password with equals sign", host: "localhost", username: "postgres", password: "pass=word", expected: "host='localhost' port=5432 user='postgres' database='testdb' password='pass=word'"},
		{name: "password with spaces", host: "localhost", username: "postgres", password: "pass word", expected: "host='localhost' port=5432 user='postgres' database='testdb' password='pass word'"},
		{name: "password with single quote", host: "localhost", username: "postgres", password: "pass'word", expected: "host='localhost' port=5432 user='postgres' database='testdb' password='pass\\'word'"},
		{name: "password with backslash", host: "localhost", username: "postgres", password: `pass\word`, expected: `host='localhost' port=5432 user='postgres' database='testdb' password='pass\\word'`},
		{name: "combined quote and backslash in password", host: "localhost", username: "postgres", password: `test\'name`, expected: `host='localhost' port=5432 user='postgres' database='testdb' password='test\\\'name'`},
		{name: "host with single quote", host: "host'name", username: "postgres", password: "pass", expected: "host='host\\'name' port=5432 user='postgres' database='testdb' password='pass'"},
		{name: "host with backslash", host: `host\name`, username: "postgres", password: "pass", expected: `host='host\\name' port=5432 user='postgres' database='testdb' password='pass'`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := ConnectionString(tt.host, "5432", tt.username, "testdb", tt.password)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestEscapeLibpqValue(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{name: "no special chars", input: "simple", expected: "simple"},
		{name: "single quote", input: "it's", expected: `it\'s`},
		{name: "backslash", input: `path\to`, expected: `path\\to`},
		{name: "combined quote and backslash", input: `test\'name`, expected: `test\\\'name`},
		{name: "empty string", input: "", expected: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := EscapeLibpqValue(tt.input)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestConnectionString_ParsesBackToValues(t *testing.T) {
	values := []string{"plain", "with space", "it's", `back\slash`, `mixed\'both`, `double"quote`}

	for _, value := range values {
		t.Run(value, func(t *testing.T) {
			cfg, err := pgconn.ParseConfig(ConnectionString(value, "5432", value, value, value))
			require.NoError(t, err)
			assert.Equal(t, value, cfg.Host)
			assert.Equal(t, value, cfg.User)
			assert.Equal(t, value, cfg.Database)
			assert.Equal(t, value, cfg.Password)
		})
	}
}

func TestConnInfo(t *testing.T) {
	assert.Equal(t, `host='h' port='5432' user='u' dbname='a=b c\'d\\e' sslmode='verify-full' sslrootcert='/c a.pem'`,
		ConnInfo("h", "5432", "u", `a=b c'd\e`, "verify-full", "/c a.pem"))
	assert.Equal(t, "host='h' dbname='db'", ConnInfo("h", "", "", "db", "", ""))
}

func TestTLSVerified(t *testing.T) {
	isolateLibpqEnv(t)

	caFile := writePEM(t, newTestCA(t).certPEM)

	tests := []struct {
		name, mode, rootCert string
		want                 bool
	}{
		{name: "no sslmode", want: false},
		{name: "disable", mode: "disable", want: false},
		{name: "allow", mode: "allow", want: false},
		{name: "prefer", mode: "prefer", want: false},
		{name: "require", mode: "require", want: false},
		{name: "require with sslrootcert checks the chain", mode: "require", rootCert: caFile, want: true},
		{name: "verify-ca", mode: "verify-ca", want: true},
		{name: "verify-full", mode: "verify-full", want: true},
		{name: "verify-full with sslrootcert", mode: "verify-full", rootCert: caFile, want: true},
		{name: "sslrootcert system forces verify-full", rootCert: "system", want: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			connInfo := ConnInfo("db.example.com", "", "u", "", tc.mode, "") + " sslrootcert='" + tc.rootCert + "'"

			cfg, err := pgconn.ParseConfig(connInfo)
			require.NoError(t, err)
			assert.Equal(t, tc.want, TLSVerified(cfg))
		})
	}
}

func TestCheckConnection_SourceTLS(t *testing.T) {
	isolateLibpqEnv(t)

	ca := newTestCA(t)
	otherCA := newTestCA(t)
	caFile := writePEM(t, ca.certPEM)
	otherCAFile := writePEM(t, otherCA.certPEM)

	tests := []struct {
		name, certHost, mode, rootCert string
		handshake                      bool
		clientErr                      string
	}{
		{name: "verify-full refuses a certificate from an unknown ca", certHost: "localhost", mode: "verify-full", rootCert: otherCAFile,
			clientErr: "certificate signed by unknown authority"},
		{name: "verify-full without sslrootcert refuses a private ca", certHost: "localhost", mode: "verify-full",
			clientErr: "tls: failed to verify certificate: x509:"},
		{name: "verify-full refuses a wrong host name", certHost: "db.example.internal", mode: "verify-full", rootCert: caFile,
			clientErr: "certificate is valid for db.example.internal, not localhost"},
		{name: "verify-full accepts the ca from sslrootcert", certHost: "localhost", mode: "verify-full", rootCert: caFile, handshake: true},
		{name: "no sslmode accepts any certificate", certHost: "db.example.internal", handshake: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := startTLSServer(t, ca.issue(t, tc.certHost))

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			conf := &models.ConnectionTest{
				Host: "localhost", Port: strconv.Itoa(srv.port), Username: "u", Password: "secret",
				SSLMode: tc.mode, SSLRootCert: tc.rootCert,
			}

			conn, tcResp := checkConnection(ctx, conf, "postgres")
			require.Nil(t, conn)
			require.NotNil(t, tcResp)
			assert.EqualValues(t, models.TCStatusError, tcResp.Status)
			assert.NotContains(t, tcResp.Message, "secret")

			if tc.clientErr != "" {
				assert.Contains(t, tcResp.Message, tc.clientErr)
			}

			assert.Equal(t, tc.handshake, srv.handshakeDone(), "server-side tls handshake result")
		})
	}
}

func isolateLibpqEnv(t *testing.T) {
	t.Helper()

	for _, env := range []string{"PGPASSWORD", "PGHOST", "PGSSLMODE", "PGSSLROOTCERT", "PGSSLCERT", "PGSSLKEY", "PGSERVICEFILE",
		"PGSERVICE"} {
		t.Setenv(env, "")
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
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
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
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: host},
		DNSNames:     []string{host},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	require.NoError(t, err)

	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func writePEM(t *testing.T, data []byte) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "ca.pem")
	require.NoError(t, os.WriteFile(path, data, 0o600))

	return path
}

type tlsServer struct {
	port       int
	handshakes chan struct{}
}

func (s *tlsServer) handshakeDone() bool {
	select {
	case <-s.handshakes:
		return true
	default:
		return false
	}
}

// startTLSServer accepts postgres SSLRequest packets, answers 'S', runs a tls handshake and closes the connection.
func startTLSServer(t *testing.T, cert tls.Certificate) *tlsServer {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	t.Cleanup(func() { _ = ln.Close() })

	srv := &tlsServer{port: ln.Addr().(*net.TCPAddr).Port, handshakes: make(chan struct{}, 16)}
	tlsCfg := &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}

			srv.serve(conn, tlsCfg)
		}
	}()

	return srv
}

func (s *tlsServer) serve(conn net.Conn, tlsCfg *tls.Config) {
	defer func() { _ = conn.Close() }()

	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

	const sslRequestLen = 8

	if _, err := io.ReadFull(conn, make([]byte, sslRequestLen)); err != nil {
		return
	}

	if _, err := conn.Write([]byte("S")); err != nil {
		return
	}

	tlsConn := tls.Server(conn, tlsCfg)
	if err := tlsConn.Handshake(); err != nil {
		return
	}

	s.handshakes <- struct{}{}
}

func TestCheckConnection_CAErrorDoesNotContainThePassword(t *testing.T) {
	isolateLibpqEnv(t)

	const password = `pa'ss s3cr3t\' x`

	conf := &models.ConnectionTest{Host: "localhost", Port: "5432", Username: "u", Password: password,
		SSLMode: "verify-full", SSLRootCert: "/nonexistent/ca.pem"}

	conn, tcResp := checkConnection(context.Background(), conf, "postgres")
	require.Nil(t, conn)
	require.NotNil(t, tcResp)
	assert.Contains(t, tcResp.Message, "/nonexistent/ca.pem")

	for _, part := range []string{"pa'ss", "s3cr3t", `\' x`} {
		assert.NotContains(t, tcResp.Message, part)
	}
}

func TestCheckConnection_PasswordSource(t *testing.T) {
	isolateLibpqEnv(t)

	const envPassword = "synthetic-engine-env-password"

	tests := []struct {
		name, password, envPassword, want string
		passfile                          bool
	}{
		{name: "the password file applies without a password", passfile: true, want: "from-passfile"},
		{name: "a configured password wins", password: "configured", passfile: true, want: "configured"},
		{name: "the engine PGPASSWORD does not apply", envPassword: envPassword, want: ""},
		{name: "the password file wins over the engine PGPASSWORD", envPassword: envPassword, passfile: true, want: "from-passfile"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)

			t.Cleanup(func() { _ = ln.Close() })

			port := strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
			t.Setenv("PGPASSWORD", tc.envPassword)
			t.Setenv("PGPASSFILE", filepath.Join(t.TempDir(), "no-pgpass"))

			if tc.passfile {
				t.Setenv("PGPASSFILE", writePEM(t, []byte("127.0.0.1:"+port+":postgres:u:from-passfile\n")))
			}

			received := make(chan string, 1)

			go func() {
				conn, err := ln.Accept()
				if err != nil {
					return
				}

				defer func() { _ = conn.Close() }()

				_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
				backend := pgproto3.NewBackend(conn, conn)

				if _, err := backend.ReceiveStartupMessage(); err != nil {
					return
				}

				backend.Send(&pgproto3.AuthenticationCleartextPassword{})

				if err := backend.Flush(); err != nil {
					return
				}

				if err := backend.SetAuthType(pgproto3.AuthTypeCleartextPassword); err != nil {
					return
				}

				if msg, err := backend.Receive(); err == nil {
					if pw, ok := msg.(*pgproto3.PasswordMessage); ok {
						received <- pw.Password
					}
				}
			}()

			conf := &models.ConnectionTest{Host: "127.0.0.1", Port: port, Username: "u", Password: tc.password, SSLMode: "disable"}

			conn, _ := checkConnection(context.Background(), conf, "postgres")
			require.Nil(t, conn)

			select {
			case pw := <-received:
				assert.True(t, pw == tc.want, "the server received an unexpected password")
			case <-time.After(5 * time.Second):
				t.Fatal("the server received no password")
			}
		})
	}
}
