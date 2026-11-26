/*
2026 © Postgres.ai
*/

package zfs

import (
	"encoding/base64"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/log"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const (
	// CheckpointPrefix prefixes the snapshot part of every checkpoint snapshot name.
	CheckpointPrefix = "cp_"

	checkpointProp        = "dle:checkpoint"
	checkpointNameProp    = "dle:checkpoint_name"
	checkpointAutoProp    = "dle:checkpoint_auto"
	checkpointMsgProp     = "dle:checkpoint_msg"
	checkpointTimeProp    = "dle:created_at"
	checkpointPGMajorProp = "dle:pg_major"

	// maxCheckpointMessageLen keeps the encoded message well below the 8 KiB limit of a ZFS user property value.
	maxCheckpointMessageLen = 1024

	checkpointListColumns = 8
)

var (
	// checkpointNameRe is the only accepted shape of a checkpoint name. Names are embedded in shell commands, so the
	// allowed set excludes every shell metacharacter and whitespace.
	checkpointNameRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)

	// checkpointDatasetRe accepts ZFS filesystem names without a snapshot part and without shell metacharacters.
	checkpointDatasetRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.:/-]*$`)

	// checkpointPGMajorRe accepts PostgreSQL major version strings (e.g. "16", "17", "9.6") without shell metacharacters.
	checkpointPGMajorRe = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?$`)

	// ErrInvalidCheckpointName reports a checkpoint name outside the accepted pattern.
	ErrInvalidCheckpointName = models.New(models.ErrCodeBadRequest,
		"invalid checkpoint name: use 1-64 characters [a-zA-Z0-9._-], starting with a letter or a digit")

	// ErrInvalidCheckpointMessage reports a checkpoint message that is too long.
	ErrInvalidCheckpointMessage = models.New(models.ErrCodeBadRequest,
		fmt.Sprintf("checkpoint message must not exceed %d bytes", maxCheckpointMessageLen))

	// ErrInvalidPGMajor reports a PostgreSQL major version string outside the accepted pattern.
	ErrInvalidPGMajor = models.New(models.ErrCodeBadRequest,
		"invalid PostgreSQL major version")

	// ErrCheckpointNotFound reports a checkpoint that does not exist on the clone dataset.
	ErrCheckpointNotFound = models.New(models.ErrCodeNotFound, "checkpoint not found")

	// ErrCheckpointExists reports an attempt to reuse the name of an existing checkpoint.
	ErrCheckpointExists = models.New(models.ErrCodeBadRequest, "checkpoint with this name already exists")

	// ErrRewindBlocked reports a rewind that would destroy a snapshot that is not a checkpoint, such as a branch commit.
	ErrRewindBlocked = models.New(models.ErrCodeBadRequest,
		"cannot rewind: the clone has snapshots newer than the checkpoint that are not checkpoints (e.g. commits)")

	// ErrRewindPGMajorMismatch reports a rewind whose checkpoint belongs to a different PostgreSQL major version.
	ErrRewindPGMajorMismatch = models.New(models.ErrCodeBadRequest,
		"cannot rewind across a PostgreSQL major version upgrade")
)

// CheckpointOptions describes a checkpoint to take.
type CheckpointOptions struct {
	Name    string
	Message string
	Auto    bool
	PGMajor string
}

// datasetSnapshot is one snapshot of a clone dataset, in creation order, with its checkpoint metadata.
type datasetSnapshot struct {
	name       string
	checkpoint bool
	meta       models.Checkpoint
}

// ValidateCheckpointName checks that name is safe to use as a checkpoint name.
func ValidateCheckpointName(name string) error {
	if !checkpointNameRe.MatchString(name) {
		return ErrInvalidCheckpointName
	}

	return nil
}

// CheckpointSnapshotName returns the snapshot name of the checkpoint name on cloneDataset.
func CheckpointSnapshotName(cloneDataset, name string) string {
	return cloneDataset + "@" + CheckpointPrefix + name
}

// IsCheckpointSnapshot reports whether snapshotName names a checkpoint snapshot.
func IsCheckpointSnapshot(snapshotName string) bool {
	return strings.Contains(snapshotName, "@"+CheckpointPrefix)
}

func validateCheckpointTarget(cloneDataset, name string) error {
	if !checkpointDatasetRe.MatchString(cloneDataset) {
		return fmt.Errorf("invalid clone dataset name %q", cloneDataset)
	}

	return ValidateCheckpointName(name)
}

// CheckRewindPGMajor refuses a rewind when the checkpoint was taken on a different PostgreSQL
// major version than the clone is currently running. Empty values are tolerated so checkpoints
// taken before dle:pg_major was recorded remain rewindable.
func CheckRewindPGMajor(checkpointMajor, currentMajor string) error {
	cpMajor := strings.TrimSpace(checkpointMajor)
	curMajor := strings.TrimSpace(currentMajor)

	if cpMajor == "" || curMajor == "" {
		return nil
	}

	if cpMajor != curMajor {
		return fmt.Errorf("%w: checkpoint was taken on PostgreSQL %s, clone is running PostgreSQL %s",
			ErrRewindPGMajorMismatch, cpMajor, curMajor)
	}

	return nil
}

