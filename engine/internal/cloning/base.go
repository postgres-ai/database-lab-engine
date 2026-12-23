/*
2019 © Postgres.ai
*/

package cloning

import (
	"context"
	"database/sql"
	stderrors "errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	_ "github.com/lib/pq" // Register Postgres database driver.
	"github.com/pkg/errors"
	"github.com/rs/xid"

	"gitlab.com/postgres-ai/database-lab/v3/internal/provision"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/resources"
	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/engine/postgres/tools/db"
	"gitlab.com/postgres-ai/database-lab/v3/internal/telemetry"
	"gitlab.com/postgres-ai/database-lab/v3/internal/webhooks"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/client/dblabapi/types"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/config/global"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/log"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/util"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/util/goroutine"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/util/pglog"
)

const (
	idleCheckDuration     = 5 * time.Minute
	leaseCheckDuration    = 5 * time.Minute
	defaultWarningMinutes = 24 * 60 // 24 hours

	clonePanicMessage = "The operation failed unexpectedly. See the engine log."
)

// Config contains a cloning configuration.
type Config struct {
	MaxIdleMinutes                 uint   `yaml:"maxIdleMinutes"`
	AccessHost                     string `yaml:"accessHost"`
	ProtectionLeaseDurationMinutes uint   `yaml:"protectionLeaseDurationMinutes"`
	ProtectionMaxDurationMinutes   uint   `yaml:"protectionMaxDurationMinutes"`
	ProtectionExpiryWarningMinutes uint   `yaml:"protectionExpiryWarningMinutes"`
}

// Base provides cloning service.
type Base struct {
	cfgMu       sync.RWMutex
	config      Config
	global      global.Config
	cloneMutex  sync.RWMutex
	clones      map[string]*CloneWrapper
	snapshotBox SnapshotBox
	provision   *provision.Provisioner
	tm          *telemetry.Agent
	observingCh chan string
	webhookCh   chan webhooks.EventTyper
}

// NewBase instances a new Base service.
// The service keeps its own copy of cfg and global, so both must be non-nil.
func NewBase(cfg *Config, global *global.Config, provision *provision.Provisioner, tm *telemetry.Agent,
	observingCh chan string, whCh chan webhooks.EventTyper) *Base {
	return &Base{
		config:      *cfg,
		global:      *global,
		clones:      make(map[string]*CloneWrapper),
		provision:   provision,
		tm:          tm,
		observingCh: observingCh,
		webhookCh:   whCh,
		snapshotBox: SnapshotBox{
			items: make(map[string]*models.Snapshot),
		},
	}
}

// Reload reloads base cloning configuration.
func (c *Base) Reload(cfg Config, global global.Config) {
	c.cfgMu.Lock()
	c.config = cfg
	c.global = global
	c.cfgMu.Unlock()
}

// Config returns a snapshot of the cloning configuration. Reload swaps the whole value, so the
// copy stays consistent after the lock is released.
func (c *Base) Config() Config {
	c.cfgMu.RLock()
	defer c.cfgMu.RUnlock()

	return c.config
}

// GlobalConfig returns a snapshot of the global configuration the service was reloaded with.
func (c *Base) GlobalConfig() global.Config {
	c.cfgMu.RLock()
	defer c.cfgMu.RUnlock()

	return c.global
}

// Run initializes and runs cloning component.
func (c *Base) Run(ctx context.Context) error {
	if err := c.provision.RevisePortPool(); err != nil {
		return fmt.Errorf("failed to revise port pool: %w", err)
	}

	if _, err := c.GetSnapshots(); err != nil {
		log.Err("no available snapshots:", err)
	}

	// A sessions file that exists but cannot be read must stop the startup: an empty clone map
	// would make cleanupInvalidClones destroy every clone dataset of the pool.
	if err := c.RestoreClonesState(); err != nil {
		return fmt.Errorf("failed to load stored sessions: %w", err)
	}

	// Must precede filterRunningClones: an interrupted upgrade has no container, and the filter
	// drops container-less clones straight into dataset destruction.
	c.RecoverInterruptedUpgrades()

	c.restartCloneContainers(ctx)

	c.filterRunningClones(ctx)

	if err := c.cleanupInvalidClones(); err != nil {
		return fmt.Errorf("failed to cleanup invalid clones: %w", err)
	}

	if err := c.provision.RevisePortPool(); err != nil {
		return fmt.Errorf("failed to revise port pool: %w", err)
	}

	goroutine.Loop(ctx, "idle clones check", func() { c.runIdleCheck(ctx) })
	goroutine.Loop(ctx, "protection lease check", func() { c.runProtectionLeaseCheck(ctx) })

	return nil
}

func (c *Base) cleanupInvalidClones() error {
	keepClones := make(map[string]struct{})

	c.cloneMutex.Lock()

	for _, clone := range c.clones {
		keepClones[clone.Clone.ID] = struct{}{}
	}

	c.cloneMutex.Unlock()

	log.Dbg("Cleaning up invalid clone instances.\nKeep clones:", keepClones)

	if err := c.provision.StopAllSessions(keepClones); err != nil {
		return fmt.Errorf("failed to stop invalid sessions: %w", err)
	}

	return nil
}

// GetLatestSnapshot returns the latest snapshot.
func (c *Base) GetLatestSnapshot() (*models.Snapshot, error) {
	snapshot, err := c.getLatestSnapshot()
	if err != nil {
		return nil, fmt.Errorf("failed to find the latest snapshot: %w", err)
	}

	return snapshot, err
}

