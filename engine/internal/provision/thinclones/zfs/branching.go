/*
2022 © Postgres.ai
*/

package zfs

import (
	"context"
	"encoding/base64"
	"fmt"
	"strings"

	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/thinclones"
	"gitlab.com/postgres-ai/database-lab/v3/internal/zfscmd"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/log"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/util/branching"
)

const (
	branchProp        = "dle:branch"
	parentProp        = "dle:parent"
	childProp         = "dle:child"
	rootProp          = "dle:root"
	messageProp       = "dle:message"
	protectedTillProp = "dle:protected_till"
	deleteAtProp      = "dle:delete_at"
	empty             = zfscmd.Unset
	clonesColumn      = "clones"
	originColumn      = "origin"
	localSource       = "local"
)

type cmdCfg struct {
	pool string
}

// InitBranching inits data branching.
func (m *Manager) InitBranching() error {
	snapshots := m.SnapshotList()

	numberSnapshots := len(snapshots)

	if numberSnapshots == 0 {
		log.Dbg("no snapshots to init data branching")
		return nil
	}

	latest := snapshots[0]

	poolName := m.Pool().Name

	if getPoolPrefix(latest.ID) != poolName {
		for _, s := range snapshots {
			if s.Pool == poolName {
				latest = s
				break
			}
		}
	}

	latestBranchProperty, err := m.getProperty(branchProp, latest.ID)
	if err != nil {
		return fmt.Errorf("failed to read snapshot property: %w", err)
	}

	if latestBranchProperty != "" {
		log.Dbg("data branching is already initialized")

		return nil
	}

	if err := m.AddBranchProp(branching.DefaultBranch, latest.ID); err != nil {
		return fmt.Errorf("failed to add branch property: %w", err)
	}

	leader := latest

	for i := 1; i < numberSnapshots; i++ {
		follower := snapshots[i]

		if getPoolPrefix(leader.ID) != getPoolPrefix(follower.ID) {
			continue
		}

		if err := m.SetRelation(follower.ID, leader.ID); err != nil {
			return fmt.Errorf("failed to set snapshot relations: %w", err)
		}

		brProperty, err := m.getProperty(branchProp, follower.ID)
		if err != nil {
			return fmt.Errorf("failed to read branch property: %w", err)
		}

		if brProperty == branching.DefaultBranch {
			if err := m.DeleteBranchProp(branching.DefaultBranch, follower.ID); err != nil {
				return fmt.Errorf("failed to delete default branch property: %w", err)
			}

			break
		}

		leader = follower
	}

	// If not exists pool/branch/main, init main branch dataset.
	pool := m.Pool()
	brName := pool.BranchName(pool.Name, branching.DefaultBranch)

	if err := m.CreateDataset(brName); err != nil {
		return fmt.Errorf("failed to init main branch dataset: %w", err)
	}

	m.RefreshSnapshotList()

	log.Msg("data branching has been successfully initialized")

	return nil
}

func getPoolPrefix(pool string) string {
	return strings.Split(pool, "@")[0]
}

