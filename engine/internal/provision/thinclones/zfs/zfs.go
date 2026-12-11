/*
2019 © Postgres.ai
*/

// Package zfs provides an interface to work with ZFS.
package zfs

import (
	"context"
	"encoding/base64"
	stderrors "errors"
	"fmt"
	"os"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pkg/errors"

	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/resources"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/runners"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/thinclones"
	"gitlab.com/postgres-ai/database-lab/v3/internal/zfscmd"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/log"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/util"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/util/branching"
)

const (
	dataStateAtLabel    = "dblab:datastateat"
	isRoughStateAtLabel = "dblab:isroughdsa"
	roughStateAtValue   = "1"

	mountpointColumn = "mountpoint"
	usedColumn       = "used"
	creationColumn   = "creation"

	// receivedProperty marks a snapshot accepted via pull or push receive, and receivePendingProperty holds,
	// on a dataset whose received snapshots are not all marked yet, the createtxg above which they lie.
	receivedProperty       = "dle:received"
	receivePendingProperty = "dle:receive_pending"
	createTXGProperty      = "createtxg"
	txgBase                = 10
	txgBitSize             = 64

	// cloneMarker is the part of a dataset name that keeps its snapshots out of retention cleanup.
	cloneMarker = "clone"
	// physicalSnapshotSuffix ends the names of the snapshots that retention cleanup removes in physical mode.
	physicalSnapshotSuffix = "_pre"

	// PoolMode defines the zfs filesystem name.
	PoolMode = "zfs"

	// Clone must have 3 segments: branch, name, revision.
	numCloneSegments = 3
)

// ListEntry defines entry of ZFS list command.
type ListEntry struct {
	Name string

	// Read-only property that identifies the amount of disk space consumed
	// by a dataset and all its descendents.
	Used uint64

	// Controls the mount point used for this file system. When the mountpoint
	// property is changed for a file system, the file system and
	// any descendents that inherit the mount point are unmounted.
	// If the new value is legacy, then they remain unmounted. Otherwise,
	// they are automatically remounted in a new location if the property
	// was previously legacy or none, or if they were mounted before
	// the property was changed. In addition, any shared file systems are
	// unshared and shared in the new location.
	MountPoint string

	// Read-only property that identifies the compression ratio achieved for
	// a dataset, expressed as a multiplier. Compression can be enabled by the
	// zfs set compression=on dataset command.
	// The value is calculated from the logical size of all files and
	// the amount of referenced physical data. It includes explicit savings
	// through the use of the compression property.
	CompressRatio float64

	// Read-only property that identifies the amount of disk space available
	// to a file system and all its children, assuming no other activity in
	// the pool. Because disk space is shared within a pool, available space
	// can be limited by various factors including physical pool size, quotas,
	// reservations, and other datasets within the pool.
	Available uint64

	// Read-only property that identifies the dataset type as filesystem
	// (file system or clone), volume, or snapshot.
	Type string

	// Read-only property for cloned file systems or volumes that identifies
	// the snapshot from which the clone was created. The origin cannot be
	// destroyed (even with the –r or –f option) as long as a clone exists.
	// Non-cloned file systems have an origin of none.
	Origin string

	// Read-only property that identifies the date and time that a dataset
	// was created.
	Creation time.Time

	// The amount of data that is accessible by this dataset, which may
	// or may not be shared with other datasets in the pool. When a snapshot
	// or clone is created, it initially references the same amount of space
	// as the  file system or snapshot it was created from, since its contents
	// are identical.
	Referenced uint64

	// The amount of space that is "logically" accessible by this dataset.
	// See the referenced property. The logical space ignores the effect
	// of the compression and copies properties, giving a quantity closer
	// to the amount of data that applications see. However, it does include
	// space consumed by metadata.
	LogicalReferenced uint64

	// The amount of space that is "logically" consumed by this dataset
	// and all its descendents. See the used property. The logical space
	// ignores the effect of the compression and copies properties, giving
	// a quantity closer to the amount of data that applications see. However,
	// it does include space consumed by metadata.
	LogicalUsed uint64

	// The amount of space consumed by snapshots of this dataset.
	// In particular, it is the amount of space that would be freed
	// if all of this dataset's snapshots were destroyed.
	// Note that this is not simply the sum of the snapshots' used properties
	// because space can be shared by multiple snapshots.
	UsedBySnapshots uint64

	// The amount of space used by children of this dataset,
	// which would be freed if all the dataset's children were destroyed.
	UsedByChildren uint64

	// DB Lab custom fields.

	// Data state timestamp.
	DataStateAt time.Time

	// Branch to which the snapshot belongs.
	Branch string

	// Message associated with the snapshot.
	Message string
}

type setFunc func(s string) error

type setTuple struct {
	column  string
	setFunc setFunc
}

// datasetOrigin is a filesystem and the snapshot it was cloned from; origin is "-" when it is not a clone.
type datasetOrigin struct {
	dataset string
	origin  string
}

// poolMount is a filesystem and its mount point.
type poolMount struct {
	name       string
	mountpoint string
}

// EmptyPoolError defines an error when storage pool has no available elements.
type EmptyPoolError struct {
	dsType dsType
	pool   string
}

// NewEmptyPoolError creates a new EmptyPoolError.
func NewEmptyPoolError(dsType dsType, pool string) *EmptyPoolError {
	return &EmptyPoolError{dsType: dsType, pool: pool}
}

// Error prints a message describing EmptyPoolError.
func (e *EmptyPoolError) Error() string {
	return fmt.Sprintf(`no available %s for pool %q`, e.dsType, e.pool)
}

// Manager describes a filesystem manager for ZFS.
type Manager struct {
	runner    runners.Runner
	zfs       *zfscmd.Client
	cfgMu     sync.RWMutex
	config    Config
	mu        *sync.Mutex
	snapshots []resources.Snapshot
}

// Config defines configuration for ZFS filesystem manager.
type Config struct {
	Pool              *resources.Pool
	PreSnapshotSuffix string
	OSUsername        string
}

// NewFSManager creates a new Manager instance for ZFS. zfs commands run through the runner as argument
// vectors; the shell interface of the runner is used only for the ownership commands.
func NewFSManager(runner runners.CommandRunner, config Config) *Manager {
	m := Manager{
		runner:    runner,
		zfs:       zfscmd.New(runner),
		config:    config,
		mu:        &sync.Mutex{},
		snapshots: make([]resources.Snapshot, 0),
	}

	return &m
}

// Pool gets a storage pool.
func (m *Manager) Pool() *resources.Pool {
	m.cfgMu.RLock()
	defer m.cfgMu.RUnlock()

	return m.config.Pool
}