// CreateClone creates a new clone.
func (c *Base) CreateClone(cloneRequest *types.CloneCreateRequest) (*models.Clone, error) {
	cloneRequest.ID = strings.TrimSpace(cloneRequest.ID)

	if _, ok := c.findWrapper(cloneRequest.ID); ok {
		return nil, models.New(models.ErrCodeBadRequest, fmt.Sprintf("clone with ID %q already exists", cloneRequest.ID))
	}

	if cloneRequest.ID == "" {
		cloneRequest.ID = xid.New().String()
	}

	createdAt := time.Now()

	err := c.fetchSnapshots()
	if err != nil {
		return nil, errors.Wrap(err, "failed to fetch snapshots")
	}

	snapshot, err := c.getLatestSnapshot()
	if err != nil {
		return nil, errors.Wrap(err, "failed to find the latest snapshot")
	}

	if cloneRequest.Snapshot != nil {
		snapshot, err = c.getSnapshotByID(cloneRequest.Snapshot.ID)
		if err != nil {
			return nil, errors.Wrap(err, "failed to find the requested snapshot")
		}
	}

	if cloneRequest.Branch == "" {
		cloneRequest.Branch = snapshot.Branch
	}

	var protectedTill *models.LocalTime
	if cloneRequest.Protected {
		protectedTill = c.calculateProtectionTime(cloneRequest.ProtectionDurationMinutes)
	}

	clone := &models.Clone{
		ID:            cloneRequest.ID,
		Snapshot:      snapshot,
		Branch:        cloneRequest.Branch,
		Protected:     cloneRequest.Protected,
		ProtectedTill: protectedTill,
		CreatedAt:     models.NewLocalTime(createdAt),
		// A fresh clone runs the engine-wide image, so the instance version is its version.
		// Recording it here is what lets the API report a per-clone major at all.
		DBVersion: c.provision.DetectDBVersion(),
		Status: models.Status{
			Code:    models.StatusCreating,
			Message: models.CloneMessageCreating,
		},
		DB: models.Database{
			Username:  cloneRequest.DB.Username,
			DBName:    cloneRequest.DB.DBName,
			OwnerUser: cloneRequest.DB.OwnerUser,
		},
		Revision: cloneRequest.Revision,
	}

	w := NewCloneWrapper(clone, createdAt)
	cloneID := clone.ID

	if !c.setWrapper(clone.ID, w) {
		return nil, models.New(models.ErrCodeBadRequest, fmt.Sprintf("clone with ID %q already exists", clone.ID))
	}

	ephemeralUser := resources.EphemeralUser{
		Name:        cloneRequest.DB.Username,
		Password:    cloneRequest.DB.Password,
		Restricted:  cloneRequest.DB.Restricted,
		AvailableDB: cloneRequest.DB.DBName,
	}

	c.IncrementCloneNumber(clone.Snapshot.ID)

	goroutine.GoOnPanic("clone creation", func() {
		session, err := c.provision.StartSession(clone, ephemeralUser, cloneRequest.ExtraConf)
		if err != nil {
			// TODO(anatoly): Empty room case.
			log.Errf("failed to start session: %v", err)

			if updateErr := c.UpdateCloneStatus(cloneID, models.Status{
				Code:    models.StatusFatal,
				Message: errors.Cause(err).Error(),
			}); updateErr != nil {
				log.Errf("failed to update clone status: %v", updateErr)
			}

			return
		}

		c.fillCloneSession(cloneID, session)
		c.SaveClonesState()

		c.webhookCh <- webhooks.CloneEvent{
			BasicEvent: webhooks.BasicEvent{
				EventType: webhooks.CloneCreatedEvent,
				EntityID:  cloneID,
			},
			Host:          c.Config().AccessHost,
			Port:          session.Port,
			Username:      clone.DB.Username,
			DBName:        clone.DB.DBName,
			OwnerUser:     clone.DB.OwnerUser,
			ContainerName: cloneID,
		}
	}, func() { c.settleAfterPanic(cloneID, models.StatusCreating, models.StatusFatal) })

	return clone, nil
}

func (c *Base) fillCloneSession(cloneID string, session *resources.Session) {
	cfg := c.Config()
	globalCfg := c.GlobalConfig()

	c.cloneMutex.Lock()
	defer c.cloneMutex.Unlock()

	w, ok := c.clones[cloneID]
	if !ok {
		log.Errf("clone %q not found", cloneID)
		return
	}

	w.Session = session
	w.TimeStartedAt = time.Now()

	clone := w.Clone
	clone.Status = models.Status{
		Code:    models.StatusOK,
		Message: models.CloneMessageOK,
	}

	if dbName := clone.DB.DBName; dbName == "" {
		clone.DB.DBName = globalCfg.Database.Name()
	}

	clone.DB.Port = strconv.FormatUint(uint64(session.Port), 10)
	clone.DB.Host = cfg.AccessHost
	clone.DB.ConnStr = cloneConnStr(clone.DB)

	clone.Metadata = models.CloneMetadata{
		CloningTime:                    w.TimeStartedAt.Sub(w.TimeCreatedAt).Seconds(),
		MaxIdleMinutes:                 cfg.MaxIdleMinutes,
		ProtectionLeaseDurationMinutes: cfg.ProtectionLeaseDurationMinutes,
		ProtectionMaxDurationMinutes:   cfg.ProtectionMaxDurationMinutes,
	}
}

