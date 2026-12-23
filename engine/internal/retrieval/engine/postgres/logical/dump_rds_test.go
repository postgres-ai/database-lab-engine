/*
2026 © Postgres.ai
*/

package logical

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go/aws"             //nolint:staticcheck // the dumper uses aws-sdk-go v1
	"github.com/aws/aws-sdk-go/aws/credentials" //nolint:staticcheck // the dumper uses aws-sdk-go v1
	"github.com/aws/aws-sdk-go/aws/session"     //nolint:staticcheck // the dumper uses aws-sdk-go v1
	"github.com/aws/aws-sdk-go/service/rds"     //nolint:staticcheck // the dumper uses aws-sdk-go v1
	"github.com/moby/moby/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/config/global"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/log"
)

const (
	rdsEndpoint     = "localhost"
	rdsEndpointPort = 5432
	rdsBundlePath   = "/nonexistent-in-engine/rds-ca-bundle.pem"
)

// newFakeRDS returns an RDS client whose DescribeDBInstances answers with the rdsEndpoint endpoint.
func newFakeRDS(t *testing.T) *rds.RDS {
	t.Helper()

	rdsSvc, _ := newCountingFakeRDS(t)

	return rdsSvc
}

// newCountingFakeRDS counts endpoint lookups separately from local token signing.
func newCountingFakeRDS(t *testing.T) (*rds.RDS, *atomic.Int32) {
	t.Helper()

	var describes atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		describes.Add(1)
		w.Header().Set("Content-Type", "text/xml")
		_, _ = w.Write([]byte(`<DescribeDBInstancesResponse xmlns="http://rds.amazonaws.com/doc/2014-10-31/">
<DescribeDBInstancesResult><DBInstances><DBInstance>
<Endpoint><Address>` + rdsEndpoint + `</Address><Port>5432</Port></Endpoint>
</DBInstance></DBInstances></DescribeDBInstancesResult>
<ResponseMetadata><RequestId>1</RequestId></ResponseMetadata>
</DescribeDBInstancesResponse>`))
	}))
	t.Cleanup(srv.Close)

	sess, err := session.NewSession(&aws.Config{
		Region:      aws.String("us-east-2"),
		Endpoint:    aws.String(srv.URL),
		Credentials: credentials.NewStaticCredentials("AKIDEXAMPLE", "secret-key", ""),
	})
	require.NoError(t, err)

	return rds.New(sess), &describes
}

// newFakeDocker returns a Docker client whose container archive API serves files and symbolic links by path, as
// Docker does: the archive of a link holds the link itself. Other paths are not found.
func newFakeDocker(t *testing.T, files map[string][]byte, links map[string]string) *client.Client {
	t.Helper()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, isFile := files[r.URL.Query().Get("path")]
		target, isLink := links[r.URL.Query().Get("path")]

		if !strings.HasSuffix(r.URL.Path, "/archive") || (!isFile && !isLink) {
			http.Error(w, `{"message":"Could not find the file"}`, http.StatusNotFound)
			return
		}

		header := &tar.Header{Name: "bundle.pem", Mode: 0o644, Size: int64(len(data)), Typeflag: tar.TypeReg}
		if isLink {
			header = &tar.Header{Name: "bundle.pem", Mode: 0o777, Linkname: target, Typeflag: tar.TypeSymlink}
		}

		var buf bytes.Buffer

		tw := tar.NewWriter(&buf)
		require.NoError(t, tw.WriteHeader(header))
		_, err := tw.Write(data)
		require.NoError(t, err)
		require.NoError(t, tw.Close())

		w.Header().Set("X-Docker-Container-Path-Stat", base64.StdEncoding.EncodeToString([]byte(`{"name":"bundle.pem","mode":420}`)))
		w.Header().Set("Content-Type", "application/x-tar")
		_, _ = w.Write(buf.Bytes())
	}))
	t.Cleanup(srv.Close)

	docker, err := client.New(client.WithHost(srv.URL), client.WithAPIVersion("1.47"))
	require.NoError(t, err)

	t.Cleanup(func() { _ = docker.Close() })

	return docker
}

