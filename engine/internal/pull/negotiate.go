/*
2026 © Postgres.ai
*/

package pull

import (
	"bytes"
	"context"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/runners"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

var (
	datasetNameRegexp  = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.:/-]*$`)
	snapshotNameRegexp = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.:/-]*@[a-zA-Z0-9_][a-zA-Z0-9_.:-]*$`)
	bookmarkNameRegexp = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.:/-]*#[a-zA-Z0-9_][a-zA-Z0-9_.:-]*$`)
	guidRegexp         = regexp.MustCompile(`^[0-9]+$`)
	resumeTokenRegexp  = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{7,}$`)
	branchNameRegexp   = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_-]*$`)
)

// LocalSnapshot identifies a snapshot on the local ZFS pool by its portable GUID.
type LocalSnapshot struct {
	GUID     string
	Name     string
	Creation int64
}

// IsValidDatasetName reports whether name is a safe ZFS dataset name.
func IsValidDatasetName(name string) bool {
	return datasetNameRegexp.MatchString(name) && !strings.Contains(name, "..")
}

// IsValidSnapshotName reports whether name is a safe ZFS snapshot identifier (dataset@snap).
func IsValidSnapshotName(name string) bool {
	return snapshotNameRegexp.MatchString(name) && !strings.Contains(name, "..")
}

// IsValidBookmarkName reports whether name is a safe ZFS bookmark identifier (dataset#bookmark).
func IsValidBookmarkName(name string) bool {
	return bookmarkNameRegexp.MatchString(name) && !strings.Contains(name, "..")
}

// IsValidGUID reports whether guid is a valid ZFS unsigned integer GUID.
func IsValidGUID(guid string) bool {
	return guidRegexp.MatchString(guid)
}

// IsValidResumeToken reports whether token is a safe ZFS receive_resume_token value.
func IsValidResumeToken(token string) bool {
	return resumeTokenRegexp.MatchString(token)
}

// IsValidBranchName reports whether name is a valid DBLab branch name.
func IsValidBranchName(name string) bool {
	return branchNameRegexp.MatchString(name)
}

// ListLocalSnapshots queries ZFS for snapshots under dataset, returning portable GUIDs and names.
func ListLocalSnapshots(ctx context.Context, runner runners.StreamRunner, dataset string) ([]LocalSnapshot, error) {
	if !IsValidDatasetName(dataset) {
		return nil, fmt.Errorf("invalid dataset name %q", dataset)
	}

	out, err := runZFSOutput(ctx, runner, "list", "-H", "-p", "-t", "snapshot", "-o", "guid,name,creation", "-r", dataset)
	if err != nil {
		// Dataset may not exist yet on an initial full pull.
		if strings.Contains(strings.ToLower(err.Error()), "dataset does not exist") {
			return nil, nil
		}

		return nil, fmt.Errorf("failed to list local snapshots for %s: %w", dataset, err)
	}

	return ParseLocalSnapshots(out), nil
}

// ParseLocalSnapshots parses `zfs list -H -p -t snapshot -o guid,name,creation` output.
func ParseLocalSnapshots(raw string) []LocalSnapshot {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}

	lines := strings.Split(trimmed, "\n")
	snaps := make([]LocalSnapshot, 0, len(lines))

	for _, line := range lines {
		fields := strings.Split(strings.TrimSpace(line), "\t")
		if len(fields) < 2 {
			continue
		}

		guid := strings.TrimSpace(fields[0])
		name := strings.TrimSpace(fields[1])
		if !IsValidGUID(guid) || !IsValidSnapshotName(name) {
			continue
		}

		var creation int64
		if len(fields) >= 3 {
			creation, _ = strconv.ParseInt(strings.TrimSpace(fields[2]), 10, 64)
		}

		snaps = append(snaps, LocalSnapshot{
			GUID:     guid,
			Name:     name,
			Creation: creation,
		})
	}

	return snaps
}