// Config returns a snapshot of the manager's configuration. UpdateConfig swaps the whole value,
// so the copy stays consistent after the lock is released; the pool it points to is shared on
// purpose, because its status is updated in place.
func (m *Manager) Config() Config {
	m.cfgMu.RLock()
	defer m.cfgMu.RUnlock()

	return m.config
}

// UpdateConfig updates the manager's configuration.
func (m *Manager) UpdateConfig(cfg Config) {
	m.cfgMu.Lock()
	m.config = cfg
	m.cfgMu.Unlock()
}

// CreateClone creates a new ZFS clone.
func (m *Manager) CreateClone(branchName, cloneName, snapshotID string, revision int) error {
	cloneMountName := m.Pool().CloneName(branchName, cloneName, revision)

	log.Dbg(cloneMountName)

	exists, err := m.cloneExists(cloneMountName)
	if err != nil {
		return fmt.Errorf("cannot check existence of clone: %w", err)
	}

	if exists && revision == branching.DefaultRevision {
		return fmt.Errorf("clone %q is already exists; skipping", cloneName)
	}

	cloneMountLocation := m.Pool().CloneLocation(branchName, cloneName, revision)
	cloneDataDir := m.Pool().ClonePath(branchName, cloneName, revision)

	cloneOptions := zfscmd.CreateOptions{Parents: true, Properties: map[string]string{mountpointColumn: cloneMountLocation}}

	if err := m.zfs.Clone(context.Background(), snapshotID, cloneMountName, cloneOptions); err != nil {
		return fmt.Errorf("zfs clone error: %w", err)
	}

	cmd := shellCommand(chownCloneCommand(cloneDataDir, cloneMountLocation, m.Config().OSUsername))

	log.Dbg(cmd)

	out, err := m.runner.Run(cmd)
	if err != nil {
		return errors.Wrapf(err, "failed to set clone ownership. Out: %v", out)
	}

	return nil
}

// IsReceivedSnapshot reports whether snapshotID was accepted via pull or push receive: it carries
// dle:received=true, or its dataset has a receive whose marking is not finished and the snapshot is
// above the createtxg recorded for it. A snapshot the engine itself takes on that dataset in the
// meantime is above it as well and counts as received.
func (m *Manager) IsReceivedSnapshot(snapshotID string) (bool, error) {
	// the pending receive is read first: its marker is cleared only after dle:received is set.
	pending, err := m.isAboveReceivePending(snapshotID)
	if err != nil || pending {
		return pending, err
	}

	val, err := m.zfs.GetValue(context.Background(), snapshotID, receivedProperty)
	if err != nil {
		if errors.Is(err, zfscmd.ErrNotFound) {
			return false, nil
		}

		return false, err
	}

	return strings.EqualFold(strings.TrimSpace(val), "true"), nil
}

// isAboveReceivePending reports whether the dataset of snapshotID carries dle:receive_pending of its
// own, and snapshotID was created after the transaction group it holds. A value inherited from a parent
// dataset says nothing about this dataset.
func (m *Manager) isAboveReceivePending(snapshotID string) (bool, error) {
	dataset, _, ok := strings.Cut(snapshotID, "@")
	if !ok {
		return false, nil
	}

	ctx := context.Background()

	properties, err := m.zfs.Get(ctx, zfscmd.GetOptions{
		Scope:      zfscmd.Scope{Targets: []string{dataset}},
		Properties: []string{receivePendingProperty},
		Sources:    []string{localSource},
	})
	if errors.Is(err, zfscmd.ErrNotFound) {
		return false, nil
	}

	if err != nil {
		return false, fmt.Errorf("failed to read %s of %s: %w", receivePendingProperty, dataset, err)
	}

	if len(properties) == 0 || properties[0].Value() == "" {
		return false, nil
	}

	pendingTXG, err := strconv.ParseUint(properties[0].Value(), txgBase, txgBitSize)
	if err != nil {
		return false, fmt.Errorf("unexpected %s value %q on %s", receivePendingProperty, properties[0].Value(), dataset)
	}

	created, err := m.zfs.GetValue(ctx, snapshotID, createTXGProperty)
	if errors.Is(err, zfscmd.ErrNotFound) {
		return false, nil
	}

	if err != nil {
		return false, fmt.Errorf("failed to read %s of %s: %w", createTXGProperty, snapshotID, err)
	}

	createTXG, err := strconv.ParseUint(created, txgBase, txgBitSize)
	if err != nil {
		return false, fmt.Errorf("unexpected %s value %q of %s", createTXGProperty, created, snapshotID)
	}

	return createTXG > pendingTXG, nil
}

// EnsureDataOwnership makes dataDir and its contents owned by the engine OS user, walking the tree
// only when it is not already owned by that user. Running it once while preparing a snapshot lets
// every clone created from that snapshot inherit correct ownership and skip the recursive walk.
//
// It skips ownership changes when the engine runs as root (which would clobber non-root postgres
// ownership on PGDATA) or when dataDir belongs to a live PostgreSQL instance (postmaster.pid present),
// such as a continuous-CDC target.
func (m *Manager) EnsureDataOwnership(dataDir string) error {
	osUsername := m.Config().OSUsername
	if osUsername == "" || osUsername == "root" {
		log.Dbg("Skip ensuring data ownership for root/empty OS user:", dataDir)
		return nil
	}

	if _, err := os.Stat(path.Join(dataDir, "postmaster.pid")); err == nil {
		log.Dbg("Skip ensuring data ownership for live PostgreSQL data directory:", dataDir)
		return nil
	}

	cmd := shellCommand(ensureOwnershipCommand(dataDir, osUsername))

	log.Dbg(cmd)

	out, err := m.runner.Run(cmd)
	if err != nil {
		return errors.Wrapf(err, "failed to ensure data ownership. Out: %v", out)
	}

	return nil
}

// shellCommand wraps a compound shell command into one simple command. The runner puts sudo in front of
// the line it is given, and sudo runs a program, not shell syntax such as an if statement.
func shellCommand(script string) string {
	return "bash -c " + runners.Quote(script)
}

// ownedByUserCondition returns a shell test that succeeds when path is owned by osUsername. The
// compared uid derives from osUsername, so the probe never disagrees with the chown that acts on it,
// and it runs through the same runner as the operation it guards. A failed uid lookup falls back to a
// non-numeric sentinel so that an unresolvable user never matches a missing path (empty == empty).
func ownedByUserCondition(path, osUsername string) string {
	return fmt.Sprintf("[ \"$(stat -c '%%u' '%s' 2>/dev/null)\" = \"$(id -u '%s' 2>/dev/null || echo nouid)\" ]",
		path, osUsername)
}