// ConnectToClone returns a new pgx connection to the PostgreSQL instance running in the clone identified by cloneID.
func (c *Base) ConnectToClone(ctx context.Context, cloneID string) (*pgx.Conn, error) {
	w, ok := c.findWrapper(cloneID)
	if !ok {
		return nil, errors.New("not found")
	}

	connStr := connectionString(
		w.Session.SocketHost, strconv.FormatUint(uint64(w.Session.Port), 10), w.Session.User, w.Clone.DB.DBName)

	db, err := pgx.Connect(ctx, connStr)
	if err != nil {
		return nil, err
	}

	return db, nil
}

// cloneConnStr builds the connection string reported to the clone's users.
func cloneConnStr(cloneDB models.Database) string {
	return fmt.Sprintf("host=%s port=%s user=%s dbname=%s",
		db.QuoteLibpqValue(cloneDB.Host), cloneDB.Port, db.QuoteLibpqValue(cloneDB.Username), db.QuoteLibpqValue(cloneDB.DBName))
}

func connectionString(host, port, username, dbname string) string {
	return fmt.Sprintf("host='%s' port=%s user='%s' database='%s'",
		db.EscapeLibpqValue(host), port,
		db.EscapeLibpqValue(username),
		db.EscapeLibpqValue(dbname))
}

// DestroyClone destroys clone.
func (c *Base) DestroyClone(cloneID string) error {
	w, ok := c.findWrapper(cloneID)
	if !ok {
		return models.New(models.ErrCodeNotFound, "clone not found")
	}

	return c.startDestroy(cloneID, w, c.destroyPreChecks)
}

// startDestroy destroys a clone in the background once claim has moved it to DELETING.
func (c *Base) startDestroy(cloneID string, w *CloneWrapper, claim func(string, *CloneWrapper) error) error {
	if err := claim(cloneID, w); err != nil {
		if stderrors.Is(err, errNoSession) {
			c.SaveClonesState()

			return nil
		}

		return err
	}

	goroutine.GoOnPanic("clone destruction", func() {
		if err := c.destroyClone(cloneID, w); err != nil {
			log.Err(err)
		}
	}, func() {
		c.settleAfterPanic(cloneID, models.StatusDeleting, models.StatusFatal)
	})

	return nil
}

var errNoSession = errors.New("no clone session")

func (c *Base) destroyPreChecks(cloneID string, w *CloneWrapper) error {
	c.cloneMutex.Lock()
	defer c.cloneMutex.Unlock()

	return c.destroyPreChecksLocked(cloneID, w)
}

// sweepPreChecks claims a clone for the idle sweeper. A user may delete a protected FATAL clone on
// purpose, the sweeper may not, and the protection can appear after the idleness check. A clone
// pending cleanup is already being deleted, so its protection no longer counts.
func (c *Base) sweepPreChecks(cloneID string, w *CloneWrapper) error {
	c.cloneMutex.Lock()
	defer c.cloneMutex.Unlock()

	if w.Clone.IsProtected() && !w.CleanupPending {
		return models.New(models.ErrCodeBadRequest, "clone is protected")
	}

	return c.destroyPreChecksLocked(cloneID, w)
}

// destroyPreChecksLocked assumes cloneMutex is held.
func (c *Base) destroyPreChecksLocked(cloneID string, w *CloneWrapper) error {
	if c.clones[cloneID] != w {
		return models.New(models.ErrCodeNotFound, "clone not found")
	}

	if w.Clone.IsProtected() && w.Clone.Status.Code != models.StatusFatal {
		return models.New(models.ErrCodeBadRequest, "clone is protected")
	}

	if w.snapshotsInProgress > 0 {
		return models.New(models.ErrCodeBadRequest, "cannot delete clone while a snapshot is being created")
	}

	switch w.Clone.Status.Code {
	case models.StatusUpgrading:
		return models.New(models.ErrCodeBadRequest, "clone is being upgraded")
	case models.StatusDeleting, models.StatusCreating, models.StatusResetting, models.StatusExporting:
		return models.New(models.ErrCodeBadRequest, fmt.Sprintf("cannot delete clone in status %s", w.Clone.Status.Code))
	}

	if w.Session == nil {
		delete(c.clones, cloneID)

		if w.Clone.Snapshot != nil {
			c.decrementCloneNumber(w.Clone.Snapshot.ID)
		}

		return errNoSession
	}

	if w.Clone.Snapshot == nil {
		return models.New(models.ErrCodeBadRequest, "clone has no origin snapshot")
	}

	if c.hasDependentSnapshots(w) {
		log.Warn("clone has dependent snapshots", cloneID)
	}

	w.wasFatal = w.Clone.Status.Code == models.StatusFatal
	w.Clone.Status = models.Status{Code: models.StatusDeleting, Message: models.CloneMessageDeleting}

	return nil
}

// DestroyCloneSync waits for clone deletion before the caller removes its origin snapshot.
func (c *Base) DestroyCloneSync(cloneID string) error {
	w, ok := c.findWrapper(cloneID)
	if !ok {
		return models.New(models.ErrCodeNotFound, "clone not found")
	}

	if err := c.destroyPreChecks(cloneID, w); err != nil {
		if stderrors.Is(err, errNoSession) {
			c.SaveClonesState()

			return nil
		}

		return err
	}

	return c.destroyClone(cloneID, w)
}