func newRDSDumpJob(t *testing.T, connStr string, containerFiles map[string][]byte) *DumpJob {
	t.Helper()

	return &DumpJob{
		dumper:       &rdsDumper{rdsCfg: &RDSConfig{AWSRegion: "us-east-2", DBInstance: "db-1", SSLRootCert: rdsBundlePath}, rdsSvc: newFakeRDS(t)},
		dockerClient: newFakeDocker(t, containerFiles, nil),
		engineProps:  &global.EngineProps{InstanceID: "instance"},
		DumpOptions: DumpOptions{Source: Source{
			Type:             sourceTypeRDS,
			ConnectionString: connStr,
			Connection:       Connection{Host: "configured.example.com", Port: 6543, Username: "alice"},
		}},
	}
}

func checkRDSToken(t *testing.T, token string) url.Values {
	t.Helper()

	u, err := url.Parse("https://" + token)
	require.NoError(t, err)
	assert.Equal(t, fmt.Sprintf("%s:%d", rdsEndpoint, rdsEndpointPort), u.Host)

	query := u.Query()
	assert.Equal(t, "alice", query.Get("DBUser"))

	return query
}

func TestRDSSetupConnectionOptions_VerifiesTheTokenEndpoint(t *testing.T) {
	isolateLibpqEnv(t)

	ca := newTestCA(t)
	otherCA := newTestCA(t)

	var buf bytes.Buffer

	log.SetOutput(&buf)
	defer log.ResetOutput()

	d := newRDSDumpJob(t, "", map[string][]byte{rdsBundlePath: ca.certPEM})

	require.NoError(t, d.setupConnectionOptions(context.Background(), "dump-container-id"))

	token := d.config.db.Password
	checkRDSToken(t, token)
	require.False(t, strings.Contains(buf.String(), token), "the log must not contain the token")
	assert.NotContains(t, buf.String(), "WARNING")

	cfg, err := sourcePgxConfig("", d.config.db, "shop")
	require.NoError(t, err)
	assert.Equal(t, rdsEndpoint, cfg.Host)
	assert.Equal(t, uint16(rdsEndpointPort), cfg.Port)
	assert.True(t, cfg.Password == token, "the engine connection uses the token")
	require.NotNil(t, cfg.TLSConfig)
	require.Empty(t, cfg.Fallbacks)
	assert.Equal(t, rdsEndpoint, cfg.TLSConfig.ServerName)

	require.NoError(t, tlsHandshake(t, cfg.TLSConfig.Clone(), ca.issue(t, rdsEndpoint)),
		"the bundle from the dump container must verify the endpoint")
	require.Error(t, tlsHandshake(t, cfg.TLSConfig.Clone(), otherCA.issue(t, rdsEndpoint)))
	require.Error(t, tlsHandshake(t, cfg.TLSConfig.Clone(), ca.issue(t, "other.example.com")))

	args, err := d.dumpConnectionArgs("shop", false)
	require.NoError(t, err)
	assert.Equal(t, []string{"-d", "host='localhost' port='5432' user='alice' dbname='shop' sslmode='verify-full' sslrootcert='" +
		rdsBundlePath + "'"}, args, "pg_dump must target the token endpoint with verify-full")
}

