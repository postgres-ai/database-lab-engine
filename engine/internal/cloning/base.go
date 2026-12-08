/*
2019 © Postgres.ai
*/

package cloning

import (
	"context"
	"database/sql"
	stderrors "errors"
	"fmt"
	"slices"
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

	// pendingRestartTimeout bounds one delivery of a restart reported before a callback was
	// registered. Deliveries run while the server is being built, where nothing else cancels them.
	pendingRestartTimeout = time.Minute

	clonePanicMessage = "The operation failed unexpectedly. See the engine log."

	cloneMessageRestartIncomplete = "The clone was restarted, but its post-restart setup failed."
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
	cfgMu            sync.RWMutex
	config           Config
	global           global.Config
	cloneMutex       sync.RWMutex
	clones           map[string]*CloneWrapper
	onCloneDestroyed func(cloneID string)
	onCloneRestarted CloneRestartedFunc
	pendingRestarts  []string
	snapshotBox      SnapshotBox
	provision        *provision.Provisioner
	tm               *telemetry.Agent
	observingCh      chan string
	webhookCh        chan webhooks.EventTyper

	checkpointProv  checkpointProvisioner
	checkpointLocks sync.Map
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

	// Must precede filterRunningClones: an interrupted upgrade or rewind has no container, and the
	// filter drops container-less clones straight into dataset destruction.
	c.RecoverInterruptedUpgrades()
	c.RecoverInterruptedRewinds(ctx)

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

	c.setWrapper(clone.ID, w)

	ephemeralUser := resources.EphemeralUser{
		Name:        cloneRequest.DB.Username,
		Password:    cloneRequest.DB.Password,
		Restricted:  cloneRequest.DB.Restricted,
		AvailableDB: cloneRequest.DB.DBName,
	}

	c.IncrementCloneNumber(clone.Snapshot.ID)

	// Return a snapshot copy so callers marshaling the HTTP 201 response do not race with
	// the background provisioning goroutine updating clone.Status and clone.DB.
	sessionClone := *clone
	responseClone := *clone

	goroutine.GoOnPanic("clone creation", func() {
		session, err := c.provision.StartSession(&sessionClone, ephemeralUser, cloneRequest.ExtraConf)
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
			Username:      sessionClone.DB.Username,
			DBName:        sessionClone.DB.DBName,
			OwnerUser:     sessionClone.DB.OwnerUser,
			ContainerName: cloneID,
		}
	}, func() { c.settleAfterPanic(cloneID, models.StatusCreating, models.StatusFatal) })

	return &responseClone, nil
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

	if w.Session == nil {
		return nil, models.New(models.ErrCodeBadRequest, fmt.Sprintf("clone %q is not running", cloneID))
	}

	connStr := connectionString(
		w.Session.SocketHost, strconv.FormatUint(uint64(w.Session.Port), 10), w.Session.User, w.Clone.DB.DBName)

	db, err := pgx.Connect(ctx, connStr)
	if err != nil {
		return nil, err
	}

	return db, nil
}

// CloneUserIsSuperuser reports whether the user a clone was created for is a superuser in that
// clone. The answer comes from the clone's own catalog, so it also holds for clones restored from
// an earlier engine's state. A user that no longer exists is reported as not a superuser.
func (c *Base) CloneUserIsSuperuser(ctx context.Context, cloneID string) (bool, error) {
	clone, err := c.GetClone(cloneID)
	if err != nil {
		return false, err
	}

	conn, err := c.ConnectToClone(ctx, cloneID)
	if err != nil {
		return false, fmt.Errorf("failed to connect to clone %q: %w", cloneID, err)
	}

	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()

	isSuperuser := false

	err = conn.QueryRow(ctx, cloneUserSuperuserQuery, clone.DB.Username).Scan(&isSuperuser)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}

	if err != nil {
		return false, fmt.Errorf("failed to read the role of clone %q user: %w", cloneID, err)
	}

	return isSuperuser, nil
}

// cloneConnStr builds the connection string reported to the clone's users.
func cloneConnStr(cloneDB models.Database) string {
	return fmt.Sprintf("host=%s port=%s user=%s dbname=%s",
		db.QuoteLibpqValue(cloneDB.Host), cloneDB.Port, db.QuoteLibpqValue(cloneDB.Username), db.QuoteLibpqValue(cloneDB.DBName))
}