// chownCloneCommand builds the ownership step for a freshly created clone. A ZFS clone inherits file
// ownership from its origin snapshot, so when the clone data directory is already owned by the engine
// OS user the expensive recursive walk over the whole data directory is skipped and only the mount
// directory is adjusted; otherwise ownership is applied recursively. The data directory owner is a
// sound probe because every ownership change in the pipeline is applied recursively (uniform owner)
// and PostgreSQL gates startup on the data directory owner.
func chownCloneCommand(dataDir, mountLocation, osUsername string) string {
	return fmt.Sprintf("if %s; then chown '%s' '%s'; else chown -R '%s' '%s'; fi",
		ownedByUserCondition(dataDir, osUsername), osUsername, mountLocation, osUsername, mountLocation)
}

// ensureOwnershipCommand builds a command that recursively assigns ownership of dataDir to osUsername
// only when it is not already owned by that user.
func ensureOwnershipCommand(dataDir, osUsername string) string {
	return fmt.Sprintf("if ! %s; then chown -R '%s' '%s'; fi",
		ownedByUserCondition(dataDir, osUsername), osUsername, dataDir)
}

// DestroyClone destroys a ZFS clone.
func (m *Manager) DestroyClone(branchName, cloneName string, revision int) error {
	cloneMountName := m.Pool().CloneName(branchName, cloneName, revision)

	log.Dbg(cloneMountName)

	exists, err := m.cloneExists(cloneMountName)
	if err != nil {
		return errors.Wrap(err, "clone does not exist")
	}

	if !exists {
		log.Msg(fmt.Sprintf("clone %q is not exists; skipping", cloneMountName))
		return nil
	}

	cloneDataset := m.Pool().CloneDataset(branchName, cloneName)

	cloneOrigins, err := m.GetDatasetOrigins(cloneDataset)
	if err != nil {
		return fmt.Errorf("failed to check clone dataset %s: %w", cloneDataset, err)
	}

	if m.hasDependentSnapshots(cloneOrigins, cloneMountName) {
		log.Msg(fmt.Sprintf("clone %q has dependent snapshot; skipping", cloneMountName))
		return nil
	}

	// TODO: check pre-clone for physical mode.
	if len(cloneOrigins) <= branching.MinDatasetNumber {
		// There are no other revisions, so we can destroy the entire clone dataset.
		cloneMountName = cloneDataset
	}

	if err = m.zfs.Destroy(context.Background(), cloneMountName, zfscmd.DestroyChildren); err != nil {
		if strings.Contains(cloneName, "clone_pre") {
			return errors.Wrap(err, "failed to run command")
		}

		log.Dbg(err)
	}

	return nil
}

// GetDatasetOrigins returns the origin of the dataset and of every dataset below it, one entry per dataset.
// A dataset that is not a clone contributes "-", and a dataset that does not exist has no entries.
func (m *Manager) GetDatasetOrigins(cloneDataset string) ([]string, error) {
	records, err := m.zfs.List(context.Background(), zfscmd.ListOptions{
		Scope:   zfscmd.Scope{Targets: []string{cloneDataset}, Recursive: true},
		Columns: []string{originColumn},
	})
	if errors.Is(err, zfscmd.ErrNotFound) {
		return nil, nil
	}

	if err != nil {
		return nil, err
	}

	origins := make([]string, 0, len(records))

	for _, record := range records {
		origin, err := record.Raw(originColumn)
		if err != nil {
			return nil, err
		}

		origins = append(origins, origin)
	}

	return origins, nil
}

// GetActiveDatasets returns the snapshots of the pool whose names contain cloneDataset.
func (m *Manager) GetActiveDatasets(cloneDataset string) ([]string, error) {
	records, err := m.zfs.List(context.Background(), zfscmd.ListOptions{
		Scope:   snapshotsOf(m.Pool().Name),
		Columns: []string{nameColumn},
	})
	if err != nil {
		return nil, fmt.Errorf("failed to list snapshots of dataset %s: %w", cloneDataset, err)
	}

	datasetRegistry := make([]string, 0, len(records))

	for _, record := range records {
		name, err := record.Raw(nameColumn)
		if err != nil {
			return nil, err
		}

		if strings.Contains(name, cloneDataset) {
			datasetRegistry = append(datasetRegistry, name)
		}
	}

	return datasetRegistry, nil
}

func (m *Manager) hasDependentSnapshots(origins []string, cloneMountName string) bool {
	for _, name := range origins {
		if name == empty {
			continue
		}

		if strings.HasPrefix(name, cloneMountName) {
			log.Dbg(fmt.Sprintf("%s has dependent snapshot %s", cloneMountName, name))
			return true
		}
	}

	return false
}

// cloneExists checks whether a ZFS clone exists.
func (m *Manager) cloneExists(name string) (bool, error) {
	exists, err := m.zfs.Exists(context.Background(), name)
	if err != nil {
		return false, errors.Wrap(err, "failed to list clones")
	}

	return exists, nil
}

// ListClonesNames lists ZFS clones.
func (m *Manager) ListClonesNames() ([]string, error) {
	datasets, err := m.ListCloneDatasets()
	if err != nil {
		return nil, err
	}

	cloneNames := make([]string, 0, len(datasets))

	for _, dataset := range datasets {
		cloneNames = append(cloneNames, dataset.Name)
	}

	return util.Unique(cloneNames), nil
}

// ListCloneDatasets lists ZFS clone datasets of the pool with their branch and revision.
func (m *Manager) ListCloneDatasets() ([]thinclones.CloneDataset, error) {
	records, err := m.zfs.List(context.Background(), zfscmd.ListOptions{Columns: []string{nameColumn}})
	if err != nil {
		return nil, errors.Wrap(err, "failed to list clones")
	}

	datasets := []thinclones.CloneDataset{}
	branchPrefix := m.Pool().Name + "/" + branching.BranchDir + "/"

	for _, record := range records {
		name, err := record.Raw(nameColumn)
		if err != nil {
			return nil, err
		}

		bcr, found := strings.CutPrefix(name, branchPrefix)
		if !found {
			// It's a pool dataset, not a clone. Skip it.
			continue
		}

		dataset, ok := parseCloneDataset(bcr)
		if !ok {
			continue
		}

		datasets = append(datasets, dataset)
	}

	return datasets, nil
}

// parseCloneDataset parses the "branch/clone/rN" tail of a clone dataset name. Branch datasets,
// pre-snapshot clones and datasets without a revision segment are not clones.
func parseCloneDataset(bcr string) (thinclones.CloneDataset, bool) {
	segments := strings.Split(bcr, "/")

	if len(segments) != numCloneSegments {
		return thinclones.CloneDataset{}, false
	}

	branchName, cloneName := segments[0], segments[1]

	if cloneName == "" || strings.Contains(bcr, "_pre") {
		return thinclones.CloneDataset{}, false
	}

	revisionSegment, found := strings.CutPrefix(segments[2], "r")
	if !found {
		return thinclones.CloneDataset{}, false
	}

	revision, err := strconv.Atoi(revisionSegment)
	if err != nil {
		return thinclones.CloneDataset{}, false
	}

	return thinclones.CloneDataset{Branch: branchName, Name: cloneName, Revision: revision}, true
}

