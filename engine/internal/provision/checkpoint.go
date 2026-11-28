/*
2026 © Postgres.ai
*/

package provision

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/moby/moby/client"

	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/databases/postgres"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/pool"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/resources"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/runners"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/thinclones/zfs"
	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/engine/postgres/tools"
	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/engine/postgres/tools/defaults"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/log"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const (
	// checkpointStopTimeout bounds the fast shutdown that precedes a rewind, in seconds.
	checkpointStopTimeout = 60

	// pendingRewindFilePrefix names the per-revision marker file persisted in CloneRevisionLocation
	// (the parent directory of the clone's revision dataset) while a rewind is in flight.
	pendingRewindFilePrefix = ".dblab_pending_rewind_r"

	pendingRewindFilePerm = 0o600
)

// RewindState records an in-flight rewind on disk so an engine restart knows to bring the clone
// container back up instead of treating a missing container as an orphaned dataset. It lives in
// CloneRevisionLocation (outside the revision dataset reverted by zfs rollback), so rolling back
// the dataset can never erase the marker.
type RewindState struct {
	CheckpointName string `json:"checkpointName"`
	CloneID        string `json:"cloneId"`
	Dataset        string `json:"dataset"`
	StartedAt      string `json:"startedAt"`
}

// checkpointOps holds test seams for container and Postgres lifecycle steps during rewind.
type checkpointOps struct {
	getFSManager   func(poolName string) (pool.FSManager, error)
	isCloneRunning func(ctx context.Context, cloneID string) bool
	stopPostgres   func(ctx context.Context, containerName, dataDir string) error
	stopContainer  func(r runners.Runner, p *resources.Pool, name, port string) error
	startContainer func(r runners.Runner, c *resources.AppConfig) error
}

// checkpointer is implemented by the filesystem managers that support clone checkpoints.
type checkpointer interface {
	CreateCheckpoint(cloneDataset string, opts zfs.CheckpointOptions) (models.Checkpoint, error)
	ListCheckpoints(cloneDataset string) ([]models.Checkpoint, error)
	CheckRewind(cloneDataset, name string) (models.Checkpoint, error)
	RewindCheckpoint(cloneDataset, name string) (models.Checkpoint, error)
	DeleteCheckpoint(cloneDataset, name string) error
}

var errCheckpointsUnsupported = models.New(models.ErrCodeBadRequest, "checkpoints are supported only on ZFS pools")

func (p *Provisioner) getFSManagerForRewind(poolName string) (pool.FSManager, error) {
	if p.checkpointOps != nil && p.checkpointOps.getFSManager != nil {
		return p.checkpointOps.getFSManager(poolName)
	}

	if p.pm == nil {
		return nil, fmt.Errorf("pool manager is not initialized")
	}

	return p.pm.GetFSManager(poolName)
}

func (p *Provisioner) isCloneRunningForRewind(ctx context.Context, cloneID string) bool {
	if p.checkpointOps != nil && p.checkpointOps.isCloneRunning != nil {
		return p.checkpointOps.isCloneRunning(ctx, cloneID)
	}

	return p.IsCloneRunning(ctx, cloneID)
}

func (p *Provisioner) stopPostgresForRewind(ctx context.Context, containerName, dataDir string) error {
	if p.checkpointOps != nil && p.checkpointOps.stopPostgres != nil {
		return p.checkpointOps.stopPostgres(ctx, containerName, dataDir)
	}

	return p.stopPostgresFast(ctx, containerName, dataDir)
}

func (p *Provisioner) stopContainerForRewind(pool *resources.Pool, name, port string) error {
	if p.checkpointOps != nil && p.checkpointOps.stopContainer != nil {
		return p.checkpointOps.stopContainer(p.runner, pool, name, port)
	}

	return postgres.Stop(p.runner, pool, name, port)
}

func (p *Provisioner) startContainerForRewind(appConfig *resources.AppConfig) error {
	if p.checkpointOps != nil && p.checkpointOps.startContainer != nil {
		return p.checkpointOps.startContainer(p.runner, appConfig)
	}

	return postgres.Start(p.runner, appConfig)
}

// checkpointTarget resolves the checkpoint-capable filesystem manager and the dataset the clone runs on.
func (p *Provisioner) checkpointTarget(session *resources.Session) (checkpointer, *resources.Pool, error) {
	fsm, err := p.getFSManagerForRewind(session.Pool)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to find the filesystem manager of the clone: %w", err)
	}

	cp, ok := fsm.(checkpointer)
	if !ok {
		return nil, nil, errCheckpointsUnsupported
	}

	return cp, fsm.Pool(), nil
}

