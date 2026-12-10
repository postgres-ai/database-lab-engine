/*
2020 © Postgres.ai
*/

// Package physical provides jobs for physical initial operations.
package physical

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"
	"github.com/pkg/errors"

	"gitlab.com/postgres-ai/database-lab/v3/internal/diagnostic"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/databases/postgres/pgconfig"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/resources"
	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/config"
	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/dbmarker"
	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/engine/postgres/tools"
	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/engine/postgres/tools/activity"
	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/engine/postgres/tools/cont"
	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/engine/postgres/tools/defaults"
	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/engine/postgres/tools/health"
	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/engine/postgres/tools/pgtool"
	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/options"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/config/global"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/log"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/util/goroutine"
)

const (
	// RestoreJobType defines the physical job type.
	RestoreJobType = "physicalRestore"

	restoreContainerPrefix = "dblab_phr_"
)

var (
	// List of original parameters to synchronize on restore.
	originalParamsToRestore = map[string]string{
		"max_connections":        "max_connections",
		"max_prepared_xacts":     "max_prepared_transactions",
		"max_locks_per_xact":     "max_locks_per_transaction",
		"max_worker_processes":   "max_worker_processes",
		"track_commit_timestamp": "track_commit_timestamp",
		"max_wal_senders":        "max_wal_senders",
	}
)

// RestoreJob describes a job for physical restoring.
type RestoreJob struct {
	name         string
	dockerClient *client.Client
	fsPool       *resources.Pool
	globalCfg    *global.Config
	engineProps  *global.EngineProps
	dbMarker     *dbmarker.Marker
	restorer     restorer
	CopyOptions
}

// CopyOptions describes options for physical copying.
type CopyOptions struct {
	Tool            string                 `yaml:"tool"`
	DockerImage     string                 `yaml:"dockerImage"`
	ContainerConfig map[string]interface{} `yaml:"containerConfig"`
	Envs            map[string]string      `yaml:"envs"`
	WALG            walgOptions            `yaml:"walg"`
	PgBackRest      pgbackrestOptions      `yaml:"pgbackrest"`
	CustomTool      customOptions          `yaml:"customTool"`
	Sync            Sync                   `yaml:"sync"`
}

// Sync describes sync instance options.
type Sync struct {
	Enabled     bool              `yaml:"enabled"`
	HealthCheck HealthCheck       `yaml:"healthCheck"`
	Configs     map[string]string `yaml:"configs"`
	Recovery    map[string]string `yaml:"recovery"`
}

// HealthCheck describes health check options of a sync instance.
type HealthCheck struct {
	Interval   int64 `yaml:"interval"`
	MaxRetries int   `yaml:"maxRetries"`
}

// restorer describes the interface of tools for physical restore.
type restorer interface {

	// Init initialize restore tooling inside of container.
	Init(ctx context.Context, containerID string) error

	// GetRestoreCommand returns a command to restore data.
	GetRestoreCommand() string

	// GetRecoveryConfig returns a recovery config to restore data.
	GetRecoveryConfig(version float64) map[string]string
}

// NewJob creates a new physical restore job.
func NewJob(cfg config.JobConfig, global *global.Config, engineProps *global.EngineProps) (*RestoreJob, error) {
	physicalJob := &RestoreJob{
		name:         cfg.Spec.Name,
		dockerClient: cfg.Docker,
		globalCfg:    global,
		engineProps:  engineProps,
		dbMarker:     cfg.Marker,
		fsPool:       cfg.FSPool,
	}

	if err := physicalJob.Reload(cfg.Spec.Options); err != nil {
		return nil, errors.Wrap(err, "failed to unmarshal configuration options")
	}

	restorer, err := physicalJob.getRestorer(cfg.Docker, physicalJob.Tool)
	if err != nil {
		return nil, errors.Wrap(err, "failed to init restorer")
	}

	physicalJob.restorer = restorer

	return physicalJob, nil
}

// getRestorer builds a tool to perform physical restoring.
func (r *RestoreJob) getRestorer(client *client.Client, tool string) (restorer, error) {
	switch tool {
	case walgTool:
		return newWALG(client, r.fsPool.DataDir(), r.WALG), nil

	case pgbackrestTool:
		return newPgBackRest(r.PgBackRest), nil

	case customTool:
		return newCustomTool(r.CustomTool), nil
	}

	return nil, errors.Errorf("unknown restore tool given: %v", tool)
}

func (r *RestoreJob) restoreContainerName() string {
	return restoreContainerPrefix + r.engineProps.InstanceID
}

// Name returns a name of the job.
func (r *RestoreJob) Name() string {
	return r.name
}

