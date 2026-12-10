/*
2026 © Postgres.ai
*/

package pull

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/runners"
	"gitlab.com/postgres-ai/database-lab/v3/internal/zfscmd"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const (
	defaultReceiveChildDataset = "dataset_1"
	minSnapshotFields          = 2

	nameColumn             = "name"
	guidColumn             = "guid"
	creationColumn         = "creation"
	clonesColumn           = "clones"
	originColumn           = "origin"
	resumeTokenProperty    = "receive_resume_token"
	allProperties          = "all"
	localSource            = "local"
	creationTimestampBase  = 10
	creationTimestampWidth = 64

	createTXGColumn   = "createtxg"
	ownSnapshotsDepth = 1
	txgBase           = 10
	txgWidth          = 64
)

var (
	snapshotColumns    = []string{guidColumn, nameColumn, creationColumn}
	ownSnapshotColumns = []string{nameColumn, createTXGColumn}
)

// snapshotsUnder selects every snapshot below dataset.
func snapshotsUnder(dataset string) zfscmd.Scope {
	return zfscmd.Scope{Targets: []string{dataset}, Types: []zfscmd.DatasetType{zfscmd.TypeSnapshot}, Recursive: true}
}

// untrustedReceiveProperties lists ZFS properties stripped with `-x` on `zfs receive`
// so a remote stream can never override local mount, execution, device, or sharing settings.
var untrustedReceiveProperties = []string{
	"mountpoint",
	"canmount",
	"sharenfs",
	"sharesmb",
	"exec",
	"setuid",
	"devices",
	"overlay",
	"zoned",
	"snapdir",
	"aclmode",
	"aclinherit",
	"keylocation",
	"encryption",
}