// GetReceiveResumeToken reads the ZFS receive_resume_token property for dataset, returning empty if unset.
func GetReceiveResumeToken(ctx context.Context, runner runners.StreamRunner, dataset string) (string, error) {
	if !IsValidDatasetName(dataset) {
		return "", fmt.Errorf("invalid dataset name %q", dataset)
	}

	out, err := runZFSOutput(ctx, runner, "get", "-H", "-o", "value", "receive_resume_token", dataset)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "dataset does not exist") {
			return "", nil
		}

		return "", fmt.Errorf("failed to read receive_resume_token for %s: %w", dataset, err)
	}

	token := strings.TrimSpace(out)
	if token == "" || token == "-" {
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

	// Find the most recent common snapshot GUID between remote history and local pool.
	if base, ok := findLatestCommonBase(localByGUID, manifest.AvailableSnapshots, manifest.GUID); ok {
		plan.Mode = models.PullModeIncremental
		plan.BaseGUID = base.GUID
		plan.BaseSnapshot = base.SnapshotName
		return plan, nil
	}

	plan.Mode = models.PullModeFull
	return plan, nil
}

func findLatestCommonBase(
	localByGUID map[string]LocalSnapshot,
	remoteAvailable []models.SnapshotEntry,
	targetGUID string,
) (models.SnapshotEntry, bool) {
	candidates := make([]models.SnapshotEntry, 0, len(remoteAvailable))
	for _, entry := range remoteAvailable {
		if entry.GUID == "" || entry.GUID == targetGUID {
			continue
		}

		if !IsValidSnapshotName(entry.SnapshotName) {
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

// BuildSendArgs constructs the zfs send argument slice for the negotiated plan.
func BuildSendArgs(plan models.PullPlan) ([]string, error) {
	switch plan.Mode {
	case models.PullModeResume:
		if !IsValidResumeToken(plan.ResumeToken) {
			return nil, fmt.Errorf("invalid resume token %q", plan.ResumeToken)
		}

		return []string{"send", "-t", plan.ResumeToken}, nil

	case models.PullModeIncremental:
		if !IsValidSnapshotName(plan.BaseSnapshot) {
			return nil, fmt.Errorf("invalid base snapshot %q", plan.BaseSnapshot)
		}

		if !IsValidSnapshotName(plan.TargetSnapshot) {
			return nil, fmt.Errorf("invalid target snapshot %q", plan.TargetSnapshot)
		}

		return []string{"send", "-c", "-i", plan.BaseSnapshot, plan.TargetSnapshot}, nil

	case models.PullModeFull:
		if !IsValidSnapshotName(plan.TargetSnapshot) {
			return nil, fmt.Errorf("invalid target snapshot %q", plan.TargetSnapshot)
		}

		return []string{"send", "-c", plan.TargetSnapshot}, nil

	case models.PullModeNoop:
		return nil, fmt.Errorf("cannot build zfs send args for noop plan")

	default:
		return nil, fmt.Errorf("unsupported pull mode %q", plan.Mode)
	}
}

// BuildReceiveArgs constructs the zfs receive argument slice with resumable receive (-s) enabled.
func BuildReceiveArgs(targetDataset string, force bool) ([]string, error) {
	if !IsValidDatasetName(targetDataset) {
		return nil, fmt.Errorf("invalid target dataset %q", targetDataset)
	}

	args := []string{"receive", "-s"}
	if force {
		args = append(args, "-F")
	}

	args = append(args, targetDataset)
	return args, nil
}

// runZFSOutput executes a short metadata ZFS command via StreamRunner and returns stdout.
func runZFSOutput(ctx context.Context, runner runners.StreamRunner, args ...string) (string, error) {
	if runner == nil {
		return "", fmt.Errorf("stream runner is nil")
	}

	var stdout bytes.Buffer
	_, err := runner.RunStream(ctx, "zfs", args, runners.StreamOptions{
		Stdout: &stdout,
	})
	if err != nil {
		return "", err
	}

	return strings.TrimSpace(stdout.String()), nil
}