func (c *Base) destroyClone(cloneID string, w *CloneWrapper) error {
	c.cloneMutex.RLock()
	clone, pending, wasFatal := *w.Clone, w.CleanupPending, w.wasFatal
	c.cloneMutex.RUnlock()

	if !pending {
		if err := c.provision.StopSession(w.Session, &clone); err != nil {
			// a clone that was up may still be running, but a FATAL one has to stay FATAL:
			// the idle sweeper retries only that.
			code := models.StatusWarning
			if wasFatal {
				code = models.StatusFatal
			}

			return c.failDestroy(cloneID, code, fmt.Errorf("failed to stop clone %q: %w", cloneID, err))
		}

		c.cloneMutex.Lock()
		w.markCleanupPending()
		c.cloneMutex.Unlock()
		c.SaveClonesState()

		c.observingCh <- cloneID
		c.webhookCh <- webhooks.CloneEvent{
			BasicEvent: webhooks.BasicEvent{EventType: webhooks.CloneStopEvent, EntityID: cloneID},
			Port:       w.Session.Port,
		}
	}

	if err := c.provision.CleanupCloneDataset(&clone, clone.Snapshot.Pool); err != nil {
		return c.failDestroy(cloneID, models.StatusFatal, fmt.Errorf("failed to clean up dataset for clone %q: %w", cloneID, err))
	}

	c.deleteClone(cloneID)
	c.decrementCloneNumber(clone.Snapshot.ID)
	c.SaveClonesState()

	c.webhookCh <- webhooks.CloneEvent{
		BasicEvent: webhooks.BasicEvent{
			EventType: webhooks.CloneDeleteEvent,
			EntityID:  cloneID,
		},
		Host:          c.Config().AccessHost,
		Port:          w.Session.Port,
		Username:      w.Clone.DB.Username,
		DBName:        w.Clone.DB.DBName,
		ContainerName: cloneID,
	}

	return nil
}

func (c *Base) failDestroy(cloneID string, code models.StatusCode, err error) error {
	if updateErr := c.UpdateCloneStatus(cloneID, models.Status{Code: code, Message: err.Error()}); updateErr != nil {
		log.Errf("failed to update clone status: %v", updateErr)
	}

	c.SaveClonesState()

	return err
}

// GetClone returns clone by ID.
func (c *Base) GetClone(id string) (*models.Clone, error) {
	c.cloneMutex.RLock()

	w, ok := c.clones[id]
	if !ok {
		c.cloneMutex.RUnlock()
		return nil, errors.New("clone not found")
	}

	clone, session, pending := *w.Clone, w.Session, w.CleanupPending
	c.cloneMutex.RUnlock()

	if session == nil || pending {
		return &clone, nil
	}

	state, err := c.provision.GetSessionState(session, clone.Branch, id)
	if err != nil {
		log.Err(fmt.Errorf("failed to get session state: %w", err))
		return &clone, nil
	}

	clone.Metadata.CloneDiffSize = state.CloneDiffSize
	clone.Metadata.LogicalSize = state.LogicalReferenced

	return &clone, nil
}

// UpdateClone updates clone.
func (c *Base) UpdateClone(id string, patch types.CloneUpdateRequest) (*models.Clone, error) {
	c.cloneMutex.Lock()

	w, ok := c.clones[id]
	if !ok {
		c.cloneMutex.Unlock()
		return nil, models.New(models.ErrCodeNotFound, "clone not found")
	}

	if w.deleting() {
		c.cloneMutex.Unlock()
		return nil, models.New(models.ErrCodeBadRequest, "clone is being deleted")
	}

	var till *models.LocalTime
	if patch.Protected {
		till = c.calculateProtectionTime(patch.ProtectionDurationMinutes)
	}

	w.Clone.Protected = patch.Protected
	w.Clone.ProtectedTill = till
	w.Clone.ProtectionWarningSent = false

	clone := *w.Clone
	if clone.Snapshot != nil {
		c.snapshotBox.snapshotMutex.RLock()
		snapshot := *clone.Snapshot
		c.snapshotBox.snapshotMutex.RUnlock()

		clone.Snapshot = &snapshot
	}
	c.cloneMutex.Unlock()

	c.SaveClonesState()

	return &clone, nil
}

// calculateProtectionTime calculates the protection expiry time based on the requested
// duration, using the clone protection lease as the default and the configured maximum as
// the cap. The shared logic lives in models.CalculateProtectionTime.
func (c *Base) calculateProtectionTime(durationMinutes *uint) *models.LocalTime {
	cfg := c.Config()

	return models.CalculateProtectionTime(durationMinutes, cfg.ProtectionLeaseDurationMinutes, cfg.ProtectionMaxDurationMinutes)
}

// UpdateCloneStatus updates the clone status.
func (c *Base) UpdateCloneStatus(cloneID string, status models.Status) error {
	c.cloneMutex.Lock()
	defer c.cloneMutex.Unlock()

	w, ok := c.clones[cloneID]
	if !ok {
		return models.New(models.ErrCodeNotFound, fmt.Sprintf("clone %q not found", cloneID))
	}

	// an observation export can race with deletion, including its deferred status update.
	if w.deleting() && (status.Code == models.StatusExporting || status.Code == models.StatusOK) {
		return models.New(models.ErrCodeBadRequest, "clone is being deleted")
	}

	if status.Code == models.StatusExporting && w.Clone.Status.Code != models.StatusOK && w.Clone.Status.Code != models.StatusWarning {
		return models.New(models.ErrCodeBadRequest, fmt.Sprintf("cannot export clone in status %s", w.Clone.Status.Code))
	}

	w.Clone.Status = status

	return nil
}