// VerifyBranchMetadata verifies data branching metadata.
func (m *Manager) VerifyBranchMetadata() error {
	snapshots := m.SnapshotList()

	numberSnapshots := len(snapshots)

	if numberSnapshots == 0 {
		log.Dbg("no snapshots to verify data branching")
		return nil
	}

	branchHeads := make(map[string]string)
	branchRoots := make(map[string]string)
	parents := make(map[string]string, numberSnapshots)
	children := make(map[string][]string, numberSnapshots)

	// Iterate oldest → newest to compute the chain in memory.
	// A snapshot can only have one parent in the ZFS chain. Fork-point snapshots
	// carry multiple branch tags but share the same predecessor, so the last
	// branch iteration produces the correct (and identical) parent value.
	for i := numberSnapshots; i > 0; i-- {
		sn := snapshots[i-1]
		log.Dbg(sn)

		for _, br := range splitBranches(sn.Branch) {
			head, ok := branchHeads[br]
			if !ok {
				branchHeads[br] = sn.ID
				branchRoots[br] = sn.ID

				continue
			}

			parents[sn.ID] = head
			children[head] = appendUnique(children[head], sn.ID)
			branchHeads[br] = sn.ID
		}
	}

	// Restore cross-branch parent/child links using dle:root properties.
	rootProps, err := m.readRootProperties()
	if err != nil {
		log.Warn(fmt.Sprintf("failed to read root properties, skipping cross-branch link restoration: %v", err))
	}

	for forkSnap, branches := range rootProps {
		for _, br := range branches {
			oldest, ok := branchRoots[br]
			if !ok {
				continue
			}

			if parents[oldest] != "" {
				continue
			}

			parents[oldest] = forkSnap
			children[forkSnap] = append(children[forkSnap], oldest)
		}
	}

	// Read existing parent/child properties in bulk to avoid rewriting unchanged values.
	existing, err := m.readParentChildProperties()
	if err != nil {
		log.Warn(fmt.Sprintf("failed to read existing properties, will write all: %v", err))

		existing = make(map[string]parentChild)
	}

	// Write only changed parent/child properties.
	for _, sn := range snapshots {
		parentVal := parents[sn.ID]
		if parentVal == "" {
			parentVal = empty
		}

		childVal := empty
		if c, ok := children[sn.ID]; ok {
			childVal = branching.JoinPropertySet(c)
		}

		cur := existing[sn.ID]

		if cur.parent != parentVal {
			if err := m.setProperty(parentProp, parentVal, sn.ID); err != nil {
				return fmt.Errorf("failed to set parent property for %s: %w", sn.ID, err)
			}
		}

		if cur.child != childVal {
			if err := m.setProperty(childProp, childVal, sn.ID); err != nil {
				return fmt.Errorf("failed to set child property for %s: %w", sn.ID, err)
			}
		}
	}

	// Assign branch tags to head snapshots before removing stale ones,
	// so the tag is never absent from all snapshots at once.
	for brName, latestID := range branchHeads {
		if err := m.AddBranchProp(brName, latestID); err != nil {
			return fmt.Errorf("failed to add branch property: %w", err)
		}
	}

	// Remove stale branch tags. A snapshot may be head of one branch but carry
	// a stale tag for another, so check each tag individually.
	for _, sn := range snapshots {
		for _, br := range splitBranches(sn.Branch) {
			if branchHeads[br] == sn.ID {
				continue
			}

			if err := m.DeleteBranchProp(br, sn.ID); err != nil {
				log.Warn(fmt.Sprintf("failed to clean branch property for %s: %v", sn.ID, err))
			}
		}
	}

	log.Msg("data branching has been verified")

	return nil
}

type parentChild struct {
	parent string
	child  string
}

// snapshotsOf selects every snapshot below the given datasets.
func snapshotsOf(datasets ...string) zfscmd.Scope {
	return zfscmd.Scope{Targets: datasets, Types: []zfscmd.DatasetType{zfscmd.TypeSnapshot}, Recursive: true}
}

// snapshotScope selects one snapshot.
func snapshotScope(snapshotName string) zfscmd.Scope {
	return zfscmd.Scope{Targets: []string{snapshotName}, Types: []zfscmd.DatasetType{zfscmd.TypeSnapshot}}
}

// readParentChildProperties reads dle:parent and dle:child for all snapshots in one zfs call.
// Values are kept as zfs prints them, so an unset property compares equal to the "-" written for it.
func (m *Manager) readParentChildProperties() (map[string]parentChild, error) {
	records, err := m.zfs.List(context.Background(), zfscmd.ListOptions{
		Scope:   snapshotsOf(m.Pool().Name),
		Columns: []string{nameColumn, parentProp, childProp},
	})
	if err != nil {
		return nil, fmt.Errorf("failed to read parent/child properties: %w", err)
	}

	result := make(map[string]parentChild, len(records))

	for _, record := range records {
		row := record.Reader()
		result[row.Raw(nameColumn)] = parentChild{parent: row.Raw(parentProp), child: row.Raw(childProp)}

		if err := row.Err(); err != nil {
			return nil, err
		}
	}

	return result, nil
}