// Reload reloads job configuration.
func (r *RestoreJob) Reload(cfg map[string]interface{}) (err error) {
	return options.Unmarshal(cfg, &r.CopyOptions)
}

// ReportActivity reports the current job activity.
func (r *RestoreJob) ReportActivity(_ context.Context) (*activity.Activity, error) {
	return &activity.Activity{}, nil
}

// Run starts the job.
func (r *RestoreJob) Run(ctx context.Context) (err error) {
	log.Msg("Run job: ", r.Name())

	defer func() {
		if err == nil && r.CopyOptions.Sync.Enabled {
			// a panic restarts both steps: runSyncInstance keeps a running instance, and without the
			// monitor a sync instance that stops responding would never be restarted.
			goroutine.Loop(ctx, "sync instance", func() {
				if syncErr := r.runSyncInstance(ctx); syncErr != nil {
					log.Err("failed to run sync instance: ", syncErr)

					if ctx.Err() != nil {
						// if context was canceled
						// - we can't use shared context
						// - main routine will stop container
						return
					}

					tools.StopContainer(ctx, r.dockerClient, r.syncInstanceName(), 1)

					return
				}

				r.monitorSyncInstance(ctx)
			})
		}
	}()

	dataDir := r.fsPool.DataDir()

	isEmpty, err := tools.IsEmptyDirectory(dataDir)
	if err != nil {
		return errors.Wrap(err, "failed to explore the data directory")
	}

	if !isEmpty {
		log.Msg("Data directory is not empty. Skipping physical restore.")

		return nil
	}

	pwd, err := tools.GeneratePassword()
	if err != nil {
		return errors.Wrap(err, "failed to generate PostgreSQL password")
	}

	hostConfig, err := cont.BuildHostConfig(ctx, r.dockerClient, r.fsPool.DataDir(), r.CopyOptions.ContainerConfig)
	if err != nil {
		return errors.Wrap(err, "failed to build container host config")
	}

	contID, err := r.startContainer(ctx, r.restoreContainerName(), r.buildContainerConfig(cont.DBLabRestoreLabel, pwd), hostConfig)
	if err != nil {
		return err
	}

	defer tools.RemoveContainer(ctx, r.dockerClient, contID, cont.StopPhysicalTimeout)

	defer func() {
		if err != nil {
			tools.PrintContainerLogs(ctx, r.dockerClient, r.restoreContainerName())
		}
	}()

	log.Msg(fmt.Sprintf("Running container: %s. ID: %v", r.restoreContainerName(), contID))

	if _, err = r.dockerClient.ContainerStart(ctx, contID, client.ContainerStartOptions{}); err != nil {
		return errors.Wrapf(err, "failed to start container: %v", contID)
	}

	if err := r.restorer.Init(ctx, contID); err != nil {
		return fmt.Errorf("failed to initialize restorer: %w", err)
	}

	log.Msg("Running restore command: ", r.restorer.GetRestoreCommand())
	log.Msg(fmt.Sprintf("View logs using the command: %s %s", tools.ViewLogsCmd, r.restoreContainerName()))

	if err := tools.ExecCommand(ctx, r.dockerClient, contID, client.ExecCreateOptions{
		Cmd: []string{"bash", "-c", r.restorer.GetRestoreCommand() + " >& /proc/1/fd/1"},
	}); err != nil {
		return errors.Wrap(err, "failed to restore data")
	}

	log.Msg("Restoring job has been finished")

	if err := r.markDatabaseData(); err != nil {
		log.Err("failed to mark database data: ", err)
	}

	cfgManager, err := pgconfig.NewCorrector(dataDir)
	if err != nil {
		return errors.Wrap(err, "failed to create a config manager")
	}

	// Apply important pg_control configs.
	pgControlParams, err := r.getPgControlParams(ctx, contID, dataDir, cfgManager.GetPgVersion())
	if err != nil {
		return errors.Wrap(err, "failed to adjust by init parameters")
	}

	if err := cfgManager.ApplyPgControl(pgControlParams); err != nil {
		return errors.Wrap(err, "failed to adjust pg_control parameters")
	}

	// Apply sync instance configs.
	if syncConfig := r.CopyOptions.Sync.Configs; len(syncConfig) > 0 {
		if err := cfgManager.ApplySync(syncConfig); err != nil {
			return errors.Wrap(err, "cannot update sync instance configs")
		}
	}

	// Adjust recovery configuration.
	if err := cfgManager.AdjustRecoveryFiles(); err != nil {
		return err
	}

	if err := cfgManager.ApplyRecovery(r.buildRecoveryConf(cfgManager.GetPgVersion())); err != nil {
		return err
	}

	// Set permissions.
	if err := tools.ExecCommand(ctx, r.dockerClient, contID, client.ExecCreateOptions{
		Cmd: []string{"chown", "-R", "postgres", dataDir},
	}); err != nil {
		return errors.Wrap(err, "failed to set permissions")
	}

	log.Msg("Configuration has been finished")

	return nil
}