// CreateCheckpoint takes a crash-consistent snapshot of cloneDataset. PGDATA and pg_wal live on the same dataset,
// so an atomic ZFS snapshot holds a state PostgreSQL recovers from like after a power loss. The snapshot and its
// metadata are created by a single command, so a checkpoint never exists without its properties.
func (m *Manager) CreateCheckpoint(cloneDataset string, opts CheckpointOptions) (models.Checkpoint, error) {
	if err := validateCheckpointTarget(cloneDataset, opts.Name); err != nil {
		return models.Checkpoint{}, err
	}

	if len(opts.Message) > maxCheckpointMessageLen {
		return models.Checkpoint{}, ErrInvalidCheckpointMessage
	}

	opts.PGMajor = strings.TrimSpace(opts.PGMajor)
	if opts.PGMajor != "" && !checkpointPGMajorRe.MatchString(opts.PGMajor) {
		return models.Checkpoint{}, fmt.Errorf("%w: %q", ErrInvalidPGMajor, opts.PGMajor)
	}

	snapshots, err := m.listDatasetSnapshots(cloneDataset)
	if err != nil {
		return models.Checkpoint{}, err
	}

	snapshotName := CheckpointSnapshotName(cloneDataset, opts.Name)

	if findSnapshot(snapshots, snapshotName) >= 0 {
		return models.Checkpoint{}, fmt.Errorf("%w: %s", ErrCheckpointExists, opts.Name)
	}

	createdAt := time.Now().UTC()

	if out, err := m.runner.Run(createCheckpointCommand(snapshotName, opts, createdAt)); err != nil {
		return models.Checkpoint{}, fmt.Errorf("failed to create checkpoint snapshot: %w. Out: %v", err, out)
	}

	return models.Checkpoint{
		Name:       opts.Name,
		SnapshotID: snapshotName,
		Dataset:    cloneDataset,
		CreatedAt:  models.NewLocalTime(createdAt),
		Message:    opts.Message,
		Auto:       opts.Auto,
		PGMajor:    opts.PGMajor,
	}, nil
}

func createCheckpointCommand(snapshotName string, opts CheckpointOptions, createdAt time.Time) string {
	pgMajor := opts.PGMajor
	if pgMajor == "" {
		pgMajor = empty
	}

	return fmt.Sprintf("zfs snapshot -o %s=true -o %s=%s -o %s=%t -o %s=%s -o %s=%s -o %s=%s %s",
		checkpointProp,
		checkpointNameProp, opts.Name,
		checkpointAutoProp, opts.Auto,
		checkpointMsgProp, encodeCheckpointMessage(opts.Message),
		checkpointTimeProp, createdAt.Format(time.RFC3339Nano),
		checkpointPGMajorProp, pgMajor,
		snapshotName)
}

// encodeCheckpointMessage turns free text into a shell-safe value: base64 output holds only [A-Za-z0-9+/=].
func encodeCheckpointMessage(message string) string {
	if message == "" {
		return empty
	}

	return base64.StdEncoding.EncodeToString([]byte(message))
}

func decodeCheckpointMessage(value string) string {
	if value == "" || value == empty {
		return ""
	}

	decoded, err := base64.StdEncoding.DecodeString(value)
	if err != nil {
		return value
	}

	return string(decoded)
}

// ListCheckpoints returns the checkpoints of cloneDataset, oldest first.
func (m *Manager) ListCheckpoints(cloneDataset string) ([]models.Checkpoint, error) {
	if !checkpointDatasetRe.MatchString(cloneDataset) {
		return nil, fmt.Errorf("invalid clone dataset name %q", cloneDataset)
	}

	snapshots, err := m.listDatasetSnapshots(cloneDataset)
	if err != nil {
		return nil, err
	}

	checkpoints := make([]models.Checkpoint, 0, len(snapshots))

	for _, snapshot := range snapshots {
		if snapshot.checkpoint {
			checkpoints = append(checkpoints, snapshot.meta)
		}
	}

	return checkpoints, nil
}

// GetCheckpoint returns the checkpoint name of cloneDataset.
func (m *Manager) GetCheckpoint(cloneDataset, name string) (models.Checkpoint, error) {
	snapshots, idx, err := m.lookupCheckpoint(cloneDataset, name)
	if err != nil {
		return models.Checkpoint{}, err
	}

	return snapshots[idx].meta, nil
}

// CheckRewind verifies that cloneDataset can be rolled back to the checkpoint name without losing anything but
// newer checkpoints, and returns the checkpoint. It runs before the clone is stopped, so a refused rewind never
// takes the clone down.
func (m *Manager) CheckRewind(cloneDataset, name string) (models.Checkpoint, error) {
	snapshots, idx, err := m.lookupCheckpoint(cloneDataset, name)
	if err != nil {
		return models.Checkpoint{}, err
	}

	for _, newer := range snapshots[idx+1:] {
		if !newer.checkpoint {
			return models.Checkpoint{}, fmt.Errorf("%w: %s", ErrRewindBlocked, newer.name)
		}
	}

	return snapshots[idx].meta, nil
}