// readRootProperties reads dle:root for all snapshots in the pool.
func (m *Manager) readRootProperties() (map[string][]string, error) {
	records, err := m.zfs.List(context.Background(), zfscmd.ListOptions{
		Scope:   snapshotsOf(m.Pool().Name),
		Columns: []string{nameColumn, rootProp},
	})
	if err != nil {
		return nil, fmt.Errorf("failed to read root properties: %w", err)
	}

	roots := make(map[string][]string)

	for _, record := range records {
		row := record.Reader()
		name, branches := row.Raw(nameColumn), branching.SplitPropertySet(row.Raw(rootProp))

		if err := row.Err(); err != nil {
			return nil, err
		}

		if len(branches) > 0 {
			roots[name] = branches
		}
	}

	return roots, nil
}

func appendUnique(slice []string, val string) []string {
	for _, s := range slice {
		if s == val {
			return slice
		}
	}

	return append(slice, val)
}

// splitBranches parses a comma-separated branch property value into individual branch names.
// Snapshots with no branch tag (empty or "-") default to the main branch to maintain
// consistency with InitBranching, which assigns untagged snapshots to the default branch.
func splitBranches(branch string) []string {
	branches := branching.SplitPropertySet(branch)
	if len(branches) == 0 {
		return []string{branching.DefaultBranch}
	}

	return branches
}

// CreateBranch clones data as a new branch.
func (m *Manager) CreateBranch(branchName, snapshotID string) error {
	if err := m.zfs.Clone(context.Background(), snapshotID, branchName, zfscmd.CreateOptions{Parents: true}); err != nil {
		return fmt.Errorf("zfs clone error: %w", err)
	}

	return nil
}

// Snapshot takes a snapshot of the current data state.
func (m *Manager) Snapshot(snapshotName string) error {
	if err := m.zfs.Snapshot(context.Background(), snapshotName, nil); err != nil {
		return fmt.Errorf("zfs snapshot error: %w", err)
	}

	return nil
}

// SnapshotBranch takes the first snapshot of a branch cloned from originSnapshotID. A zfs clone does
// not keep the properties of its origin, so the snapshot of a branch of a received snapshot is created
// with dle:received, and clones of the branch drop the remote postgresql.auto.conf as well.
func (m *Manager) SnapshotBranch(snapshotName, originSnapshotID string) error {
	received, err := m.IsReceivedSnapshot(originSnapshotID)
	if err != nil {
		return fmt.Errorf("failed to check whether snapshot %s was received: %w", originSnapshotID, err)
	}

	var properties map[string]string

	if received {
		properties = map[string]string{receivedProperty: "true"}
	}

	if err := m.zfs.Snapshot(context.Background(), snapshotName, properties); err != nil {
		return fmt.Errorf("zfs snapshot error: %w", err)
	}

	return nil
}

// ListBranches lists data pool branches.
func (m *Manager) ListBranches() (map[string]string, error) {
	return m.listBranches()
}

// ListAllBranches lists all branches.
func (m *Manager) ListAllBranches(poolList []string) ([]models.BranchEntity, error) {
	scope := zfscmd.Scope{Types: []zfscmd.DatasetType{zfscmd.TypeSnapshot}}

	if len(poolList) > 0 {
		scope = snapshotsOf(poolList...)
	}

	records, err := m.zfs.List(context.Background(), zfscmd.ListOptions{
		Scope:   scope,
		Columns: []string{branchProp, nameColumn},
		Sort:    []zfscmd.SortKey{{Property: dataStateAtLabel, Descending: true}},
	})
	if err != nil {
		return nil, fmt.Errorf("failed to list branches: %w", err)
	}

	branches := make([]models.BranchEntity, 0)

	for _, record := range records {
		row := record.Reader()
		snapshotID, branchNames := row.Raw(nameColumn), branching.SplitPropertySet(row.Raw(branchProp))

		if err := row.Err(); err != nil {
			return nil, err
		}

		dataset := branching.ParseBaseDatasetFromSnapshot(snapshotID)

		for _, branchName := range branchNames {
			branches = append(branches, models.BranchEntity{Name: branchName, Dataset: dataset, SnapshotID: snapshotID})
		}
	}

	return branches, nil
}

