/*
2020 © Postgres.ai
*/

// Package pool provides components to work with storage pools.
package pool

import (
	"errors"
	"fmt"
	"os/user"
	"strings"

	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/resources"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/runners"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/thinclones"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/thinclones/zfs"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/log"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const removedLVMMode = "lvm"

// ErrLVMRemoved is returned when LVM thin cloning is requested in DBLab 5.
var ErrLVMRemoved = errors.New("LVM thin cloning was removed in DBLab 5; migrate to ZFS (see docs/v5-agent-quickstart.md)")

// ValidateFSType validates that the requested pool filesystem mode is supported in DBLab 5.
func ValidateFSType(fsType string) error {
	switch strings.ToLower(strings.TrimSpace(fsType)) {
	case zfs.PoolMode:
		return nil

	case removedLVMMode:
		return ErrLVMRemoved

	default:
		return fmt.Errorf(`unsupported thin-clone manager specified: "%s"`, fsType)
	}
}

// FSManager defines an interface to work different thin-clone managers.
type FSManager interface {
	Cloner
	Snapshotter
	StateReporter
	Pooler
	Branching
}

// Cloner describes methods of clone management.
type Cloner interface {
	CreateClone(branch, name, snapshotID string, revision int) error
	DestroyClone(branch, name string, revision int) error
	ListClonesNames() ([]string, error)
	ListCloneDatasets() ([]thinclones.CloneDataset, error)
}

// StateReporter describes methods of state reporting.
type StateReporter interface {
	GetSessionState(branch, name string) (*resources.SessionState, error)
	GetBatchSessionState(requests []resources.SessionStateRequest) (map[string]resources.SessionState, error)
	GetFilesystemState() (models.FileSystem, error)
}

// Snapshotter describes methods of snapshot management.
type Snapshotter interface {
	EnsureDataOwnership(dataDir string) error
	CreateSnapshot(poolSuffix, dataStateAt string) (snapshotName string, err error)
	DestroySnapshot(snapshotName string, options thinclones.DestroyOptions) (err error)
	CleanupSnapshots(retentionLimit int, mode models.RetrievalMode) ([]string, error)
	SnapshotList() []resources.Snapshot
	RefreshSnapshotList()
}

// Branching describes methods for data branching.
type Branching interface {
	InitBranching() error
	VerifyBranchMetadata() error
	CreateDataset(datasetName string) error
	CreateBranch(branchName, snapshotID string) error
	DestroyDataset(dataset string) (err error)
	DestroyBranchDataset(branchDataset string) error
	ListBranches() (map[string]string, error)
	ListAllBranches(filterPools []string) ([]models.BranchEntity, error)
	GetRepo() (*models.Repo, error)
	GetAllRepo() (*models.Repo, error)
	SetRelation(parent, snapshotName string) error
	Snapshot(snapshotName string) error
	Move(baseSnap, currentSnap, target string) error
	SetMountpoint(path, branch string) error
	Rename(oldName, branch string) error
	GetSnapshotProperties(snapshotName string) (thinclones.SnapshotProperties, error)
	AddBranchProp(branch, snapshotName string) error
	DeleteBranchProp(branch, snapshotName string) error
	DeleteChildProp(childSnapshot, snapshotName string) error
	DeleteRootProp(branch, snapshotName string) error
	SetRoot(branch, snapshotName string) error
	SetDSA(dsa, snapshotName string) error
	SetMessage(message, snapshotName string) error
	Reset(snapshotID string, options thinclones.ResetOptions) error
	HasDependentEntity(snapshotName string) ([]string, error)
	KeepRelation(snapshotName string) error
	GetDatasetOrigins(snapshotName string) []string
	GetActiveDatasets(dataset string) ([]string, error)
	SetProtectedTill(value, target string) error
	SetDeleteAt(value, target string) error
	GetProtection(target string) (thinclones.ProtectionProperties, error)
	ListProtection() (map[string]thinclones.ProtectionProperties, error)
}

// Pooler describes methods for Pool providing.
type Pooler interface {
	Pool() *resources.Pool
}

// ManagerConfig defines thin-clone manager config.
type ManagerConfig struct {
	Pool              *resources.Pool
	PreSnapshotSuffix string
}

// NewManager defines constructor for thin-clone managers.
func NewManager(runner runners.Runner, config ManagerConfig) (FSManager, error) {
	if config.Pool == nil {
		return nil, errors.New("storage pool configuration is required")
	}

	if err := ValidateFSType(config.Pool.Mode); err != nil {
		return nil, err
	}

	zfsConfig, err := buildZFSConfig(config)
	if err != nil {
		return nil, err
	}

	manager := zfs.NewFSManager(runner, zfsConfig)

	log.Dbg(fmt.Sprintf(`Using "%s" thin-clone manager.`, zfs.PoolMode))

	return manager, nil
}

// BuildFromExistingManager prepares FSManager from an existing one.
func BuildFromExistingManager(fsm FSManager, config ManagerConfig) (FSManager, error) {
	if config.Pool != nil && strings.EqualFold(strings.TrimSpace(config.Pool.Mode), removedLVMMode) {
		return nil, ErrLVMRemoved
	}

	switch manager := fsm.(type) {
	case *zfs.Manager:
		zfsConfig, err := buildZFSConfig(config)
		if err != nil {
			return nil, err
		}

		manager.UpdateConfig(zfsConfig)

		fsm = manager

	default:
		return nil, fmt.Errorf(`unsupported thin-clone manager: %T`, manager)
	}

	return fsm, nil
}

func buildZFSConfig(config ManagerConfig) (zfs.Config, error) {
	osUser, err := user.Current()
	if err != nil {
		return zfs.Config{}, fmt.Errorf("failed to get current user: %w", err)
	}

	return zfs.Config{
		Pool:              config.Pool,
		PreSnapshotSuffix: config.PreSnapshotSuffix,
		OSUsername:        osUser.Username,
	}, nil
}