// CreateDataset creates a new dataset.
func (m *Manager) CreateDataset(datasetName string) error {
	if err := m.zfs.Create(context.Background(), datasetName, zfscmd.CreateOptions{Parents: true}); err != nil {
		return fmt.Errorf("failed to create dataset: %w", err)
	}

	return nil
}

// CreateSnapshot creates a new snapshot.
func (m *Manager) CreateSnapshot(poolSuffix, dataStateAt string) (string, error) {
	poolName := m.Pool().Name

	if poolSuffix != "" {
		poolName = util.GetPoolName(m.Pool().Name, poolSuffix)
	}

	originalDSA := dataStateAt

	if dataStateAt == "" {
		dataStateAt = time.Now().Format(util.DataStateAtFormat)
	}

	snapshotName := getSnapshotName(poolName, dataStateAt)

	snapshotList, err := m.listSnapshots(poolName)
	if err != nil {
		var emptyErr *EmptyPoolError
		if !errors.As(err, &emptyErr) {
			return "", fmt.Errorf("failed to get a snapshot list: %w", err)
		}
	}

	for _, entry := range snapshotList {
		if entry.Name == snapshotName {
			return "", thinclones.NewSnapshotExistsError(snapshotName)
		}
	}

	preSnapshotSuffix := m.Config().PreSnapshotSuffix
	properties := map[string]string{dataStateAtLabel: strings.TrimSuffix(dataStateAt, preSnapshotSuffix)}

	if originalDSA == "" {
		properties[isRoughStateAtLabel] = roughStateAtValue
	}

	// the properties are set by the command that creates the snapshot, so it never exists without them.
	if err := m.zfs.Snapshot(context.Background(), snapshotName, properties); err != nil {
		return "", errors.Wrap(err, "failed to create snapshot")
	}

	dataStateTime, err := util.ParseCustomTime(strings.TrimSuffix(dataStateAt, preSnapshotSuffix))
	if err != nil {
		return "", fmt.Errorf("failed to parse dataStateAt: %w", err)
	}

	branch := branching.ParseBranchNameFromSnapshot(snapshotName, poolName)
	if branch == "" {
		branch = branching.DefaultBranch
	}

	newSnapshot := resources.Snapshot{
		ID:          snapshotName,
		CreatedAt:   time.Now(),
		DataStateAt: dataStateTime,
		Pool:        m.Pool().Name,
		Branch:      branch,
	}

	if !strings.HasSuffix(snapshotName, preSnapshotSuffix) {
		m.addSnapshotToList(newSnapshot)

		log.Dbg("New snapshot:", newSnapshot)

		m.RefreshSnapshotList()
	}

	return snapshotName, nil
}

// getSnapshotName builds a snapshot name.
func getSnapshotName(pool, dataStateAt string) string {
	return fmt.Sprintf("%s@snapshot_%s", pool, dataStateAt)
}

// DestroySnapshot destroys the snapshot.
func (m *Manager) DestroySnapshot(snapshotName string, opts thinclones.DestroyOptions) error {
	rel, err := m.detectBranching(snapshotName)
	if err != nil {
		return fmt.Errorf("failed to inspect snapshot properties: %w", err)
	}

	scope := zfscmd.DestroyTarget

	if opts.Force {
		scope = zfscmd.DestroyDependents
	}

	if err := m.zfs.Destroy(context.Background(), snapshotName, scope); err != nil {
		return fmt.Errorf("failed to destroy snapshot: %w", err)
	}

	if rel != nil {
		if err := m.moveBranchPointer(rel, snapshotName); err != nil {
			return err
		}
	}

	m.removeSnapshotFromList(snapshotName)

	return nil
}

// DestroyDataset destroys dataset with all dependent objects.
func (m *Manager) DestroyDataset(dataset string) error {
	if err := m.zfs.Destroy(context.Background(), dataset, zfscmd.DestroyDependents); err != nil {
		return fmt.Errorf("failed to destroy dataset: %w", err)
	}

	return nil
}

// DestroyBranchDataset recursively destroys a branch dataset and everything nested under it:
// its commit snapshots and the residual committed-snapshot clone datasets that DestroyClone
// deliberately leaves behind (<pool>/branch/<name>/<clone>/r<n>). Those residuals belong to
// the branch and must be swept. The recursive destroy has no ZFS backstop against removing a
// live clone, so callers must run it under the clone-deletion lock (WithBranchDeletionLock),
// which atomically guarantees no registered clone depends on the branch's snapshots before
// the destroy proceeds.
func (m *Manager) DestroyBranchDataset(branchDataset string) error {
	return m.DestroyDataset(branchDataset)
}

type snapshotRelation struct {
	parent string
	branch string
}

// detectBranching returns the parent and the branch of a snapshot, or nil when either is not set.
func (m *Manager) detectBranching(snapshotName string) (*snapshotRelation, error) {
	records, err := m.zfs.List(context.Background(), zfscmd.ListOptions{
		Scope:   zfscmd.Scope{Targets: []string{snapshotName}},
		Columns: []string{parentProp, branchProp},
	})
	if err != nil {
		return nil, errors.Wrap(err, "failed to read snapshot relations")
	}

	if len(records) != 1 {
		return nil, nil
	}

	row := records[0].Reader()
	parent, branch := row.Value(parentProp), row.Value(branchProp)

	if err := row.Err(); err != nil {
		return nil, err
	}

	if parent == "" || branch == "" {
		return nil, nil
	}

	return &snapshotRelation{parent: parent, branch: branch}, nil
}

func (m *Manager) moveBranchPointer(rel *snapshotRelation, snapshotName string) error {
	if rel == nil {
		return nil
	}

	if err := m.DeleteChildProp(snapshotName, rel.parent); err != nil {
		return fmt.Errorf("failed to delete a child property from snapshot %s: %w", rel.parent, err)
	}

	parentProperties, err := m.GetSnapshotProperties(rel.parent)
	if err != nil {
		return fmt.Errorf("failed to get parent snapshot properties: %w", err)
	}

	if parentProperties.Root == rel.branch {
		if err := m.DeleteRootProp(rel.branch, rel.parent); err != nil {
			return fmt.Errorf("failed to delete root property: %w", err)
		}
	} else {
		if err := m.AddBranchProp(rel.branch, rel.parent); err != nil {
			return fmt.Errorf("failed to set branch property to snapshot %s: %w", rel.parent, err)
		}
	}

	return nil
}

