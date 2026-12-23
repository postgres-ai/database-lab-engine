/*
2020 © Postgres.ai
*/

package logical

import (
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"

	"gitlab.com/postgres-ai/database-lab/v3/internal/diagnostic"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/databases/postgres/pgconfig"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/resources"
	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/config"
	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/dbmarker"
	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/engine/postgres/tools"
	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/engine/postgres/tools/activity"
	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/engine/postgres/tools/cont"
	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/engine/postgres/tools/db"
	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/engine/postgres/tools/defaults"
	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/engine/postgres/tools/health"
	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/options"
	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/probe"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/config/global"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/log"
)

const (
	// DumpJobType declares a job type for logical dumping.
	DumpJobType = "logicalDump"

	// Defines dump options.
	dumpContainerPrefix = "dblab_ld_"

	// Defines a temporary directory path as a PGDATA to dump a database without immediate restore.
	tmpDBLabPGDataDir = "/tmp/dblab_dump"

	// Defines dump source types.
	sourceTypeLocal  = "local"
	sourceTypeRemote = "remote"
	sourceTypeRDS    = "rdsIam"

	// reservePort defines reserve port in case of a local dump.
	reservePort = 9999

	// Container network modes.
	networkModeDefault = container.NetworkMode("default")
	networkModeHost    = container.NetworkMode("host")

	// PostgreSQL pg_dump formats.
	customFormat    = "custom"
	plainFormat     = "plain"
	directoryFormat = "directory"
)

// DumpJob declares a job for logical dumping.
type DumpJob struct {
	name         string
	dockerClient *client.Client
	fsPool       *resources.Pool
	globalCfg    *global.Config
	engineProps  *global.EngineProps
	config       dumpJobConfig
	dumper       dumper
	dbMarker     *dbmarker.Marker
	dbMark       *dbmarker.Config
	DumpOptions
}

// DumpOptions defines a logical dump options.
type DumpOptions struct {
	DumpLocation    string                    `yaml:"dumpLocation"`
	DockerImage     string                    `yaml:"dockerImage"`
	ContainerConfig map[string]interface{}    `yaml:"containerConfig"`
	Connection      Connection                `yaml:"connection"`
	Source          Source                    `yaml:"source"`
	Databases       map[string]DumpDefinition `yaml:"databases"`
	ParallelJobs    int                       `yaml:"parallelJobs"`
	Restore         ImmediateRestore          `yaml:"immediateRestore"`
	CustomOptions   []string                  `yaml:"customOptions"`
}

// Source describes source of data to dump.
type Source struct {
	Type string `yaml:"type"`
	// ConnectionString is an optional libpq connection string (URI or
	// keyword/value form) describing the source. When set it wins over the
	// discrete Connection fields and preserves every libpq option (sslmode,
	// connect_timeout, options, …) end-to-end into pg_dump and the engine's
	// own pgx connections to the source. The password must never be embedded
	// in it — it is supplied separately via Connection.Password / PGPASSWORD.
	//
	// It is intended for remote/managed sources: the connection target is used
	// verbatim (including any explicit port), so the local-source reserve-port
	// remapping in getEnvironmentVariables does not apply when it is set.
	ConnectionString string     `yaml:"connectionString"`
	Connection       Connection `yaml:"connection"`
	RDS              *RDSConfig `yaml:"rdsIam"`
}

// DumpDefinition describes a database for dumping.
type DumpDefinition struct {
	Tables        []string        `yaml:"tables"`
	ExcludeTables []string        `yaml:"excludeTables"`
	Format        string          `yaml:"format"`
	Compression   compressionType `yaml:"compression"`
	dbName        string
}

type dumpJobConfig struct {
	db Connection
	// mu guards db and ready, which activity polling reads during a run.
	mu sync.Mutex
	// ready reports that db holds the complete connection of the current run.
	ready bool
}

// dumper describes the interface to prepare environment for a logical dump.
type dumper interface {
	// GetEnvVariables returns dumper environment variables.
	GetCmdEnvVariables() []string

	// SetConnectionOptions sets connection options for dumping.
	SetConnectionOptions(context.Context, *Connection) error

	// GetDatabaseListQuery provides the query to get the list of databases for dumping.
	GetDatabaseListQuery(username string) string
}

// Connection provides connection options.
type Connection struct {
	Host        string `yaml:"host"`
	Port        int    `yaml:"port"`
	DBName      string `yaml:"dbname"`
	Username    string `yaml:"username"`
	Password    string `yaml:"password" json:"-"`
	SSLMode     string `yaml:"sslmode"`
	SSLRootCert string `yaml:"sslrootcert"`

	// rootCAs verify the source in the engine in place of the SSLRootCert file.
	rootCAs *x509.CertPool
}

// ImmediateRestore contains options for direct data restore without saving the dump file on disk.
type ImmediateRestore struct {
	Enabled       bool              `yaml:"enabled"`
	Configs       map[string]string `yaml:"configs"`
	CustomOptions []string          `yaml:"customOptions"`
}

