/*
2020 © Postgres.ai
*/

// Package snapshot provides components for preparing initial snapshots.
package snapshot

import (
	"context"
	"fmt"
	"path"
	"slices"
	"sync"
	"time"

	"github.com/moby/moby/api/types/container"

	"github.com/moby/moby/client"

	"github.com/pkg/errors"

	"gitlab.com/postgres-ai/database-lab/v3/internal/diagnostic"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/databases/postgres/pgconfig"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/pool"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/resources"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/thinclones"
	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/config"
	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/dbmarker"
	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/engine/postgres/tools"
	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/engine/postgres/tools/activity"
	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/engine/postgres/tools/cont"
	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/engine/postgres/tools/health"
	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/engine/postgres/tools/query"
	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/options"
	"gitlab.com/postgres-ai/database-lab/v3/internal/telemetry"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/config/global"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/log"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/util"
)

const (
	// LogicalSnapshotType declares a job type for preparing a logical initial snapshot.
	LogicalSnapshotType = "logicalSnapshot"

	patchContainerPrefix        = "dblab_patch_"
	maxSnapshotCollisionRetries = 60
)

// LogicalInitial describes a job for preparing a logical initial snapshot.
type LogicalInitial struct {
	name                 string
	cloneManager         pool.FSManager
	tm                   *telemetry.Agent
	fsPool               *resources.Pool
	dockerClient         *client.Client
	options              LogicalOptions
	globalCfg            *global.Config
	engineProps          *global.EngineProps
	dbMarker             *dbmarker.Marker
	queryProcessor       *query.Processor
	createdMu            sync.Mutex
	lastCreatedSnapshots []string
}

// LogicalOptions describes options for a logical initialization job.
type LogicalOptions struct {
	DataPatching        DataPatching      `yaml:"dataPatching"`
	PreprocessingScript string            `yaml:"preprocessingScript"`
	DatabaseRename      map[string]string `yaml:"databaseRename"`
	Configs             map[string]string `yaml:"configs"`
	Schedule            Scheduler         `yaml:"schedule"`
}

// DataPatching allows executing queries to transform data before snapshot taking.
type DataPatching struct {
	DockerImage        string                 `yaml:"dockerImage"`
	QueryPreprocessing query.PreprocessorCfg  `yaml:"queryPreprocessing"`
	ContainerConfig    map[string]interface{} `yaml:"containerConfig"`
}

// NewLogicalInitialJob creates a new logical initial job.
func NewLogicalInitialJob(cfg config.JobConfig, global *global.Config, engineProps *global.EngineProps, cloneManager pool.FSManager,
	tm *telemetry.Agent) (*LogicalInitial, error) {
	li := &LogicalInitial{
		name:         cfg.Spec.Name,
		cloneManager: cloneManager,
		fsPool:       cfg.FSPool,
		dockerClient: cfg.Docker,
		globalCfg:    global,
		engineProps:  engineProps,
		dbMarker:     cfg.Marker,
		tm:           tm,
	}

	if err := li.Reload(cfg.Spec.Options); err != nil {
		return nil, errors.Wrap(err, "failed to unmarshal configuration options")
	}

	if qp := li.options.DataPatching.QueryPreprocessing; qp.QueryPath != "" || qp.Inline != "" {
		li.queryProcessor = query.NewQueryProcessor(cfg.Docker, qp, global.Database.Name(), global.Database.User())
	}

	return li, nil
}

// Name returns a name of the job.
func (s *LogicalInitial) Name() string {
	return s.name
}

// patchContainerName returns container name.
func (s *LogicalInitial) patchContainerName() string {
	return patchContainerPrefix + s.engineProps.InstanceID
}

// Reload reloads job configuration.
func (s *LogicalInitial) Reload(cfg map[string]interface{}) (err error) {
	return options.Unmarshal(cfg, &s.options)
}

// ReportActivity reports the current job activity.
func (s *LogicalInitial) ReportActivity(_ context.Context) (*activity.Activity, error) {
	return &activity.Activity{}, nil
}

// CreatedSnapshotIDs returns the exact snapshot ID(s) created during the last Run.
func (s *LogicalInitial) CreatedSnapshotIDs() []string {
	s.createdMu.Lock()
	defer s.createdMu.Unlock()

	return slices.Clone(s.lastCreatedSnapshots)
}