// settleAfterPanic moves a clone out of the transient status of a background operation that
// panicked, because nothing else would. The status is replaced only if it is still the transient
// one: past that point the operation has finished, and a clone that is up must not be marked FATAL.
func (c *Base) settleAfterPanic(cloneID string, transient, settled models.StatusCode) {
	c.cloneMutex.Lock()

	w, ok := c.clones[cloneID]

	replaced := ok && w.Clone.Status.Code == transient
	if replaced {
		w.Clone.Status = models.Status{Code: settled, Message: clonePanicMessage}
	}

	c.cloneMutex.Unlock()

	if replaced {
		c.SaveClonesState()
	}
}

// UpdateCloneSnapshot updates clone snapshot.
func (c *Base) UpdateCloneSnapshot(cloneID string, snapshot *models.Snapshot) error {
	c.cloneMutex.Lock()
	defer c.cloneMutex.Unlock()

	w, ok := c.clones[cloneID]
	if !ok {
		return errors.Errorf("clone %q not found", cloneID)
	}

	w.Clone.Snapshot = snapshot

	return nil
}

func (c *Base) markResetting(cloneID string, w *CloneWrapper) error {
	c.cloneMutex.Lock()
	defer c.cloneMutex.Unlock()

	if c.clones[cloneID] != w || w.Session == nil || w.Clone == nil {
		return models.New(models.ErrCodeBadRequest, "clone is not started yet")
	}

	if w.deleting() {
		return models.New(models.ErrCodeBadRequest, "clone is being deleted")
	}

	switch w.Clone.Status.Code {
	case models.StatusUpgrading:
		return models.New(models.ErrCodeBadRequest, "clone is being upgraded")
	case models.StatusResetting:
		return models.New(models.ErrCodeBadRequest, "clone is being reset")
	case models.StatusExporting:
		return models.New(models.ErrCodeBadRequest, "clone is being exported")
	}

	w.wasFatal = w.Clone.Status.Code == models.StatusFatal
	w.Clone.Status = models.Status{Code: models.StatusResetting, Message: models.CloneMessageResetting}

	return nil
}

// ResetClone resets clone to chosen snapshot.
func (c *Base) ResetClone(cloneID string, resetOptions types.ResetCloneRequest) error {
	w, ok := c.findWrapper(cloneID)
	if !ok {
		return models.New(models.ErrCodeNotFound, "the clone not found")
	}

	var snapshotID string

	if resetOptions.SnapshotID != "" {
		snapshot, err := c.getSnapshotByID(resetOptions.SnapshotID)
		if err != nil {
			return errors.Wrap(err, "failed to get snapshot ID")
		}

		snapshotID = snapshot.ID
	}

	if err := c.markResetting(cloneID, w); err != nil {
		return err
	}

	if snapshotID == "" && !resetOptions.Latest {
		snapshotID = w.Clone.Snapshot.ID
	}

	revisionBumped := false

	if c.hasDependentSnapshots(w) {
		log.Warn("clone has dependent snapshots", cloneID)
		c.cloneMutex.Lock()
		w.Clone.Revision++
		revisionBumped = true
		c.cloneMutex.Unlock()
	}

	goroutine.GoOnPanic("clone reset", func() {
		var originalSnapshotID string

		if w.Clone.Snapshot != nil {
			originalSnapshotID = w.Clone.Snapshot.ID
		}

		snapshot, err := c.provision.ResetSession(w.Session, w.Clone, snapshotID)
		if err != nil {
			log.Errf("failed to reset clone: %v", err)

			// the clone keeps running on the old revision, and the bumped one has no dataset:
			// leaving it in place breaks the idleness check and the retry leaks the old dataset.
			c.cloneMutex.Lock()
			wasFatal := w.wasFatal

			if revisionBumped && provision.IsCloneIntact(err) {
				w.Clone.Revision--
			}
			c.cloneMutex.Unlock()

			if updateErr := c.UpdateCloneStatus(cloneID, resetFailureStatus(err, wasFatal)); updateErr != nil {
				log.Errf("failed to update clone status: %v", updateErr)
			}

			return
		}

		// Reset re-provisions from the snapshot on the engine default image, which is exactly
		// what undoes a major upgrade, so the per-clone override goes with it and the version
		// is the instance one again, as on a fresh clone.
		dbVersion := c.provision.DetectDBVersion()

		c.cloneMutex.Lock()
		w.Clone.Snapshot = snapshot
		w.Clone.DockerImage = ""
		w.Clone.DBVersion = dbVersion
		c.cloneMutex.Unlock()
		c.decrementCloneNumber(originalSnapshotID)
		c.IncrementCloneNumber(snapshot.ID)

		if err := c.UpdateCloneStatus(cloneID, models.Status{
			Code:    models.StatusOK,
			Message: models.CloneMessageOK,
		}); err != nil {
			log.Errf("failed to update clone status: %v", err)
		}

		c.SaveClonesState()

		c.webhookCh <- webhooks.CloneEvent{
			BasicEvent: webhooks.BasicEvent{
				EventType: webhooks.CloneResetEvent,
				EntityID:  cloneID,
			},
			Host:          c.Config().AccessHost,
			Port:          w.Session.Port,
			Username:      w.Clone.DB.Username,
			DBName:        w.Clone.DB.DBName,
			ContainerName: cloneID,
		}

		c.tm.SendEvent(context.Background(), telemetry.CloneResetEvent, telemetry.CloneCreated{
			ID:          util.HashID(w.Clone.ID),
			CloningTime: w.Clone.Metadata.CloningTime,
			DSADiff:     util.GetDataFreshness(snapshot.DataStateAt.Time),
		})
	}, func() {
		// a panic says nothing about the clone, which may still be running, and FATAL would cost
		// a running clone its dataset on the next restart.
		c.settleAfterPanic(cloneID, models.StatusResetting, models.StatusWarning)
	})

	return nil
}