// checkDependentClones returns the comma-separated clones of a snapshot, empty when there are none.
func (m *Manager) checkDependentClones(snapshotName string) (string, error) {
	records, err := m.zfs.List(context.Background(), zfscmd.ListOptions{
		Scope:   snapshotScope(snapshotName),
		Columns: []string{clonesColumn},
	})
	if err != nil {
		return "", fmt.Errorf("failed to list dependent clones: %w", err)
	}

	if len(records) != 1 {
		return "", fmt.Errorf("expected one snapshot %s, zfs listed %d", snapshotName, len(records))
	}

	return records[0].Value(clonesColumn)
}

// CleanupSnapshots destroys old snapshots considering retention limit and related clones.
// It returns the names of the destroyed snapshots.
func (m *Manager) CleanupSnapshots(retentionLimit int, mode models.RetrievalMode) ([]string, error) {
	origins, err := m.listDatasetOrigins()
	if err != nil {
		return nil, errors.Wrap(err, "failed to list datasets")
	}

	busySnapshots := m.getBusySnapshotList(origins)

	branchHeads, err := m.getBranchHeadSnapshots()
	if err != nil {
		return nil, fmt.Errorf("failed to determine protected snapshots: %w", err)
	}

	busySnapshots = append(busySnapshots, branchHeads...)

	protectedSnapshots, err := m.getProtectedSnapshots()
	if err != nil {
		return nil, err
	}

	busySnapshots = append(busySnapshots, protectedSnapshots...)

	snapshotNames, err := m.listSnapshotsOldestFirst()
	if err != nil {
		return nil, errors.Wrap(err, "failed to list snapshots")
	}

	expired := selectExpiredSnapshots(retentionRequest{
		snapshots: snapshotNames,
		limit:     retentionLimit,
		physical:  mode == models.Physical,
		busy:      busySnapshots,
	})

	destroyed, err := m.destroySnapshots(expired)
	if err != nil {
		return destroyed, errors.Wrap(err, "failed to clean up snapshots")
	}

	if err := m.cleanupEmptyDatasets(origins); err != nil {
		return destroyed, fmt.Errorf("failed to clean up empty datasets: %w", err)
	}

	m.RefreshSnapshotList()

	firstSnapshotID := ""

	m.mu.Lock()
	if l := len(m.snapshots); l > 0 {
		firstSnapshotID = m.snapshots[l-1].ID
	}
	m.mu.Unlock()

	m.reviewParentProperty(firstSnapshotID)

	return destroyed, nil
}

// listDatasetOrigins lists the filesystems of the pool with their origins.
func (m *Manager) listDatasetOrigins() ([]datasetOrigin, error) {
	records, err := m.zfs.List(context.Background(), zfscmd.ListOptions{
		Scope:   zfscmd.Scope{Targets: []string{m.Pool().Name}, Recursive: true},
		Columns: []string{nameColumn, originColumn},
	})
	if err != nil {
		return nil, err
	}

	origins := make([]datasetOrigin, 0, len(records))

	for _, record := range records {
		row := record.Reader()
		origins = append(origins, datasetOrigin{dataset: row.Raw(nameColumn), origin: row.Raw(originColumn)})

		if err := row.Err(); err != nil {
			return nil, err
		}
	}

	return origins, nil
}

// listSnapshotsOldestFirst lists the snapshots of the pool ordered by data state time, then by creation time.
func (m *Manager) listSnapshotsOldestFirst() ([]string, error) {
	records, err := m.zfs.List(context.Background(), zfscmd.ListOptions{
		Scope:   snapshotsOf(m.Pool().Name),
		Columns: []string{nameColumn},
		Sort:    []zfscmd.SortKey{{Property: dataStateAtLabel}, {Property: creationColumn}},
	})
	if err != nil {
		return nil, err
	}

	names := make([]string, 0, len(records))

	for _, record := range records {
		name, err := record.Raw(nameColumn)
		if err != nil {
			return nil, err
		}

		names = append(names, name)
	}

	return names, nil
}

// retentionRequest describes one retention cleanup.
type retentionRequest struct {
	// snapshots are all snapshots of the pool, oldest first.
	snapshots []string
	// limit is the number of newest candidates to keep.
	limit int
	// physical restricts the candidates to the snapshots taken in physical mode.
	physical bool
	// busy are the snapshots that must survive: clone origins, branch heads and protected snapshots.
	busy []string
}

// selectExpiredSnapshots returns the snapshots a retention cleanup destroys, oldest first.
// A snapshot whose name contains the clone marker and a checkpoint are never candidates. The newest limit
// candidates are kept, and of the rest every snapshot whose name contains a busy name is kept as well.
// A negative limit is not a retention setting and destroys nothing.
func selectExpiredSnapshots(req retentionRequest) []string {
	if req.limit < 0 {
		return nil
	}

	candidates := make([]string, 0, len(req.snapshots))

	for _, name := range req.snapshots {
		if strings.Contains(name, cloneMarker) || IsCheckpointSnapshot(name) {
			continue
		}

		if req.physical && !strings.HasSuffix(name, physicalSnapshotSuffix) {
			continue
		}

		candidates = append(candidates, name)
	}

	outdated := len(candidates) - req.limit
	if outdated <= 0 {
		return nil
	}

	expired := make([]string, 0, outdated)

	for _, name := range candidates[:outdated] {
		if !containsAny(name, req.busy) {
			expired = append(expired, name)
		}
	}

	return expired
}

func containsAny(name string, fragments []string) bool {
	for _, fragment := range fragments {
		if fragment != "" && strings.Contains(name, fragment) {
			return true
		}
	}

	return false
}

// destroySnapshots destroys every snapshot with its dependents. A failure does not stop the rest;
// the destroyed names are returned together with the joined failures.
func (m *Manager) destroySnapshots(snapshotNames []string) ([]string, error) {
	destroyed := make([]string, 0, len(snapshotNames))

	var failures []error

	for _, name := range snapshotNames {
		if err := m.zfs.Destroy(context.Background(), name, zfscmd.DestroyDependents); err != nil {
			failures = append(failures, err)
			continue
		}

		destroyed = append(destroyed, name)
	}

	return destroyed, stderrors.Join(failures...)
}

func (m *Manager) reviewParentProperty(snapshotID string) {
	if snapshotID == "" {
		return
	}

	parent, err := m.getProperty(parentProp, snapshotID)
	if err != nil {
		log.Err("failed to review parent property:", err)

		return
	}

	if parent == "" {
		return
	}

	_, err = m.GetSnapshotProperties(parent)
	if err == nil {
		return
	}

	if !errors.Is(err, zfscmd.ErrNotFound) {
		log.Err("failed to review parent property:", err)

		return
	}

	// parent snapshot not found, clean up the property.
	if err = m.setParent("", snapshotID); err != nil {
		log.Err(err)
	}
}

