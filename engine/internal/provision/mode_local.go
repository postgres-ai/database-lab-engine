/*
2019 © Postgres.ai
*/

package provision

import (
	"bytes"
	"context"
	"encoding/csv"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/moby/moby/client"
	"github.com/pkg/errors"

	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/databases/postgres"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/databases/postgres/pgconfig"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/docker"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/pool"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/resources"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/runners"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/thinclones"
	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/engine/postgres/tools"
	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/engine/postgres/tools/fs"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/log"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/util/branching"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/util/goroutine"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/util/networks"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/util/pglog"
)

const (
	maxNumberOfPortsToCheck = 5
	portCheckingTimeout     = 3 * time.Second
	unknownVersion          = "unknown"
	wildcardIP              = "0.0.0.0"
)

// PortPool describes an available port range for clones.
type PortPool struct {
	From uint `yaml:"from"`
	To   uint `yaml:"to"`
}

// Config defines configuration for provisioning.
type Config struct {
	PortPool    PortPool `yaml:"portPool"`
	DockerImage string   `yaml:"dockerImage"`
	// PgUpgradeImage runs pg_upgrade for the clone major upgrade action. An empty value is
	// valid and means the feature is not configured: engine startup is unaffected and only
	// the upgrade endpoint rejects requests.
	PgUpgradeImage string `yaml:"pgUpgradeImage"`
	// PgUpgradeTimeout bounds a single upgrade container run. Zero means defaultUpgradeTimeout.
	PgUpgradeTimeout time.Duration `yaml:"pgUpgradeTimeout"`
	// PgUpgradePullTimeout bounds a single image pull made for an upgrade. Zero means
	// defaultUpgradePullTimeout.
	PgUpgradePullTimeout time.Duration `yaml:"pgUpgradePullTimeout"`
	// UpgradeImageAllowList restricts the repositories an upgrade request may name explicitly.
	// Empty, the default, allows only the repository of the clone image; a single "*" entry
	// allows any repository.
	UpgradeImageAllowList []string          `yaml:"upgradeImageAllowList"`
	UseSudo               bool              `yaml:"useSudo"`
	KeepUserPasswords     bool              `yaml:"keepUserPasswords"`
	ContainerConfig       map[string]string `yaml:"containerConfig"`
	CloneAccessAddresses  string            `yaml:"cloneAccessAddresses"`
}

// Provisioner describes a struct for ports and clones management.
type Provisioner struct {
	cfgMu          sync.RWMutex
	config         Config
	dbCfg          resources.DB
	ctx            context.Context
	dockerClient   *client.Client
	runner         runners.Runner
	mu             *sync.Mutex
	ports          []bool
	sessionCounter uint32
	portChecker    portChecker
	pm             *pool.Manager
	networkID      string
	instanceID     string
	gateway        string

	// upgradeTarget caches the major read out of the configured upgrade image itself. Only the
	// image-inspect path fills it: reading the major out of a release tag costs nothing and needs
	// no cache, while an inspect is a call to the daemon on every status poll.
	upgradeTarget upgradeTargetCache

	// checkpointOps overrides Docker/Postgres calls for unit tests; nil uses production defaults.
	checkpointOps *checkpointOps
}

// upgradeTargetCache holds the major resolved for one upgrade image. The image is part of the
// entry rather than assumed constant because Reload can repoint provision.pgUpgradeImage, and a
// major resolved for the previous image must not be answered for the new one.
type upgradeTargetCache struct {
	mu    sync.Mutex
	image string
	major int
}

func (c *upgradeTargetCache) get(image string) (int, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.image != image || c.major <= 0 {
		return 0, false
	}

	return c.major, true
}

func (c *upgradeTargetCache) set(image string, major int) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.image, c.major = image, major
}

// New creates a new Provisioner instance. The provisioner keeps its own copy of cfg and dbCfg, so
// both must be non-nil.
func New(ctx context.Context, cfg *Config, dbCfg *resources.DB, docker *client.Client, pm *pool.Manager,
	instanceID, networkID, gateway string) (*Provisioner, error) {
	if err := IsValidConfig(*cfg); err != nil {
		return nil, errors.Wrap(err, "configuration is not valid")
	}

	p := &Provisioner{
		runner:       runners.NewLocalRunner(cfg.UseSudo),
		mu:           &sync.Mutex{},
		dockerClient: docker,
		config:       *cfg,
		dbCfg:        *dbCfg,
		ctx:          ctx,
		portChecker:  &localPortChecker{},
		pm:           pm,
		networkID:    networkID,
		instanceID:   instanceID,
		gateway:      gateway,
		ports:        make([]bool, cfg.PortPool.To-cfg.PortPool.From+1),
	}

	return p, nil
}

