/*
2026 © Postgres.ai
*/

package cloning

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/rs/xid"

	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/resources"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/thinclones/zfs"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/log"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const (
	cloneMessageRewinding       = "Clone is being rewound to a checkpoint."
	cloneMessageRewindWarning   = "Rewind to a checkpoint failed"
	cloneMessageRewindRecovered = "Rewind was interrupted; the clone was restarted."
	cloneMessageRewindUnsettled = "Rewind did not settle. The clone is not running; recovery will retry when the engine restarts."
)

// checkpointProvisioner is the part of the provisioner that checkpoints and rewinds need.
type checkpointProvisioner interface {
	CreateCheckpoint(session *resources.Session, clone *models.Clone, req models.CheckpointCreateRequest) (models.Checkpoint, error)
	ListCheckpoints(session *resources.Session, clone *models.Clone) ([]models.Checkpoint, error)
	DeleteCheckpoint(session *resources.Session, clone *models.Clone, name string) error
	CheckRewind(session *resources.Session, clone *models.Clone, name string) (models.Checkpoint, error)
	StopCloneForRewind(ctx context.Context, session *resources.Session, clone *models.Clone) error
	RollbackCheckpoint(session *resources.Session, clone *models.Clone, name string) (models.Checkpoint, error)
	StartCloneAfterRewind(session *resources.Session, clone *models.Clone) error
	MarkPendingRewind(session *resources.Session, clone *models.Clone, checkpointName string) error
	ClearPendingRewind(session *resources.Session, clone *models.Clone) error
	HasPendingRewind(session *resources.Session, clone *models.Clone) bool
	RecoverRewind(ctx context.Context, session *resources.Session, clone *models.Clone) error
}

// cloneSnapshot is a consistent copy of what a checkpoint operation reads from a clone wrapper.
type cloneSnapshot struct {
	session *resources.Session
	clone   models.Clone
}

func (c *Base) checkpoints() checkpointProvisioner {
	if c.checkpointProv != nil {
		return c.checkpointProv
	}

	return c.provision
}

func isRewindingStatus(status models.Status) bool {
	return status.Code == models.StatusResetting && status.Message == cloneMessageRewinding
}

func (c *Base) hasPendingRewind(session *resources.Session, clone *models.Clone) bool {
	if session == nil || clone == nil {
		return false
	}

	if c.checkpointProv != nil {
		return c.checkpointProv.HasPendingRewind(session, clone)
	}

	if c.provision == nil {
		return false
	}

	return c.provision.HasPendingRewind(session, clone)
}

// HasUnsettledRewind reports whether a clone is currently rewinding or still carries a
// pending-rewind marker on disk.
func (c *Base) HasUnsettledRewind(cloneID string) bool {
	c.cloneMutex.RLock()

	w, ok := c.clones[cloneID]
	if !ok || w.Clone == nil || w.Session == nil {
		c.cloneMutex.RUnlock()

		return false
	}

	rewinding := isRewindingStatus(w.Clone.Status)
	clone, session := *w.Clone, *w.Session

	c.cloneMutex.RUnlock()

	if rewinding {
		return true
	}

	return c.hasPendingRewind(&session, &clone)
}

// RecoverInterruptedRewinds brings back clones whose rewind was interrupted by an engine crash or
// a failed restart. It must run before filterRunningClones, which otherwise drops container-less
// clones from the registry and lets cleanupInvalidClones destroy their datasets.
func (c *Base) RecoverInterruptedRewinds(ctx context.Context) {
	prov := c.checkpoints()

	for _, w := range c.clonesToRecoverRewind() {
		log.Msg("Recovering a rewind interrupted by an engine restart, clone:", w.Clone.ID)

		if err := prov.RecoverRewind(ctx, w.Session, w.Clone); err != nil {
			log.Errf("failed to recover interrupted rewind of clone %s: %v", w.Clone.ID, err)
			c.setCloneStatus(w.Clone.ID, models.Status{
				Code:    models.StatusWarning,
				Message: fmt.Sprintf("%s Cause: %v", cloneMessageRewindUnsettled, err),
			})
			c.SaveClonesState()

			continue
		}

		restartErr := c.notifyCloneRestarted(ctx, w.Clone.ID)
		if restartErr != nil {
			log.Errf("failed to restore the state of recovered clone %s: %v", w.Clone.ID, restartErr)
		}

		recovered := models.Status{Code: models.StatusWarning, Message: cloneMessageRewindRecovered}
		c.setCloneStatus(w.Clone.ID, restartedCloneStatus(recovered, restartErr))
		c.SaveClonesState()
	}
}

