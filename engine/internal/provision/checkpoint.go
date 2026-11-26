/*
2026 © Postgres.ai
*/

package provision

import (
	"context"
	"fmt"
	"strconv"

	"github.com/moby/moby/client"

	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/databases/postgres"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/resources"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/thinclones/zfs"
	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/engine/postgres/tools"
	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/engine/postgres/tools/defaults"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/log"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

// checkpointStopTimeout bounds the fast shutdown that precedes a rewind, in seconds.
const checkpointStopTimeout = 60

// checkpointer is implemented by the filesystem managers that support clone checkpoints.
type checkpointer interface {
	CreateCheckpoint(cloneDataset string, opts zfs.CheckpointOptions) (models.Checkpoint, error)
	ListCheckpoints(cloneDataset string) ([]models.Checkpoint, error)
	CheckRewind(cloneDataset, name string) (models.Checkpoint, error)
	RewindCheckpoint(cloneDataset, name string) (models.Checkpoint, error)
	DeleteCheckpoint(cloneDataset, name string) error
}

var errCheckpointsUnsupported = models.New(models.ErrCodeBadRequest, "checkpoints are supported only on ZFS pools")

// checkpointTarget resolves the checkpoint-capable filesystem manager and the dataset the clone runs on.
func (p *Provisioner) checkpointTarget(session *resources.Session) (checkpointer, *resources.Pool, error) {
	fsm, err := p.pm.GetFSManager(session.Pool)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to find the filesystem manager of the clone: %w", err)
	}

	cp, ok := fsm.(checkpointer)
	if !ok {
		return nil, nil, errCheckpointsUnsupported
	}

	return cp, fsm.Pool(), nil
}

func (p *Provisioner) cloneCheckpointer(session *resources.Session, clone *models.Clone) (checkpointer, string, error) {
	cp, pool, err := p.checkpointTarget(session)
	if err != nil {
		return nil, "", err
	}

	return cp, pool.CloneName(clone.Branch, clone.ID, clone.Revision), nil
}

// CreateCheckpoint takes a checkpoint of the dataset the clone runs on.
func (p *Provisioner) CreateCheckpoint(session *resources.Session, clone *models.Clone,
	req models.CheckpointCreateRequest) (models.Checkpoint, error) {
	cp, dataset, err := p.cloneCheckpointer(session, clone)
	if err != nil {
		return models.Checkpoint{}, err
	}

	return cp.CreateCheckpoint(dataset, zfs.CheckpointOptions{Name: req.Name, Message: req.Message, Auto: req.Auto})
}

// ListCheckpoints lists the checkpoints of the clone, oldest first.
func (p *Provisioner) ListCheckpoints(session *resources.Session, clone *models.Clone) ([]models.Checkpoint, error) {
	cp, dataset, err := p.cloneCheckpointer(session, clone)
	if err != nil {
		return nil, err
	}

	return cp.ListCheckpoints(dataset)
}

// DeleteCheckpoint destroys a checkpoint of the clone.
func (p *Provisioner) DeleteCheckpoint(session *resources.Session, clone *models.Clone, name string) error {
	cp, dataset, err := p.cloneCheckpointer(session, clone)
	if err != nil {
		return err
	}

	return cp.DeleteCheckpoint(dataset, name)
}

// CheckRewind verifies that the clone can be rewound to the checkpoint without touching the running clone.
func (p *Provisioner) CheckRewind(session *resources.Session, clone *models.Clone, name string) (models.Checkpoint, error) {
	cp, dataset, err := p.cloneCheckpointer(session, clone)
	if err != nil {
		return models.Checkpoint{}, err
	}

	return cp.CheckRewind(dataset, name)
}

// RollbackCheckpoint rolls the clone dataset back to the checkpoint. The clone container must be stopped.
func (p *Provisioner) RollbackCheckpoint(session *resources.Session, clone *models.Clone, name string) (models.Checkpoint, error) {
	cp, dataset, err := p.cloneCheckpointer(session, clone)
	if err != nil {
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

	if p.IsCloneRunning(ctx, clone.ID) {
		dataDir := pool.ClonePath(clone.Branch, clone.ID, clone.Revision)

		if err := p.stopPostgresFast(ctx, clone.ID, dataDir); err != nil {
			return fmt.Errorf("failed to stop Postgres, the clone keeps running: %w", err)
		}
	}

	port := strconv.FormatUint(uint64(session.Port), 10)
	if err := postgres.Stop(p.runner, pool, clone.ID, port); err != nil {
		return fmt.Errorf("failed to remove the clone container: %w", err)
	}

	return nil
}

func (p *Provisioner) stopPostgresFast(ctx context.Context, containerName, dataDir string) error {
	pgVersion, err := tools.DetectPGVersion(dataDir)
	if err != nil {
		return fmt.Errorf("failed to detect PostgreSQL version: %w", err)
	}

	stopCommand := []string{fmt.Sprintf("/usr/lib/postgresql/%g/bin/pg_ctl", pgVersion),
		"-D", dataDir, "-m", "fast", "-w", "--timeout", strconv.Itoa(checkpointStopTimeout), "stop"}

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

	if err := postgres.Start(p.runner, appConfig); err != nil {
		return fmt.Errorf("failed to start the clone container: %w", err)
	}

	return nil
}