// Run starts the job.
func (s *LogicalInitial) Run(ctx context.Context) error {
	s.createdMu.Lock()
	s.lastCreatedSnapshots = nil
	s.createdMu.Unlock()

	if len(s.options.DatabaseRename) > 0 {
		if err := validateDatabaseRenames(s.options.DatabaseRename, s.globalCfg.Database.Name()); err != nil {
			return fmt.Errorf("invalid database rename configuration: %w", err)
		}
	}

	if s.options.PreprocessingScript != "" {
		if err := runPreprocessingScript(s.options.PreprocessingScript); err != nil {
			return err
		}
	}

	if err := s.touchConfigFiles(); err != nil {
		return errors.Wrap(err, "failed to create PostgreSQL configuration files")
	}

	dataDir := s.fsPool.DataDir()

	// Run basic PostgreSQL configuration.
	cfgManager, err := pgconfig.NewCorrector(dataDir)
	if err != nil {
		return errors.Wrap(err, "failed to create a config manager")
	}

	// Apply snapshot-specific configs.
	if err := cfgManager.ApplySnapshot(s.options.Configs); err != nil {
		return errors.Wrap(err, "failed to store PostgreSQL configs for the snapshot")
	}

	if s.queryProcessor != nil || len(s.options.DatabaseRename) > 0 {
		if err := s.runPreprocessingQueries(ctx, dataDir); err != nil {
			return errors.Wrap(err, "failed to run preprocessing queries")
		}
	}

	log.Dbg("Cleaning up old snapshots from a dataset")

	if _, err := s.cloneManager.CleanupSnapshots(0, models.Logical); err != nil {
		return errors.Wrap(err, "failed to destroy old snapshots")
	}

	dataStateAt := extractDataStateAt(s.dbMarker)

	// normalize ownership of the prepared data so clones inherit it and skip the per-clone chown.
	if err := s.cloneManager.EnsureDataOwnership(dataDir); err != nil {
		return errors.Wrap(err, "failed to ensure data ownership")
	}

	createdSnapshotID, resolvedDSA, err := s.createSnapshotWithMonotonicFallback(dataStateAt)
	if err != nil {
		return errors.Wrap(err, "failed to create a snapshot")
	}

	if createdSnapshotID != "" {
		s.createdMu.Lock()
		s.lastCreatedSnapshots = append(s.lastCreatedSnapshots, createdSnapshotID)
		s.createdMu.Unlock()
	}

	if err := s.markDatabaseData(resolvedDSA, resolvedDSA != dataStateAt); err != nil {
		return errors.Wrap(err, "failed to mark logical data")
	}

	s.tm.SendEvent(ctx, telemetry.SnapshotCreatedEvent, telemetry.SnapshotCreated{})

	return nil
}

func (s *LogicalInitial) createSnapshotWithMonotonicFallback(dataStateAt string) (string, string, error) {
	createdSnapshotID, err := s.cloneManager.CreateSnapshot("", dataStateAt)
	if err == nil {
		return createdSnapshotID, dataStateAt, nil
	}

	var existsError *thinclones.SnapshotExistsError
	if !errors.As(err, &existsError) {
		return "", "", err
	}

	// On continuous-CDC pools, logicalDump does not rewrite .dblab/dbmarker between manual
	// snapshots, so the marker's dataStateAt collides with the previous snapshot. Fall back
	// to a fresh monotonic UTC timestamp and persist it to .dblab/dbmarker after creation.
	log.Msg("Snapshot already exists for dataStateAt, retrying with fresh monotonic timestamp:", existsError.Error())

	candidate := nextMonotonicDataStateAt(dataStateAt, time.Now().UTC())

	for attempt := 0; attempt < maxSnapshotCollisionRetries; attempt++ {
		freshDSA := candidate.Format(util.DataStateAtFormat)

		createdSnapshotID, err = s.cloneManager.CreateSnapshot("", freshDSA)
		if err == nil {
			return createdSnapshotID, freshDSA, nil
		}

		if !errors.As(err, &existsError) {
			return "", "", err
		}

		candidate = candidate.Add(time.Second)
	}

	return "", "", err
}

func nextMonotonicDataStateAt(previous string, now time.Time) time.Time {
	candidate := now.UTC().Truncate(time.Second)

	if prev, err := util.ParseCustomTime(previous); err == nil && !candidate.After(prev) {
		candidate = prev.Add(time.Second)
	}

	return candidate
}

func (s *LogicalInitial) markDatabaseData(dataStateAt string, forceUpdate bool) error {
	if s.dbMarker == nil {
		return nil
	}

	if !forceUpdate && dataStateAt != "" {
		return nil
	}

	targetDSA := dataStateAt
	if targetDSA == "" {
		targetDSA = time.Now().UTC().Format(util.DataStateAtFormat)
	}

	dataType := dbmarker.LogicalDataType
	if existing, err := s.dbMarker.GetConfig(); err == nil && existing != nil && existing.DataType != "" {
		dataType = existing.DataType
	}

	if err := s.dbMarker.CreateConfig(); err != nil {
		return errors.Wrap(err, "failed to create a DBMarker config of the database")
	}

	return s.dbMarker.SaveConfig(&dbmarker.Config{
		DataType:    dataType,
		DataStateAt: targetDSA,
	})
}