// clonesToRecoverRewind lists started clones that were mid-rewind when the engine stopped or
// still carry a pending-rewind marker on disk.
func (c *Base) clonesToRecoverRewind() []*CloneWrapper {
	c.cloneMutex.RLock()
	defer c.cloneMutex.RUnlock()

	recovering := make([]*CloneWrapper, 0)

	for _, w := range c.clones {
		if w.Clone == nil || w.Session == nil {
			continue
		}

		if isRewindingStatus(w.Clone.Status) || c.hasPendingRewind(w.Session, w.Clone) {
			recovering = append(recovering, w)
		}
	}

	return recovering
}

// lockCheckpoints serializes checkpoint operations of one clone, so a checkpoint is never taken or destroyed while
// the clone is being rewound.
func (c *Base) lockCheckpoints(cloneID string) func() {
	v, _ := c.checkpointLocks.LoadOrStore(cloneID, &sync.Mutex{})
	mu := v.(*sync.Mutex)
	mu.Lock()

	return mu.Unlock
}

// readClone returns a copy of a started clone. When requireIdle is set, the clone must be in the OK or WARNING
// status: any other status means another operation owns the clone.
func (c *Base) readClone(cloneID string, requireIdle bool) (cloneSnapshot, error) {
	c.cloneMutex.RLock()
	defer c.cloneMutex.RUnlock()

	w, ok := c.clones[cloneID]
	if !ok || w.Clone == nil {
		return cloneSnapshot{}, models.New(models.ErrCodeNotFound, "clone not found")
	}

	if w.Session == nil {
		return cloneSnapshot{}, models.New(models.ErrCodeBadRequest, "clone is not started yet")
	}

	if requireIdle && !isIdleStatus(w.Clone.Status.Code) {
		return cloneSnapshot{}, models.New(models.ErrCodeBadRequest,
			fmt.Sprintf("clone must have the %s or %s status, but it is %s", models.StatusOK, models.StatusWarning, w.Clone.Status.Code))
	}

	return cloneSnapshot{session: w.Session, clone: *w.Clone}, nil
}

func isIdleStatus(code models.StatusCode) bool {
	return code == models.StatusOK || code == models.StatusWarning
}

func (c *Base) fillCheckpoint(cp *models.Checkpoint, clone models.Clone) {
	cp.CloneID = clone.ID

	if clone.Snapshot != nil {
		cp.DataStateAt = clone.Snapshot.DataStateAt
	}
}

// CreateCheckpoint takes a crash-consistent checkpoint of a running clone. The clone keeps serving connections.
func (c *Base) CreateCheckpoint(_ context.Context, cloneID string, req models.CheckpointCreateRequest) (*models.Checkpoint, error) {
	if err := zfs.ValidateCheckpointName(req.Name); err != nil {
		return nil, err
	}

	unlock := c.lockCheckpoints(cloneID)
	defer unlock()

	cs, err := c.readClone(cloneID, true)
	if err != nil {
		return nil, err
	}

	started := time.Now()

	cp, err := c.checkpoints().CreateCheckpoint(cs.session, &cs.clone, req)
	if err != nil {
		return nil, fmt.Errorf("failed to create checkpoint: %w", err)
	}

	cp.DurationMs = time.Since(started).Milliseconds()
	c.fillCheckpoint(&cp, cs.clone)

	log.Msg(fmt.Sprintf("checkpoint %q of clone %s created in %d ms", cp.Name, cloneID, cp.DurationMs))

	return &cp, nil
}

// ListCheckpoints lists the checkpoints of a clone, oldest first.
func (c *Base) ListCheckpoints(_ context.Context, cloneID string) ([]models.Checkpoint, error) {
	cs, err := c.readClone(cloneID, false)
	if err != nil {
		return nil, err
	}

	checkpoints, err := c.checkpoints().ListCheckpoints(cs.session, &cs.clone)
	if err != nil {
		return nil, fmt.Errorf("failed to list checkpoints: %w", err)
	}

	for i := range checkpoints {
		c.fillCheckpoint(&checkpoints[i], cs.clone)
	}

	return checkpoints, nil
}