// RewindCheckpoint rolls cloneDataset back to the checkpoint name. Checkpoints newer than it are destroyed by the
// rollback; any other newer snapshot refuses the rewind. The clone container must be stopped by the caller.
func (m *Manager) RewindCheckpoint(cloneDataset, name string) (models.Checkpoint, error) {
	checkpoint, err := m.CheckRewind(cloneDataset, name)
	if err != nil {
		return models.Checkpoint{}, err
	}

	cmd := "zfs rollback -r " + checkpoint.SnapshotID

	if out, err := m.runner.Run(cmd, true); err != nil {
		return models.Checkpoint{}, fmt.Errorf("failed to roll back to checkpoint: %w. Out: %v", err, out)
	}

	log.Msg(fmt.Sprintf("clone dataset %s rolled back to checkpoint %s", cloneDataset, name))

	return checkpoint, nil
}

// DeleteCheckpoint destroys the checkpoint name of cloneDataset.
func (m *Manager) DeleteCheckpoint(cloneDataset, name string) error {
	snapshots, idx, err := m.lookupCheckpoint(cloneDataset, name)
	if err != nil {
		return err
	}

	cmd := "zfs destroy " + snapshots[idx].name

	if out, err := m.runner.Run(cmd); err != nil {
		return fmt.Errorf("failed to destroy checkpoint: %w. Out: %v", err, out)
	}

	return nil
}

// lookupCheckpoint lists the snapshots of cloneDataset and finds the checkpoint name among them. A snapshot
// that carries the checkpoint name but not the checkpoint property is not a checkpoint and is never touched.
func (m *Manager) lookupCheckpoint(cloneDataset, name string) ([]datasetSnapshot, int, error) {
	if err := validateCheckpointTarget(cloneDataset, name); err != nil {
		return nil, 0, err
	}

	snapshots, err := m.listDatasetSnapshots(cloneDataset)
	if err != nil {
		return nil, 0, err
	}

	idx := findSnapshot(snapshots, CheckpointSnapshotName(cloneDataset, name))
	if idx < 0 || !snapshots[idx].checkpoint {
		return nil, 0, fmt.Errorf("%w: %s", ErrCheckpointNotFound, name)
	}

	return snapshots, idx, nil
}

func findSnapshot(snapshots []datasetSnapshot, snapshotName string) int {
	for i, snapshot := range snapshots {
		if snapshot.name == snapshotName {
			return i
		}
	}

	return -1
}

// listDatasetSnapshots lists the direct snapshots of cloneDataset in creation order. createtxg orders snapshots
// taken within the same second, which the creation property cannot.
func (m *Manager) listDatasetSnapshots(cloneDataset string) ([]datasetSnapshot, error) {
	cmd := fmt.Sprintf("zfs list -H -p -t snapshot -d 1 -s createtxg -o name,creation,%s,%s,%s,%s,%s,%s %s",
		checkpointProp, checkpointNameProp, checkpointAutoProp, checkpointMsgProp, checkpointTimeProp, checkpointPGMajorProp, cloneDataset)

	out, err := m.runner.Run(cmd, false)
	if err != nil {
		return nil, fmt.Errorf("failed to list snapshots of %s: %w. Out: %v", cloneDataset, err, out)
	}

	return parseDatasetSnapshots(cloneDataset, out), nil
}

func parseDatasetSnapshots(cloneDataset, out string) []datasetSnapshot {
	snapshots := make([]datasetSnapshot, 0)
	prefix := cloneDataset + "@"

	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		fields := strings.Split(line, "\t")
		if len(fields) != checkpointListColumns || !strings.HasPrefix(fields[0], prefix) {
			continue
		}

		snapshot := datasetSnapshot{name: fields[0]}
		snapshot.checkpoint = fields[2] == "true" && strings.HasPrefix(fields[0], prefix+CheckpointPrefix)

		if snapshot.checkpoint {
			snapshot.meta = checkpointFromFields(cloneDataset, fields)
		}

		snapshots = append(snapshots, snapshot)
	}

	return snapshots
}

func checkpointFromFields(cloneDataset string, fields []string) models.Checkpoint {
	name := strings.TrimPrefix(fields[0], cloneDataset+"@"+CheckpointPrefix)

	createdAt, err := time.Parse(time.RFC3339Nano, fields[6])
	if err != nil {
		createdAt = parseUnixSeconds(fields[1])
	}

	pgMajor := fields[7]
	if pgMajor == empty {
		pgMajor = ""
	}

	return models.Checkpoint{
		Name:       name,
		SnapshotID: fields[0],
		Dataset:    cloneDataset,
		CreatedAt:  models.NewLocalTime(createdAt),
		Message:    decodeCheckpointMessage(fields[5]),
		Auto:       fields[4] == "true",
		PGMajor:    pgMajor,
	}
}

func parseUnixSeconds(value string) time.Time {
	seconds, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return time.Time{}
	}

	return time.Unix(seconds, 0).UTC()
}