// resetFailureStatus picks the status of a clone whose reset failed. A failure before the
// teardown left the clone untouched and running, and a running clone must not be marked FATAL:
// the startup cleanup destroys what FATAL clones point at, and so does the idle sweeper. Once
// the teardown has begun the engine can no longer vouch for the clone, so a failure from that
// point is fatal even when a container refuses to stop. A clone that was FATAL before the reset
// is still dead after an early failure, and only FATAL lets the idle sweeper remove it.
func resetFailureStatus(resetErr error, wasFatal bool) models.Status {
	if provision.IsCloneIntact(resetErr) && !wasFatal {
		return models.Status{
			Code:    models.StatusWarning,
			Message: joinNonEmpty(models.CloneMessageResetWarning, "Cause: "+errors.Cause(resetErr).Error()),
		}
	}

	return models.Status{Code: models.StatusFatal, Message: errors.Cause(resetErr).Error()}
}

// GetCloningState returns the current state of instance.
func (c *Base) GetCloningState() models.Cloning {
	clones := c.GetClones()
	cfg := c.Config()
	cloning := models.Cloning{
		ExpectedCloningTime:            c.getExpectedCloningTime(),
		Clones:                         clones,
		NumClones:                      uint64(len(clones)),
		ProtectionLeaseDurationMinutes: cfg.ProtectionLeaseDurationMinutes,
		ProtectionMaxDurationMinutes:   cfg.ProtectionMaxDurationMinutes,
	}

	return cloning
}

// GetSnapshots returns all available snapshots.
func (c *Base) GetSnapshots() ([]models.Snapshot, error) {
	// TODO(anatoly): Update snapshots dynamically.
	if err := c.fetchSnapshots(); err != nil {
		return nil, errors.Wrap(err, "failed to fetch snapshots")
	}

	return c.getSnapshotList(), nil
}

// GetSnapshotByID returns snapshot by ID.
func (c *Base) GetSnapshotByID(snapshotID string) (*models.Snapshot, error) {
	return c.getSnapshotByID(snapshotID)
}

// ReloadSnapshots reloads snapshot list and refreshes cached protection state.
func (c *Base) ReloadSnapshots() error {
	c.refreshProtection()

	return c.fetchSnapshots()
}

// WithBranchDeletionLock runs a branch-destroy closure atomically with respect to clone
// creation. It holds cloneMutex while checking that none of the given snapshots has a
// registered clone and then invoking destroy. CreateClone registers a clone in the clones
// map (under cloneMutex) before it provisions the dataset, so a concurrent creation is
// either already registered here (the destroy is refused) or blocked on cloneMutex until
// the destroy completes (its later zfs clone cannot land in a dataset being removed). The
// map is checked rather than the snapshot clone counter because the counter is bumped under
// a different lock at a slightly later point than registration.
func (c *Base) WithBranchDeletionLock(snapshotIDs []string, destroy func() error) error {
	c.cloneMutex.Lock()
	defer c.cloneMutex.Unlock()

	if snapshotID := c.cloneDependentSnapshotLocked(snapshotIDs); snapshotID != "" {
		return fmt.Errorf("snapshot %s has a dependent clone", snapshotID)
	}

	return destroy()
}

// cloneDependentSnapshotLocked returns the first of the given snapshots that has a
// registered clone, or an empty string if none do. It assumes cloneMutex is held.
func (c *Base) cloneDependentSnapshotLocked(snapshotIDs []string) string {
	wanted := make(map[string]struct{}, len(snapshotIDs))
	for _, id := range snapshotIDs {
		wanted[id] = struct{}{}
	}

	for _, w := range c.clones {
		if w == nil || w.Clone.Snapshot == nil {
			continue
		}

		if _, ok := wanted[w.Clone.Snapshot.ID]; ok {
			return w.Clone.Snapshot.ID
		}
	}

	return ""
}

// ClonedSnapshots returns the set of snapshot IDs that currently back at least one registered
// clone. The auto-deletion sweeper consults it to decide whether a branch still has a live clone
// dependent, using the same registry that WithBranchDeletionLock checks before a destroy so the
// deletion clock and the destroy guard cannot disagree. A branch's own residual committed-snapshot
// datasets (<pool>/branch/<name>/<clone>/r<n>), left behind by DestroyClone and destroyed
// recursively together with the branch, are not registered clones and so are absent from the set.
func (c *Base) ClonedSnapshots() map[string]struct{} {
	c.cloneMutex.RLock()
	defer c.cloneMutex.RUnlock()

	ids := make(map[string]struct{}, len(c.clones))

	for _, w := range c.clones {
		if w == nil || w.Clone == nil || w.Clone.Snapshot == nil {
			continue
		}

		ids[w.Clone.Snapshot.ID] = struct{}{}
	}

	return ids
}