func (r *RestoreJob) startContainer(ctx context.Context, containerName string, containerConfig *container.Config,
	hostConfig *container.HostConfig) (string, error) {
	if err := tools.PullImage(ctx, r.dockerClient, r.CopyOptions.DockerImage); err != nil {
		return "", err
	}

	containerID, err := tools.CreateContainerIfMissing(ctx, r.dockerClient, containerName, containerConfig, hostConfig)

	if err != nil {
		return "", fmt.Errorf("failed to create container %q %w", containerName, err)
	}

	if _, err = r.dockerClient.ContainerStart(ctx, containerID, client.ContainerStartOptions{}); err != nil {
		return "", errors.Wrapf(err, "failed to start container %s", containerName)
	}

	return containerID, nil
}

func (r *RestoreJob) syncInstanceName() string {
	return cont.SyncInstanceContainerPrefix + r.engineProps.InstanceID
}

func (r *RestoreJob) runSyncInstance(ctx context.Context) (err error) {
	syncContainer, err := r.dockerClient.ContainerInspect(ctx, r.syncInstanceName(), client.ContainerInspectOptions{})
	if err != nil && !errdefs.IsNotFound(err) {
		return errors.Wrap(err, "failed to inspect sync container")
	}

	if err == nil {
		if syncContainer.Container.State != nil && syncContainer.Container.State.Running {
			log.Msg("Sync instance is already running")
			return nil
		}

		log.Msg("Removing non-running sync instance")

		tools.RemoveContainer(ctx, r.dockerClient, syncContainer.Container.ID, cont.StopPhysicalTimeout)
	}

	syncInstanceConfig, err := r.buildSyncInstanceConfig()
	if err != nil {
		return errors.Wrap(err, "failed to build a sync instance config")
	}

	defer func() {
		if err != nil {
			r.collectSyncDiagnostics(ctx)
		}
	}()

	log.Msg("Starting sync instance: ", r.syncInstanceName())

	hostConfig, err := cont.BuildHostConfig(ctx, r.dockerClient, r.fsPool.DataDir(), r.CopyOptions.ContainerConfig)
	if err != nil {
		return fmt.Errorf("failed to build container host config: %w", err)
	}

	path := filepath.Join(r.fsPool.SocketDir(), r.syncInstanceName())
	if err := os.MkdirAll(path, 0755); err != nil {
		return fmt.Errorf("failed to make socket directory: %w", err)
	}

	hostConfig.Mounts = append(hostConfig.Mounts, mount.Mount{
		Type:     mount.TypeBind,
		Source:   path,
		Target:   cont.DefaultPostgresSocket,
		ReadOnly: false,
	})

	syncInstanceID, err := r.startContainer(ctx, r.syncInstanceName(), syncInstanceConfig, hostConfig)
	if err != nil {
		return err
	}

	log.Msg("Starting PostgreSQL and waiting for readiness")
	log.Msg(fmt.Sprintf("View logs using the command: %s %s", tools.ViewLogsCmd, r.syncInstanceName()))

	if err := tools.CheckContainerReadiness(ctx, r.dockerClient, syncInstanceID); err != nil {
		return errors.Wrap(err, "failed to readiness check")
	}

	log.Msg("Sync instance has been running")

	return nil
}

// collectSyncDiagnostics prints the recent sync instance output and saves container and Postgres logs to the diagnostics directory.
func (r *RestoreJob) collectSyncDiagnostics(ctx context.Context) {
	tools.PrintContainerLogs(ctx, r.dockerClient, r.syncInstanceName())
	tools.PrintLastPostgresLogs(ctx, r.dockerClient, r.syncInstanceName(), r.fsPool.DataDir())

	filterArgs := make(client.Filters).Add("label", fmt.Sprintf("%s=%s", cont.DBLabControlLabel, cont.DBLabSyncLabel))

	if err := diagnostic.CollectDiagnostics(ctx, r.dockerClient, filterArgs, r.syncInstanceName(), r.fsPool.DataDir()); err != nil {
		log.Err("failed to collect container diagnostics", err)
	}
}