// NewDumpJob creates a new DumpJob.
func NewDumpJob(jobCfg config.JobConfig, global *global.Config, engineProps *global.EngineProps) (*DumpJob, error) {
	dumpJob := &DumpJob{
		name:         jobCfg.Spec.Name,
		dockerClient: jobCfg.Docker,
		fsPool:       jobCfg.FSPool,
		globalCfg:    global,
		engineProps:  engineProps,
		dbMarker:     jobCfg.Marker,
		dbMark: &dbmarker.Config{
			DataType: dbmarker.LogicalDataType,
		},
	}

	if err := dumpJob.Reload(jobCfg.Spec.Options); err != nil {
		return nil, fmt.Errorf("failed to load job config: %w", err)
	}

	if err := dumpJob.setupDumper(); err != nil {
		return nil, fmt.Errorf("failed to set up a dump helper: %w", err)
	}

	return dumpJob, nil
}

func (d *DumpJob) validate() error {
	if d.Restore.Enabled && d.ParallelJobs > 1 {
		return errors.New(`parallel backup not supported for the direct restore. 
Either set 'numberOfJobs' equals to 1 or disable the restore section`)
	}

	if d.Source.Type != sourceTypeRDS {
		return ValidateSourceTLS(d.Source.Connection.SSLMode, d.Source.Connection.SSLRootCert)
	}

	return nil
}

func (d *DumpJob) setDefaults() {
	// TODO: Default yaml values in tags.
	if d.DumpOptions.Source.Connection.Port == 0 {
		d.DumpOptions.Source.Connection.Port = defaults.Port
	}

	if d.DumpOptions.Source.Connection.Username == "" {
		d.DumpOptions.Source.Connection.Username = defaults.Username
	}

	if d.DumpOptions.ParallelJobs == 0 {
		d.DumpOptions.ParallelJobs = defaultParallelJobs
	}

	d.publishConnection(d.DumpOptions.Source.Connection, false)
}

// publishConnection replaces the source connection in one step, so that a concurrent activity request never sees
// a part of it, for example an RDS token with the TLS settings of an earlier connection.
func (d *DumpJob) publishConnection(conn Connection, ready bool) {
	d.config.mu.Lock()
	defer d.config.mu.Unlock()

	d.config.db = conn
	d.config.ready = ready
}

// setupDumper sets up a tool to perform physical restoring.
func (d *DumpJob) setupDumper() error {
	switch d.Source.Type {
	case sourceTypeLocal, sourceTypeRemote, "":
		d.dumper = newDefaultDumper()
		return nil

	case sourceTypeRDS:
		if d.Source.RDS == nil {
			return errors.New("the RDS IAM configuration section must not be empty when using the RDS IAM source type")
		}

		dumper, err := newRDSDumper(d.Source.RDS)
		if err != nil {
			return fmt.Errorf("failed to create an RDS IAM dumper: %w", err)
		}

		d.dumper = dumper

		return nil
	}

	return fmt.Errorf("unknown source type given: %v", d.Source.Type)
}

func (d *DumpJob) dumpContainerName() string {
	return dumpContainerPrefix + d.engineProps.InstanceID
}

// Name returns a name of the job.
func (d *DumpJob) Name() string {
	return d.name
}

// Reload reloads job configuration.
func (d *DumpJob) Reload(cfg map[string]interface{}) (err error) {
	if err := options.Unmarshal(cfg, &d.DumpOptions); err != nil {
		return fmt.Errorf("failed to unmarshal configuration options: %w", err)
	}

	if err := d.applySourceConnectionString(); err != nil {
		return fmt.Errorf("invalid source connection string: %w", err)
	}

	if err := d.validate(); err != nil {
		return fmt.Errorf("invalid logical dump job: %w", err)
	}

	d.setDefaults()

	return nil
}

// applySourceConnectionString derives the discrete source connection fields
// (host/port/username/dbname) from Source.ConnectionString when it is set. The
// connection string wins over any YAML connection.* values, which then serve
// only display and validation. The password is never taken from the string —
// it is kept in Connection.Password (or supplied via PGPASSWORD) so it never
// reaches logs, telemetry, or projection writes.
func (d *DumpJob) applySourceConnectionString() error {
	if d.DumpOptions.Source.ConnectionString == "" {
		return nil
	}

	if d.DumpOptions.Source.Connection.SSLMode != "" || d.DumpOptions.Source.Connection.SSLRootCert != "" {
		return errors.New("source.connection.sslmode and source.connection.sslrootcert apply only without " +
			"source.connectionString: set the TLS options inside source.connectionString")
	}

	conn, err := probe.ParseConnectionString(d.DumpOptions.Source.ConnectionString)
	if err != nil {
		return err
	}

	password := d.DumpOptions.Source.Connection.Password
	d.DumpOptions.Source.Connection = Connection{
		Host:     conn.Host,
		Port:     conn.Port,
		DBName:   conn.DBName,
		Username: conn.Username,
		Password: password,
	}

	return nil
}