const cloneUserSuperuserQuery = "select rolsuper from pg_catalog.pg_roles where rolname = $1"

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

	if err := c.destroyPreChecks(cloneID, w); err != nil {
		if stderrors.Is(err, errNoSession) || stderrors.Is(err, errCloneDeleting) {
			return nil
		}

		return err
	}

	goroutine.GoOnPanic("clone destruction", func() { c.destroyClone(cloneID, w) }, func() {
		c.settleAfterPanic(cloneID, models.StatusDeleting, models.StatusFatal)
		c.abandonDestroy(cloneID)
	})

	return nil
}

var errNoSession = errors.New("no clone session")

// errCloneDeleting refuses a second destruction of a clone whose destruction runs: the second run would
// free its port and decrement the snapshot's clone count again. DestroyClone treats it as done, since the
// running destruction removes the clone; DestroyCloneSync returns it, since it cannot wait.
var errCloneDeleting = models.New(models.ErrCodeBadRequest, "clone is being deleted")

func (c *Base) destroyPreChecks(cloneID string, w *CloneWrapper) error {
	c.cloneMutex.RLock()
	protected := w.Clone.IsProtected()
	status := w.Clone.Status
	c.cloneMutex.RUnlock()

	if protected && status.Code != models.StatusFatal {
		return models.New(models.ErrCodeBadRequest, "clone is protected")
	}

	// A destroy in the middle of pg_upgrade would pull the dataset out from under the running
	// upgrade container.
	if status.Code == models.StatusUpgrading {
		return models.New(models.ErrCodeBadRequest, "clone is being upgraded")
	}

	// A destroy in the middle of a rewind would race with zfs rollback and container restart.
	if isRewindingStatus(status) {
		return models.New(models.ErrCodeBadRequest, "clone is being rewound")
	}

	if c.hasDependentSnapshots(w) {
		log.Warn("clone has dependent snapshots", cloneID)
	}

	c.cloneMutex.Lock()

	cur, ok := c.clones[cloneID]
	if !ok {
		c.cloneMutex.Unlock()
		return errors.Errorf("clone %q not found", cloneID)
	}

	if cur.Clone.Status.Code == models.StatusUpgrading {
		c.cloneMutex.Unlock()
		return models.New(models.ErrCodeBadRequest, "clone is being upgraded")
	}

	if isRewindingStatus(cur.Clone.Status) {
		c.cloneMutex.Unlock()
		return models.New(models.ErrCodeBadRequest, "clone is being rewound")
	}

	if cur.destroying {
		c.cloneMutex.Unlock()
		return errCloneDeleting
	}

	cur.destroying = true
	cur.Clone.Status = models.Status{
		Code:    models.StatusDeleting,
		Message: models.CloneMessageDeleting,
	}
	c.cloneMutex.Unlock()

	if w.Session == nil {
		c.deleteClone(cloneID)

		if w.Clone.Snapshot != nil {
			c.decrementCloneNumber(w.Clone.Snapshot.ID)
		}

		return errNoSession
	}

	return nil
}

func (c *Base) DestroyCloneSync(cloneID string) error {
	w, ok := c.findWrapper(cloneID)
	if !ok {
		return models.New(models.ErrCodeNotFound, "clone not found")
	}

	if err := c.destroyPreChecks(cloneID, w); err != nil {
		if stderrors.Is(err, errNoSession) {
			return nil
		}

		return err
	}

	c.destroyClone(cloneID, w)

	return nil
}