func TestRDSSetupConnectionOptions_ConnectionStringMustVerify(t *testing.T) {
	isolateLibpqEnv(t)

	const kv, uri = "host=tunnel.example.com port=6543 user=alice dbname=orig", "postgres://alice@tunnel.example.com:6543/orig"
	caFile := writeTestFile(t, "ca.pem", newTestCA(t).certPEM)
	verified := "sslmode=verify-full&sslrootcert=" + caFile

	tests := []struct{ name, connStr, dbName string }{
		{name: "no sslmode", connStr: kv},
		{name: "require", connStr: kv + " sslmode=require"},
		{name: "require with sslrootcert", connStr: kv + " sslmode=require sslrootcert=" + caFile},
		{name: "verify-ca", connStr: kv + " sslmode=verify-ca sslrootcert=" + caFile},
		{name: "pg_dump takes the last sslmode", connStr: uri + "?sslmode=verify-full&sslmode=require&sslrootcert=" + caFile},
		{name: "libpq has no uri fragment", connStr: uri + "?sslmode=verify-full&sslrootcert=" + caFile + "#&sslmode=disable"},
		{name: "uri ssl=true", connStr: uri + "?sslmode=verify-full&sslrootcert=" + caFile + "&ssl=true"},
		{name: "pg_dump gets no empty fragment", connStr: uri + "?sslmode=verify-full&sslrootcert=" + caFile + "&ssl=true#"},
		{name: "requiressl=0", connStr: kv + " sslmode=verify-full sslrootcert=" + caFile + " requiressl=0"},
		{name: "requiressl=1", connStr: uri + "?sslmode=verify-full&sslrootcert=" + caFile + "&requiressl=1"},
		{name: "a string that does not parse", connStr: "host='tunnel.example.com"},
		{name: "uri raw space after a key", connStr: uri + "?sslmode=verify-full&sslrootcert=" + caFile + "&sslmode =disable"},
		{name: "uri raw space before a key", connStr: uri + "?sslmode=verify-full&sslrootcert=" + caFile + "& sslmode=disable"},
		{name: "uri raw space before a value", connStr: uri + "?sslmode=verify-full&sslrootcert=" + caFile + "&ssl= true"},
		{name: "uri raw space after ssl", connStr: uri + "?sslmode=verify-full&sslrootcert=" + caFile + "&ssl =true"},
		{name: "empty last value takes the database name", connStr: kv + " sslmode=verify-full sslrootcert=" + caFile + " application_name="},
		{name: "escaped last space takes the database name", connStr: kv + " sslmode=verify-full sslrootcert=" + caFile + ` application_name=dle\ `},
		{name: "abstract unix socket", connStr: "host=@tunnel port=6543 user=alice sslmode=verify-full sslrootcert=" + caFile},
		{name: "abstract unix socket in a host list", connStr: "host=tunnel.example.com,@tunnel user=alice sslmode=verify-full sslrootcert=" + caFile},
		{name: "abstract unix socket as the last host", connStr: kv + " sslmode=verify-full sslrootcert=" + caFile + " host=@tunnel"},
		{name: "unix socket directory as the last host", connStr: kv + " sslmode=verify-full sslrootcert=" + caFile + " host=/sockdir"},
		{name: "unix socket directory", connStr: "host=/var/run/postgresql user=alice sslmode=verify-full sslrootcert=" + caFile},
		{name: "keyword tab after an empty last value", connStr: kv + " sslmode=verify-full sslrootcert=" + caFile + " application_name=\t"},
		{name: "uri host key with a socket directory", connStr: uri + "?" + verified + "&host=tunnel.example.com&host=/sockdir"},
		{name: "uri host key with an abstract socket", connStr: uri + "?" + verified + "&host=tunnel.example.com&host=@tunnel"},
		{name: "uri percent-encoded host key", connStr: uri + "?" + verified + "&host=tunnel.example.com&%68ost=/sockdir"},
		{name: "uri empty host key", connStr: uri + "?" + verified + "&host=tunnel.example.com&host="},
		{name: "uri empty host item", connStr: "postgres://alice@tunnel.example.com:6543,:6544/orig?" + verified},
		{name: "uri two @ in the user info", connStr: "postgres://alice@@tunnel:6543/orig?" + verified},
		{name: "uri percent-encoded user info", connStr: "postgres://alice@%2Fsockdir@tunnel.example.com:6543/orig?" + verified},
		{name: "uri percent in the user", connStr: "postgres://al%69ce@tunnel.example.com:6543/orig?" + verified},
		{name: "uri password part", connStr: "postgres://alice:secret@tunnel.example.com:6543/orig?" + verified},
		{name: "uri percent in a value", connStr: uri + "?" + verified + "&application_name=a%2Db"},
		{name: "uri repeated key", connStr: uri + "?" + verified + "&connect_timeout=5&connect_timeout=6"},
		{name: "uri repeated sslmode", connStr: uri + "?" + verified + "&sslmode=verify-full"},
		{name: "uri repeated sslrootcert", connStr: uri + "?" + verified + "&sslrootcert=" + caFile},
		{name: "uri host key", connStr: uri + "?" + verified + "&host=tunnel.example.com"},
		{name: "uri hostaddr key", connStr: uri + "?" + verified + "&hostaddr=127.0.0.1"},
		{name: "uri dbname key", connStr: uri + "?" + verified + "&dbname=other"},
		{name: "uri ipv6 host", connStr: "postgres://alice@[::1]:6543/orig?" + verified},
		{name: "uri upper-case key", connStr: uri + "?" + verified + "&Application_name=nightly"},
		{name: "keyword escaped socket directory", connStr: `host=\/var/run/postgresql port=6543 user=alice sslmode=verify-full sslrootcert=` + caFile},
		{name: "keyword escaped abstract socket", connStr: `host=\@tunnel port=6543 user=alice sslmode=verify-full sslrootcert=` + caFile},
		{name: "keyword quoted escaped socket", connStr: `host='\/tmp' port=6543 user=alice sslmode=verify-full sslrootcert=` + caFile},
		{name: "keyword escaped socket in a host list", connStr: `host=tunnel.example.com,\@x user=alice sslmode=verify-full sslrootcert=` + caFile},
		{name: "keyword backslash in another value", connStr: kv + " sslmode=verify-full sslrootcert=" + caFile + ` application_name=a\b`},
		{name: "keyword host list", connStr: "host=a.example.com,b.example.com user=alice sslmode=verify-full sslrootcert=" + caFile},
		{name: "uri two hosts", connStr: "postgres://alice@a.example.com:6543,b.example.com:6544/orig?" + verified},
		{name: "keyword open quote at the end", dbName: "a=b",
			connStr: kv + " sslmode=verify-full sslrootcert=" + caFile + " application_name='"},
		{name: "keyword quote inside an unquoted value", dbName: "a=b",
			connStr: kv + " sslmode=verify-full sslrootcert=" + caFile + " application_name=a'b application_name='c"},
		{name: "keyword space around =", connStr: "host = tunnel.example.com port=6543 user=alice sslmode=verify-full sslrootcert=" + caFile},
		{name: "keyword quoted value followed by a keyword", connStr: kv + " sslmode=verify-full sslrootcert=" + caFile + " application_name='a'connect_timeout=5"},
		{name: "keyword upper-case key", connStr: kv + " sslmode=verify-full sslrootcert=" + caFile + " Application_name=nightly"},
		{name: "keyword backslash in a quoted value", connStr: kv + " sslmode=verify-full sslrootcert=" + caFile + ` application_name='a\b'`},
		{name: "keyword nul byte", connStr: kv + " sslmode=verify-full sslrootcert=" + caFile + " application_name=x\x00 port=1"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d := newRDSDumpJob(t, tc.connStr, nil)
			d.Source.Connection.DBName = tc.dbName

			err := d.setupConnectionOptions(context.Background(), "dump-container-id")
			require.Error(t, err)
			assert.Contains(t, err.Error(), "remove source.connectionString")
			assert.Contains(t, err.Error(), "set sslmode=verify-full and give the CA file with sslrootcert")

			if strings.HasPrefix(tc.connStr, "postgres") {
				assert.Contains(t, err.Error(), "no host, hostaddr or dbname key")
			} else {
				assert.Contains(t, err.Error(), "no empty unquoted value")
			}

			assert.NotContains(t, err.Error(), "tunnel.example.com")
			assert.True(t, d.config.db.Password == "", "no token is generated")

			act, err := d.ReportActivity(context.Background())
			require.NoError(t, err)
			assert.Empty(t, act.Source, "a failed setup must not publish the connection")
		})
	}
}