// IsValidConfig defines a method for validation of a configuration.
func IsValidConfig(cfg Config) error {
	return isValidConfigModeLocal(cfg)
}

func isValidConfigModeLocal(config Config) error {
	portPool := config.PortPool

	if portPool.From == 0 {
		return errors.New(`"portPool.from" must be defined and be greater than 0`)
	}

	if portPool.To == 0 {
		return errors.New(`"portPool.to" must be defined and be greater than 0`)
	}

	if portPool.To < portPool.From {
		return errors.New(`"portPool" must include at least one port`)
	}

	return nil
}

// Init inits provision.
func (p *Provisioner) Init() error {
	dockerImage := p.Config().DockerImage

	if err := docker.PrepareImage(p.ctx, p.dockerClient, dockerImage); err != nil {
		return fmt.Errorf("cannot prepare docker image %s: %w", dockerImage, err)
	}

	return nil
}

// Reload reloads provision configuration. A repointed pgUpgradeImage needs its target resolved
// again, and the fetch that may involve must not block the reload.
func (p *Provisioner) Reload(cfg Config, dbCfg resources.DB) {
	p.cfgMu.Lock()
	p.config = cfg
	p.dbCfg = dbCfg
	p.cfgMu.Unlock()

	goroutine.Go("upgrade target resolution", p.ResolveUpgradeTarget)
}

// Config returns a snapshot of the provisioning configuration. Reload swaps the whole value, and
// neither the container config map nor the allow-list slice is ever mutated in place, so the copy
// stays consistent after the lock is released.
func (p *Provisioner) Config() Config {
	p.cfgMu.RLock()
	defer p.cfgMu.RUnlock()

	return p.config
}

// DBConfig returns a snapshot of the default database configuration.
func (p *Provisioner) DBConfig() resources.DB {
	p.cfgMu.RLock()
	defer p.cfgMu.RUnlock()

	return p.dbCfg
}

// ContainerOptions returns provisioner configuration for running containers.
func (p *Provisioner) ContainerOptions() models.ContainerOptions {
	cfg := p.Config()

	return models.ContainerOptions{
		DockerImage:     cfg.DockerImage,
		ContainerConfig: cfg.ContainerConfig,
	}
}

// StartSession starts a new session.
func (p *Provisioner) StartSession(clone *models.Clone, user resources.EphemeralUser,
	extraConfig map[string]string) (*resources.Session, error) {
	snapshot, err := p.getSnapshot(clone.Snapshot.ID)
	if err != nil {
		// Clone ZFS checkpoints (<dataset>@cp_<name>) are not listed in branch snapshots; allow
		// starting an ephemeral session from them when Pool is explicitly resolved by the engine.
		if clone.Snapshot != nil && clone.Snapshot.Pool != "" && strings.Contains(clone.Snapshot.ID, "@cp_") {
			snapshot = &resources.Snapshot{
				ID:     clone.Snapshot.ID,
				Pool:   clone.Snapshot.Pool,
				Branch: clone.Snapshot.Branch,
			}
		} else {
			return nil, errors.Wrap(err, "failed to get snapshots")
		}
	}

	fsm, err := p.pm.GetFSManager(snapshot.Pool)
	if err != nil {
		return nil, fmt.Errorf("cannot work with pool %s: %w", snapshot.Pool, err)
	}

	return p.startSession(fsm, clone, snapshot.ID, user, extraConfig)
}