func (c *Base) destroyClone(cloneID string, w *CloneWrapper) {
	if err := c.provision.StopSession(w.Session, w.Clone); err != nil {
		log.Errf("failed to delete clone: %v", err)

		if updateErr := c.UpdateCloneStatus(cloneID, models.Status{
			Code:    models.StatusFatal,
			Message: errors.Cause(err).Error(),
		}); updateErr != nil {
			log.Errf("failed to update clone status: %v", updateErr)
		}

		c.abandonDestroy(cloneID)

		return
	}

	c.deleteClone(cloneID)

	if w.Clone.Snapshot != nil {
		c.decrementCloneNumber(w.Clone.Snapshot.ID)
	}

	c.observingCh <- cloneID

	if err := c.provision.CleanupCloneDataset(w.Clone, w.Clone.Snapshot.Pool); err != nil {
		log.Errf("failed to cleanup clone dataset: %v", err)
	}

	if err := c.checkpoints().ClearPendingRewind(w.Session, w.Clone); err != nil {
		log.Dbg("could not clear pending rewind marker on clone destroy:", err)
	}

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
}

// CloneStatus returns the status of a clone without refreshing its metadata, which GetClone does with a
// call to the pool, so a caller can read it while it holds a lock of its own.
func (c *Base) CloneStatus(cloneID string) (models.Status, error) {
	c.cloneMutex.RLock()
	defer c.cloneMutex.RUnlock()

	w, ok := c.clones[cloneID]
	if !ok || w.Clone == nil {
		return models.Status{}, errors.New("clone not found")
	}

	return w.Clone.Status, nil
}

// GetClone returns clone by ID.
func (c *Base) GetClone(id string) (*models.Clone, error) {
	w, ok := c.findWrapper(id)
	if !ok {
		return nil, errors.New("clone not found")
	}

	c.refreshCloneMetadata(w)

	c.cloneMutex.RLock()
	if w.Clone == nil {
		c.cloneMutex.RUnlock()
		return nil, errors.New("clone not found")
	}

	cloneCopy := *w.Clone
	c.cloneMutex.RUnlock()

	return &cloneCopy, nil
}

func (c *Base) refreshCloneMetadata(w *CloneWrapper) {
	if w == nil || w.Session == nil || w.Clone == nil {
		// Not started yet.
		return
	}

	sessionState, err := c.provision.GetSessionState(w.Session, w.Clone.Branch, w.Clone.ID)
	if err != nil {
		// Session not ready yet.
		log.Err(fmt.Errorf("failed to get session state: %w", err))

		return
	}

	c.cloneMutex.Lock()
	w.Clone.Metadata.CloneDiffSize = sessionState.CloneDiffSize
	w.Clone.Metadata.LogicalSize = sessionState.LogicalReferenced
	c.cloneMutex.Unlock()
}