var (
	guidRegexp       = regexp.MustCompile(`^[0-9]+$`)
	branchNameRegexp = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_-]*$`)
)

// LocalSnapshot identifies a snapshot on the local ZFS pool by its portable GUID.
type LocalSnapshot struct {
	GUID     string
	Name     string
	Creation int64
}

// IsValidDatasetName reports whether name is a safe ZFS dataset name.
func IsValidDatasetName(name string) bool {
	return zfscmd.IsDatasetName(name)
}

// IsChildDatasetName reports whether name is a valid ZFS child dataset (contains '/' and is never a bare pool root).
func IsChildDatasetName(name string) bool {
	if !IsValidDatasetName(name) {
		return false
	}

	if strings.HasPrefix(name, "/") || strings.HasSuffix(name, "/") || strings.Contains(name, "//") {
		return false
	}

	poolPart, childPart, ok := strings.Cut(name, "/")

	return ok && poolPart != "" && childPart != ""
}

// DefaultReceiveDataset guarantees a child dataset target (<pool>/dataset_1) and never returns a bare pool root.
func DefaultReceiveDataset(poolOrDataset string) string {
	trimmed := strings.TrimSpace(poolOrDataset)
	if trimmed == "" {
		return ""
	}

	if IsChildDatasetName(trimmed) {
		return trimmed
	}

	if IsValidDatasetName(trimmed) && !strings.Contains(trimmed, "/") {
		return trimmed + "/" + defaultReceiveChildDataset
	}

	return trimmed
}

// IsValidSnapshotName reports whether name is a safe ZFS snapshot identifier (dataset@snap).
func IsValidSnapshotName(name string) bool {
	return zfscmd.IsSnapshotName(name)
}

// SnapshotDataset returns the ZFS dataset prefix before '@' in snapshotName, or empty if absent.
func SnapshotDataset(snapshotName string) string {
	dataset, _, ok := strings.Cut(strings.TrimSpace(snapshotName), "@")
	if !ok {
		return ""
	}

	return dataset
}

// IsValidBookmarkName reports whether name is a safe ZFS bookmark identifier (dataset#bookmark).
func IsValidBookmarkName(name string) bool {
	return zfscmd.IsBookmarkName(name)
}

// IsValidGUID reports whether guid is a valid ZFS unsigned integer GUID.
func IsValidGUID(guid string) bool {
	return guidRegexp.MatchString(guid)
}

// IsValidBranchName reports whether name is a valid DBLab branch name.
func IsValidBranchName(name string) bool {
	return branchNameRegexp.MatchString(name)
}

// ListLocalSnapshots queries ZFS for snapshots under dataset, returning portable GUIDs and names.
// Snapshots whose GUID or name is not a safe identifier are left out.
func ListLocalSnapshots(ctx context.Context, runner runners.StreamRunner, dataset string) ([]LocalSnapshot, error) {
	if !IsValidDatasetName(dataset) {
		return nil, fmt.Errorf("invalid dataset name %q", dataset)
	}

	records, err := zfscmd.New(runner).List(ctx, zfscmd.ListOptions{Scope: snapshotsUnder(dataset), Columns: snapshotColumns})
	if err != nil {
		// Dataset may not exist yet on an initial full pull.
		if errors.Is(err, zfscmd.ErrNotFound) {
			return nil, nil
		}

		return nil, fmt.Errorf("failed to list local snapshots for %s: %w", dataset, err)
	}

	var snaps []LocalSnapshot

	for _, record := range records {
		row := record.Reader()
		guid, name, created := row.Raw(guidColumn), row.Raw(nameColumn), row.Raw(creationColumn)

		if err := row.Err(); err != nil {
			return nil, err
		}

		if !IsValidGUID(guid) || !IsValidSnapshotName(name) {
			continue
		}

		creation, _ := strconv.ParseInt(created, creationTimestampBase, creationTimestampWidth)

		snaps = append(snaps, LocalSnapshot{GUID: guid, Name: name, Creation: creation})
	}

	return snaps, nil
}

// GetReceiveResumeToken reads the ZFS receive_resume_token property for dataset, returning empty if unset.
func GetReceiveResumeToken(ctx context.Context, runner runners.StreamRunner, dataset string) (string, error) {
	if !IsValidDatasetName(dataset) {
		return "", fmt.Errorf("invalid dataset name %q", dataset)
	}

	token, err := zfscmd.New(runner).GetValue(ctx, dataset, resumeTokenProperty)
	if err != nil {
		if errors.Is(err, zfscmd.ErrNotFound) {
			return "", nil
		}

		return "", fmt.Errorf("failed to read receive_resume_token for %s: %w", dataset, err)
	}

	if token == "" {
		return "", nil
	}

	if !IsValidResumeToken(token) {
		return "", fmt.Errorf("unexpected receive_resume_token format %q", token)
	}

	return token, nil
}

// NegotiatePlan determines the pull mode (resume, noop, incremental, or full) using portable ZFS GUIDs.
func NegotiatePlan(
	remoteName string,
	localSnaps []LocalSnapshot,
	resumeToken string,
	manifest models.SnapshotManifest,
	compat models.CompatibilityReport,
) (models.PullPlan, error) {
	plan := models.PullPlan{
		Remote:         remoteName,
		Branch:         manifest.Branch,
		TargetGUID:     manifest.GUID,
		TargetSnapshot: manifest.SnapshotName,
		TargetOrigin:   strings.TrimSpace(manifest.OriginSnapshot),
		Compatibility:  compat,
	}

	if !compat.Compatible {
		return plan, CompatibilityError(compat)
	}

	if !IsValidGUID(manifest.GUID) {
		return plan, fmt.Errorf("remote manifest has invalid target guid %q", manifest.GUID)
	}

	if !IsValidSnapshotName(manifest.SnapshotName) {
		return plan, fmt.Errorf("remote manifest has invalid target snapshot name %q", manifest.SnapshotName)
	}

	// Resume takes priority when a resumable partial receive token exists locally.
	resumeToken = strings.TrimSpace(resumeToken)
	if resumeToken != "" && resumeToken != "-" {
		if !IsValidResumeToken(resumeToken) {
			return plan, fmt.Errorf("invalid receive_resume_token %q", resumeToken)
		}

		plan.Mode = models.PullModeResume
		plan.ResumeToken = resumeToken

		return plan, nil
	}

	// Index local snapshots by portable ZFS GUID (pool-name independent).
	localByGUID := make(map[string]LocalSnapshot, len(localSnaps))

	for _, s := range localSnaps {
		if IsValidGUID(s.GUID) {
			localByGUID[s.GUID] = s
		}
	}

	// Target snapshot already exists locally.
	if localMatch, ok := localByGUID[manifest.GUID]; ok {
		plan.Mode = models.PullModeNoop
		plan.BaseGUID = localMatch.GUID
		plan.BaseSnapshot = localMatch.Name

		return plan, nil
	}

	// Find the most recent common snapshot GUID on the target's dataset or its ZFS origin snapshot.
	if base, ok := findLatestCommonBase(
		localByGUID,
		manifest.AvailableSnapshots,
		manifest.GUID,
		manifest.SnapshotName,
		manifest.OriginSnapshot,
	); ok {
		plan.Mode = models.PullModeIncremental
		plan.BaseGUID = base.GUID
		plan.BaseSnapshot = base.SnapshotName

		return plan, nil
	}

	plan.Mode = models.PullModeFull

	return plan, nil
}

// ReadDatasetOrigin reads the ZFS origin snapshot of dataset, returning empty if dataset is not a clone
// or its origin cannot be determined.
func ReadDatasetOrigin(ctx context.Context, runner runners.StreamRunner, dataset string) string {
	if runner == nil || !IsValidDatasetName(dataset) {
		return ""
	}

	origin, err := zfscmd.New(runner).GetValue(ctx, dataset, originColumn)
	if err != nil {
		return ""
	}

	origin = strings.TrimSpace(origin)
	if !IsValidSnapshotName(origin) {
		return ""
	}

	return origin
}

// ReadDatasetOrigins reads the clone origins within a pool in one ZFS query.
func ReadDatasetOrigins(ctx context.Context, runner runners.StreamRunner, pool string) map[string]string {
	if runner == nil || !IsValidDatasetName(pool) {
		return nil
	}

	properties, err := zfscmd.New(runner).Get(ctx, zfscmd.GetOptions{
		Scope: zfscmd.Scope{
			Targets:   []string{pool},
			Types:     []zfscmd.DatasetType{zfscmd.TypeFilesystem},
			Recursive: true,
		},
		Properties: []string{originColumn},
	})
	if err != nil {
		return nil
	}

	origins := make(map[string]string)

	for _, property := range properties {
		origin := strings.TrimSpace(property.Value())
		if IsValidDatasetName(property.Dataset) && IsValidSnapshotName(origin) {
			origins[property.Dataset] = origin
		}
	}

	return origins
}

// isValidIncrementalBase reports whether baseSnapshot can be used as the `zfs send -I/-i` base
// for targetSnapshot: either both snapshots live on the same ZFS dataset, or baseSnapshot is
// the target dataset's ZFS origin snapshot.
func isValidIncrementalBase(baseSnapshot, targetSnapshot, targetOrigin string) bool {
	if !IsValidSnapshotName(baseSnapshot) || !IsValidSnapshotName(targetSnapshot) {
		return false
	}

	if baseSnapshot == targetSnapshot {
		return false
	}

	targetDataset := SnapshotDataset(targetSnapshot)
	if targetDataset != "" && SnapshotDataset(baseSnapshot) == targetDataset {
		return true
	}

	trimmedOrigin := strings.TrimSpace(targetOrigin)

	return trimmedOrigin != "" && IsValidSnapshotName(trimmedOrigin) && baseSnapshot == trimmedOrigin
}

func findLatestCommonBase(
	localByGUID map[string]LocalSnapshot,
	remoteAvailable []models.SnapshotEntry,
	targetGUID string,
	targetSnapshot string,
	targetOrigin string,
) (models.SnapshotEntry, bool) {
	var targetCreation int64

	for _, entry := range remoteAvailable {
		if (targetGUID != "" && entry.GUID == targetGUID) ||
			(targetSnapshot != "" && entry.SnapshotName == targetSnapshot) {
			if entry.Creation > 0 {
				targetCreation = entry.Creation
			}

			break
		}
	}

	candidates := make([]models.SnapshotEntry, 0, len(remoteAvailable))

	for _, entry := range remoteAvailable {
		if entry.GUID == "" || entry.GUID == targetGUID {
			continue
		}

		if !isValidIncrementalBase(entry.SnapshotName, targetSnapshot, targetOrigin) {
			continue
		}

		// Never select a base that is not strictly older than the requested target snapshot.
		if targetCreation > 0 && entry.Creation > 0 && entry.Creation >= targetCreation {
			continue
		}

		if _, existsLocally := localByGUID[entry.GUID]; existsLocally {
			candidates = append(candidates, entry)
		}
	}

	if len(candidates) == 0 {
		return models.SnapshotEntry{}, false
	}

	// Prefer the newest common base by creation timestamp (stable fallback preserves input order).
	sort.SliceStable(candidates, func(i, j int) bool {
		return candidates[i].Creation > candidates[j].Creation
	})

	return candidates[0], true
}

// BuildSendOptions describes the zfs send stream of the negotiated plan.
// Incremental sends include intermediary snapshots (per #758) unless SkipIntermediaries is set.
func BuildSendOptions(plan models.PullPlan) (zfscmd.SendOptions, error) {
	switch plan.Mode {
	case models.PullModeResume:
		if !IsValidResumeToken(plan.ResumeToken) {
			return zfscmd.SendOptions{}, fmt.Errorf("invalid resume token %q", plan.ResumeToken)
		}

		return zfscmd.SendOptions{ResumeToken: plan.ResumeToken}, nil

	case models.PullModeIncremental:
		if !IsValidSnapshotName(plan.BaseSnapshot) {
			return zfscmd.SendOptions{}, fmt.Errorf("invalid base snapshot %q", plan.BaseSnapshot)
		}

		if !IsValidSnapshotName(plan.TargetSnapshot) {
			return zfscmd.SendOptions{}, fmt.Errorf("invalid target snapshot %q", plan.TargetSnapshot)
		}

		if !isValidIncrementalBase(plan.BaseSnapshot, plan.TargetSnapshot, plan.TargetOrigin) {
			return zfscmd.SendOptions{}, fmt.Errorf(
				"incremental base snapshot %q and target snapshot %q must belong to the same ZFS dataset or target origin",
				plan.BaseSnapshot,
				plan.TargetSnapshot,
			)
		}

		return zfscmd.SendOptions{
			Snapshot:          plan.TargetSnapshot,
			From:              plan.BaseSnapshot,
			SkipIntermediates: plan.SkipIntermediaries,
			Compressed:        true,
		}, nil

	case models.PullModeFull:
		if !IsValidSnapshotName(plan.TargetSnapshot) {
			return zfscmd.SendOptions{}, fmt.Errorf("invalid target snapshot %q", plan.TargetSnapshot)
		}

		return zfscmd.SendOptions{Snapshot: plan.TargetSnapshot, Compressed: true}, nil

	case models.PullModeNoop:
		return zfscmd.SendOptions{}, fmt.Errorf("cannot build zfs send args for noop plan")

	default:
		return zfscmd.SendOptions{}, fmt.Errorf("unsupported pull mode %q", plan.Mode)
	}
}

// BuildReceiveOptions describes a zfs receive into a child dataset: resumable (-s), never auto-mounted (-u),
// and with untrusted remote ZFS properties stripped (-x), so only allowlisted dle:* properties are applied
// via the manifest.
func BuildReceiveOptions(targetDataset string, force bool) (zfscmd.ReceiveOptions, error) {
	if !IsChildDatasetName(targetDataset) {
		return zfscmd.ReceiveOptions{}, fmt.Errorf(
			"invalid target dataset %q: must be a child dataset (e.g. <pool>/dataset_1), never a pool root",
			targetDataset,
		)
	}

	return zfscmd.ReceiveOptions{
		Target:            targetDataset,
		Resumable:         true,
		NoMount:           true,
		Force:             force,
		ExcludeProperties: untrustedReceiveProperties,
	}, nil
}

// AbortReceive discards any pending partial resumable receive state on targetDataset via
// `zfs receive -A <targetDataset>`. Missing datasets or datasets without partial receive state
// are treated as an idempotent no-op.
func AbortReceive(ctx context.Context, runner runners.StreamRunner, targetDataset string) error {
	if !IsChildDatasetName(targetDataset) {
		return fmt.Errorf(
			"invalid target dataset %q: must be a child dataset (e.g. <pool>/dataset_1), never a pool root",
			targetDataset,
		)
	}

	err := zfscmd.New(runner).AbortReceive(ctx, targetDataset)
	if err != nil {
		if errors.Is(err, zfscmd.ErrNotFound) || errors.Is(err, zfscmd.ErrNoResumableReceive) {
			return nil
		}

		return fmt.Errorf("failed to abort partial receive on %s: %w", targetDataset, err)
	}

	return nil
}