// startSession provisions a clone on fsm. Whatever it set up is reverted unless it finishes, which
// covers a panic as well as an error: nobody else knows about the port and the clone until it returns.
func (p *Provisioner) startSession(fsm pool.FSManager, clone *models.Clone, snapshotID string, user resources.EphemeralUser,
	extraConfig map[string]string) (*resources.Session, error) {
	port, err := p.allocatePort()
	if err != nil {
		return nil, errors.New("failed to get a free port")
	}

	name := clone.ID

	log.Dbg(fmt.Sprintf(`Starting session for port: %d.`, port))

	started := false

	defer func() {
		if started {
			return
		}

		p.revertSession(fsm, clone.Branch, name, strconv.FormatUint(uint64(port), 10), clone.Revision)

		if portErr := p.FreePort(port); portErr != nil {
			log.Err(portErr)
		}
	}()

	if err = fsm.CreateClone(clone.Branch, name, snapshotID, clone.Revision); err != nil {
		return nil, errors.Wrap(err, "failed to create clone")
	}

	appConfig := p.getAppConfig(fsm.Pool(), clone.Branch, name, clone.Revision, port)
	appConfig.DockerImage = resolveCloneImage(p.Config().DockerImage, clone.DockerImage)
	appConfig.SetExtraConf(extraConfig)

	if err := fs.CleanupLogsDir(appConfig.DataDir()); err != nil {
		log.Warn("Failed to clean up logs directory:", err.Error())
	}

	if err := stripReceivedAutoConf(fsm, snapshotID, appConfig.DataDir()); err != nil {
		return nil, errors.Wrap(err, "failed to sanitize received snapshot configuration")
	}

	if err = postgres.Start(p.runner, appConfig); err != nil {
		return nil, errors.Wrap(err, "failed to start a container")
	}

	if err = p.prepareDB(appConfig, user); err != nil {
		return nil, errors.Wrap(err, "failed to prepare a database")
	}

	atomic.AddUint32(&p.sessionCounter, 1)

	session := &resources.Session{
		ID:            strconv.FormatUint(uint64(p.sessionCounter), 10),
		Pool:          fsm.Pool().Name,
		Port:          port,
		User:          appConfig.DB.Username,
		SocketHost:    appConfig.Host,
		EphemeralUser: user,
		ExtraConfig:   extraConfig,
	}

	started = true

	return session, nil
}

// StopSession stops an existing session.
func (p *Provisioner) StopSession(session *resources.Session, clone *models.Clone) error {
	fsm, err := p.pm.GetFSManager(session.Pool)
	if err != nil {
		return errors.Wrap(err, "failed to find a filesystem manager of this session")
	}

	name := clone.ID

	if err := postgres.Stop(p.runner, fsm.Pool(), name, clone.DB.Port); err != nil {
		return errors.Wrap(err, "failed to stop container")
	}

	if err := p.FreePort(session.Port); err != nil {
		return errors.Wrap(err, "failed to unbind a port")
	}

	return nil
}

// ResetSession resets an existing session.
func (p *Provisioner) ResetSession(session *resources.Session, clone *models.Clone, snapshotID string) (*models.Snapshot, error) {
	fsm, err := p.pm.GetFSManager(session.Pool)
	if err != nil {
		return nil, errors.Wrap(err, "failed to find filesystem manager of this session")
	}

	name := clone.ID

	snapshot, err := p.getSnapshot(snapshotID)
	if err != nil {
		return nil, errors.Wrap(err, "failed to get snapshots")
	}

	log.Dbg("Snapshot ID to reset session: ", snapshot.ID)

	newFSManager := fsm

	if snapshot.Pool != session.Pool {
		newFSManager, err = p.pm.GetFSManager(snapshot.Pool)
		if err != nil {
			return nil, errors.Wrap(err, "failed to find filesystem manager for a new session")
		}

		session.Pool = snapshot.Pool
		session.SocketHost = newFSManager.Pool().SocketCloneDir(name)
	}

	defer func() {
		if err != nil {
			p.revertSession(newFSManager, clone.Branch, name, clone.DB.Port, clone.Revision)
		}
	}()

	if err = postgres.Stop(p.runner, fsm.Pool(), name, clone.DB.Port); err != nil {
		return nil, errors.Wrap(err, "failed to stop container")
	}

	if err = fsm.DestroyClone(clone.Branch, name, clone.Revision); err != nil {
		return nil, errors.Wrap(err, "failed to destroy clone")
	}

	if err = newFSManager.CreateClone(clone.Branch, name, snapshot.ID, clone.Revision); err != nil {
		return nil, errors.Wrap(err, "failed to create clone")
	}

	// Reset deliberately keeps the engine-wide image even when the clone carries an override:
	// re-provisioning from the origin snapshot is what undoes a major upgrade, so the clone has
	// to come back on the version the snapshot data belongs to.
	appConfig := p.getAppConfig(newFSManager.Pool(), clone.Branch, name, clone.Revision, session.Port)
	appConfig.SetExtraConf(session.ExtraConfig)

	if err := fs.CleanupLogsDir(appConfig.DataDir()); err != nil {
		log.Warn("Failed to clean up logs directory:", err.Error())
	}

	if err = stripReceivedAutoConf(newFSManager, snapshot.ID, appConfig.DataDir()); err != nil {
		return nil, errors.Wrap(err, "failed to sanitize received snapshot configuration")
	}

	if err = postgres.Start(p.runner, appConfig); err != nil {
		return nil, errors.Wrap(err, "failed to start container")
	}

	if err = p.prepareDB(appConfig, session.EphemeralUser); err != nil {
		return nil, errors.Wrap(err, "failed to prepare database")
	}

	return models.NewSnapshot(*snapshot), nil
}