func (m *Manager) cleanupEmptyDatasets(origins []datasetOrigin) error {
	datasetsToRemove := m.getEmptyDatasets(origins)

	for _, dataset := range datasetsToRemove {
		log.Dbg("Remove empty dataset: ", dataset)

		if err := m.DestroyDataset(dataset); err != nil {
			return fmt.Errorf("failed to destroy dataset %s: %w", dataset, err)
		}
	}

	return nil
}

func (m *Manager) getEmptyDatasets(origins []datasetOrigin) []string {
	allDatasets := make(map[string]struct{})
	emptyDatasets := []string{}

	for _, entry := range origins {
		dataset := entry.dataset
		origin := entry.origin

		// Skip branch datasets (only process clones)
		// <pool_name>/branch/<branch_name>/<clone_name>/r<number>
		pathParts := strings.Split(dataset, "/")
		if len(pathParts) <= 3 || pathParts[1] != branching.BranchDir {
			continue
		}

		allDatasets[dataset] = struct{}{}

		if origin == empty {
			emptyDatasets = append(emptyDatasets, dataset)
		}
	}

	// Find empty datasets without children
	datasetsToRemove := []string{}

	for _, dataset := range emptyDatasets {
		hasChild := false
		prefix := dataset + "/"

		for other := range allDatasets {
			if strings.HasPrefix(other, prefix) {
				hasChild = true
				break
			}
		}

		if !hasChild {
			datasetsToRemove = append(datasetsToRemove, dataset)
		}
	}

	// Sort by depth (the deepest first) to avoid conflicts
	sort.Slice(datasetsToRemove, func(i, j int) bool {
		return strings.Count(datasetsToRemove[i], "/") > strings.Count(datasetsToRemove[j], "/")
	})

	return datasetsToRemove
}

// getBusySnapshotList returns the snapshots that clones and branches depend on. Starting at the origin of
// every dataset other than a system pre-clone, it walks the origin chain upward (snapshot, its dataset,
// that dataset's origin) and marks every snapshot on the path busy. A system pre-clone is a dataset under
// <pool>/branch/main/clone_pre_* (<pool>/clone_pre_* on pools created before data branching) whose origin
// is a pre-snapshot. The origin check keeps a user clone whose ID starts with clone_pre_ a dependent.
// A pre-clone on the path leads to its own pre-snapshot, so a pre-snapshot is busy only while a clone
// or branch depends on it, and one without dependents stays eligible for retention.
func (m *Manager) getBusySnapshotList(origins []datasetOrigin) []string {
	systemDatasetPrefix := fmt.Sprintf("%s/%s/%s/clone_pre_", m.Pool().Name, branching.BranchDir, branching.DefaultBranch)
	legacySystemDatasetPrefix := m.Pool().Name + "/clone_pre_"

	originByDataset := make(map[string]string, len(origins))
	dependentDatasets := []string{}

	for _, entry := range origins {
		if entry.origin == empty {
			continue
		}

		originByDataset[entry.dataset] = entry.origin

		hasSystemName := strings.HasPrefix(entry.dataset, systemDatasetPrefix) ||
			strings.HasPrefix(entry.dataset, legacySystemDatasetPrefix)
		isSystemDataset := hasSystemName && strings.HasSuffix(entry.origin, physicalSnapshotSuffix)

		if !isSystemDataset {
			dependentDatasets = append(dependentDatasets, entry.dataset)
		}
	}

	visited := make(map[string]struct{})
	busySnapshots := []string{}

	for _, dataset := range dependentDatasets {
		snapshot, ok := originByDataset[dataset]

		for ok {
			if _, seen := visited[snapshot]; seen {
				break
			}

			busySnapshots = append(busySnapshots, snapshot)
			visited[snapshot] = struct{}{}

			originDataset, _, _ := strings.Cut(snapshot, "@")
			snapshot, ok = originByDataset[originDataset]
		}
	}

	return busySnapshots
}

// getBranchHeadSnapshots returns branch head snapshots and their upstream origin snapshots.
// This prevents cleanup from destroying snapshots that serve as branch heads or
// pre-snapshots whose clone chains contain branch heads.
func (m *Manager) getBranchHeadSnapshots() ([]string, error) {
	branches, err := m.listBranches()
	if err != nil {
		return nil, fmt.Errorf("failed to list branches for cleanup protection: %w", err)
	}

	protected := make([]string, 0, len(branches))

	for _, snapshotID := range branches {
		protected = append(protected, snapshotID)

		dataset, _, found := strings.Cut(snapshotID, "@")
		if !found {
			continue
		}

		origin, err := m.zfs.GetValue(context.Background(), dataset, originColumn)
		if err != nil {
			log.Dbg("failed to get origin for dataset", dataset, ":", err)
			continue
		}

		if origin != "" {
			protected = append(protected, origin)
		}
	}

	return protected, nil
}

// getProtectedSnapshots returns names of snapshots with a locally-set, currently-active
// dle:protected_till. Only local values count (inherited branch-dataset protection must not
// over-protect every snapshot under it), and an expired or malformed value does not protect.
func (m *Manager) getProtectedSnapshots() ([]string, error) {
	protection, err := m.ListProtection()
	if err != nil {
		return nil, fmt.Errorf("failed to list protected snapshots: %w", err)
	}

	protected := make([]string, 0, len(protection))

	for name, props := range protection {
		if models.ProtectedTillActive(props.ProtectedTill) {
			protected = append(protected, name)
		}
	}

	return protected, nil
}

// GetSessionState returns a state of a session.
func (m *Manager) GetSessionState(branch, name string) (*resources.SessionState, error) {
	entries, err := m.listFilesystems(m.Pool().Name)
	if err != nil {
		return nil, errors.Wrap(err, "failed to list filesystems")
	}

	var sEntry *ListEntry

	entryName := branching.CloneDataset(m.Pool().Name, branch, name)

	for _, entry := range entries {
		if entry.Name == entryName {
			sEntry = entry
			break
		}
	}

	if sEntry == nil {
		return nil, errors.New("cannot get session state: specified ZFS pool does not exist")
	}

	state := &resources.SessionState{
		CloneDiffSize:     sEntry.Used,
		LogicalReferenced: sEntry.LogicalReferenced,
	}

	return state, nil
}

