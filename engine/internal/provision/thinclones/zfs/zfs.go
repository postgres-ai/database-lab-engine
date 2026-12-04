/*
2019 © Postgres.ai
*/

// Package zfs provides an interface to work with ZFS.
package zfs

import (
	"encoding/base64"
	"fmt"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/pkg/errors"

	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/resources"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/runners"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/thinclones"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/log"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/util"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/util/branching"
)

const (
	headerOffset        = 1
	dataStateAtLabel    = "dblab:datastateat"
	isRoughStateAtLabel = "dblab:isroughdsa"

	// physicalSnapshotSuffix ends the names of the pre-snapshots that system pre-clones are created from.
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
	field   string
	setFunc setFunc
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

// NewFSManager creates a new Manager instance for ZFS.
func NewFSManager(runner runners.Runner, config Config) *Manager {
	m := Manager{
		runner:    runner,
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

	cmd := fmt.Sprintf("zfs clone -p -o mountpoint=%s %s %s && %s",
		cloneMountLocation, snapshotID, cloneMountName,
		chownCloneCommand(cloneDataDir, cloneMountLocation, m.Config().OSUsername))

	log.Dbg(cmd)

	out, err := m.runner.Run(cmd)
	if err != nil {
		return errors.Wrapf(err, "zfs clone error. Out: %v", out)
	}

	return nil
}

// EnsureDataOwnership makes dataDir and its contents owned by the engine OS user, walking the tree
// only when it is not already owned by that user. Running it once while preparing a snapshot lets
// every clone created from that snapshot inherit correct ownership and skip the recursive walk.
func (m *Manager) EnsureDataOwnership(dataDir string) error {
	cmd := ensureOwnershipCommand(dataDir, m.Config().OSUsername)

	log.Dbg(cmd)

	out, err := m.runner.Run(cmd)
	if err != nil {
		return errors.Wrapf(err, "failed to ensure data ownership. Out: %v", out)
	}

	return nil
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
	cloneOrigins := m.GetDatasetOrigins(cloneDataset)

	if m.hasDependentSnapshots(cloneOrigins, cloneMountName) {
		log.Msg(fmt.Sprintf("clone %q has dependent snapshot; skipping", cloneMountName))
		return nil
	}

	// TODO: check pre-clone for physical mode.
	if len(cloneOrigins) <= branching.MinDatasetNumber {
		// There are no other revisions, so we can destroy the entire clone dataset.
		cloneMountName = cloneDataset
	}

	// Delete the clone and all snapshots and clones depending on it.
	// TODO(anatoly): right now, we are using this function only for
	// deleting thin clones created by users. If we are going to use
	// this function to delete clones used during the preparation
	// of baseline snapshots, we need to omit `-R`, to avoid
	// unexpected deletion of users' clones.
	cmd := fmt.Sprintf("zfs destroy -r %s", cloneMountName)

	if _, err = m.runner.Run(cmd); err != nil {
		if strings.Contains(cloneName, "clone_pre") {
			return errors.Wrap(err, "failed to run command")
		}

		log.Dbg(err)
	}

	return nil
}

func (m *Manager) GetDatasetOrigins(cloneDataset string) []string {
	listZfsClonesCmd := "zfs list -H -o origin -r " + cloneDataset

	out, err := m.runner.Run(listZfsClonesCmd, false)
	if err != nil {
		log.Warn(fmt.Sprintf("failed to check clone dataset %s: %v", cloneDataset, err))
		return nil
	}

	lines := strings.Split(strings.TrimSpace(out), "\n")

	return lines
}

func (m *Manager) GetActiveDatasets(cloneDataset string) ([]string, error) {
	listZfsClonesCmd := fmt.Sprintf("zfs list -t snapshot -H -o name -r %s | grep %s", m.Pool().Name, cloneDataset)

	out, err := m.runner.Run(listZfsClonesCmd, false)
	if err != nil {
		log.Dbg(fmt.Sprintf("no active datasets %s: %v", cloneDataset, err))
	}

	lines := strings.Split(strings.TrimSpace(out), "\n")

	datasetRegistry := make([]string, 0, len(lines))

	for _, line := range lines {
		name := strings.TrimSpace(line)
		if name == "" || name == empty {
			continue
		}

		datasetRegistry = append(datasetRegistry, name)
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
	listZfsClonesCmd := "zfs list -r " + m.Pool().Name

	out, err := m.runner.Run(listZfsClonesCmd, false)
	if err != nil {
		return false, errors.Wrap(err, "failed to list clones")
	}

	return strings.Contains(out, name), nil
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
	listZfsClonesCmd := "zfs list -o name -H"

	cmdOutput, err := m.runner.Run(listZfsClonesCmd, false)
	if err != nil {
		return nil, errors.Wrap(err, "failed to list clones")
	}

	datasets := []thinclones.CloneDataset{}
	branchPrefix := m.Pool().Name + "/" + branching.BranchDir + "/"

	for _, line := range strings.Split(strings.TrimSpace(cmdOutput), "\n") {
		bcr, found := strings.CutPrefix(line, branchPrefix)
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
	datasetCmd := fmt.Sprintf("zfs create -p %s", datasetName)

	cmdOutput, err := m.runner.Run(datasetCmd)
	if err != nil {
		log.Dbg(cmdOutput)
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

	cmd := fmt.Sprintf("zfs snapshot %s", snapshotName)

	if _, err := m.runner.Run(cmd, true); err != nil {
		return "", errors.Wrap(err, "failed to create snapshot")
	}

	preSnapshotSuffix := m.Config().PreSnapshotSuffix

	cmd = fmt.Sprintf("zfs set %s=%q %s", dataStateAtLabel, strings.TrimSuffix(dataStateAt, preSnapshotSuffix), snapshotName)

	if _, err := m.runner.Run(cmd, true); err != nil {
		return "", errors.Wrap(err, "failed to set the dataStateAt option for snapshot")
	}

	if originalDSA == "" {
		cmd = fmt.Sprintf("zfs set %s=%q %s", isRoughStateAtLabel, "1", snapshotName)

		if _, err := m.runner.Run(cmd, true); err != nil {
			return "", errors.Wrap(err, "failed to set the rough flag of dataStateAt option for snapshot")
		}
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

	flags := ""

	if opts.Force {
		flags = "-R"
	}

	cmd := fmt.Sprintf("zfs destroy %s %s", flags, snapshotName)

	if _, err := m.runner.Run(cmd); err != nil {
		return fmt.Errorf("failed to run command: %w", err)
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
	cmd := fmt.Sprintf("zfs destroy -R %s", dataset)

	if _, err := m.runner.Run(cmd); err != nil {
		return fmt.Errorf("failed to run command: %w", err)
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

func (m *Manager) detectBranching(snapshotName string) (*snapshotRelation, error) {
	cmd := fmt.Sprintf("zfs list -H -o dle:parent,dle:branch %s", snapshotName)

	out, err := m.runner.Run(cmd)
	if err != nil {
		return nil, errors.Wrap(err, "failed to run command")
	}

	response := strings.Fields(out)

	const fieldsCounter = 2

	if len(response) != fieldsCounter || response[0] == "-" || response[1] == "-" {
		return nil, nil
	}

	return &snapshotRelation{
		parent: response[0],
		branch: response[1],
	}, nil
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

func (m *Manager) checkDependentClones(snapshotName string) (string, error) {
	clonesCmd := fmt.Sprintf("zfs list -t snapshot -H -o clones %s", snapshotName)

	clonesOutput, err := m.runner.Run(clonesCmd)
	if err != nil {
		log.Dbg(clonesOutput)
		return "", fmt.Errorf("failed to list dependent clones: %w", err)
	}

	return strings.Trim(strings.TrimSpace(clonesOutput), "-"), nil
}

// CleanupSnapshots destroys old snapshots considering retention limit and related clones.
func (m *Manager) CleanupSnapshots(retentionLimit int, mode models.RetrievalMode) ([]string, error) {
	clonesCmd := fmt.Sprintf("zfs list -S clones -o name,origin -H -r %s", m.Pool().Name)

	clonesOutput, err := m.runner.Run(clonesCmd)
	if err != nil {
		return nil, errors.Wrap(err, "failed to list snapshots")
	}

	busySnapshots := m.getBusySnapshotList(clonesOutput)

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

	modeFilter := ""

	if mode == models.Physical {
		modeFilter = "| grep _pre$"
	}

	cleanupCmd := fmt.Sprintf(
		"zfs list -t snapshot -H -o name -s %s -s creation -r %s | grep -v clone %s | head -n -%d %s"+
			"| xargs -n1 --no-run-if-empty zfs destroy -R ",
		dataStateAtLabel, m.Pool().Name, modeFilter, retentionLimit, excludeBusySnapshots(busySnapshots))

	out, err := m.runner.Run(cleanupCmd)
	if err != nil {
		log.Dbg(out)

		return nil, errors.Wrap(err, "failed to clean up snapshots")
	}

	if err := m.cleanupEmptyDatasets(clonesOutput); err != nil {
		return nil, fmt.Errorf("failed to clean up empty datasets: %w", err)
	}

	lines := strings.Split(out, "\n")

	m.RefreshSnapshotList()

	firstSnapshotID := ""

	m.mu.Lock()
	if l := len(m.snapshots); l > 0 {
		firstSnapshotID = m.snapshots[l-1].ID
	}
	m.mu.Unlock()

	m.reviewParentProperty(firstSnapshotID)

	return lines, nil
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
	if err != nil {
		// Parent snapshot not found, clean up the property.
		if err = m.setParent("", snapshotID); err != nil {
			log.Err(err)
		}
	}
}

func (m *Manager) cleanupEmptyDatasets(clonesOutput string) error {
	datasetsToRemove := m.getEmptyDatasets(clonesOutput)

	for _, dataset := range datasetsToRemove {
		log.Dbg("Remove empty dataset: ", dataset)

		if err := m.DestroyDataset(dataset); err != nil {
			return fmt.Errorf("failed to destroy dataset %s: %w", dataset, err)
		}
	}

	return nil
}

func (m *Manager) getEmptyDatasets(clonesOutput string) []string {
	const outputParts = 2

	lines := strings.Split(strings.TrimSpace(clonesOutput), "\n")

	allDatasets := make(map[string]struct{})
	emptyDatasets := []string{}

	for _, line := range lines {
		if line == "" {
			continue
		}

		parts := strings.Fields(line)
		if len(parts) != outputParts {
			continue
		}

		dataset := parts[0]
		origin := parts[1]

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

// getBusySnapshotList returns the snapshots that clones and branches depend on, parsed from
// "name origin" lines of `zfs list -o name,origin`. Starting at the origin of every dataset other than
// a system pre-clone, it walks the origin chain upward (snapshot, its dataset, that dataset's origin)
// and marks every snapshot on the path busy. A system pre-clone is a dataset under
// <pool>/branch/main/clone_pre_* (<pool>/clone_pre_* on pools created before data branching) whose origin
// is a pre-snapshot. The origin check keeps a user clone whose ID starts with clone_pre_ a dependent.
// A pre-clone on the path leads to its own pre-snapshot, so a pre-snapshot is busy only while a clone or
// branch depends on it, and one without dependents stays eligible for retention.
func (m *Manager) getBusySnapshotList(clonesOutput string) []string {
	systemDatasetPrefix := fmt.Sprintf("%s/%s/%s/clone_pre_", m.Pool().Name, branching.BranchDir, branching.DefaultBranch)
	legacySystemDatasetPrefix := m.Pool().Name + "/clone_pre_"

	origins := make(map[string]string)
	dependentDatasets := []string{}

	for _, line := range strings.Split(clonesOutput, "\n") {
		cloneLine := strings.FieldsFunc(line, unicode.IsSpace)

		if len(cloneLine) != 2 || cloneLine[1] == "-" {
			continue
		}

		origins[cloneLine[0]] = cloneLine[1]

		hasSystemName := strings.HasPrefix(cloneLine[0], systemDatasetPrefix) ||
			strings.HasPrefix(cloneLine[0], legacySystemDatasetPrefix)
		isSystemDataset := hasSystemName && strings.HasSuffix(cloneLine[1], physicalSnapshotSuffix)

		if !isSystemDataset {
			dependentDatasets = append(dependentDatasets, cloneLine[0])
		}
	}

	visited := make(map[string]struct{})
	busySnapshots := []string{}

	for _, dataset := range dependentDatasets {
		snapshot, ok := origins[dataset]

		for ok {
			if _, seen := visited[snapshot]; seen {
				break
			}

			busySnapshots = append(busySnapshots, snapshot)
			visited[snapshot] = struct{}{}

			originDataset, _, _ := strings.Cut(snapshot, "@")
			snapshot, ok = origins[originDataset]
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

		origin, err := m.runner.Run("zfs get -H -o value origin " + dataset)
		if err != nil {
			log.Dbg("failed to get origin for dataset", dataset, ":", err)
			continue
		}

		origin = strings.TrimSpace(origin)
		if origin != "" && origin != "-" {
			protected = append(protected, origin)
		}
	}

	return protected, nil
}

// excludeBusySnapshots excludes snapshots that match a pattern by name.
// Names are regexp-quoted so metacharacters in a snapshot/dataset name (`.`, etc.) match
// literally and a protected name cannot accidentally over- or under-match another.
// regexp.QuoteMeta escapes regex metacharacters, not shell ones: the result is embedded in a
// single-quoted grep argument run via bash, so a name containing a single quote would break
// out of the quoting. This is safe only because ZFS rejects single quotes and shell
// metacharacters in dataset/snapshot names; the patterns here always come from ZFS-listed names.
func excludeBusySnapshots(busySnapshots []string) string {
	if len(busySnapshots) == 0 {
		return ""
	}

	quoted := make([]string, 0, len(busySnapshots))
	for _, name := range busySnapshots {
		quoted = append(quoted, regexp.QuoteMeta(name))
	}

	return fmt.Sprintf("| grep -Ev '%s' ", strings.Join(quoted, "|"))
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
		preSnapshot, err := m.runner.Run(buildOriginCommand(preClone), false)
		if err != nil {
			log.Err("failed to get pre-clone origin", err.Error())
			continue
		}

		// Get the pre-snapshot size.
		sizeStr, err := m.runner.Run(buildSizeCommand(preSnapshot), false)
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

func buildOriginCommand(clone string) string {
	return "zfs get -H -o value origin " + clone
}

func buildSizeCommand(snapshot string) string {
	return "zfs get -H -p -o value used " + snapshot
}

// listDetails lists all ZFS types.
func (m *Manager) listDetails(filter snapshotFilter) ([]*ListEntry, error) {
	// TODO(anatoly): Return map.
	// TODO(anatoly): Generalize.
	listCommand := buildListCommand(filter)

	out, err := m.runner.Run(listCommand, false)
	if err != nil {
		return nil, errors.Wrap(err, "failed to list details")
	}

	lines := strings.Split(out, "\n")

	// First line is header.
	if len(lines) <= headerOffset {
		return nil, NewEmptyPoolError(filter.dsType, filter.pool)
	}

	numberFields := len([]string(filter.fields)) // 16
	entries := make([]*ListEntry, len(lines)-headerOffset)

	for i := headerOffset; i < len(lines); i++ {
		fields := strings.Fields(lines[i])

		// Empty value of standard ZFS params is "-", but for custom
		// params it will be just an empty string. Which mean that fields
		// array contain less elements. It's still bad to not have our
		// custom variables, but we don't want fail completely in this case.
		if len(fields) == numberFields-1 {
			log.Dbg(fmt.Sprintf("Probably %q is not set. Manually check ZFS snapshots.", dataStateAtLabel))

			fields = append(fields, "-")
		}

		// In other cases something really wrong with output format.
		if len(fields) != numberFields {
			return nil, errors.Errorf("ZFS error: some fields are empty. First of all, check " + dataStateAtLabel)
		}

		zfsListEntry := &ListEntry{
			Name:       fields[0],
			MountPoint: fields[2],
			Type:       fields[5],
			Origin:     fields[6],
			Branch:     fields[14],
		}

		setRules := []setTuple{
			{field: fields[1], setFunc: zfsListEntry.setUsed},
			{field: fields[3], setFunc: zfsListEntry.setCompressRatio},
			{field: fields[4], setFunc: zfsListEntry.setAvailable},
			{field: fields[7], setFunc: zfsListEntry.setCreation},
			{field: fields[8], setFunc: zfsListEntry.setReferenced},
			{field: fields[9], setFunc: zfsListEntry.setLogicalReferenced},
			{field: fields[10], setFunc: zfsListEntry.setLogicalUsed},
			{field: fields[11], setFunc: zfsListEntry.setUsedBySnapshots},
			{field: fields[12], setFunc: zfsListEntry.setUsedByChildren},
			{field: fields[13], setFunc: zfsListEntry.setDataStateAt},
			{field: fields[15], setFunc: zfsListEntry.setMessage},
		}

		for _, rule := range setRules {
			if len(rule.field) == 0 || rule.field == "-" {
				continue
			}

			if err := rule.setFunc(rule.field); err != nil {
				return nil, errors.Errorf("ZFS error: cannot parse output.\nCommand: %s.\nOutput: %s\nErr: %v",
					listCommand, out, err)
			}
		}

		entries[i-1] = zfsListEntry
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
func PoolMappings(runner runners.Runner, mountDir, preSnapshotSuffix string) (map[string]string, error) {
	listCmd := "zfs list -Ho name,mountpoint -t filesystem | grep -v " + preSnapshotSuffix

	output, err := runner.Run(listCmd, false)
	if err != nil {
		return nil, errors.Wrap(err, "failed to list pools")
	}

	return processMappingOutput(output, mountDir), nil
}

func processMappingOutput(commandOutput, mountDir string) map[string]string {
	poolMappings := make(map[string]string)

	lines := strings.Split(commandOutput, "\n")

	for i := range lines {
		fields := strings.Fields(lines[i])

		const poolFieldsNum = 2

		if len(fields) < poolFieldsNum {
			log.Dbg("Mapping fields not found: ", fields)
			continue
		}

		// Select pools from the first nested level.
		trimPrefix := strings.TrimPrefix(fields[1], mountDir)
		poolDir := strings.Trim(trimPrefix, "/")
		baseDir := path.Base(fields[1])

		if poolDir == "" || baseDir != poolDir {
			continue
		}

		poolMappings[poolDir] = fields[0]
	}

	return poolMappings
}