const pgAutoConfFileName = "postgresql.auto.conf"

type receivedSnapshotChecker interface {
	IsReceivedSnapshot(snapshotID string) (bool, error)
}

// stripReceivedAutoConf removes postgresql.auto.conf from a freshly created clone data directory
// only when the origin snapshot was received via pull/push (dle:received=true). Physical-mode
// snapshots and user ALTER SYSTEM changes on existing clones are left untouched.
func stripReceivedAutoConf(fsm pool.FSManager, snapshotID, dataDir string) error {
	checker, ok := fsm.(receivedSnapshotChecker)
	if !ok || snapshotID == "" || dataDir == "" {
		return nil
	}

	received, err := checker.IsReceivedSnapshot(snapshotID)
	if err != nil {
		return fmt.Errorf("check dle:received on snapshot %q: %w", snapshotID, err)
	}

	if !received {
		return nil
	}

	if err := os.Remove(filepath.Join(dataDir, pgAutoConfFileName)); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove inherited %s from received snapshot clone: %w", pgAutoConfFileName, err)
	}

	return nil
}

// ListProtection aggregates locally-set protection properties of all snapshots across
// available pools, keyed by snapshot name. It backs the display-only protection cache
// (refreshProtection); deletion safety never reads it. A failing pool is logged and skipped
// so a single transient error does not blank protection display for the healthy pools. The
// delete paths re-read protection live and fail safe instead: manual delete via
// ensureNotProtected (GetProtection), the sweeper via isProtectedNow (GetProtection, a read
// error counts as protected), and count-based retention via getProtectedSnapshots (a read
// error aborts the cleanup for that pool).
func (p *Provisioner) ListProtection() map[string]thinclones.ProtectionProperties {
	protection := make(map[string]thinclones.ProtectionProperties)

	for _, activeFSManager := range p.pm.GetAvailableFSManagers() {
		poolProtection, err := activeFSManager.ListProtection()
		if err != nil {
			log.Err(fmt.Sprintf("failed to list protection for pool %s: %v", activeFSManager.Pool().Name, err))
			continue
		}

		for name, props := range poolProtection {
			protection[name] = props
		}
	}

	return protection
}

// GetSnapshots provides a snapshot list from active pools.
func (p *Provisioner) GetSnapshots() ([]resources.Snapshot, error) {
	snapshots := []resources.Snapshot{}

	for _, activeFSManager := range p.pm.GetAvailableFSManagers() {
		poolSnapshots := activeFSManager.SnapshotList()
		if len(poolSnapshots) == 0 {
			log.Msg(fmt.Sprintf("no snapshots for pool %s", activeFSManager.Pool().Name))
			continue
		}

		snapshots = append(snapshots, poolSnapshots...)
	}

	return snapshots, nil
}

// GetSessionState describes the state of the session.
func (p *Provisioner) GetSessionState(s *resources.Session, branch, cloneID string) (*resources.SessionState, error) {
	fsm, err := p.pm.GetFSManager(s.Pool)
	if err != nil {
		return nil, errors.Wrap(err, "failed to find filesystem manager of this session")
	}

	return fsm.GetSessionState(branch, cloneID)
}