// GetBatchSessionState returns session states for multiple clones in a single ZFS query.
func (m *Manager) GetBatchSessionState(requests []resources.SessionStateRequest) (map[string]resources.SessionState, error) {
	entries, err := m.listFilesystems(m.Pool().Name)
	if err != nil {
		return nil, fmt.Errorf("failed to list filesystems: %w", err)
	}

	entryMap := make(map[string]*ListEntry, len(entries))
	for _, entry := range entries {
		entryMap[entry.Name] = entry
	}

	sessionStates := make(map[string]resources.SessionState, len(requests))

	for _, req := range requests {
		entryName := branching.CloneDataset(m.Pool().Name, req.Branch, req.CloneID)

		if entry, ok := entryMap[entryName]; ok {
			sessionStates[req.CloneID] = resources.SessionState{
				CloneDiffSize:     entry.Used,
				LogicalReferenced: entry.LogicalReferenced,
			}
		}
	}

	return sessionStates, nil
}

// GetFilesystemState returns a disk state.
func (m *Manager) GetFilesystemState() (models.FileSystem, error) {
	parts := strings.SplitN(m.Pool().Name, "/", 2)
	if len(parts) == 0 {
		return models.FileSystem{}, errors.New("failed to get a storage pool name")
	}

	parentPool := parts[0]

	entries, err := m.listFilesystems(parentPool)
	if err != nil {
		return models.FileSystem{}, errors.Wrap(err, "failed to list filesystems")
	}

	var parentPoolEntry, poolEntry *ListEntry

	for _, entry := range entries {
		if entry.Name == parentPool {
			parentPoolEntry = entry
		}

		if entry.Name == m.Pool().Name {
			poolEntry = entry
		}

		if parentPoolEntry != nil && poolEntry != nil {
			break
		}
	}

	if parentPoolEntry == nil || poolEntry == nil {
		return models.FileSystem{}, errors.New("cannot get disk state: pool entries not found")
	}

	fileSystem := models.FileSystem{
		Mode:            PoolMode,
		Size:            parentPoolEntry.Available + parentPoolEntry.Used,
		Free:            poolEntry.Available,
		Used:            poolEntry.Used,
		UsedBySnapshots: poolEntry.UsedBySnapshots,
		UsedByClones:    poolEntry.UsedByChildren,
		DataSize:        poolEntry.LogicalReferenced,
		CompressRatio:   poolEntry.CompressRatio,
	}

	return fileSystem, nil
}

// SnapshotList returns a copy of the snapshot list. The copy matters: removeSnapshotFromList
// shifts the internal slice in place under m.mu, so a caller iterating the internal slice would
// race with a snapshot destruction.
func (m *Manager) SnapshotList() []resources.Snapshot {
	m.mu.Lock()
	defer m.mu.Unlock()

	return slices.Clone(m.snapshots)
}

// RefreshSnapshotList updates the list of snapshots.
func (m *Manager) RefreshSnapshotList() {
	snapshots, err := m.getSnapshots()

	var emptyPoolError *EmptyPoolError
	if err != nil && !errors.As(err, &emptyPoolError) {
		log.Err("failed to refresh snapshot list: ", err)
		return
	}

	m.mu.Lock()
	m.snapshots = snapshots
	m.mu.Unlock()
}

func (m *Manager) getSnapshots() ([]resources.Snapshot, error) {
	cfg := m.Config()
	poolName := cfg.Pool.Name

	entries, err := m.listSnapshots(poolName)
	if err != nil {
		return nil, fmt.Errorf("failed to list snapshots: %w", err)
	}

	snapshots := make([]resources.Snapshot, 0, len(entries))

	for _, entry := range entries {
		// Filter pre-snapshots, they will not be allowed to be used for cloning.
		if strings.HasSuffix(entry.Name, cfg.PreSnapshotSuffix) {
			continue
		}

		// checkpoints belong to a single clone and are not sources for new clones.
		if IsCheckpointSnapshot(entry.Name) {
			continue
		}

		branch := entry.Branch

		if branch == empty {
			if parsedBranch := branching.ParseBranchNameFromSnapshot(entry.Name, poolName); parsedBranch != "" {
				branch = parsedBranch
			} else {
				branch = branching.DefaultBranch
			}
		}

		snapshot := resources.Snapshot{
			ID:                entry.Name,
			CreatedAt:         entry.Creation,
			DataStateAt:       entry.DataStateAt,
			Used:              entry.Used,
			LogicalReferenced: entry.LogicalReferenced,
			Pool:              poolName,
			Branch:            branch,
			Message:           entry.Message,
		}

		snapshots = append(snapshots, snapshot)
	}

	return snapshots, nil
}

func (m *Manager) addSnapshotToList(snapshot resources.Snapshot) {
	m.mu.Lock()
	m.snapshots = append([]resources.Snapshot{snapshot}, m.snapshots...)
	m.mu.Unlock()
}

func (m *Manager) removeSnapshotFromList(snapshotName string) {
	m.mu.Lock()

	for i, snapshot := range m.snapshots {
		if snapshot.ID == snapshotName {
			m.snapshots = append((m.snapshots)[:i], (m.snapshots)[i+1:]...)

			break
		}
	}

	m.mu.Unlock()
}

// ListFilesystems lists ZFS file systems (clones, pools).
func (m *Manager) listFilesystems(pool string) ([]*ListEntry, error) {
	filter := snapshotFilter{
		fields:  defaultFields,
		sorting: defaultSorting,
		pool:    pool,
		dsType:  fileSystemType,
	}

	return m.listDetails(filter)
}

// ListSnapshots lists ZFS snapshots.
func (m *Manager) listSnapshots(pool string) ([]*ListEntry, error) {
	filter := snapshotFilter{
		fields:  defaultFields,
		sorting: defaultSorting,
		pool:    pool,
		dsType:  snapshotType,
	}

	listEntries, err := m.listDetails(filter)
	if err != nil {
		return nil, err
	}

	m.calculateEntrySize(listEntries)

	return listEntries, err
}
func (m *Manager) calculateEntrySize(listEntries []*ListEntry) {
	// TODO: The `go-libzfs` library might be useful to avoid a lot of command actions: https://github.com/bicomsystems/go-libzfs
	const preCloneParts = 2

	for _, entry := range listEntries {
		// Extract the pre-clone name.
		splitEntry := strings.SplitN(entry.Name, "@", preCloneParts)
		if len(splitEntry) < preCloneParts {
			continue
		}

		preClone := splitEntry[0]

		if !strings.Contains(preClone, "_pre") {
			continue
		}

		// Get the pre-clone origin.
		preSnapshot, err := m.zfs.GetValue(context.Background(), preClone, originColumn)
		if err != nil {
			log.Err("failed to get pre-clone origin", err.Error())
			continue
		}

		if preSnapshot == "" {
			continue
		}

		// Get the pre-snapshot size.
		sizeStr, err := m.zfs.GetValue(context.Background(), preSnapshot, usedColumn)
		if err != nil {
			log.Err("failed to get pre-snapshot size:", err.Error())
			continue
		}

		usedByPreSnapshot, err := util.ParseBytes(sizeStr)
		if err != nil {
			log.Err("cannot parse the extracted size of a pre-snapshot:", err)
			continue
		}

		entry.Used += usedByPreSnapshot
	}
}