func (p *Provisioner) cloneCheckpointer(session *resources.Session, clone *models.Clone) (checkpointer, *resources.Pool, string, error) {
	cp, pool, err := p.checkpointTarget(session)
	if err != nil {
		return nil, nil, "", err
	}

	return cp, pool, pool.CloneName(clone.Branch, clone.ID, clone.Revision), nil
}

// clonePGMajor reads the PostgreSQL major version from the clone's data directory (PG_VERSION) and
// falls back to clone.DBVersion when PG_VERSION is not readable.
func (p *Provisioner) clonePGMajor(pool *resources.Pool, clone *models.Clone) string {
	dataDir := pool.ClonePath(clone.Branch, clone.ID, clone.Revision)
	if version, err := tools.DetectPGVersion(dataDir); err == nil {
		return formatPGVersion(version)
	}

	return strings.TrimSpace(clone.DBVersion)
}

func pendingRewindPath(pool *resources.Pool, clone *models.Clone) string {
	return path.Join(
		pool.CloneRevisionLocation(clone.Branch, clone.ID),
		fmt.Sprintf("%s%d.json", pendingRewindFilePrefix, clone.Revision),
	)
}

func writePendingRewindFile(pool *resources.Pool, clone *models.Clone, state RewindState) error {
	markerPath := pendingRewindPath(pool, clone)
	dir := filepath.Dir(markerPath)

	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("failed to create rewind state directory: %w", err)
	}

	data, err := json.Marshal(state)
	if err != nil {
		return fmt.Errorf("failed to encode pending rewind state: %w", err)
	}

	tmpFile, err := os.CreateTemp(dir, filepath.Base(markerPath)+".*.tmp")
	if err != nil {
		return fmt.Errorf("failed to create temporary pending rewind file: %w", err)
	}

	tmpPath := tmpFile.Name()

	if _, err := tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)

		return fmt.Errorf("failed to write pending rewind state: %w", err)
	}

	if err := tmpFile.Chmod(pendingRewindFilePerm); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)

		return fmt.Errorf("failed to set pending rewind permissions: %w", err)
	}

	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)

		return fmt.Errorf("failed to sync pending rewind state: %w", err)
	}

	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmpPath)

		return fmt.Errorf("failed to close pending rewind state: %w", err)
	}

	if err := os.Rename(tmpPath, markerPath); err != nil {
		_ = os.Remove(tmpPath)

		return fmt.Errorf("failed to persist pending rewind marker: %w", err)
	}

	return nil
}

func readPendingRewindFile(pool *resources.Pool, clone *models.Clone) (RewindState, error) {
	var state RewindState

	data, err := os.ReadFile(pendingRewindPath(pool, clone))
	if err != nil {
		return state, err
	}

	if err := json.Unmarshal(data, &state); err != nil {
		return state, fmt.Errorf("failed to decode pending rewind state: %w", err)
	}

	return state, nil
}

func clearPendingRewindFile(pool *resources.Pool, clone *models.Clone) error {
	if err := os.Remove(pendingRewindPath(pool, clone)); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to remove pending rewind marker: %w", err)
	}

	return nil
}

// MarkPendingRewind persists a pending-rewind marker outside the clone's revision dataset before
// the clone container is stopped, so a crash or failed restart never leaves the clone unprotected.
func (p *Provisioner) MarkPendingRewind(session *resources.Session, clone *models.Clone, checkpointName string) error {
	_, pool, err := p.checkpointTarget(session)
	if err != nil {
		return err
	}

	state := RewindState{
		CheckpointName: checkpointName,
		CloneID:        clone.ID,
		Dataset:        pool.CloneName(clone.Branch, clone.ID, clone.Revision),
		StartedAt:      time.Now().UTC().Format(time.RFC3339Nano),
	}

	return writePendingRewindFile(pool, clone, state)
}