// activityConnection signs a private copy for each poll because a single dump can outlive its token.
func (d *DumpJob) activityConnection() (*Connection, error) {
	d.config.mu.Lock()
	conn, ready := d.config.db, d.config.ready
	d.config.mu.Unlock()

	if !ready {
		return nil, nil
	}

	rds, ok := d.dumper.(*rdsDumper)
	if !ok || os.Getenv("PGPASSWORD") != "" {
		conn.Password = d.passwordFor(conn)

		return &conn, nil
	}

	if err := rds.setAuthToken(&conn); err != nil {
		return nil, fmt.Errorf("failed to sign RDS IAM token for source activity: %w", err)
	}

	return &conn, nil
}

// ReportActivity reports the current job activity.
func (d *DumpJob) ReportActivity(ctx context.Context) (*activity.Activity, error) {
	jobActivity := &activity.Activity{}

	conn, err := d.activityConnection()
	if err != nil {
		return nil, err
	}

	if conn != nil {
		pgeList, err := dbSourceActivity(ctx, d.DumpOptions.Source.ConnectionString, *conn)
		if err != nil {
			return nil, fmt.Errorf("failed to get source activity: %w", err)
		}

		jobActivity.Source = pgeList
	}

	if d.DumpOptions.Restore.Enabled {
		pgEvents, err := pgContainerActivity(ctx, d.dockerClient, d.dumpContainerName(), d.globalCfg.Database)
		if err != nil {
			log.Err(err)
			return jobActivity, fmt.Errorf("failed to get activity for target container: %w", err)
		}

		jobActivity.Target = pgEvents
	}

	return jobActivity, nil
}

// Run starts the job.
func (d *DumpJob) Run(ctx context.Context) (err error) {
	log.Msg("Run job: ", d.Name())

	dataDir := d.fsPool.DataDir()

	isEmpty, err := tools.IsEmptyDirectory(dataDir)
	if err != nil {
		return fmt.Errorf("failed to explore the data directory: %w", err)
	}

	if d.DumpOptions.Restore.Enabled && !isEmpty {
		log.Warn("The data directory is not empty. Existing data will be overwritten.")

		if err := updateConfigs(dataDir, d.DumpOptions.Restore.Configs); err != nil {
			return fmt.Errorf("failed to update configs: %w", err)
		}
	}

	if err := tools.PullImage(ctx, d.dockerClient, d.DockerImage); err != nil {
		return fmt.Errorf("failed to prepare dump image %q: %w", d.DockerImage, err)
	}

	if err := os.MkdirAll(d.DumpOptions.DumpLocation, 0666); err != nil {
		return fmt.Errorf("failed to create a location directory: %w", err)
	}

	hostConfig, err := d.buildHostConfig(ctx)
	if err != nil {
		return fmt.Errorf("failed to build container host config: %w", err)
	}

	pwd, err := tools.GeneratePassword()
	if err != nil {
		return fmt.Errorf("failed to generate PostgreSQL password: %w", err)
	}

	containerID, err := tools.CreateContainerIfMissing(ctx, d.dockerClient, d.dumpContainerName(), d.buildContainerConfig(pwd), hostConfig)

	if err != nil {
		return fmt.Errorf("failed to create container %q %w", d.dumpContainerName(), err)
	}

	defer tools.RemoveContainer(ctx, d.dockerClient, containerID, cont.StopTimeout)

	defer func() {
		if err != nil {
			tools.PrintContainerLogs(ctx, d.dockerClient, d.dumpContainerName())
		}
	}()

	log.Msg(fmt.Sprintf("Running container: %s. ID: %v", d.dumpContainerName(), containerID))

	if _, err := d.dockerClient.ContainerStart(ctx, containerID, client.ContainerStartOptions{}); err != nil {
		collectDiagnostics(ctx, d.dockerClient, d.dumpContainerName(), dataDir)
		return fmt.Errorf("failed to start container %q: %w", d.dumpContainerName(), err)
	}

	defer d.publishConnection(d.DumpOptions.Source.Connection, false)

	if err := d.setupConnectionOptions(ctx, containerID); err != nil {
		collectDiagnostics(ctx, d.dockerClient, d.dumpContainerName(), dataDir)
		return fmt.Errorf("failed to setup connection options: %w", err)
	}

	log.Msg("Waiting for container readiness")

	if err := tools.MakeDir(ctx, d.dockerClient, containerID, tmpDBLabPGDataDir); err != nil {
		return err
	}

	pgDataDir := tmpDBLabPGDataDir
	if d.DumpOptions.Restore.Enabled {
		pgDataDir = dataDir
	}

	if err := tools.CheckContainerReadiness(ctx, d.dockerClient, containerID); err != nil {
		var errHealthCheck *tools.ErrHealthCheck
		if !errors.As(err, &errHealthCheck) {
			return fmt.Errorf("failed to readiness check: %w", err)
		}

		var configs map[string]string

		if d.DumpOptions.Restore.Enabled {
			configs = d.DumpOptions.Restore.Configs
		}

		if err := setupPGData(ctx, d.dockerClient, pgDataDir, containerID, configs); err != nil {
			collectDiagnostics(ctx, d.dockerClient, d.dumpContainerName(), pgDataDir)
			return fmt.Errorf("failed to set up Postgres data: %w", err)
		}
	}

	versionHint := d.sourceVersionHint(ctx, containerID)
	if versionHint != "" {
		log.Warn(versionHint)
	}

	dbList := d.Databases

	if len(dbList) == 0 {
		dbList, err = d.getDBList(ctx)
		if err != nil {
			return fmt.Errorf("failed to extract the list of databases for dumping: %w", err)
		}
	}

	if err := d.cleanupDumpLocation(ctx, containerID, dbList); err != nil {
		return err
	}

	if err := d.dumpDatabases(ctx, containerID, dbList); err != nil {
		return withHint(err, versionHint)
	}

	if d.DumpOptions.Restore.Enabled {
		if err := d.markDatabaseData(); err != nil {
			return fmt.Errorf("failed to mark the created dump: %w", err)
		}

		analyzeCmd := buildAnalyzeCommand(
			Connection{Username: d.globalCfg.Database.User(), DBName: d.globalCfg.Database.Name()},
			d.DumpOptions.ParallelJobs,
		)

		log.Msg("Running analyze command: ", analyzeCmd)

		if err := tools.ExecCommand(ctx, d.dockerClient, containerID, client.ExecCreateOptions{
			Cmd: analyzeCmd,
			Env: []string{"PGAPPNAME=" + dleRetrieval},
		}); err != nil {
			return fmt.Errorf("failed to recalculate statistics after restore: %w", err)
		}

		if err := tools.RunCheckpoint(ctx, d.dockerClient, containerID, d.globalCfg.Database.User(), d.globalCfg.Database.Name()); err != nil {
			return fmt.Errorf("failed to run checkpoint before stop: %w", err)
		}

		if err := tools.StopPostgres(ctx, d.dockerClient, containerID, dataDir, tools.DefaultStopTimeout); err != nil {
			return fmt.Errorf("failed to stop Postgres instance: %w", err)
		}
	}

	return nil
}