func TestRDSSetupConnectionOptions_KeywordStringMustSetHost(t *testing.T) {
	isolateLibpqEnv(t)
	t.Setenv("PGHOST", "tunnel.example.com")

	caFile := writeTestFile(t, "ca.pem", newTestCA(t).certPEM)

	tests := []struct{ name, connStr string }{
		{name: "no host", connStr: "port=6543 user=alice sslmode=verify-full sslrootcert=" + caFile},
		{name: "empty host", connStr: "host='' port=6543 user=alice sslmode=verify-full sslrootcert=" + caFile},
		{name: "last host empty", connStr: "host=tunnel.example.com user=alice sslmode=verify-full sslrootcert=" + caFile + " host=''"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d := newRDSDumpJob(t, tc.connStr, nil)

			require.Error(t, d.setupConnectionOptions(context.Background(), "dump-container-id"))
			assert.True(t, d.config.db.Password == "", "no token is generated")
		})
	}
}

func TestRDSSetupConnectionOptions_PlainConnectionStringGetsToken(t *testing.T) {
	isolateLibpqEnv(t)

	caFile := writeTestFile(t, "ca.pem", newTestCA(t).certPEM)
	verified := "sslmode=verify-full&sslrootcert=" + caFile

	tests := []struct{ name, connStr string }{
		{name: "uri with one host", connStr: "postgres://alice@tunnel.example.com/orig?" + verified},
		{name: "uri with a port", connStr: "postgresql://alice@tunnel.example.com:6543/orig?" + verified},
		{name: "uri host name with _", connStr: "postgres://alice@pg_source:6543/orig?" + verified},
		{name: "uri with extra keys", connStr: "postgres://alice@tunnel.example.com:6543/orig?" + verified +
			"&connect_timeout=10&application_name=dblab_nightly"},
		{name: "uri without user and database", connStr: "postgres://tunnel.example.com:6543?" + verified},
		{name: "keyword form", connStr: "host=tunnel.example.com port=6543 user=alice sslmode=verify-full sslrootcert=" + caFile},
		{name: "keyword = at the end of the last value", connStr: "host=tunnel.example.com user=alice sslmode=verify-full sslrootcert=" + caFile + " application_name=nightly="},
		{name: "keyword quoted value with a space", connStr: "host=tunnel.example.com sslmode=verify-full sslrootcert=" + caFile + " application_name='nightly dump'"},
		{name: "keyword quoted options", connStr: "host=tunnel.example.com sslmode=verify-full sslrootcert=" + caFile + " options='-c statement_timeout=0'"},
		{name: "keyword host name with _", connStr: "host=pg_source port=6543 user=alice sslmode=verify-full sslrootcert=" + caFile},
		{name: "keyword string that ends in a line break", connStr: "host=tunnel.example.com user=alice sslmode=verify-full sslrootcert=" + caFile + "\n"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer

			log.SetOutput(&buf)
			defer log.ResetOutput()

			d := newRDSDumpJob(t, tc.connStr, nil)

			require.NoError(t, d.setupConnectionOptions(context.Background(), "dump-container-id"))
			assert.True(t, d.config.db.Password != "", "a token is generated")
			assert.NotContains(t, buf.String(), "WARNING")
		})
	}
}