// listDetails lists the datasets the filter selects. Sizes are exact byte counts and times are epoch seconds.
func (m *Manager) listDetails(filter snapshotFilter) ([]*ListEntry, error) {
	records, err := m.zfs.List(context.Background(), filter.listOptions())
	if err != nil {
		return nil, errors.Wrap(err, "failed to list details")
	}

	if len(records) == 0 {
		return nil, NewEmptyPoolError(filter.dsType, filter.pool)
	}

	entries := make([]*ListEntry, 0, len(records))

	for _, record := range records {
		row := record.Reader()
		zfsListEntry := &ListEntry{
			Name:       row.Raw(nameColumn),
			MountPoint: row.Raw(mountpointColumn),
			Type:       row.Raw(typeColumn),
			Origin:     row.Raw(originColumn),
			Branch:     row.Raw(branchProp),
		}

		if err := row.Err(); err != nil {
			return nil, err
		}

		setRules := []setTuple{
			{column: usedColumn, setFunc: zfsListEntry.setUsed},
			{column: compressRatioColumn, setFunc: zfsListEntry.setCompressRatio},
			{column: availableColumn, setFunc: zfsListEntry.setAvailable},
			{column: creationColumn, setFunc: zfsListEntry.setCreation},
			{column: referencedColumn, setFunc: zfsListEntry.setReferenced},
			{column: logicalReferencedColumn, setFunc: zfsListEntry.setLogicalReferenced},
			{column: logicalUsedColumn, setFunc: zfsListEntry.setLogicalUsed},
			{column: usedBySnapshotsColumn, setFunc: zfsListEntry.setUsedBySnapshots},
			{column: usedByChildrenColumn, setFunc: zfsListEntry.setUsedByChildren},
			{column: dataStateAtLabel, setFunc: zfsListEntry.setDataStateAt},
			{column: messageProp, setFunc: zfsListEntry.setMessage},
		}

		for _, rule := range setRules {
			value, err := record.Value(rule.column)
			if err != nil {
				return nil, err
			}

			if value == "" {
				continue
			}

			if err := rule.setFunc(value); err != nil {
				return nil, fmt.Errorf("cannot parse %s %q of %s: %w", rule.column, value, zfsListEntry.Name, err)
			}
		}

		entries = append(entries, zfsListEntry)
	}

	return entries, nil
}

func (z *ListEntry) setUsed(field string) error {
	used, err := util.ParseBytes(field)
	if err != nil {
		return err
	}

	z.Used = used

	return nil
}

func (z *ListEntry) setCompressRatio(field string) error {
	ratioStr := strings.ReplaceAll(field, "x", "")

	compressRatio, err := strconv.ParseFloat(ratioStr, 64)
	if err != nil {
		return err
	}

	z.CompressRatio = compressRatio

	return nil
}

func (z *ListEntry) setAvailable(field string) error {
	available, err := util.ParseBytes(field)
	if err != nil {
		return err
	}

	z.Available = available

	return nil
}

func (z *ListEntry) setCreation(field string) error {
	creation, err := util.ParseUnixTime(field)
	if err != nil {
		return err
	}

	z.Creation = creation

	return nil
}

func (z *ListEntry) setReferenced(field string) error {
	referenced, err := util.ParseBytes(field)
	if err != nil {
		return err
	}

	z.Referenced = referenced

	return nil
}

func (z *ListEntry) setLogicalReferenced(field string) error {
	logicalReferenced, err := util.ParseBytes(field)
	if err != nil {
		return err
	}

	z.LogicalReferenced = logicalReferenced

	return nil
}

func (z *ListEntry) setLogicalUsed(field string) error {
	logicalUsed, err := util.ParseBytes(field)
	if err != nil {
		return err
	}

	z.LogicalUsed = logicalUsed

	return nil
}

func (z *ListEntry) setUsedBySnapshots(field string) error {
	usedBySnapshots, err := util.ParseBytes(field)
	if err != nil {
		return err
	}

	z.UsedBySnapshots = usedBySnapshots

	return nil
}

func (z *ListEntry) setUsedByChildren(field string) error {
	usedByChildren, err := util.ParseBytes(field)
	if err != nil {
		return err
	}

	z.UsedByChildren = usedByChildren

	return nil
}

func (z *ListEntry) setDataStateAt(field string) error {
	stateAt, err := util.ParseCustomTime(field)
	if err != nil {
		return err
	}

	z.DataStateAt = stateAt

	return nil
}

func (z *ListEntry) setMessage(field string) error {
	if field == empty || field == "" {
		z.Message = field
		return nil
	}

	decoded, err := base64.StdEncoding.DecodeString(field)
	if err != nil {
		return err
	}

	z.Message = string(decoded)

	return nil
}

// PoolMappings provides a mapping of pool name and mount point directory.
// Filesystems whose name or mount point contains preSnapshotSuffix are left out.
func PoolMappings(runner runners.StreamRunner, mountDir, preSnapshotSuffix string) (map[string]string, error) {
	records, err := zfscmd.New(runner).List(context.Background(), zfscmd.ListOptions{
		Scope:   zfscmd.Scope{Types: []zfscmd.DatasetType{zfscmd.TypeFilesystem}},
		Columns: []string{nameColumn, mountpointColumn},
	})
	if err != nil {
		return nil, errors.Wrap(err, "failed to list pools")
	}

	mounts := make([]poolMount, 0, len(records))

	for _, record := range records {
		row := record.Reader()
		mount := poolMount{name: row.Raw(nameColumn), mountpoint: row.Raw(mountpointColumn)}

		if err := row.Err(); err != nil {
			return nil, err
		}

		if preSnapshotSuffix != "" && strings.Contains(mount.name+" "+mount.mountpoint, preSnapshotSuffix) {
			continue
		}

		mounts = append(mounts, mount)
	}

	return mapPoolMounts(mounts, mountDir), nil
}

// mapPoolMounts maps the directory of every pool mounted directly under mountDir to the pool name.
func mapPoolMounts(mounts []poolMount, mountDir string) map[string]string {
	poolMappings := make(map[string]string)

	for _, mount := range mounts {
		// Select pools from the first nested level.
		trimPrefix := strings.TrimPrefix(mount.mountpoint, mountDir)
		poolDir := strings.Trim(trimPrefix, "/")
		baseDir := path.Base(mount.mountpoint)

		if poolDir == "" || baseDir != poolDir {
			continue
		}

		poolMappings[poolDir] = mount.name
	}

	return poolMappings
}