// GetBatchSessionState retrieves session states for multiple clones efficiently.
func (p *Provisioner) GetBatchSessionState(batch map[string][]resources.SessionStateRequest) (map[string]resources.SessionState, error) {
	batchResults := make(map[string]resources.SessionState)

	for poolName, reqs := range batch {
		fsm, err := p.pm.GetFSManager(poolName)
		if err != nil {
			log.Err(fmt.Sprintf("failed to find filesystem manager for pool %s: %v", poolName, err))
			continue
		}

		results, err := fsm.GetBatchSessionState(reqs)
		if err != nil {
			log.Err(fmt.Sprintf("failed to get batch session state for pool %s: %v", poolName, err))
			continue
		}

		for cloneID, state := range results {
			batchResults[cloneID] = state
		}
	}

	return batchResults, nil
}

// GetPoolEntryList provides an ordered list of available pools.
func (p *Provisioner) GetPoolEntryList() []models.PoolEntry {
	fsmList := p.pm.GetFSManagerOrderedList()
	pools := make([]models.PoolEntry, 0, len(fsmList))

	for _, fsManager := range fsmList {
		poolEntry, err := buildPoolEntry(fsManager)
		if err != nil {
			log.Err("skip pool entry: ", err.Error())
			continue
		}

		pools = append(pools, poolEntry)
	}

	return pools
}

func buildPoolEntry(fsm pool.FSManager) (models.PoolEntry, error) {
	fsmPool := fsm.Pool()
	if fsmPool == nil {
		return models.PoolEntry{}, errors.New("empty pool")
	}

	listClones, err := fsm.ListClonesNames()
	if err != nil {
		log.Err(fmt.Sprintf("failed to get clone list related to the pool %s", fsmPool.Name))
	}

	fileSystem, err := fsm.GetFilesystemState()
	if err != nil {
		log.Err(fmt.Sprintf("failed to get disk stats for the pool %s", fsmPool.Name))
	}

	poolEntry := models.PoolEntry{
		Name:        fsmPool.Name,
		Mode:        fsmPool.Mode,
		DataStateAt: models.NewLocalTime(fsmPool.DataStateAt()),
		CloneList:   listClones,
		FileSystem:  fileSystem,
		Status:      fsm.Pool().Status(),
	}

	return poolEntry, nil
}

// Other methods.
func (p *Provisioner) revertSession(fsm pool.FSManager, branch, name, port string, revision int) {
	log.Dbg(`Reverting start of session...`)

	if runnerErr := postgres.Stop(p.runner, fsm.Pool(), name, port); runnerErr != nil {
		log.Err("stop Postgres:", runnerErr)
	}

	if runnerErr := fsm.DestroyClone(branch, name, revision); runnerErr != nil {
		log.Err("destroy clone:", runnerErr)
	}
}

func (p *Provisioner) getSnapshot(snapshotID string) (*resources.Snapshot, error) {
	snapshots, err := p.GetSnapshots()
	if err != nil {
		return nil, errors.Wrap(err, "failed to get snapshots")
	}

	if len(snapshots) == 0 {
		return nil, errors.New("no snapshots available")
	}

	if snapshotID != "" {
		for _, snapshot := range snapshots {
			if snapshot.ID == snapshotID {
				return &snapshot, nil
			}
		}

		return nil, errors.Errorf("snapshot %q not found", snapshotID)
	}

	return getLatestSnapshot(snapshots)
}

func getLatestSnapshot(snapshots []resources.Snapshot) (*resources.Snapshot, error) {
	if len(snapshots) == 0 {
		return nil, errors.New("no snapshots available")
	}

	sort.Slice(snapshots, func(i, j int) bool {
		if !snapshots[i].DataStateAt.IsZero() && !snapshots[j].DataStateAt.IsZero() {
			return snapshots[i].DataStateAt.After(snapshots[j].DataStateAt)
		}

		return snapshots[i].CreatedAt.After(snapshots[j].CreatedAt)
	})

	return &snapshots[0], nil
}