func collectDiagnostics(ctx context.Context, docker *client.Client, postgresName, dataDir string) {
	filterArgs := make(client.Filters).Add("label", fmt.Sprintf("%s=%s", cont.DBLabControlLabel, cont.DBLabDumpLabel))

	if err := diagnostic.CollectDiagnostics(ctx, docker, filterArgs, postgresName, dataDir); err != nil {
		log.Err("failed to collect container diagnostics", err)
	}
}

func (d *DumpJob) getDBList(ctx context.Context) (map[string]DumpDefinition, error) {
	dbList := make(map[string]DumpDefinition)

	querier, err := d.connectSource(ctx)
	if err != nil {
		return nil, err
	}

	defer func() { _ = querier.Close(context.Background()) }()

	rows, err := querier.Query(ctx, d.dumper.GetDatabaseListQuery(d.config.db.Username))
	if err != nil {
		return nil, fmt.Errorf("failed to perform query listing databases: %w", err)
	}

	defer rows.Close()

	for rows.Next() {
		var dbName string
		if err := rows.Scan(&dbName); err != nil {
			return nil, fmt.Errorf("failed to scan next row in database list result set: %w", err)
		}

		dbList[dbName] = DumpDefinition{}
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("row iteration error: %w", err)
	}

	return dbList, nil
}

// connectSource opens a connection to the source database.
func (d *DumpJob) connectSource(ctx context.Context) (*pgx.Conn, error) {
	conn := d.config.db
	conn.Password = d.getPassword()

	pgxCfg, err := sourcePgxConfig(d.DumpOptions.Source.ConnectionString, conn, d.config.db.DBName)
	if err != nil {
		return nil, fmt.Errorf("failed to build source connection config: %w", err)
	}

	querier, err := pgx.ConnectConfig(ctx, pgxCfg)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to DB: %w", err)
	}

	return querier, nil
}

// sourceVersionHint compares the source server with pg_dump of the dump image and returns advice when the source
// runs a newer minor release. The check is advisory, so a failure to perform it never stops the dump,
// and its time is bounded so an unresponsive source cannot hold the dump back.
func (d *DumpJob) sourceVersionHint(ctx context.Context, contID string) string {
	ctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()

	querier, err := d.connectSource(ctx)
	if err != nil {
		log.Dbg("skip the source version check:", err)
		return ""
	}

	defer func() { _ = querier.Close(context.Background()) }()

	var sourceVersionNum int

	if err := querier.QueryRow(ctx, versionNumQuery).Scan(&sourceVersionNum); err != nil {
		log.Dbg("skip the source version check:", err)
		return ""
	}

	dumpVersionNum, err := toolVersionNum(ctx, d.dockerClient, contID, "pg_dump")
	if err != nil {
		log.Dbg("skip the source version check:", err)
		return ""
	}

	return minorVersionHint(sourceVersionNum, dumpVersionNum, d.DockerImage)
}

func (d *DumpJob) getPassword() string {
	return d.passwordFor(d.config.db)
}

func (d *DumpJob) passwordFor(conn Connection) string {
	pwd := os.Getenv("PGPASSWORD")

	if conn.Password != "" && os.Getenv("PGPASSWORD") == "" {
		pwd = conn.Password
	}

	return pwd
}