func (r *RestoreJob) buildSyncInstanceConfig() (*container.Config, error) {
	pwd, err := tools.GeneratePassword()
	if err != nil {
		return nil, errors.Wrap(err, "failed to generate PostgreSQL password")
	}

	hcInterval := health.DefaultRestoreInterval
	hcRetries := health.DefaultRestoreRetries

	if r.CopyOptions.Sync.HealthCheck.Interval != 0 {
		hcInterval = time.Duration(r.CopyOptions.Sync.HealthCheck.Interval) * time.Second
	}

	if r.CopyOptions.Sync.HealthCheck.MaxRetries != 0 {
		hcRetries = r.CopyOptions.Sync.HealthCheck.MaxRetries
	}

	// user-defined envs may point PGHOST and PGPORT at the source for the restore tool,
	// so the health check targets the local socket the engine connects to.
	hcTest := fmt.Sprintf("pg_isready -h %s -p %d -U %s -d %s",
		cont.DefaultPostgresSocket, defaults.Port, r.globalCfg.Database.User(), r.globalCfg.Database.Name())

	return r.buildContainerConfigWithHealthCheck(cont.DBLabSyncLabel, pwd,
		health.OptionInterval(hcInterval), health.OptionRetries(hcRetries), health.OptionTest(hcTest)), nil
}

func (r *RestoreJob) buildContainerConfigWithHealthCheck(label, password string, hcOptions ...health.ContainerOption) *container.Config {
	containerCfg := r.buildContainerConfig(label, password)
	containerCfg.Healthcheck = health.GetConfig(r.globalCfg.Database.User(), r.globalCfg.Database.Name(), hcOptions...)

	return containerCfg
}

func (r *RestoreJob) buildContainerConfig(label, password string) *container.Config {
	return &container.Config{
		Labels: map[string]string{
			cont.DBLabControlLabel:    label,
			cont.DBLabInstanceIDLabel: r.engineProps.InstanceID,
			cont.DBLabEngineNameLabel: r.engineProps.ContainerName,
		},
		Env:   r.getEnvironmentVariables(password),
		Image: r.CopyOptions.DockerImage,
	}
}

func (r *RestoreJob) getEnvironmentVariables(password string) []string {
	// pass allowlisted host environment variables and job-specific backup/storage credentials only.
	envVariables := append(
		tools.FilterEnv(
			os.Environ(),
			"PG", "AWS_", "GCS_", "GOOGLE_", "WALG_", "WALE_", "PGBACKREST_", "AZURE_", "S3_",
		),
		"POSTGRES_PASSWORD="+password,
		"PGDATA="+r.fsPool.DataDir(),
		"LC_ALL=C",
		"LC_MESSAGES=C",
	)

	// Add user-defined environment variables.
	for env, value := range r.Envs {
		envVariables = append(envVariables, fmt.Sprintf("%s=%s", env, value))
	}

	return envVariables
}

func (r *RestoreJob) buildRecoveryConf(pgVersion float64) map[string]string {
	recoveryConf := r.restorer.GetRecoveryConfig(pgVersion)

	// Add user-defined recovery configuration.
	if len(r.Sync.Recovery) > 0 {
		for recoveryKey, recoveryValue := range r.Sync.Recovery {
			recoveryConf[recoveryKey] = recoveryValue
		}
	}

	return recoveryConf
}

func (r *RestoreJob) markDatabaseData() error {
	if err := r.dbMarker.CreateConfig(); err != nil {
		return errors.Wrap(err, "failed to create a DBMarker config of the database")
	}

	return r.dbMarker.SaveConfig(&dbmarker.Config{DataType: dbmarker.PhysicalDataType})
}

func (r *RestoreJob) getPgControlParams(ctx context.Context, contID, dataDir string, pgVersion float64) (map[string]string, error) {
	log.Msg("Check pg_controldata configuration options")

	attachResponse, err := pgtool.ReadControlData(ctx, r.dockerClient, contID, dataDir, pgVersion)
	if err != nil {
		return nil, errors.Wrap(err, "failed to attach to the exec command")
	}

	defer attachResponse.Close()

	return extractControlDataParams(ctx, attachResponse.Reader)
}

func extractControlDataParams(ctx context.Context, read io.Reader) (map[string]string, error) {
	extractedConfigs := make(map[string]string)
	scanner := bufio.NewScanner(read)

	const settingSuffix = " setting:"

	for scanner.Scan() {
		if ctx.Err() != nil {
			return extractedConfigs, ctx.Err()
		}

		responseLine := scanner.Text()

		for param, configName := range originalParamsToRestore {
			extractedName := param + settingSuffix

			if !strings.HasPrefix(responseLine, extractedName) {
				continue
			}

			value := strings.TrimSpace(strings.TrimPrefix(responseLine, extractedName))

			extractedConfigs[configName] = value
		}

		if len(originalParamsToRestore) == len(extractedConfigs) {
			break
		}
	}

	return extractedConfigs, nil
}