// listBranches maps every branch of the pool to the snapshot that carries its dle:branch tag.
func (m *Manager) listBranches() (map[string]string, error) {
	records, err := m.zfs.List(context.Background(), zfscmd.ListOptions{
		Scope:   snapshotsOf(m.Pool().Name),
		Columns: []string{branchProp, nameColumn},
	})
	if err != nil {
		return nil, fmt.Errorf("failed to list branches: %w", err)
	}

	branches := make(map[string]string)

	for _, record := range records {
		row := record.Reader()
		snapshotID, branchNames := row.Raw(nameColumn), branching.SplitPropertySet(row.Raw(branchProp))

		if err := row.Err(); err != nil {
			return nil, err
		}

		for _, branchName := range branchNames {
			branches[branchName] = snapshotID
		}
	}

	return branches, nil
}

var repoColumns = []string{
	nameColumn, parentProp, childProp, branchProp, rootProp, dataStateAtLabel, messageProp, clonesColumn,
	protectedTillProp, deleteAtProp,
}

// GetRepo provides repository details about snapshots and branches filtered by data pool.
func (m *Manager) GetRepo() (*models.Repo, error) {
	return m.getRepo(cmdCfg{pool: m.Pool().Name})
}

// GetAllRepo provides all repository details about snapshots and branches.
func (m *Manager) GetAllRepo() (*models.Repo, error) {
	return m.getRepo(cmdCfg{})
}

func (m *Manager) getRepo(cmdCfg cmdCfg) (*models.Repo, error) {
	scope := zfscmd.Scope{Types: []zfscmd.DatasetType{zfscmd.TypeSnapshot}}

	if cmdCfg.pool != "" {
		scope = snapshotsOf(cmdCfg.pool)
	}

	records, err := m.zfs.List(context.Background(), zfscmd.ListOptions{Scope: scope, Columns: repoColumns})
	if err != nil {
		return nil, fmt.Errorf("failed to list branches: %w", err)
	}

	repo := models.NewRepo()

	for _, record := range records {
		row := record.Reader()
		snapshotID := row.Raw(nameColumn)

		if IsCheckpointSnapshot(snapshotID) {
			continue
		}

		dataset, _, _ := strings.Cut(snapshotID, "@")

		protected, protectedTill, err := models.ParseProtectedTill(row.Value(protectedTillProp))
		if err != nil {
			log.Warn(err)
		}

		deleteAt, err := models.ParseDeleteAt(row.Value(deleteAtProp))
		if err != nil {
			log.Warn(err)
		}

		snDetail := models.SnapshotDetails{
			ID:            snapshotID,
			Parent:        row.Raw(parentProp),
			Child:         branching.SplitPropertySet(row.Raw(childProp)),
			Branch:        branching.SplitPropertySet(row.Raw(branchProp)),
			Root:          branching.SplitPropertySet(row.Raw(rootProp)),
			DataStateAt:   row.Value(dataStateAtLabel),
			Message:       decodeCommitMessage(row.Raw(messageProp)),
			Dataset:       dataset,
			Clones:        branching.SplitPropertySet(row.Raw(clonesColumn)),
			Protected:     protected,
			ProtectedTill: protectedTill,
			DeleteAt:      deleteAt,
		}

		if err := row.Err(); err != nil {
			return nil, err
		}

		repo.Snapshots[snapshotID] = snDetail

		for _, branchName := range snDetail.Branch {
			repo.Branches[branchName] = snapshotID
		}
	}

	return repo, nil
}

func decodeCommitMessage(field string) string {
	if field == "" || field == empty {
		return field
	}

	decodedString, err := base64.StdEncoding.DecodeString(field)
	if err != nil {
		log.Dbg(fmt.Sprintf("Unable to decode commit message: %#v\n", field))
		return field
	}

	return string(decodedString)
}

// GetSnapshotProperties get custom snapshot properties.
func (m *Manager) GetSnapshotProperties(snapshotName string) (thinclones.SnapshotProperties, error) {
	records, err := m.zfs.List(context.Background(), zfscmd.ListOptions{Scope: snapshotScope(snapshotName), Columns: repoColumns})
	if err != nil {
		return thinclones.SnapshotProperties{}, err
	}

	if len(records) != 1 {
		return thinclones.SnapshotProperties{}, fmt.Errorf("expected one snapshot %s, zfs listed %d", snapshotName, len(records))
	}

	row := records[0].Reader()

	properties := thinclones.SnapshotProperties{
		Name:          row.Raw(nameColumn),
		Parent:        row.Value(parentProp),
		Child:         row.Value(childProp),
		Branch:        row.Value(branchProp),
		Root:          row.Value(rootProp),
		DataStateAt:   row.Value(dataStateAtLabel),
		Message:       decodeCommitMessage(row.Raw(messageProp)),
		Clones:        row.Value(clonesColumn),
		ProtectedTill: row.Value(protectedTillProp),
		DeleteAt:      row.Value(deleteAtProp),
	}

	if err := row.Err(); err != nil {
		return thinclones.SnapshotProperties{}, err
	}

	return properties, nil
}