// RevisePortPool checks and aligns availability of the port range.
func (p *Provisioner) RevisePortPool() error {
	portOpts := p.Config().PortPool

	log.Msg(fmt.Sprintf("Revising availability of the port range [%d - %d]", portOpts.From, portOpts.To))

	host, err := hostIP(p.gateway)
	if err != nil {
		return err
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	availablePorts := 0

	for port := portOpts.From; port <= portOpts.To; port++ {
		if err := p.portChecker.checkPortAvailability(host, port); err != nil {
			log.Msg(fmt.Sprintf("port %d is not available, marking as busy", port))

			if err := p.setPortStatus(port, true); err != nil {
				return errors.Wrapf(err, "port %d is not available", port)
			}

			continue
		}

		if err := p.setPortStatus(port, false); err != nil {
			log.Err(fmt.Sprintf("cannot free port %d: %s", port, err))
		}

		availablePorts++
	}

	log.Msg(availablePorts, " ports are available")

	return nil
}

func hostIP(gateway string) (string, error) {
	if gateway != "" {
		return gateway, nil
	}

	return externalIP()
}

// allocatePort tries to find a free port and occupy it.
func (p *Provisioner) allocatePort() (uint, error) {
	portOpts := p.Config().PortPool

	attempts := 0

	host, err := hostIP(p.gateway)
	if err != nil {
		return 0, err
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	for index, bind := range p.ports {
		if attempts >= maxNumberOfPortsToCheck {
			break
		}

		if bind {
			continue
		}

		port := portOpts.From + uint(index)

		log.Msg(fmt.Sprintf("checking port %d ...", port))

		if err := p.portChecker.checkPortAvailability(host, port); err != nil {
			log.Msg(fmt.Sprintf("port %d is not available: %v", port, err))

			attempts++

			continue
		}

		if err := p.setPortStatus(port, true); err != nil {
			return 0, errors.Wrapf(err, "failed to set status for port %v", port)
		}

		return port, nil
	}

	return 0, errors.WithStack(NewNoRoomError("no available ports"))
}

func externalIP() (string, error) {
	res, err := exec.Command("bash", "-c", "/sbin/ip route | awk '/default/ { print $3 }'").Output()
	if err != nil {
		return "", err
	}

	return string(bytes.TrimSpace(res)), nil
}

// FreePort marks the port as free.
func (p *Provisioner) FreePort(port uint) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.setPortStatus(port, false)
}

// setPortStatus updates the port status.
// It's not safe to invoke without ports mutex locking. Use allocatePort and FreePort methods.
func (p *Provisioner) setPortStatus(port uint, bind bool) error {
	portOpts := p.Config().PortPool

	if port < portOpts.From || port > portOpts.To {
		return errors.Errorf("port %d is out of bounds of the port pool", port)
	}

	index := port - portOpts.From
	p.ports[index] = bind

	return nil
}

// StopAllSessions stops all running clone containers.
func (p *Provisioner) StopAllSessions(exceptClones map[string]struct{}) error {
	for _, fsm := range p.pm.GetFSManagerList() {
		if err := p.stopPoolSessions(fsm, exceptClones); err != nil {
			return err
		}
	}

	return nil
}

func reviewDown(repo *models.Repo, cloneDataset string) string {
	for snapshotID := range repo.Snapshots {
		if strings.HasPrefix(snapshotID, cloneDataset) {
			return snapshotID
		}
	}

	return ""
}

// CleanupCloneDataset removes a clone dataset.
func (p *Provisioner) CleanupCloneDataset(clone *models.Clone, pool string) error {
	if clone.Snapshot == nil {
		return fmt.Errorf("clone has no snapshot, so the pool cannot be determined. Skip cleanup")
	}

	fsm, err := p.pm.GetFSManager(clone.Snapshot.Pool)
	if err != nil {
		return fmt.Errorf("cannot work with pool %s: %w", pool, err)
	}

	repo, err := fsm.GetRepo()
	if err != nil {
		return fmt.Errorf("failed to get snapshots: %w", err)
	}

	snapshotDep := reviewDown(repo, branching.CloneName(pool, clone.Branch, clone.ID, clone.Revision))
	if snapshotDep != "" {
		log.Dbg(fmt.Sprintf("Dataset has commit: %s. Skip destroying", snapshotDep))

		return nil
	}

	if err = fsm.DestroyClone(clone.Branch, clone.ID, clone.Revision); err != nil {
		return fmt.Errorf("failed to destroy clone: %w", err)
	}

	return nil
}

func (p *Provisioner) stopPoolSessions(fsm pool.FSManager, exceptClones map[string]struct{}) error {
	fsPool := fsm.Pool()

	instances, err := postgres.List(p.runner, fsPool.Name)
	if err != nil {
		return errors.Wrap(err, "failed to list containers")
	}

	log.Dbg("Containers running:", instances)

	for _, instance := range instances {
		if _, ok := exceptClones[instance]; ok {
			continue
		}

		log.Dbg("Stopping container:", instance)

		port := "" // TODO: check this case to prevent removing active sockets.

		if err = postgres.Stop(p.runner, fsPool, instance, port); err != nil {
			return errors.Wrap(err, "failed to container")
		}
	}

	clones, err := fsm.ListCloneDatasets()
	if err != nil {
		return err
	}

	log.Dbg("Clone list:", clones)

	for _, clone := range clones {
		if _, ok := exceptClones[clone.Name]; ok {
			continue
		}

		if err := fsm.DestroyClone(clone.Branch, clone.Name, clone.Revision); err != nil {
			return err
		}
	}

	return nil
}

func (p *Provisioner) getAppConfig(pool *resources.Pool, branch, name string, rev int, port uint) *resources.AppConfig {
	provisionHosts := p.getProvisionHosts()
	cfg := p.Config()
	dbCfg := p.DBConfig()

	appConfig := &resources.AppConfig{
		CloneName:      name,
		Branch:         branch,
		Revision:       rev,
		DockerImage:    cfg.DockerImage,
		Host:           pool.SocketCloneDir(name),
		Port:           port,
		DB:             &dbCfg,
		Pool:           pool,
		ContainerConf:  cfg.ContainerConfig,
		NetworkID:      p.networkID,
		ProvisionHosts: provisionHosts,
	}

	return appConfig
}

// UpgradeImageAllowList returns the repositories an upgrade request may name explicitly, as
// configured. An empty list stands for the repository of the clone image, which the upgrade
// endpoint resolves per clone; a "*" entry allows any repository.
func (p *Provisioner) UpgradeImageAllowList() []string {
	return p.Config().UpgradeImageAllowList
}

// resolveCloneImage picks the image a clone container must run. A clone carries an override only
// after a major upgrade; an empty override means the engine-wide image, which is how a reset
// returns an upgraded clone to the default version.
func resolveCloneImage(defaultImage, cloneImage string) string {
	if cloneImage == "" {
		return defaultImage
	}

	return cloneImage
}

// getProvisionHosts adds an internal Docker gateway to the hosts rule if the user restricts access to IP addresses.
func (p *Provisioner) getProvisionHosts() string {
	provisionHosts := p.Config().CloneAccessAddresses

	if provisionHosts == "" || provisionHosts == wildcardIP {
		return provisionHosts
	}

	hostSet := []string{p.gateway}

	for _, hostIP := range strings.Split(provisionHosts, ",") {
		if hostIP != p.gateway {
			hostSet = append(hostSet, hostIP)
		}
	}

	provisionHosts = strings.Join(hostSet, ",")

	return provisionHosts
}

// LastSessionActivity returns the time of the last session activity.
func (p *Provisioner) LastSessionActivity(session *resources.Session, branch, cloneID string, revision int,
	minimumTime time.Time) (*time.Time, error) {
	fsm, err := p.pm.GetFSManager(session.Pool)
	if err != nil {
		return nil, errors.Wrap(err, "failed to find filesystem manager")
	}

	ctx, cancel := context.WithCancel(p.ctx)
	defer cancel()

	clonePath := fsm.Pool().ClonePath(branch, cloneID, revision)
	fileSelector := pglog.NewSelector(clonePath)

	if err := fileSelector.DiscoverLogDir(); err != nil {
		return nil, errors.Wrap(err, "failed to init file selector")
	}

	location := detectLogsTimeZone(clonePath)

	fileSelector.SetMinimumTime(minimumTime)
	fileSelector.FilterOldFilesInList()

	for {
		filename, err := fileSelector.Next()
		if err != nil {
			if err == pglog.ErrLastFile {
				break
			}

			return nil, errors.Wrap(err, "failed get CSV log filenames")
		}

		activity, err := p.scanCSVLogFile(ctx, filename, minimumTime, location)
		if err == io.EOF {
			continue
		}

		return activity, err
	}

	return nil, pglog.ErrNotFound
}

const (
	csvMessageLogFieldsLength = 14
	logTZ                     = "log_timezone"
)

func detectLogsTimeZone(dataDir string) *time.Location {
	userCfg, err := pgconfig.ReadUserConfig(dataDir)
	if err != nil {
		log.Msg("unable to read user-defined config of clone:", err.Error())

		return time.UTC
	}

	if tz, ok := userCfg[logTZ]; ok {
		location, err := time.LoadLocation(tz)

		if err != nil {
			log.Msg(fmt.Sprintf("unable to load location (%q) defined in config: %s", tz, err.Error()))

			return time.UTC
		}

		return location
	}

	return time.UTC
}

func (p *Provisioner) scanCSVLogFile(ctx context.Context, filename string, availableTime time.Time,
	location *time.Location) (*time.Time, error) {
	csvFile, err := os.Open(filename)
	if err != nil {
		return nil, errors.Wrap(err, "failed to open CSV log file")
	}

	defer func() {
		if err := csvFile.Close(); err != nil {
			log.Errf("failed to close CSV log file: %s", err.Error())
		}
	}()

	csvReader := csv.NewReader(csvFile)

	for {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}

		entry, err := csvReader.Read()
		if err != nil {
			return nil, err
		}

		if len(entry) < csvMessageLogFieldsLength {
			return nil, errors.New("wrong CSV file content")
		}

		logTime := entry[0]
		logMessage := entry[13]

		lastActivity, err := pglog.ParsePostgresLastActivity(logTime, logMessage, location)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to determine last activity timestamp")
		}

		// Filter invalid and non-recent activity.
		if lastActivity == nil || lastActivity.In(time.UTC).Before(availableTime) {
			continue
		}

		return lastActivity, nil
	}
}