// UpdateClone updates clone.
func (c *Base) UpdateClone(id string, patch types.CloneUpdateRequest) (*models.Clone, error) {
	w, ok := c.findWrapper(id)
	if !ok {
		return nil, models.New(models.ErrCodeNotFound, "clone not found")
	}

	var clone *models.Clone

	c.cloneMutex.Lock()

	if patch.Protected {
		w.Clone.Protected = true
		w.Clone.ProtectedTill = c.calculateProtectionTime(patch.ProtectionDurationMinutes)
		w.Clone.ProtectionWarningSent = false
	} else {
		w.Clone.Protected = false
		w.Clone.ProtectedTill = nil
		w.Clone.ProtectionWarningSent = false
	}

	cloneCopy := *w.Clone
	clone = &cloneCopy
	c.cloneMutex.Unlock()

	c.SaveClonesState()

	return clone, nil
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
		return errors.Errorf("clone %q not found", cloneID)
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

// ResetClone resets clone to chosen snapshot.
func (c *Base) ResetClone(cloneID string, resetOptions types.ResetCloneRequest) error {
	w, ok := c.findWrapper(cloneID)
	if !ok {
		return models.New(models.ErrCodeNotFound, "the clone not found")
	}

	if w.Session == nil || w.Clone == nil {
		return models.New(models.ErrCodeBadRequest, "clone is not started yet")
	}

	c.cloneMutex.RLock()
	status := w.Clone.Status
	c.cloneMutex.RUnlock()

	if status.Code == models.StatusUpgrading {
		return models.New(models.ErrCodeBadRequest, "clone is being upgraded")
	}

	if isRewindingStatus(status) {
		return models.New(models.ErrCodeBadRequest, "clone is being rewound")
	}

	var snapshotID string

	if resetOptions.SnapshotID != "" {
		snapshot, err := c.getSnapshotByID(resetOptions.SnapshotID)
		if err != nil {
			return errors.Wrap(err, "failed to get snapshot ID")
		}

		snapshotID = snapshot.ID
	}

	// If the snapshotID variable is empty, the latest snapshot will be chosen.
	if snapshotID == "" && !resetOptions.Latest {
		snapshotID = w.Clone.Snapshot.ID
	}

	c.cloneMutex.Lock()

	cur, ok := c.clones[cloneID]
	if !ok {
		c.cloneMutex.Unlock()
		return errors.Errorf("clone %q not found", cloneID)
	}

	if cur.Clone.Status.Code == models.StatusUpgrading {
		c.cloneMutex.Unlock()
		return models.New(models.ErrCodeBadRequest, "clone is being upgraded")
	}

	if isRewindingStatus(cur.Clone.Status) {
		c.cloneMutex.Unlock()
		return models.New(models.ErrCodeBadRequest, "clone is being rewound")
	}

	// a reset would rebuild the clone the running destruction removes, and replace its DELETING status.
	if cur.destroying {
		c.cloneMutex.Unlock()
		return models.New(models.ErrCodeBadRequest, "clone is being deleted")
	}

	cur.Clone.Status = models.Status{
		Code:    models.StatusResetting,
		Message: models.CloneMessageResetting,
	}
	c.cloneMutex.Unlock()

	if c.hasDependentSnapshots(w) {
		log.Warn("clone has dependent snapshots", cloneID)
		c.cloneMutex.Lock()
		w.Clone.Revision++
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

			if updateErr := c.UpdateCloneStatus(cloneID, models.Status{
				Code:    models.StatusFatal,
				Message: errors.Cause(err).Error(),
			}); updateErr != nil {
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

		restartErr := c.notifyCloneRestarted(context.Background(), cloneID)
		if restartErr != nil {
			log.Errf("failed to restore the state of reset clone %s: %v", cloneID, restartErr)
		}

		status := restartedCloneStatus(models.Status{Code: models.StatusOK, Message: models.CloneMessageOK}, restartErr)
		if err := c.UpdateCloneStatus(cloneID, status); err != nil {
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

	for _, cloneWrapper := range c.clones {
		if cloneWrapper.Internal {
			continue
		}

		if cloneWrapper.Clone.Snapshot != nil {
			snapshot, err := c.getSnapshotByID(cloneWrapper.Clone.Snapshot.ID)
			if err != nil {
				log.Err("snapshot not found: ", cloneWrapper.Clone.Snapshot.ID)
			}

			if snapshot != nil {
				cloneWrapper.Clone.Snapshot = snapshot
			}
		}

		if cloneWrapper.Session != nil && cloneWrapper.Clone != nil {
			pool := cloneWrapper.Session.Pool
			requestsByPool[pool] = append(requestsByPool[pool], resources.SessionStateRequest{
				CloneID: cloneWrapper.Clone.ID,
				Branch:  cloneWrapper.Clone.Branch,
			})
		}

		clones = append(clones, cloneWrapper.Clone)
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

// setWrapper adds a clone wrapper to the map of clones.
func (c *Base) setWrapper(id string, wrapper *CloneWrapper) {
	c.cloneMutex.Lock()
	c.clones[id] = wrapper
	c.cloneMutex.Unlock()
}

// SetOnCloneDestroyed registers a callback invoked whenever a clone is removed from the registry.
func (c *Base) SetOnCloneDestroyed(fn func(cloneID string)) {
	c.cloneMutex.Lock()
	c.onCloneDestroyed = fn
	c.cloneMutex.Unlock()
}

// CloneRestartedFunc is called after a clone container has been recreated. A returned error means
// the clone is running without something the callback had to restore.
type CloneRestartedFunc func(ctx context.Context, cloneID string) error

// SetOnCloneRestarted registers a callback invoked synchronously whenever a clone container is
// recreated (reset, checkpoint rewind, rewind recovery, or upgrade) before marking it ready.
// Restarts reported while no callback was registered, as on the startup recovery paths, are
// delivered to the first callback registered, once, each within pendingRestartTimeout.
func (c *Base) SetOnCloneRestarted(fn CloneRestartedFunc) {
	c.cloneMutex.Lock()
	c.onCloneRestarted = fn

	var pending []string

	if fn != nil {
		pending = c.pendingRestarts
		c.pendingRestarts = nil
	}
	c.cloneMutex.Unlock()

	for _, cloneID := range pending {
		c.deliverPendingRestart(fn, cloneID)
	}
}

// deliverPendingRestart reports a restart that happened before the callback was registered. The
// clone may have been dropped from the registry since; then there is nothing left to restore. A
// delivery that runs out of time counts as failed.
func (c *Base) deliverPendingRestart(fn CloneRestartedFunc, cloneID string) {
	w, ok := c.findWrapper(cloneID)
	if !ok {
		return
	}

	c.cloneMutex.RLock()
	current := w.Clone.Status
	c.cloneMutex.RUnlock()

	ctx, cancel := context.WithTimeout(context.Background(), pendingRestartTimeout)
	defer cancel()

	err := fn(ctx, cloneID)
	if err == nil {
		return
	}

	log.Errf("failed to restore the state of restarted clone %s: %v", cloneID, err)
	c.setCloneStatus(cloneID, restartedCloneStatus(current, err))
	c.SaveClonesState()
}

// notifyCloneRestarted reports a recreated clone container to the registered callback, or keeps
// the clone ID until a callback is registered.
func (c *Base) notifyCloneRestarted(ctx context.Context, cloneID string) error {
	c.cloneMutex.Lock()
	cb := c.onCloneRestarted

	if cb == nil && !slices.Contains(c.pendingRestarts, cloneID) {
		c.pendingRestarts = append(c.pendingRestarts, cloneID)
	}
	c.cloneMutex.Unlock()

	if cb == nil {
		return nil
	}

	return cb(ctx, cloneID)
}

// restartedCloneStatus folds a failed restart callback into the status of a clone that is running.
// The result is a warning, never FATAL: a FATAL clone loses its dataset on the next engine start.
// A clone that is already FATAL is not running and keeps its status.
func restartedCloneStatus(status models.Status, err error) models.Status {
	if err == nil || status.Code == models.StatusFatal {
		return status
	}

	message := fmt.Sprintf("%s Cause: %v", cloneMessageRestartIncomplete, err)
	if status.Code == models.StatusWarning && status.Message != "" {
		message = status.Message + " " + message
	}

	return models.Status{Code: models.StatusWarning, Message: message}
}

// deleteClone removes the clone by ID.
// abandonDestroy clears the destroy mark of a clone whose destruction ended without removing it, so
// the destruction can be retried.
func (c *Base) abandonDestroy(cloneID string) {
	c.cloneMutex.Lock()
	if w, ok := c.clones[cloneID]; ok {
		w.destroying = false
	}
	c.cloneMutex.Unlock()
}

func (c *Base) deleteClone(cloneID string) {
	c.cloneMutex.Lock()
	delete(c.clones, cloneID)
	cb := c.onCloneDestroyed
	c.cloneMutex.Unlock()

	if cb != nil {
		cb(cloneID)
	}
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
	if c.Config().MaxIdleMinutes == 0 {
		return
	}

	idleTimer := time.NewTimer(idleCheckDuration)

	for {
		select {
		case <-idleTimer.C:
			c.destroyIdleClones(ctx)
			idleTimer.Reset(idleCheckDuration)
			c.SaveClonesState()

		case <-ctx.Done():
			idleTimer.Stop()
			return
		}
	}
}

func (c *Base) destroyIdleClones(ctx context.Context) {
	for _, cloneWrapper := range c.clones {
		select {
		case <-ctx.Done():
			return
		default:
			isIdleClone, err := c.isIdleClone(cloneWrapper)
			if err != nil {
				log.Errf("failed to check idleness of clone %s: %v", cloneWrapper.Clone.ID, err)
				continue
			}

			if isIdleClone {
				log.Msg(fmt.Sprintf("Idle clone %q is going to be removed.", cloneWrapper.Clone.ID))

				if err = c.DestroyClone(cloneWrapper.Clone.ID); err != nil {
					log.Errf("failed to destroy clone: %v", err)
					continue
				}
			}
		}
	}
}

// isIdleClone checks if clone is idle.
func (c *Base) isIdleClone(wrapper *CloneWrapper) (bool, error) {
	currentTime := time.Now()

	idleDuration := time.Duration(c.Config().MaxIdleMinutes) * time.Minute
	minimumTime := currentTime.Add(-idleDuration)

	c.cloneMutex.RLock()
	protected := wrapper.Clone.IsProtected()
	status := wrapper.Clone.Status
	timeStartedAt := wrapper.TimeStartedAt
	cloneCopy := *wrapper.Clone
	session := wrapper.Session
	c.cloneMutex.RUnlock()

	if protected || status.Code == models.StatusExporting ||
		status.Code == models.StatusUpgrading || isRewindingStatus(status) ||
		c.hasPendingRewind(session, &cloneCopy) ||
		timeStartedAt.After(minimumTime) ||
		c.hasDependentSnapshots(wrapper) {
		return false, nil
	}

	if session == nil {
		if wrapper.Clone.Status.Code == models.StatusFatal {
			return true, nil
		}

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

	c.cloneMutex.RLock()
	clones := make([]*CloneWrapper, 0, len(c.clones))

	for _, w := range c.clones {
		clones = append(clones, w)
	}

	c.cloneMutex.RUnlock()

	for _, wrapper := range clones {
		select {
		case <-ctx.Done():
			return
		default:
			c.processProtectionLease(wrapper, warningDuration)
		}
	}
}

func (c *Base) processProtectionLease(wrapper *CloneWrapper, warningDuration time.Duration) {
	clone := wrapper.Clone

	if !clone.Protected || clone.ProtectedTill == nil {
		return
	}

	expiresIn := clone.ProtectionExpiresIn()

	if expiresIn == 0 {
		c.handleExpiredProtection(wrapper)
		return
	}

	if expiresIn <= warningDuration {
		c.sendProtectionExpiryWarning(wrapper, expiresIn)
	}
}

func (c *Base) handleExpiredProtection(wrapper *CloneWrapper) {
	clone := wrapper.Clone

	log.Msg(fmt.Sprintf("Protection lease expired for clone %q", clone.ID))

	c.cloneMutex.Lock()
	clone.Protected = false
	clone.ProtectedTill = nil
	c.cloneMutex.Unlock()

	c.SaveClonesState()

	if wrapper.Session == nil {
		return
	}

	c.webhookCh <- webhooks.CloneProtectionEvent{
		BasicEvent: webhooks.BasicEvent{
			EventType: webhooks.CloneProtectionExpiredEvent,
			EntityID:  clone.ID,
		},
		Host:          c.Config().AccessHost,
		Port:          wrapper.Session.Port,
		Username:      clone.DB.Username,
		DBName:        clone.DB.DBName,
		ContainerName: clone.ID,
	}
}

func (c *Base) sendProtectionExpiryWarning(wrapper *CloneWrapper, expiresIn time.Duration) {
	clone := wrapper.Clone

	if wrapper.Session == nil {
		return
	}

	c.cloneMutex.Lock()
	if clone.ProtectionWarningSent {
		c.cloneMutex.Unlock()
		return
	}

	clone.ProtectionWarningSent = true
	c.cloneMutex.Unlock()

	c.SaveClonesState()

	expiresInHours := int(expiresIn.Hours())
	if expiresInHours < 1 {
		expiresInHours = 1
	}

	protectedTillStr := ""
	if clone.ProtectedTill != nil {
		protectedTillStr = clone.ProtectedTill.Format(time.RFC3339)
	}

	c.webhookCh <- webhooks.CloneProtectionEvent{
		BasicEvent: webhooks.BasicEvent{
			EventType: webhooks.CloneProtectionExpiringEvent,
			EntityID:  clone.ID,
		},
		Host:           c.Config().AccessHost,
		Port:           wrapper.Session.Port,
		Username:       clone.DB.Username,
		DBName:         clone.DB.DBName,
		ContainerName:  clone.ID,
		ProtectedTill:  protectedTillStr,
		ExpiresInHours: expiresInHours,
	}
}