func (d *DumpJob) cleanupDumpLocation(ctx context.Context, dumpContID string, dbList map[string]DumpDefinition) error {
	if d.DumpOptions.DumpLocation == "" || d.DumpOptions.Restore.Enabled {
		return nil
	}

	if len(dbList) == 0 {
		return nil
	}

	cleanupCmd := []string{"rm", "-rf"}

	for dbName := range dbList {
		dumpDir, err := d.dumpDirectory(dbName)
		if err != nil {
			return err
		}

		cleanupCmd = append(cleanupCmd, dumpDir)
	}

	log.Msg("Running cleanup command: ", cleanupCmd)

	if out, err := tools.ExecCommandWithOutput(ctx, d.dockerClient, dumpContID, client.ExecCreateOptions{
		TTY: true,
		Cmd: cleanupCmd,
	}); err != nil {
		log.Err(out)
		return fmt.Errorf("failed to clean up dump location: %w", err)
	}

	return nil
}

func (d *DumpJob) dumpDatabases(ctx context.Context, containerID string, dbList map[string]DumpDefinition) error {
	for dbName, dbDetails := range dbList {
		if err := d.refreshRDSToken(); err != nil {
			return fmt.Errorf("failed to refresh RDS IAM token for database %s: %w", dbName, err)
		}

		if err := d.dumpDatabase(ctx, containerID, dbName, dbDetails); err != nil {
			return fmt.Errorf("failed to dump the database %s: %w", dbName, err)
		}
	}

	return nil
}

func (d *DumpJob) dumpDatabase(ctx context.Context, dumpContID, dbName string, dumpDefinition DumpDefinition) error {
	dumpCommand, err := d.buildLogicalDumpCommand(dbName, dumpDefinition)
	if err != nil {
		return fmt.Errorf("failed to build dump command: %w", err)
	}

	if len(dumpDefinition.Tables) > 0 ||
		len(dumpDefinition.ExcludeTables) > 0 {
		log.Msg("Partial dump")

		if len(dumpDefinition.Tables) > 0 {
			log.Msg("Including tables: ", strings.Join(dumpDefinition.Tables, ", "))
		}

		if len(dumpDefinition.ExcludeTables) > 0 {
			log.Msg("Excluding tables: ", strings.Join(dumpDefinition.ExcludeTables, ", "))
		}
	}

	log.Msg(fmt.Sprintf("running dump command for the database %q", dbName))

	if output, err := d.performDumpCommand(ctx, dumpContID, client.ExecCreateOptions{
		TTY: true,
		Cmd: dumpCommand,
		Env: d.getExecEnvironmentVariables(),
	}); err != nil {
		log.Err("dump command failed: ", output)

		return fmt.Errorf("failed to dump a database: %w. Output: %s", err, output)
	}

	log.Msg(fmt.Sprintf("Dumping job for the database %q has been finished", dbName))

	return nil
}

func setupPGData(ctx context.Context, dockerClient *client.Client, dataDir, dumpContID string, configs map[string]string) error {
	entryList, err := tools.LsContainerDirectory(ctx, dockerClient, dumpContID, dataDir)
	if err != nil {
		return fmt.Errorf("failed to explore the data directory: %w", err)
	}

	// Already initialized.
	if len(entryList) != 0 {
		return nil
	}

	if err := tools.ExecCommand(ctx, dockerClient, dumpContID, client.ExecCreateOptions{
		Cmd: []string{"chown", "-R", "postgres", dataDir},
	}); err != nil {
		return fmt.Errorf("failed to set permissions: %w", err)
	}

	if err := tools.InitDB(ctx, dockerClient, dumpContID); err != nil {
		return fmt.Errorf("failed to init Postgres: %w", err)
	}

	log.Dbg("Database has been initialized")

	if err := updateConfigs(dataDir, configs); err != nil {
		return fmt.Errorf("failed to update configs: %w", err)
	}

	if err := tools.StartPostgres(ctx, dockerClient, dumpContID, tools.DefaultStopTimeout); err != nil {
		return fmt.Errorf("failed to init Postgres: %w", err)
	}

	log.Dbg("Postgres has been started")

	return nil
}

func updateConfigs(dataDir string, configs map[string]string) error {
	if len(configs) == 0 {
		return nil
	}

	cfgManager, err := pgconfig.NewCorrector(dataDir)
	if err != nil {
		return fmt.Errorf("failed to create a config manager: %w", err)
	}

	if err := cfgManager.AppendGeneralConfig(configs); err != nil {
		return fmt.Errorf("failed to append general configuration: %w", err)
	}

	return nil
}

// setupConnectionOptions prepares connection options to perform a logical dump.
// The connection is complete before it is published: in RDS IAM mode it holds the endpoint, the token, the TLS
// settings and the CA bundle together.
func (d *DumpJob) setupConnectionOptions(ctx context.Context, contID string) error {
	conn := d.DumpOptions.Source.Connection

	if d.Source.Type == sourceTypeRDS && d.DumpOptions.Source.ConnectionString != "" &&
		!connectionStringVerifiesHost(d.DumpOptions.Source.ConnectionString, conn) {
		return unverifiedConnStrError(d.DumpOptions.Source.ConnectionString)
	}

	if err := d.dumper.SetConnectionOptions(ctx, &conn); err != nil {
		return fmt.Errorf("failed to set connection options: %w", err)
	}

	if d.Source.Type == sourceTypeRDS && d.DumpOptions.Source.ConnectionString == "" {
		rootCAs, err := d.rdsRootCAs(ctx, contID, conn.SSLRootCert)
		if err != nil {
			return err
		}

		conn.rootCAs = rootCAs
	}

	d.publishConnection(conn, true)
	d.warnIfSourceUnverified(conn)

	return nil
}