// ClearPendingRewind removes the pending-rewind marker once the clone container is healthy again.
func (p *Provisioner) ClearPendingRewind(session *resources.Session, clone *models.Clone) error {
	if p == nil || session == nil || clone == nil {
		return nil
	}

	if p.pm == nil && (p.checkpointOps == nil || p.checkpointOps.getFSManager == nil) {
		return nil
	}

	fsm, err := p.getFSManagerForRewind(session.Pool)
	if err != nil {
		return fmt.Errorf("failed to find the filesystem manager of the clone: %w", err)
	}

	return clearPendingRewindFile(fsm.Pool(), clone)
}

// HasPendingRewind reports whether the clone carries an unsettled pending-rewind marker on disk.
// Mirrors HasPendingUpgrade: filterRunningClones and startup recovery consult it so a clone
// whose rewind was interrupted is restarted instead of having its dataset destroyed.
func (p *Provisioner) HasPendingRewind(session *resources.Session, clone *models.Clone) bool {
	if p == nil || session == nil || clone == nil {
		return false
	}

	if p.pm == nil && (p.checkpointOps == nil || p.checkpointOps.getFSManager == nil) {
		return false
	}

	fsm, err := p.getFSManagerForRewind(session.Pool)
	if err != nil {
		log.Dbg("cannot inspect the rewind state of clone", clone.ID, err)

		return false
	}

	_, err = os.Stat(pendingRewindPath(fsm.Pool(), clone))

	return err == nil
}

// RecoverRewind brings back a clone whose rewind was interrupted by an engine crash or a failed
// restart. Even when Docker still reports the clone container as running, Postgres inside it may
// already be stopped or mid-shutdown from stopPostgresFast before the crash, so a running
// container is stopped cleanly and restarted before clearing the pending-rewind marker. If
// starting the container fails, the marker stays on disk so filterRunningClones and
// cleanupInvalidClones never destroy the clone dataset.
func (p *Provisioner) RecoverRewind(ctx context.Context, session *resources.Session, clone *models.Clone) error {
	fsm, err := p.getFSManagerForRewind(session.Pool)
	if err != nil {
		return fmt.Errorf("failed to find the filesystem manager of the clone: %w", err)
	}

	pool := fsm.Pool()

	if p.isCloneRunningForRewind(ctx, clone.ID) {
		dataDir := pool.ClonePath(clone.Branch, clone.ID, clone.Revision)

		if err := p.stopPostgresForRewind(ctx, clone.ID, dataDir); err != nil {
			// best-effort: postgres may already be stopped inside the container before the crash
			log.Dbg("best-effort Postgres stop during rewind recovery:", clone.ID, err)
		}
	}

	port := strconv.FormatUint(uint64(session.Port), 10)
	if err := p.stopContainerForRewind(pool, clone.ID, port); err != nil {
		return fmt.Errorf("failed to clean up stale clone container: %w", err)
	}

	if err := p.StartCloneAfterRewind(session, clone); err != nil {
		return err
	}

	return clearPendingRewindFile(pool, clone)
}

// CreateCheckpoint takes a checkpoint of the dataset the clone runs on.
func (p *Provisioner) CreateCheckpoint(session *resources.Session, clone *models.Clone,
	req models.CheckpointCreateRequest) (models.Checkpoint, error) {
	cp, pool, dataset, err := p.cloneCheckpointer(session, clone)
	if err != nil {
		return models.Checkpoint{}, err
	}

	return cp.CreateCheckpoint(dataset, zfs.CheckpointOptions{
		Name:    req.Name,
		Message: req.Message,
		Auto:    req.Auto,
		PGMajor: p.clonePGMajor(pool, clone),
	})
}

// ListCheckpoints lists the checkpoints of the clone, oldest first.
func (p *Provisioner) ListCheckpoints(session *resources.Session, clone *models.Clone) ([]models.Checkpoint, error) {
	cp, _, dataset, err := p.cloneCheckpointer(session, clone)
	if err != nil {
		return nil, err
	}

	return cp.ListCheckpoints(dataset)
}

// DeleteCheckpoint destroys a checkpoint of the clone.
func (p *Provisioner) DeleteCheckpoint(session *resources.Session, clone *models.Clone, name string) error {
	cp, _, dataset, err := p.cloneCheckpointer(session, clone)
	if err != nil {
		return err
	}

	return cp.DeleteCheckpoint(dataset, name)
}