func TestRDSSetupConnectionOptions_VerifiedConnectionStringAsOnMaster(t *testing.T) {
	isolateLibpqEnv(t)

	var buf bytes.Buffer

	log.SetOutput(&buf)
	defer log.ResetOutput()

	connStr := "host=tunnel.example.com port=6543 user=alice dbname=orig sslmode=verify-full sslrootcert=" +
		writeTestFile(t, "ca.pem", newTestCA(t).certPEM)

	d := newRDSDumpJob(t, connStr, nil)

	require.NoError(t, d.setupConnectionOptions(context.Background(), "dump-container-id"))
	checkRDSToken(t, d.config.db.Password)

	cfg, err := sourcePgxConfig(connStr, d.config.db, "shop")
	require.NoError(t, err)
	assert.Equal(t, "tunnel.example.com", cfg.Host)
	assert.Equal(t, uint16(6543), cfg.Port)
	assert.True(t, cfg.Password == d.config.db.Password, "the engine connection uses the token")

	args, err := d.dumpConnectionArgs("shop", false)
	require.NoError(t, err)
	assert.Equal(t, []string{"-d", connStr + " dbname='shop'"}, args)

	envs := d.getExecEnvironmentVariables()
	assert.Equal(t, "verify-ca", envValue(envs, "PGSSLMODE"))
	assert.Equal(t, rdsBundlePath, envValue(envs, "PGSSLROOTCERT"))
	assert.NotContains(t, buf.String(), "WARNING")
}