// refreshRDSToken signs a token for each dump because rds iam tokens expire after 15 minutes.
// publishConnection supplies the token to getExecEnvironmentVariables for pg_dump.
func (d *DumpJob) refreshRDSToken() error {
	rds, ok := d.dumper.(*rdsDumper)
	if !ok {
		return nil
	}

	conn := d.config.db
	if err := rds.setAuthToken(&conn); err != nil {
		return err
	}

	d.publishConnection(conn, true)

	return nil
}

// warnIfSourceUnverified logs one warning when the connection to the source does not verify the server certificate.
// sslmode is read from the string that pg_dump gets (see connectionStringVerifiesHost), and a keyword string whose
// last value can take the appended database name is not verified (see takesAppendedDatabase). A config that cannot
// be built is not reported here: the connection attempt reports that error.
func (d *DumpJob) warnIfSourceUnverified(conn Connection) {
	connStr := d.DumpOptions.Source.ConnectionString
	verified, host := sslModeVerifiesChain(conn.SSLMode), conn.Host
	fix := "set source.connection.sslmode: verify-full and source.connection.sslrootcert: " +
		"a CA bundle file that exists at the same path in the engine container and in the dump container"

	if connStr != "" {
		pgxCfg, err := sourcePgxConfig(connStr, conn, conn.DBName)
		dumpConnStr, dumpErr := withDatabase(connStr, cmp.Or(conn.DBName, defaults.DBName))

		if err != nil || dumpErr != nil {
			return
		}

		verified = !takesAppendedDatabase(connStr) && sslModeVerifiesChain(connStringSSLMode(dumpConnStr)) &&
			db.TLSVerified(&pgxCfg.Config)
		host = pgxCfg.Host
		fix = "set sslmode=verify-full and sslrootcert in source.connectionString"
	}

	if verified || (d.Source.Type == sourceTypeLocal && isLocalHost(host)) {
		return
	}

	log.Warn("the connection to the source database does not verify the server certificate: " + fix)
}

const (
	// unverifiedConnStrPrefix starts the error for an RDS IAM source.connectionString that
	// connectionStringVerifiesHost rejects.
	unverifiedConnStrPrefix = "an RDS IAM token is sent only over a connection that verifies the server: " +
		"remove source.connectionString, or set sslmode=verify-full and give the CA file with sslrootcert " +
		"(readable at the same path in the engine and dump containers); "

	// unverifiedURIRules gives the rules of isPlainURI.
	unverifiedURIRules = "use the plain form postgres://[user@]host[:port]/dbname?key=value&key=value: " +
		"one host name of letters, digits and . _ - that starts with a letter or digit; " +
		"only letters, digits and . _ ~ - in the user and the database name, and no password; lower-case keys; " +
		"values of letters, digits and . _ ~ / : -; each key once; no host, hostaddr or dbname key; " +
		"or use the keyword form"

	// unverifiedKeywordRules gives the rules of isPlainKeywordString.
	unverifiedKeywordRules = "in the keyword form use lower-case keywords, no space around =, white space between items, " +
		"no empty unquoted value, no backslash or NUL byte, a quote only around a whole value, " +
		"and host set to one host name of letters, digits and . _ - that starts with a letter or digit"
)

// unverifiedConnStrError returns the error for an RDS IAM source.connectionString that connectionStringVerifiesHost
// rejects, with the rules for the form of connStr. The error has no value from the string.
func unverifiedConnStrError(connStr string) error {
	if isURIConnString(connStr) {
		return errors.New(unverifiedConnStrPrefix + unverifiedURIRules)
	}

	return errors.New(unverifiedConnStrPrefix + unverifiedKeywordRules)
}

// connectionStringVerifiesHost reports whether pg_dump and the engine both verify the certificate and the host name
// of the server that connStr describes. pg_dump gets connStr with a database name set by withDatabase, so libpq must
// read sslmode=verify-full from that string. The engine connects with pgx, not libpq, so every TLS config of the
// engine connection is checked too. The string must be plain (see isPlainURI and isPlainKeywordString): then pgx and
// libpq read the same single TCP host, and the database name does not change how libpq reads the string, so
// defaults.DBName stands in for an empty one. A string that does not parse is not verified; its parse error can
// contain the string and is dropped.
func connectionStringVerifiesHost(connStr string, conn Connection) bool {
	pgxCfg, err := sourcePgxConfig(connStr, conn, conn.DBName)
	dumpConnStr, dumpErr := withDatabase(connStr, cmp.Or(conn.DBName, defaults.DBName))
	plain := isPlainKeywordString(connStr)

	if isURIConnString(connStr) {
		plain = isPlainURI(connStr)
	}

	if err != nil || dumpErr != nil || !plain || connStringSSLMode(dumpConnStr) != sslModeVerifyFull {
		return false
	}

	for _, tlsConfig := range append([]*tls.Config{pgxCfg.TLSConfig}, fallbackTLSConfigs(pgxCfg.Fallbacks)...) {
		if tlsConfig == nil || tlsConfig.InsecureSkipVerify || tlsConfig.ServerName == "" {
			return false
		}
	}

	return true
}