// GetClones returns the list of clones descend ordered by creation time.
func (c *Base) GetClones() []*models.Clone {
	clones := make([]*models.Clone, 0, c.lenClones())

	c.cloneMutex.RLock()
	requestsByPool := make(map[string][]resources.SessionStateRequest)

	for _, w := range c.clones {
		clone := *w.Clone
		if clone.Snapshot != nil {
			snapshot, err := c.getSnapshotByID(clone.Snapshot.ID)
			if err != nil {
				log.Err("snapshot not found: ", clone.Snapshot.ID)
			}

			if snapshot != nil {
				clone.Snapshot = snapshot
			}
		}

		if w.Session != nil && !w.CleanupPending {
			pool := w.Session.Pool
			requestsByPool[pool] = append(requestsByPool[pool], resources.SessionStateRequest{
				CloneID: clone.ID,
				Branch:  clone.Branch,
			})
		}

		clones = append(clones, &clone)
	}
	c.cloneMutex.RUnlock()

	sessionStates, err := c.provision.GetBatchSessionState(requestsByPool)
	if err != nil {
		log.Err("failed to get batch session states: ", err)
	}

	for _, clone := range clones {
		if state, ok := sessionStates[clone.ID]; ok {
			clone.Metadata.CloneDiffSize = state.CloneDiffSize
			clone.Metadata.LogicalSize = state.LogicalReferenced
		}
	}

	sort.Slice(clones, func(i, j int) bool {
		return clones[i].CreatedAt.After(clones[j].CreatedAt.Time)
	})

	return clones
}

// findWrapper retrieves a clone findWrapper by id.
func (c *Base) findWrapper(id string) (*CloneWrapper, bool) {
	c.cloneMutex.RLock()
	w, ok := c.clones[id]
	c.cloneMutex.RUnlock()

	return w, ok
}

// setWrapper reserves the id until deletion finishes, even for concurrent create requests.
func (c *Base) setWrapper(id string, wrapper *CloneWrapper) bool {
	c.cloneMutex.Lock()
	defer c.cloneMutex.Unlock()

	if _, exists := c.clones[id]; exists {
		return false
	}

	c.clones[id] = wrapper

	return true
}

// deleteClone removes the clone by ID.
func (c *Base) deleteClone(cloneID string) {
	c.cloneMutex.Lock()
	delete(c.clones, cloneID)
	c.cloneMutex.Unlock()
}

func (c *Base) resetClones() {
	c.cloneMutex.Lock()
	c.clones = make(map[string]*CloneWrapper)
	c.cloneMutex.Unlock()
}

// lenClones returns the number of clones.
func (c *Base) lenClones() int {
	c.cloneMutex.RLock()
	lenClones := len(c.clones)
	c.cloneMutex.RUnlock()

	return lenClones
}

func (c *Base) getExpectedCloningTime() float64 {
	lenClones := c.lenClones()

	if lenClones == 0 {
		return 0
	}

	sum := 0.0

	c.cloneMutex.RLock()
	for _, cloneWrapper := range c.clones {
		sum += cloneWrapper.Clone.Metadata.CloningTime
	}
	c.cloneMutex.RUnlock()

	return sum / float64(lenClones)
}

func (c *Base) runIdleCheck(ctx context.Context) {
	ticker := time.NewTicker(idleCheckDuration)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			c.destroyIdleClones(ctx)
		case <-ctx.Done():
			return
		}
	}
}

func (c *Base) cloneWrappers() []*CloneWrapper {
	c.cloneMutex.RLock()
	defer c.cloneMutex.RUnlock()

	clones := make([]*CloneWrapper, 0, len(c.clones))
	for _, w := range c.clones {
		clones = append(clones, w)
	}

	return clones
}

func (c *Base) destroyIdleClones(ctx context.Context) {
	for _, w := range c.cloneWrappers() {
		if ctx.Err() != nil {
			return
		}

		remove, err := c.shouldDestroy(w)
		if err != nil {
			log.Errf("failed to check idleness of clone %s: %v", w.Clone.ID, err)
			continue
		}

		if !remove {
			continue
		}

		if err := c.startDestroy(w.Clone.ID, w, c.sweepPreChecks); err != nil {
			log.Errf("failed to destroy clone %s: %v", w.Clone.ID, err)
		}
	}
}

// retry only the stopped sessions whose previous cleanup failed. a pending clone has
// no postgres process to check for activity, even when idle deletion is enabled.
func (c *Base) shouldDestroy(w *CloneWrapper) (bool, error) {
	c.cloneMutex.RLock()
	wrapper, clone := *w, *w.Clone
	c.cloneMutex.RUnlock()

	if wrapper.CleanupPending {
		return clone.Status.Code == models.StatusFatal, nil
	}

	if clone.Status.Code == models.StatusDeleting || clone.Status.Code == models.StatusResetting {
		return false, nil
	}

	wrapper.Clone = &clone

	return c.isIdleClone(&wrapper)
}