// StartCheckpointDiffClone starts a short-lived read-only clone directly from a ZFS checkpoint
// snapshot (<cloneDataset>@cp_<name>) so POST /diff can compare a running clone against one of
// its checkpoints. The caller MUST invoke the returned cleanup function to stop and remove the
// ephemeral clone and its ZFS dataset.
func (c *Base) StartCheckpointDiffClone(_ context.Context, sourceCloneID, checkpointName string) (string, func(), error) {
	cs, err := c.readClone(sourceCloneID, false)
	if err != nil {
		return "", nil, err
	}

	checkpoints, err := c.checkpoints().ListCheckpoints(cs.session, &cs.clone)
	if err != nil {
		return "", nil, fmt.Errorf("failed to list checkpoints for clone %q: %w", sourceCloneID, err)
	}

	var matched *models.Checkpoint

	for i := range checkpoints {
		cp := &checkpoints[i]
		if cp.Name == checkpointName || cp.SnapshotID == checkpointName || strings.HasSuffix(cp.SnapshotID, "@"+checkpointName) {
			matched = cp
			break
		}
	}

	if matched == nil {
		return "", nil, models.New(
			models.ErrCodeNotFound,
			fmt.Sprintf("checkpoint %q not found on clone %q", checkpointName, sourceCloneID),
		)
	}

	poolName := ""
	if cs.clone.Snapshot != nil {
		poolName = cs.clone.Snapshot.Pool
	}

	dbUser := cs.clone.DB.Username
	if dbUser == "" {
		dbUser = "postgres"
	}

	tempID := "diff-cp-" + xid.New().String()
	now := time.Now()
	tempClone := &models.Clone{
		ID:     tempID,
		Branch: cs.clone.Branch,
		Snapshot: &models.Snapshot{
			ID:     matched.SnapshotID,
			Pool:   poolName,
			Branch: cs.clone.Branch,
		},
		CreatedAt: models.NewLocalTime(now),
		DBVersion: cs.clone.DBVersion,
		Status: models.Status{
			Code:    models.StatusCreating,
			Message: models.CloneMessageCreating,
		},
		DB: models.Database{
			Username:  dbUser,
			DBName:    cs.clone.DB.DBName,
			OwnerUser: cs.clone.DB.OwnerUser,
		},
	}

	ephemeralUser := resources.EphemeralUser{
		Name:        dbUser,
		Password:    "DiffCp!" + xid.New().String(),
		Restricted:  true,
		AvailableDB: cs.clone.DB.DBName,
	}

	session, err := c.provision.StartSession(tempClone, ephemeralUser, nil)
	if err != nil {
		return "", nil, fmt.Errorf("failed to start ephemeral checkpoint diff clone for %q: %w", checkpointName, err)
	}

	// Never store the password on tempClone or expose internal checkpoint-diff clones in GET /clones;
	// ConnectToClone connects via the local Unix socket as the engine user.
	tempClone.DB.Password = ""

	w := NewCloneWrapper(tempClone, now)
	w.Internal = true
	c.setWrapper(tempID, w)
	c.fillCloneSession(tempID, session)

	cleanup := func() {
		c.cloneMutex.Lock()
		delete(c.clones, tempID)
		c.cloneMutex.Unlock()

		if stopErr := c.provision.StopSession(session, tempClone); stopErr != nil {
			log.Errf("failed to stop ephemeral checkpoint diff clone %s: %v", tempID, stopErr)
		}

		if dsErr := c.provision.CleanupCloneDataset(tempClone, poolName); dsErr != nil {
			log.Errf("failed to cleanup ephemeral checkpoint diff dataset %s: %v", tempID, dsErr)
		}
	}

	return tempID, cleanup, nil
}

// DeleteCheckpoint destroys a checkpoint of a clone.
func (c *Base) DeleteCheckpoint(_ context.Context, cloneID, name string) error {
	if err := zfs.ValidateCheckpointName(name); err != nil {
		return err
	}

	unlock := c.lockCheckpoints(cloneID)
	defer unlock()

	cs, err := c.readClone(cloneID, true)
	if err != nil {
		return err
	}

	if err := c.checkpoints().DeleteCheckpoint(cs.session, &cs.clone, name); err != nil {
		return fmt.Errorf("failed to delete checkpoint: %w", err)
	}

	return nil
}

// claimRewind moves an idle clone into the rewinding state and returns its copy with the status it had before.
func (c *Base) claimRewind(cloneID string) (cloneSnapshot, models.Status, error) {
	c.cloneMutex.Lock()
	defer c.cloneMutex.Unlock()

	w, ok := c.clones[cloneID]
	if !ok || w.Clone == nil {
		return cloneSnapshot{}, models.Status{}, models.New(models.ErrCodeNotFound, "clone not found")
	}

	if w.Session == nil {
		return cloneSnapshot{}, models.Status{}, models.New(models.ErrCodeBadRequest, "clone is not started yet")
	}

	if !isIdleStatus(w.Clone.Status.Code) {
		return cloneSnapshot{}, models.Status{}, models.New(models.ErrCodeBadRequest,
			fmt.Sprintf("clone must have the %s or %s status to be rewound, but it is %s",
				models.StatusOK, models.StatusWarning, w.Clone.Status.Code))
	}

	previous := w.Clone.Status
	w.Clone.Status = models.Status{Code: models.StatusResetting, Message: cloneMessageRewinding}

	return cloneSnapshot{session: w.Session, clone: *w.Clone}, previous, nil
}