func TestRDSSetupConnectionOptions_BundleBehindSymlinks(t *testing.T) {
	isolateLibpqEnv(t)

	ca := newTestCA(t)
	loop := map[string]string{rdsBundlePath: "a.pem", "/nonexistent-in-engine/a.pem": rdsBundlePath}

	tests := []struct {
		name    string
		links   map[string]string
		wantErr bool
	}{
		{name: "absolute target", links: map[string]string{rdsBundlePath: "/etc/ssl/real.pem"}},
		{name: "relative target", links: map[string]string{rdsBundlePath: "../etc/ssl/real.pem"}},
		{name: "two links", links: map[string]string{rdsBundlePath: "next.pem", "/nonexistent-in-engine/next.pem": "/etc/ssl/real.pem"}},
		{name: "a link loop", links: loop, wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d := newRDSDumpJob(t, "", nil)
			d.dockerClient = newFakeDocker(t, map[string][]byte{"/etc/ssl/real.pem": ca.certPEM}, tc.links)

			err := d.setupConnectionOptions(context.Background(), "dump-container-id")
			if tc.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "is not a regular file")

				return
			}

			require.NoError(t, err)

			cfg, err := sourcePgxConfig("", d.config.db, "shop")
			require.NoError(t, err)
			require.NoError(t, tlsHandshake(t, cfg.TLSConfig.Clone(), ca.issue(t, rdsEndpoint)))
		})
	}
}

func TestRDSSetupConnectionOptions_BundleInNeitherContainer(t *testing.T) {
	isolateLibpqEnv(t)

	d := newRDSDumpJob(t, "", nil)

	err := d.setupConnectionOptions(context.Background(), "dump-container-id")
	require.Error(t, err)
	assert.Contains(t, err.Error(), rdsBundlePath)
	assert.Contains(t, err.Error(), "engine container")
	assert.Contains(t, err.Error(), dumpContainerPrefix+"instance")

	act, err := d.ReportActivity(context.Background())
	require.NoError(t, err)
	assert.Empty(t, act.Source, "a failed setup must not publish the connection")
}

// rotatingCredentials changes the session token even when both dumps start in the same second.
type rotatingCredentials struct {
	calls int
}

func (r *rotatingCredentials) IsExpired() bool { return true }

func (r *rotatingCredentials) Retrieve() (credentials.Value, error) {
	r.calls++

	return credentials.Value{
		AccessKeyID: "AKIDEXAMPLE", SecretAccessKey: "secret-key", SessionToken: fmt.Sprintf("session-%d", r.calls),
	}, nil
}

func TestRDSRefreshToken_NewTokenForEachDatabase(t *testing.T) {
	isolateLibpqEnv(t)

	ctx := context.Background()
	d := newRDSDumpJob(t, "", map[string][]byte{rdsBundlePath: newTestCA(t).certPEM})
	rdsSvc, describes := newCountingFakeRDS(t)
	d.dumper.(*rdsDumper).rdsSvc = rdsSvc
	require.NoError(t, d.setupConnectionOptions(ctx, "dump-container-id"))
	roots := d.config.db.rootCAs

	rdsSvc.Config.Credentials = credentials.NewCredentials(&rotatingCredentials{})
	passwords := make(chan string, 2)
	d.dockerClient = newDumpExecClient(t, passwords)
	dbs := map[string]DumpDefinition{"db1": {}, "db2": {}}
	require.NoError(t, d.dumpDatabases(ctx, "dump-container-id", dbs))

	require.Len(t, passwords, 2)
	for _, session := range []string{"session-1", "session-2"} {
		query := checkRDSToken(t, <-passwords)
		assert.Equal(t, session, query.Get("X-Amz-Security-Token"))
	}

	assert.Equal(t, int32(1), describes.Load())
	assert.Same(t, roots, d.config.db.rootCAs)
	assert.True(t, d.config.ready)

	rdsSvc.Config.Credentials = credentials.NewStaticCredentials("", "", "")
	err := d.dumpDatabases(ctx, "dump-container-id", map[string]DumpDefinition{"db3": {}})
	require.ErrorIs(t, err, credentials.ErrStaticCredentialsEmpty)
	assert.ErrorContains(t, err, "db3")
	assert.Empty(t, passwords, "a signing failure must stop the dump")
}