// isIdleClone checks if clone is idle.
func (c *Base) isIdleClone(wrapper *CloneWrapper) (bool, error) {
	currentTime := time.Now()

	idleDuration := time.Duration(c.Config().MaxIdleMinutes) * time.Minute
	if idleDuration == 0 {
		return false, nil
	}

	minimumTime := currentTime.Add(-idleDuration)

	if wrapper.Clone.IsProtected() || wrapper.Clone.Status.Code == models.StatusExporting ||
		wrapper.Clone.Status.Code == models.StatusUpgrading || wrapper.TimeStartedAt.After(minimumTime) ||
		c.hasDependentSnapshots(wrapper) {
		return false, nil
	}

	// a FATAL clone is beyond recovery, so no activity can save it; a session it still holds only
	// pins a port of the pool. The age limit above counts from the clone start, not from the
	// failure: a clone that turns FATAL when already past the limit is removed at the next sweep.
	if wrapper.Clone.Status.Code == models.StatusFatal {
		return true, nil
	}

	session := wrapper.Session

	if session == nil {
		return false, errors.New("failed to get clone session")
	}

	if _, err := c.provision.LastSessionActivity(session, wrapper.Clone.Branch, wrapper.Clone.ID, wrapper.Clone.Revision,
		minimumTime); err != nil {
		if err == pglog.ErrNotFound {
			log.Dbg(fmt.Sprintf("Not found recent activity for session: %q. Clone name: %q",
				session.ID, wrapper.Clone.ID))

			return hasNotQueryActivity(session)
		}

		return false, errors.Wrap(err, "failed to get the last session activity")
	}

	return false, nil
}

const pgDriverName = "postgres"

// hasNotQueryActivity opens connection and checks if there is no any query running by a user.
func hasNotQueryActivity(session *resources.Session) (bool, error) {
	log.Dbg(fmt.Sprintf("Check an active query for: %q.", session.ID))

	db, err := sql.Open(pgDriverName, getSocketConnStr(session))

	if err != nil {
		return false, errors.Wrap(err, "cannot connect to database")
	}

	defer func() {
		if err := db.Close(); err != nil {
			log.Err("cannot close database connection")
		}
	}()

	return checkActiveQueryNotExists(db)
}

func getSocketConnStr(session *resources.Session) string {
	return fmt.Sprintf("host='%s' user='%s' port=%d dbname=postgres",
		db.EscapeLibpqValue(session.SocketHost), db.EscapeLibpqValue(session.User), session.Port)
}

// checkActiveQueryNotExists runs query to check a user activity.
func checkActiveQueryNotExists(db *sql.DB) (bool, error) {
	var isRunningQueryNotExists bool

	query := `select not exists (
		select * from pg_stat_activity
		where state <> 'idle' and query not like 'autovacuum: %' and pid <> pg_backend_pid()
	)`
	err := db.QueryRow(query).Scan(&isRunningQueryNotExists)

	return isRunningQueryNotExists, err
}

func (c *Base) runProtectionLeaseCheck(ctx context.Context) {
	cfg := c.Config()
	if cfg.ProtectionLeaseDurationMinutes == 0 && cfg.ProtectionMaxDurationMinutes == 0 {
		return
	}

	leaseTimer := time.NewTimer(leaseCheckDuration)

	for {
		select {
		case <-leaseTimer.C:
			c.checkProtectionLeases(ctx)
			leaseTimer.Reset(leaseCheckDuration)

		case <-ctx.Done():
			leaseTimer.Stop()
			return
		}
	}
}

func (c *Base) checkProtectionLeases(ctx context.Context) {
	warningMinutes := c.Config().ProtectionExpiryWarningMinutes
	if warningMinutes == 0 {
		warningMinutes = defaultWarningMinutes
	}

	warningDuration := time.Duration(warningMinutes) * time.Minute

	for _, wrapper := range c.cloneWrappers() {
		select {
		case <-ctx.Done():
			return
		default:
			c.processProtectionLease(wrapper, warningDuration)
		}
	}
}

func (c *Base) processProtectionLease(wrapper *CloneWrapper, warningDuration time.Duration) {
	// check and update the same lease so a concurrent renewal cannot be cleared.
	c.cloneMutex.Lock()

	clone := wrapper.Clone
	if c.clones[clone.ID] != wrapper || wrapper.deleting() || !clone.Protected || clone.ProtectedTill == nil {
		c.cloneMutex.Unlock()
		return
	}

	expiresIn := clone.ProtectionExpiresIn()
	event := webhooks.CloneProtectionEvent{
		BasicEvent:    webhooks.BasicEvent{EntityID: clone.ID},
		Username:      clone.DB.Username,
		DBName:        clone.DB.DBName,
		ContainerName: clone.ID,
	}

	switch {
	case expiresIn == 0:
		clone.Protected = false
		clone.ProtectedTill = nil
		event.EventType = webhooks.CloneProtectionExpiredEvent
	case expiresIn <= warningDuration && wrapper.Session != nil && !clone.ProtectionWarningSent:
		clone.ProtectionWarningSent = true
		event.EventType = webhooks.CloneProtectionExpiringEvent
		event.ProtectedTill = clone.ProtectedTill.Format(time.RFC3339)
		event.ExpiresInHours = max(1, int(expiresIn.Hours()))
	default:
		c.cloneMutex.Unlock()
		return
	}

	session := wrapper.Session
	if session != nil {
		event.Port = session.Port
	}
	c.cloneMutex.Unlock()

	c.SaveClonesState()

	if expiresIn == 0 {
		log.Msg(fmt.Sprintf("protection lease expired for clone %q", event.EntityID))
	}

	if session != nil {
		event.Host = c.Config().AccessHost
		c.webhookCh <- event
	}
}