// CheckRewind verifies that the clone can be rewound to the checkpoint without touching the running clone.
func (p *Provisioner) CheckRewind(session *resources.Session, clone *models.Clone, name string) (models.Checkpoint, error) {
	cp, pool, dataset, err := p.cloneCheckpointer(session, clone)
	if err != nil {
		return models.Checkpoint{}, err
	}

	checkpoint, err := cp.CheckRewind(dataset, name)
	if err != nil {
		return models.Checkpoint{}, err
	}

	if err := zfs.CheckRewindPGMajor(checkpoint.PGMajor, p.clonePGMajor(pool, clone)); err != nil {
		return models.Checkpoint{}, err
	}

	return checkpoint, nil
}

// RollbackCheckpoint rolls the clone dataset back to the checkpoint. The clone container must be stopped.
func (p *Provisioner) RollbackCheckpoint(session *resources.Session, clone *models.Clone, name string) (models.Checkpoint, error) {
	cp, pool, dataset, err := p.cloneCheckpointer(session, clone)
	if err != nil {
		return models.Checkpoint{}, err
	}

	checkpoint, err := cp.CheckRewind(dataset, name)
	if err != nil {
		return models.Checkpoint{}, err
	}

	if err := zfs.CheckRewindPGMajor(checkpoint.PGMajor, p.clonePGMajor(pool, clone)); err != nil {
		return models.Checkpoint{}, err
	}

	return cp.RewindCheckpoint(dataset, name)
}

// StopCloneForRewind shuts Postgres down in fast mode and removes the clone container, keeping the clone port
// reserved so the clone comes back on the same address. A container that is not running is only removed, which
// lets a failed rewind be retried.
func (p *Provisioner) StopCloneForRewind(ctx context.Context, session *resources.Session, clone *models.Clone) error {
	_, pool, err := p.checkpointTarget(session)
	if err != nil {
		return err
	}

	if p.isCloneRunningForRewind(ctx, clone.ID) {
		dataDir := pool.ClonePath(clone.Branch, clone.ID, clone.Revision)

		if err := p.stopPostgresForRewind(ctx, clone.ID, dataDir); err != nil {
			return fmt.Errorf("failed to stop Postgres, the clone keeps running: %w", err)
		}
	}

	port := strconv.FormatUint(uint64(session.Port), 10)
	if err := p.stopContainerForRewind(pool, clone.ID, port); err != nil {
		return fmt.Errorf("failed to remove the clone container: %w", err)
	}

	return nil
}

func (p *Provisioner) stopPostgresFast(ctx context.Context, containerName, dataDir string) error {
	pgVersion, err := tools.DetectPGVersion(dataDir)
	if err != nil {
		return fmt.Errorf("failed to detect PostgreSQL version: %w", err)
	}

	// Resolve pg_ctl from PATH first (Alpine / custom images use /usr/local/bin/pg_ctl),
	// falling back to Debian's versioned path (/usr/lib/postgresql/<major>/bin/pg_ctl).
	stopCommand := []string{
		"sh", "-c",
		`PG_CTL=$(command -v pg_ctl 2>/dev/null || echo "/usr/lib/postgresql/$1/bin/pg_ctl"); ` +
			`exec "$PG_CTL" -D "$2" -m fast -w --timeout "$3" stop`,
		"_",
		fmt.Sprintf("%g", pgVersion),
		dataDir,
		strconv.Itoa(checkpointStopTimeout),
	}

	output, err := tools.ExecCommandWithOutput(ctx, p.dockerClient, containerName, client.ExecCreateOptions{
		User: defaults.Username,
		Cmd:  stopCommand,
	})
	if err != nil {
		log.Dbg(output)
		return fmt.Errorf("pg_ctl stop failed: %w", err)
	}

	return nil
}

// StartCloneAfterRewind starts the clone container on the port, image and configuration the clone had before the
// rewind, and waits until Postgres accepts connections. The clone users live in the data directory, so the
// rolled-back state already holds the credentials the clone was created with.
func (p *Provisioner) StartCloneAfterRewind(session *resources.Session, clone *models.Clone) error {
	_, pool, err := p.checkpointTarget(session)
	if err != nil {
		return err
	}

	appConfig := p.getAppConfig(pool, clone.Branch, clone.ID, clone.Revision, session.Port)
	appConfig.DockerImage = resolveCloneImage(p.Config().DockerImage, clone.DockerImage)
	appConfig.SetExtraConf(session.ExtraConfig)

	if err := p.startContainerForRewind(appConfig); err != nil {
		return fmt.Errorf("failed to start the clone container: %w", err)
	}

	return nil
}
