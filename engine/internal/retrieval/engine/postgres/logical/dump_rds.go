/*
2020 © Postgres.ai
*/

package logical

import (
	"archive/tar"
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"os"
	"path"

	"github.com/aws/aws-sdk-go/aws"         //nolint:staticcheck // TODO: migrate to aws-sdk-go-v2
	"github.com/aws/aws-sdk-go/aws/session" //nolint:staticcheck // TODO: migrate to aws-sdk-go-v2
	"github.com/aws/aws-sdk-go/service/iam" //nolint:staticcheck // TODO: migrate to aws-sdk-go-v2
	"github.com/aws/aws-sdk-go/service/rds" //nolint:staticcheck // TODO: migrate to aws-sdk-go-v2
	"github.com/aws/aws-sdk-go/service/rds/rdsutils"
	"github.com/moby/moby/client"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/log"
)

const (
	sslRootCert       = "/cert/ssl-combined-ca-bundle.pem"
	sslModeVerifyCA   = "verify-ca"
	sslModeVerifyFull = "verify-full"

	rdsDatabaseListQuery = `select datname from pg_catalog.pg_database
	where not datistemplate and has_database_privilege('%s', datname, 'CONNECT')`
)

type rdsDumper struct {
	rdsCfg *RDSConfig
	iamSvc *iam.IAM
	rdsSvc *rds.RDS
}

// RDSConfig describes configuration of an RDS instance.
type RDSConfig struct {
	AWSRegion   string `yaml:"awsRegion"`
	DBInstance  string `yaml:"dbInstanceIdentifier"`
	SSLRootCert string `yaml:"sslRootCert"`
}

func newRDSDumper(rdsCfg *RDSConfig) (*rdsDumper, error) {
	awsSession, err := session.NewSession(&aws.Config{
		Region: aws.String(rdsCfg.AWSRegion),
	})
	if err != nil {
		return nil, fmt.Errorf("failed to start AWS session: %w", err)
	}

	credentials, err := awsSession.Config.Credentials.Get()
	if err != nil || !credentials.HasKeys() {
		log.Dbg(err)

		return nil, errors.New(`failed to check AWS credentials.
Set up valid environment variables AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY`)
	}

	return &rdsDumper{
		rdsCfg: rdsCfg,
		iamSvc: iam.New(awsSession, aws.NewConfig()),
		rdsSvc: rds.New(awsSession),
	}, nil
}

// GetCmdEnvVariables returns dumper environment variables.
func (r *rdsDumper) GetCmdEnvVariables() []string {
	cert := sslRootCert

	if r.rdsCfg.SSLRootCert != "" {
		cert = r.rdsCfg.SSLRootCert
	}

	execEnvs := []string{
		"PGSSLROOTCERT=" + cert,
		"PGSSLMODE=verify-ca",
	}

	return execEnvs
}

// SetConnectionOptions sets connection options for dumping.
func (r *rdsDumper) SetConnectionOptions(ctx context.Context, c *Connection) error {
	dbInstancesOutput, err := r.rdsSvc.DescribeDBInstancesWithContext(ctx, &rds.DescribeDBInstancesInput{
		DBInstanceIdentifier: aws.String(r.rdsCfg.DBInstance),
	})
	if err != nil {
		return err
	}

	const expectedDBInstances = 1

	if len(dbInstancesOutput.DBInstances) != expectedDBInstances {
		return fmt.Errorf("invalid quantity of DBInstances: %d", len(dbInstancesOutput.DBInstances))
	}

	dbInstance := dbInstancesOutput.DBInstances[0]

	c.Host = aws.StringValue(dbInstance.Endpoint.Address)
	c.Port = int(aws.Int64Value(dbInstance.Endpoint.Port))
	r.setTLSOptions(c)

	return r.setAuthToken(c)
}