func (s *LogicalInitial) touchConfigFiles() error {
	dataDir := s.fsPool.DataDir()

	if err := tools.TouchFile(path.Join(dataDir, "postgresql.conf")); err != nil {
		return err
	}

	return tools.TouchFile(path.Join(dataDir, "pg_hba.conf"))
}

func (s *LogicalInitial) runPreprocessingQueries(ctx context.Context, dataDir string) error {
	pgVersion, err := tools.DetectPGVersion(dataDir)
	if err != nil {
		return errors.Wrap(err, "failed to detect the Postgres version")
	}

	patchImage := s.options.DataPatching.DockerImage
	if patchImage == "" {
		patchImage = fmt.Sprintf("postgresai/extended-postgres:%g", pgVersion)
	}

	if err := tools.PullImage(ctx, s.dockerClient, patchImage); err != nil {
		return errors.Wrap(err, "failed to scan image pulling response")
	}

	pwd, err := tools.GeneratePassword()
	if err != nil {
		return errors.Wrap(err, "failed to generate PostgreSQL password")
	}

	hostConfig, err := cont.BuildHostConfig(ctx, s.dockerClient, s.fsPool.DataDir(), s.options.DataPatching.ContainerConfig)
	if err != nil {
		return errors.Wrap(err, "failed to build container host config")
	}

	// Run patch container.
	containerID, err := tools.CreateContainerIfMissing(ctx, s.dockerClient, s.patchContainerName(),
		s.buildContainerConfig(dataDir, patchImage, pwd), hostConfig)

	if err != nil {
		return fmt.Errorf("failed to create container %w", err)
	}

	defer tools.RemoveContainer(ctx, s.dockerClient, containerID, cont.StopPhysicalTimeout)

	defer func() {
		if err != nil {
			tools.PrintContainerLogs(ctx, s.dockerClient, s.patchContainerName())
			tools.PrintLastPostgresLogs(ctx, s.dockerClient, s.patchContainerName(), dataDir)

			filterArgs := make(client.Filters).Add("label", fmt.Sprintf("%s=%s", cont.DBLabControlLabel, cont.DBLabPatchLabel))

			if err := diagnostic.CollectDiagnostics(ctx, s.dockerClient, filterArgs, s.patchContainerName(), dataDir); err != nil {
				log.Err("failed to collect container diagnostics", err)
			}
		}
	}()

	log.Msg(fmt.Sprintf("Running container: %s. ID: %v", s.patchContainerName(), containerID))

	if _, err := s.dockerClient.ContainerStart(ctx, containerID, client.ContainerStartOptions{}); err != nil {
		return errors.Wrap(err, "failed to start container")
	}

	log.Msg("Starting PostgreSQL and waiting for readiness")
	log.Msg(fmt.Sprintf("View logs using the command: %s %s", tools.ViewLogsCmd, s.patchContainerName()))

	if err := tools.CheckContainerReadiness(ctx, s.dockerClient, containerID); err != nil {
		return errors.Wrap(err, "failed to readiness check")
	}

	if s.queryProcessor != nil {
		if err := s.queryProcessor.ApplyPreprocessingQueries(ctx, containerID); err != nil {
			return errors.Wrap(err, "failed to run preprocessing queries")
		}
	}

	if len(s.options.DatabaseRename) > 0 {
		if err := executeDatabaseRenames(
			ctx, s.dockerClient, containerID,
			s.globalCfg.Database.User(), s.globalCfg.Database.Name(),
			s.options.DatabaseRename,
		); err != nil {
			return fmt.Errorf("failed to rename databases: %w", err)
		}
	}

	if err := tools.RunCheckpoint(ctx, s.dockerClient, containerID, s.globalCfg.Database.User(), s.globalCfg.Database.Name()); err != nil {
		return errors.Wrap(err, "failed to run checkpoint before stop")
	}

	return nil
}

func (s *LogicalInitial) buildContainerConfig(clonePath, patchImage, password string) *container.Config {
	hcInterval := health.DefaultRestoreInterval
	hcRetries := health.DefaultRestoreRetries

	return &container.Config{
		Labels: map[string]string{
			cont.DBLabControlLabel:    cont.DBLabPatchLabel,
			cont.DBLabInstanceIDLabel: s.engineProps.InstanceID,
			cont.DBLabEngineNameLabel: s.engineProps.ContainerName,
		},
		Env: []string{
			"PGDATA=" + clonePath,
			"POSTGRES_PASSWORD=" + password,
		},
		Image: patchImage,
		Healthcheck: health.GetConfig(
			s.globalCfg.Database.User(),
			s.globalCfg.Database.Name(),
			health.OptionInterval(hcInterval),
			health.OptionRetries(hcRetries),
		),
	}
}