// sslModeVerifiesChain reports whether libpq checks the certificate chain with mode. An empty mode means PGSSLMODE
// from the engine environment, which both clients read. require is not reported as verified: libpq connects without
// a chain check when the sslrootcert file is missing in the dump container.
func sslModeVerifiesChain(mode string) bool {
	if mode == "" {
		mode = os.Getenv("PGSSLMODE")
	}

	return mode == sslModeVerifyCA || mode == sslModeVerifyFull
}

// isLocalHost reports whether host is a Unix socket directory or a loopback address.
func isLocalHost(host string) bool {
	if host == "localhost" || strings.HasPrefix(host, "/") {
		return true
	}

	ip := net.ParseIP(host)

	return ip != nil && ip.IsLoopback()
}

func (d *DumpJob) performDumpCommand(ctx context.Context, contID string, commandCfg client.ExecCreateOptions) (string, error) {
	if d.DumpOptions.Restore.Enabled {
		d.dbMark.DataStateAt = time.Now().Format(tools.DataStateAtFormat)
	}

	return tools.ExecCommandWithOutput(ctx, d.dockerClient, contID, commandCfg)
}

func (d *DumpJob) getEnvironmentVariables(password string) []string {
	envs := []string{
		"POSTGRES_PASSWORD=" + password,
	}

	// Avoid initialization of PostgreSQL in the DataDir in case of preparing of a dump without immediate restore.
	pgData := tmpDBLabPGDataDir

	if d.DumpOptions.Restore.Enabled {
		pgData = d.fsPool.DataDir()
	}

	envs = append(envs, "PGDATA="+pgData)

	if d.DumpOptions.Source.Type == sourceTypeLocal && d.DumpOptions.Source.Connection.Port == defaults.Port {
		log.Msg(fmt.Sprintf("The default PostgreSQL port is busy, trying to use an alternative one: %d", reservePort))
		envs = append(envs, "PGPORT="+strconv.Itoa(reservePort))
	}

	return envs
}

func (d *DumpJob) buildContainerConfig(password string) *container.Config {
	return &container.Config{
		Labels: map[string]string{
			cont.DBLabControlLabel:    cont.DBLabDumpLabel,
			cont.DBLabInstanceIDLabel: d.engineProps.InstanceID,
			cont.DBLabEngineNameLabel: d.engineProps.ContainerName,
		},
		Env:         d.getEnvironmentVariables(password),
		Image:       d.DockerImage,
		Healthcheck: health.GetConfig(d.globalCfg.Database.User(), d.globalCfg.Database.Name()),
	}
}

func (d *DumpJob) buildHostConfig(ctx context.Context) (*container.HostConfig, error) {
	hostConfig, err := cont.BuildHostConfig(ctx, d.dockerClient, d.fsPool.DataDir(), d.DumpOptions.ContainerConfig)
	if err != nil {
		return nil, err
	}

	if d.DumpOptions.DumpLocation != "" && !isAlreadyMounted(hostConfig.Mounts, d.DumpOptions.DumpLocation) {
		hostConfig.Mounts = append(hostConfig.Mounts,
			mount.Mount{
				Type:   mount.TypeBind,
				Source: d.DumpOptions.DumpLocation,
				Target: d.DumpOptions.DumpLocation,
				BindOptions: &mount.BindOptions{
					Propagation: mount.PropagationRShared,
				},
			},
		)

		log.Dbg("Mount dump location", d.DumpOptions.DumpLocation)
	}

	hostConfig.NetworkMode = d.getContainerNetworkMode()

	return hostConfig, nil
}

func (d *DumpJob) getContainerNetworkMode() container.NetworkMode {
	networkMode := networkModeDefault

	if d.Source.Type == sourceTypeLocal {
		networkMode = networkModeHost
	}

	return networkMode
}

func (d *DumpJob) getExecEnvironmentVariables() []string {
	execEnvs := append(os.Environ(), d.dumper.GetCmdEnvVariables()...)

	if d.config.db.Password != "" && os.Getenv("PGPASSWORD") == "" {
		execEnvs = append(execEnvs, "PGPASSWORD="+d.config.db.Password)
	}

	// Set unlimited statement_timeout for the dump session
	// because there is a risk of dump failure due to exceeding the statement_timeout.
	//
	// PGAPPNAME marks the dumping command to detect retrieval events in pg_stat_activity.
	execEnvs = append(execEnvs, "PGOPTIONS=-c statement_timeout=0", "PGAPPNAME="+dleRetrieval)

	return execEnvs
}