// setAuthToken signs for the resolved rds endpoint and database user already stored in c.
func (r *rdsDumper) setAuthToken(c *Connection) error {
	dbAuthToken, err := rdsutils.BuildAuthToken(
		fmt.Sprintf("%s:%d", c.Host, c.Port),
		r.rdsCfg.AWSRegion,
		c.Username,
		r.rdsSvc.Config.Credentials,
	)
	if err != nil {
		return fmt.Errorf("failed to build an auth token: %w", err)
	}

	c.Password = dbAuthToken

	return nil
}

// setTLSOptions makes the discrete connection verify the RDS certificate chain and the endpoint host name: the
// certificate of an RDS instance names its endpoint, and the connection host is that endpoint. A source
// connectionString does not use these fields.
func (r *rdsDumper) setTLSOptions(c *Connection) {
	c.SSLMode = sslModeVerifyFull
	c.SSLRootCert = sslRootCert

	if r.rdsCfg.SSLRootCert != "" {
		c.SSLRootCert = r.rdsCfg.SSLRootCert
	}
}

func (r *rdsDumper) GetDatabaseListQuery(username string) string {
	return fmt.Sprintf(rdsDatabaseListQuery, username) //nolint:gosec // username is a trusted configuration value, not direct user input
}

// maxCABundleSize limits the CA bundle read from the dump container.
const maxCABundleSize = 4 << 20

// rdsRootCAs loads the RDS CA bundle for the engine connections. The engine reads path from its own file system
// first. Setups that give the bundle only to the dump container keep working: the engine then reads the same path
// from the running dump container. Without the bundle the setup fails; it never falls back to an unverified
// connection.
func (d *DumpJob) rdsRootCAs(ctx context.Context, contID, path string) (*x509.CertPool, error) {
	bundle, err := os.ReadFile(path)
	if err != nil {
		bundle, err = readContainerFile(ctx, d.dockerClient, contID, path)
	}

	if err != nil {
		return nil, fmt.Errorf("cannot read the RDS CA bundle %s in the engine container or in the dump container %s: "+
			"mount it into one of them at this path, or set rdsIam.sslRootCert: %w", path, d.dumpContainerName(), err)
	}

	rootCAs := x509.NewCertPool()
	if !rootCAs.AppendCertsFromPEM(bundle) {
		return nil, fmt.Errorf("the RDS CA bundle %s contains no PEM certificate", path)
	}

	return rootCAs, nil
}

// maxSymlinkHops limits the symbolic links that readContainerFile follows.
const maxSymlinkHops = 5

// readContainerFile returns the content of the regular file at path in the container. It follows symbolic links,
// because the archive of a link holds the link itself.
func readContainerFile(ctx context.Context, docker *client.Client, contID, path string) ([]byte, error) {
	current := path

	for range maxSymlinkHops + 1 {
		data, target, err := copyContainerFile(ctx, docker, contID, current)
		if err != nil || target == "" {
			return data, err
		}

		current = linkTarget(current, target)
	}

	return nil, fmt.Errorf("%s is not a regular file", path)
}

// linkTarget returns the path that the link at linkPath points to: an absolute target, or a target relative to the
// directory of the link.
func linkTarget(linkPath, target string) string {
	if path.IsAbs(target) {
		return target
	}

	return path.Join(path.Dir(linkPath), target)
}

// copyContainerFile returns the content of the file at path in the container, or the target when it is a symbolic link.
func copyContainerFile(ctx context.Context, docker *client.Client, contID, path string) ([]byte, string, error) {
	copyResult, err := docker.CopyFromContainer(ctx, contID, client.CopyFromContainerOptions{SourcePath: path})
	if err != nil {
		return nil, "", err
	}

	defer func() { _ = copyResult.Content.Close() }()

	tr := tar.NewReader(copyResult.Content)

	header, err := tr.Next()
	if err != nil {
		return nil, "", fmt.Errorf("read the archive of %s: %w", path, err)
	}

	switch header.Typeflag {
	case tar.TypeReg:
		data, err := io.ReadAll(io.LimitReader(tr, maxCABundleSize))
		return data, "", err

	case tar.TypeSymlink:
		if header.Linkname != "" {
			return nil, header.Linkname, nil
		}
	}

	return nil, "", fmt.Errorf("%s is not a regular file", path)
}