func TestRDSReportActivity_SignsEachPollWithoutChangingTheDumpToken(t *testing.T) {
	isolateLibpqEnv(t)

	ctx := context.Background()
	d := newRDSDumpJob(t, "", map[string][]byte{rdsBundlePath: newTestCA(t).certPEM})
	rdsSvc, describes := newCountingFakeRDS(t)
	d.dumper.(*rdsDumper).rdsSvc = rdsSvc
	require.NoError(t, d.setupConnectionOptions(ctx, "dump-container-id"))
	published := d.config.db

	rdsSvc.Config.Credentials = credentials.NewCredentials(&rotatingCredentials{})

	for _, session := range []string{"session-1", "session-2"} {
		conn, err := d.activityConnection()
		require.NoError(t, err)
		require.NotNil(t, conn)
		assert.Same(t, published.rootCAs, conn.rootCAs)

		query := checkRDSToken(t, conn.Password)
		assert.Equal(t, session, query.Get("X-Amz-Security-Token"))
	}

	rdsSvc.Config.Credentials = credentials.NewStaticCredentials("", "", "")
	_, err := d.ReportActivity(ctx)
	require.ErrorIs(t, err, credentials.ErrStaticCredentialsEmpty)
	assert.Equal(t, int32(1), describes.Load())
	assert.True(t, d.config.db == published, "polling must preserve the dump connection")
	assert.True(t, d.config.ready)

	t.Setenv("PGPASSWORD", "override")
	conn, err := d.activityConnection()
	require.NoError(t, err)
	require.NotNil(t, conn)
	assert.Equal(t, "override", conn.Password)
}

func newDumpExecClient(t *testing.T, passwords chan<- string) *client.Client {
	t.Helper()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/exec"):
			var exec client.ExecCreateOptions
			if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&exec)) {
				http.Error(w, "invalid exec request", http.StatusBadRequest)
				return
			}

			assert.Equal(t, "pg_dump", exec.Cmd[0])
			passwords <- envValue(exec.Env, "PGPASSWORD")
			_, _ = w.Write([]byte(`{"Id":"dump"}`))
		case strings.HasSuffix(r.URL.Path, "/exec/dump/start"):
			w.Header().Set("Connection", "close")
			w.WriteHeader(http.StatusSwitchingProtocols)
		case strings.HasSuffix(r.URL.Path, "/exec/dump/json"):
			_, _ = w.Write([]byte(`{"ExitCode":0}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	docker, err := client.New(client.WithHost("tcp://"+srv.Listener.Addr().String()), client.WithAPIVersion("1.47"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = docker.Close() })

	return docker
}

func TestRDSRefreshToken_OtherSourcesKeepTheirConnection(t *testing.T) {
	isolateLibpqEnv(t)

	for _, sourceType := range []string{"", sourceTypeLocal, sourceTypeRemote} {
		d := &DumpJob{DumpOptions: DumpOptions{Source: Source{Type: sourceType}}}
		require.NoError(t, d.setupDumper())

		conn := Connection{Host: "source.example.com", Username: "alice", Password: "secret"}
		d.publishConnection(conn, true)

		require.NoError(t, d.refreshRDSToken(), sourceType)
		assert.Equal(t, conn, d.config.db, sourceType)

		poll, err := d.activityConnection()
		require.NoError(t, err)
		assert.Equal(t, &conn, poll, sourceType)
	}
}