func (p *Provisioner) prepareDB(pgConf *resources.AppConfig, user resources.EphemeralUser) error {
	if !p.Config().KeepUserPasswords {
		whitelist := []string{p.DBConfig().Username}

		if err := postgres.ResetAllPasswords(pgConf, whitelist); err != nil {
			return errors.Wrap(err, "failed to reset all passwords")
		}
	}

	if err := postgres.CreateUser(pgConf, user); err != nil {
		return errors.Wrap(err, "failed to create user")
	}

	return nil
}

// IsCloneRunning checks if clone is running.
func (p *Provisioner) IsCloneRunning(ctx context.Context, cloneName string) bool {
	isRunning, err := docker.IsContainerRunning(ctx, p.dockerClient, cloneName)
	if err != nil {
		log.Err(err)
	}

	return isRunning
}

// ReconnectClone disconnects clone from the old instance network and connect to the actual one.
func (p *Provisioner) ReconnectClone(ctx context.Context, cloneName string) error {
	return networks.Reconnect(ctx, p.dockerClient, p.instanceID, cloneName)
}

// StartCloneContainer starts clone container.
func (p *Provisioner) StartCloneContainer(ctx context.Context, containerName string) error {
	_, err := p.dockerClient.ContainerStart(ctx, containerName, client.ContainerStartOptions{})

	return err
}

// DetectDBVersion detects version of the database.
func (p *Provisioner) DetectDBVersion() string {
	fsManager := p.pm.First()
	if fsManager == nil {
		return unknownVersion
	}

	pgVersion, err := tools.DetectPGVersion(fsManager.Pool().DataDir())
	if err != nil {
		return parseImageVersion(p.Config().DockerImage)
	}

	return strconv.FormatFloat(pgVersion, 'g', -1, 64)
}

// regDockerImage captures the leading integer of an image tag (the part after
// the final colon). This yields the Postgres major from both legacy dotted tags
// (`:14.2` → 14, `:9.6` → 9) and the unified tag scheme
// (`:16-0.7.0-glibc236` → 16), and matches the major returned by the primary
// PG_VERSION-file detection path.
var regDockerImage = regexp.MustCompile(`:(\d+)`)

func parseImageVersion(image string) string {
	allStringSubmatch := regDockerImage.FindAllStringSubmatch(image, -1)
	if len(allStringSubmatch) == 0 {
		return ""
	}

	if lastMatch := allStringSubmatch[len(allStringSubmatch)-1]; len(lastMatch) > 1 {
		return lastMatch[1]
	}

	return ""
}