// AddBranchProp adds branch to snapshot property.
func (m *Manager) AddBranchProp(branch, snapshotName string) error {
	return m.addToSet(branchProp, snapshotName, branch)
}

// DeleteBranchProp deletes branch from snapshot property.
func (m *Manager) DeleteBranchProp(branch, snapshotName string) error {
	return m.deleteFromSet(branchProp, branch, snapshotName)
}

// SetRelation sets up relation between two snapshots.
func (m *Manager) SetRelation(parent, snapshotName string) error {
	if err := m.setParent(parent, snapshotName); err != nil {
		return err
	}

	return m.addChild(parent, snapshotName)
}

// DeleteChildProp deletes child from snapshot property.
func (m *Manager) DeleteChildProp(childSnapshot, snapshotName string) error {
	return m.deleteFromSet(childProp, childSnapshot, snapshotName)
}

// DeleteRootProp deletes root from snapshot property.
func (m *Manager) DeleteRootProp(branch, snapshotName string) error {
	return m.deleteFromSet(rootProp, branch, snapshotName)
}

func (m *Manager) setParent(parent, snapshotName string) error {
	return m.setProperty(parentProp, parent, snapshotName)
}

func (m *Manager) addChild(parent, snapshotName string) error {
	return m.addToSet(childProp, parent, snapshotName)
}

// SetRoot marks snapshot as a root of branch.
func (m *Manager) SetRoot(branch, snapshotName string) error {
	return m.addToSet(rootProp, snapshotName, branch)
}

// SetDSA sets value of DataStateAt to snapshot.
func (m *Manager) SetDSA(dsa, snapshotName string) error {
	return m.setProperty(dataStateAtLabel, dsa, snapshotName)
}

// SetMessage uses the given message as the commit message.
func (m *Manager) SetMessage(message, snapshotName string) error {
	encodedMessage := base64.StdEncoding.EncodeToString([]byte(message))
	return m.setProperty(messageProp, encodedMessage, snapshotName)
}

// HasDependentEntity gets the root property of the snapshot.
func (m *Manager) HasDependentEntity(snapshotName string) ([]string, error) {
	root, err := m.getProperty(rootProp, snapshotName)
	if err != nil {
		return nil, fmt.Errorf("failed to check root property: %w", err)
	}

	if root != "" {
		log.Warn(fmt.Errorf("snapshot has dependent branches: %s", root))
	}

	child, err := m.getProperty(childProp, snapshotName)
	if err != nil {
		return nil, fmt.Errorf("failed to check snapshot child property: %w", err)
	}

	if child != "" {
		log.Warn(fmt.Sprintf("snapshot %s has dependent snapshots: %s", snapshotName, child))
	}

	clones, err := m.checkDependentClones(snapshotName)
	if err != nil {
		return nil, fmt.Errorf("failed to check dependent clones: %w", err)
	}

	dependentClones := strings.Split(clones, ",")

	return dependentClones, nil
}

// KeepRelation keeps relation between adjacent snapshots.
func (m *Manager) KeepRelation(snapshotName string) error {
	child, err := m.getProperty(childProp, snapshotName)
	if err != nil {
		return fmt.Errorf("failed to check snapshot child property: %w", err)
	}

	parent, err := m.getProperty(parentProp, snapshotName)
	if err != nil {
		return fmt.Errorf("failed to check snapshot parent property: %w", err)
	}

	if parent != "" {
		if err := m.DeleteChildProp(snapshotName, parent); err != nil {
			return fmt.Errorf("failed to delete child: %w", err)
		}

		if err := m.addChild(parent, child); err != nil {
			return fmt.Errorf("failed to add child: %w", err)
		}
	}

	if child != "" {
		if err := m.setParent(parent, child); err != nil {
			return fmt.Errorf("failed to set parent: %w", err)
		}
	}

	return nil
}