func (d *DumpJob) buildLogicalDumpCommand(dbName string, dump DumpDefinition) ([]string, error) {
	// don't use map here, it creates inconsistency in the order of arguments
	dumpCmd := []string{"pg_dump", "--create"}

	// the immediate-restore branch joins dumpCmd into a single `sh -c` string, so
	// every value that is not a literal of this function must be shell-quoted to
	// keep its spaces and metacharacters from breaking argument boundaries or
	// being interpreted. Custom options are joined verbatim in both paths: they
	// are operator-written option strings, not values the engine derives.
	forShell := d.DumpOptions.Restore.Enabled
	quote := quoteFor(forShell)

	connArgs, err := d.dumpConnectionArgs(dbName, forShell)
	if err != nil {
		return nil, err
	}

	dumpCmd = append(dumpCmd, connArgs...)

	if d.DumpOptions.ParallelJobs > 0 {
		dumpCmd = append(dumpCmd, "--jobs", strconv.Itoa(d.DumpOptions.ParallelJobs))
	}

	for _, table := range dump.Tables {
		dumpCmd = append(dumpCmd, "--table", quote(table))
	}

	for _, table := range dump.ExcludeTables {
		dumpCmd = append(dumpCmd, "--exclude-table", quote(table))
	}

	dumpCmd = append(dumpCmd, d.DumpOptions.CustomOptions...)

	// Define if restore directly or export to dump location.
	if d.DumpOptions.Restore.Enabled {
		dumpCmd = append(dumpCmd, "--format", customFormat)
		dumpCmd = append(dumpCmd, d.buildLogicalRestoreCommand(dbName)...)

		return []string{"sh", "-c", strings.Join(dumpCmd, " ")}, nil
	}

	dumpDir, err := d.dumpDirectory(dbName)
	if err != nil {
		return nil, err
	}

	dumpCmd = append(dumpCmd, "--format", directoryFormat, "--file", dumpDir)

	return dumpCmd, nil
}

// dumpDirectory returns the directory in the dump location that holds the dump of dbName. The name must be exactly
// one path element: ".." or a name with "/" such as "../x" leaves the dump location, "" and "." resolve to the dump
// location itself, and "a/b" puts a dump where restore discovery does not look. The cleanup before a dump runs
// rm -rf on this directory, and without logicalDump.options.databases the names come from the source.
func (d *DumpJob) dumpDirectory(dbName string) (string, error) {
	if dbName == "" || dbName == "." || dbName == ".." || strings.Contains(dbName, "/") {
		return "", fmt.Errorf("database name %q cannot be a directory name in the dump location: "+
			"list the databases to dump without it in logicalDump.options.databases", dbName)
	}

	return path.Join(d.DumpOptions.DumpLocation, dbName), nil
}

// dumpConnectionArgs returns the pg_dump connection-target arguments for dbName:
// one libpq conninfo passed via -d. When Source.ConnectionString is set it is
// passed as is (preserving sslmode and every other option), with the database
// overridden to dbName through withDatabase; otherwise the conninfo is built from
// the discrete fields (see discreteConnInfo), with dbName as a quoted literal.
// The password is never included here — it travels separately via PGPASSWORD
// (see getExecEnvironmentVariables).
//
// When forShell is true the conninfo is shell-quoted, because the
// immediate-restore path joins the command into a single `sh -c` string where an
// unquoted connection string (which legitimately contains spaces in the
// keyword/value form, and may contain shell metacharacters) would break
// argument boundaries or be interpreted. The non-shell exec path takes the
// value verbatim.
func (d *DumpJob) dumpConnectionArgs(dbName string, forShell bool) ([]string, error) {
	connInfo := discreteConnInfo(d.config.db, dbName)

	if d.DumpOptions.Source.ConnectionString != "" {
		var err error

		if connInfo, err = withDatabase(d.DumpOptions.Source.ConnectionString, dbName); err != nil {
			return nil, err
		}
	}

	return []string{"-d", quoteFor(forShell)(connInfo)}, nil
}

// quoteFor returns shellQuote when the value is going to be joined into a
// `sh -c` string, and the identity otherwise, so that the exec path passes the
// value as its own argv element without literal quotes.
func quoteFor(forShell bool) func(string) string {
	if forShell {
		return shellQuote
	}

	return func(s string) string { return s }
}

// buildLogicalRestoreCommand returns the pg_restore half of the dump-and-restore
// pipeline. It is only ever joined into a `sh -c` string, so the user name is
// shell-quoted; the target database is a literal of the engine.
func (d *DumpJob) buildLogicalRestoreCommand(dbName string) []string {
	restoreCmd := []string{"|", pgRestoreBinary, "--username", shellQuote(d.globalCfg.Database.User()), "--dbname", defaults.DBName}

	if dbName != defaults.DBName {
		// To avoid recreating of the default database.
		restoreCmd = append(restoreCmd, "--create")
	}

	restoreCmd = append(restoreCmd, d.DumpOptions.Restore.CustomOptions...)

	return restoreCmd
}

func (d *DumpJob) markDatabaseData() error {
	if err := d.dbMarker.CreateConfig(); err != nil {
		return fmt.Errorf("failed to create a DBMarker config of the database: %w", err)
	}

	return d.dbMarker.SaveConfig(d.dbMark)
}