// RewindCheckpoint rolls a clone back to a checkpoint. Postgres is stopped in fast mode, the clone dataset is
// rolled back, and the container is started again on the same host, port and credentials, so the DSN that
// clients hold keeps working. The checkpoint is verified before the clone goes down: a refused rewind leaves the
// clone untouched. Before stopping the container, a pending-rewind marker and the rewinding status are persisted
// so an engine crash or failed restart recovers the clone instead of destroying its dataset. A failure after
// that leaves the clone in the WARNING status, never FATAL.
func (c *Base) RewindCheckpoint(ctx context.Context, cloneID, name string) (*models.CheckpointRewindResponse, error) {
	if err := zfs.ValidateCheckpointName(name); err != nil {
		return nil, err
	}

	unlock := c.lockCheckpoints(cloneID)
	defer unlock()

	cs, previous, err := c.claimRewind(cloneID)
	if err != nil {
		return nil, err
	}

	settled := false

	defer func() {
		if !settled {
			c.settleAfterPanic(cloneID, models.StatusResetting, models.StatusWarning)
		}
	}()

	started := time.Now()
	prov := c.checkpoints()

	checkedCP, err := prov.CheckRewind(cs.session, &cs.clone, name)
	if err != nil {
		settled = true

		c.setCloneStatus(cloneID, previous)

		return nil, fmt.Errorf("failed to rewind clone: %w", err)
	}

	if err := zfs.CheckRewindPGMajor(checkedCP.PGMajor, cs.clone.DBVersion); err != nil {
		settled = true

		c.setCloneStatus(cloneID, previous)

		return nil, fmt.Errorf("failed to rewind clone: %w", err)
	}

	if err := prov.MarkPendingRewind(cs.session, &cs.clone, name); err != nil {
		settled = true

		c.setCloneStatus(cloneID, previous)

		return nil, fmt.Errorf("failed to persist rewind state: %w", err)
	}

	// Persisted immediately before stopping the container, matching UpgradeClone: from here on an
	// engine restart must recognize the clone as mid-rewind and recover it instead of dropping it.
	c.SaveClonesState()

	cp, err := c.rewind(ctx, prov, cs, name)
	settled = true

	if err != nil {
		c.setCloneStatus(cloneID, models.Status{Code: models.StatusWarning, Message: fmt.Sprintf("%s: %v", cloneMessageRewindWarning, err)})
		c.SaveClonesState()

		return nil, fmt.Errorf("failed to rewind clone: %w", err)
	}

	restartErr := c.notifyCloneRestarted(ctx, cloneID)
	if restartErr != nil {
		log.Errf("failed to restore the state of rewound clone %s: %v", cloneID, restartErr)
	}

	status := restartedCloneStatus(models.Status{Code: models.StatusOK, Message: models.CloneMessageOK}, restartErr)
	c.setCloneStatus(cloneID, status)
	c.SaveClonesState()

	c.fillCheckpoint(&cp, cs.clone)

	resp := &models.CheckpointRewindResponse{
		CloneID:          cloneID,
		Checkpoint:       cp,
		RewindDurationMs: time.Since(started).Milliseconds(),
		DSN:              cs.clone.DB.ConnStr,
		Host:             cs.clone.DB.Host,
		Port:             cs.clone.DB.Port,
		Status:           status,
	}

	log.Msg(fmt.Sprintf("clone %s rewound to checkpoint %q in %d ms", cloneID, name, resp.RewindDurationMs))

	return resp, nil
}

// rewind runs the stop, rollback and start sequence. When the rollback fails the clone is started again on the
// data it had, so it stays reachable. The pending-rewind marker is cleared only after the restarted container
// is confirmed healthy; if stopping or starting fails, the marker stays on disk for startup recovery.
func (c *Base) rewind(ctx context.Context, prov checkpointProvisioner, cs cloneSnapshot, name string) (models.Checkpoint, error) {
	if err := prov.StopCloneForRewind(ctx, cs.session, &cs.clone); err != nil {
		return models.Checkpoint{}, err
	}

	cp, rollbackErr := prov.RollbackCheckpoint(cs.session, &cs.clone, name)

	if err := prov.StartCloneAfterRewind(cs.session, &cs.clone); err != nil {
		if rollbackErr != nil {
			return models.Checkpoint{}, fmt.Errorf("%w; restarting the clone also failed: %w", rollbackErr, err)
		}

		return models.Checkpoint{}, err
	}

	if err := prov.ClearPendingRewind(cs.session, &cs.clone); err != nil {
		log.Errf("failed to clear pending rewind marker for clone %s: %v", cs.clone.ID, err)
	}

	if rollbackErr != nil {
		return models.Checkpoint{}, fmt.Errorf("%w; the clone was restarted on its current data", rollbackErr)
	}

	return cp, nil
}

func (c *Base) setCloneStatus(cloneID string, status models.Status) {
	if err := c.UpdateCloneStatus(cloneID, status); err != nil {
		log.Errf("failed to update clone status: %v", err)
	}
}