// addToSet adds value to a set property of the snapshot.
func (m *Manager) addToSet(property, snapshot, value string) error {
	original, err := m.getProperty(property, snapshot)
	if err != nil {
		return err
	}

	return m.setProperty(property, branching.AddToPropertySet(original, value), snapshot)
}

// deleteFromSet deletes specific value from snapshot property.
func (m *Manager) deleteFromSet(prop, branch, snapshotName string) error {
	propertyValue, err := m.getProperty(prop, snapshotName)
	if err != nil {
		return err
	}

	return m.setProperty(prop, branching.RemoveFromPropertySet(propertyValue, branch), snapshotName)
}

// getProperty reads one property and returns an empty string when it is unset.
func (m *Manager) getProperty(property, snapshotName string) (string, error) {
	value, err := m.zfs.GetValue(context.Background(), snapshotName, property)
	if err != nil {
		return "", fmt.Errorf("error when trying to get property: %w", err)
	}

	return value, nil
}

// setProperty writes one property. An empty value is stored as "-", which reads back as unset.
func (m *Manager) setProperty(property, value, snapshotName string) error {
	if value == "" {
		value = empty
	}

	if err := m.zfs.Set(context.Background(), snapshotName, map[string]string{property: value}); err != nil {
		return fmt.Errorf("error when trying to set property: %w", err)
	}

	return nil
}

// SetProtectedTill sets the protection-expiry timestamp on a snapshot or branch dataset.
// An empty value clears the property.
func (m *Manager) SetProtectedTill(value, target string) error {
	return m.setProperty(protectedTillProp, value, target)
}

// SetDeleteAt sets the scheduled-deletion timestamp on a snapshot or branch dataset.
// An empty value clears the property.
func (m *Manager) SetDeleteAt(value, target string) error {
	return m.setProperty(deleteAtProp, value, target)
}

// GetProtection returns the locally-set protection properties of a snapshot or branch
// dataset in a single zfs call. Inherited values are excluded (-s local) so a branch-level
// property is not reported for nested clones or snapshots that merely inherit it.
func (m *Manager) GetProtection(target string) (thinclones.ProtectionProperties, error) {
	properties, err := m.zfs.Get(context.Background(), zfscmd.GetOptions{
		Scope:      zfscmd.Scope{Targets: []string{target}},
		Properties: []string{protectedTillProp, deleteAtProp},
		Sources:    []string{localSource},
	})
	if err != nil {
		return thinclones.ProtectionProperties{}, fmt.Errorf("failed to get protection properties: %w", err)
	}

	props := thinclones.ProtectionProperties{}

	for _, property := range properties {
		setProtectionField(&props, property.Name, property.Value())
	}

	return props, nil
}

// ListProtection returns the locally-set protection properties of every snapshot in the
// pool, keyed by snapshot name, in a single zfs call. Inherited values are excluded
// (-s local), so callers do not read each entity separately.
func (m *Manager) ListProtection() (map[string]thinclones.ProtectionProperties, error) {
	properties, err := m.zfs.Get(context.Background(), zfscmd.GetOptions{
		Scope:      snapshotsOf(m.Pool().Name),
		Properties: []string{protectedTillProp, deleteAtProp},
		Sources:    []string{localSource},
	})
	if err != nil {
		return nil, fmt.Errorf("failed to list protection properties: %w", err)
	}

	result := make(map[string]thinclones.ProtectionProperties)

	for _, property := range properties {
		props := result[property.Dataset]
		setProtectionField(&props, property.Name, property.Value())
		result[property.Dataset] = props
	}

	return result, nil
}

// setProtectionField assigns a single zfs property value to the matching protection field.
func setProtectionField(props *thinclones.ProtectionProperties, property, value string) {
	switch property {
	case protectedTillProp:
		props.ProtectedTill = value
	case deleteAtProp:
		props.DeleteAt = value
	}
}

// Reset rollbacks data to ZFS snapshot.
func (m *Manager) Reset(snapshotID string, _ thinclones.ResetOptions) error {
	if err := m.zfs.Rollback(context.Background(), snapshotID, false); err != nil {
		return fmt.Errorf("failed to rollback a snapshot: %w", err)
	}

	return nil
}
