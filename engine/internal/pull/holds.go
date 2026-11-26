/*
2026 © Postgres.ai
*/

package pull

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/runners"
)

const (
	// HoldTagPrefix identifies ZFS holds and bookmarks managed by DBLab pull.
	HoldTagPrefix = "dle_pull_"

	// DefaultHoldTTL is the default expiry window for pull holds and bookmarks.
	DefaultHoldTTL = 7 * 24 * time.Hour

	minHoldFields      = 3
	minBookmarkFields  = 2
	bookmarkGUIDFields = 3
)

// HoldInfo describes an active ZFS user hold on a snapshot.
type HoldInfo struct {
	Snapshot  string
	Tag       string
	CreatedAt time.Time
}

// BookmarkInfo describes a ZFS pull bookmark.
type BookmarkInfo struct {
	Name      string
	GUID      string
	CreatedAt time.Time
}

// CleanupReport lists holds released and bookmarks destroyed during expiry cleanup.
type CleanupReport struct {
	ReleasedHolds      []HoldInfo
	DestroyedBookmarks []BookmarkInfo
}

// HoldTag returns the deterministic ZFS hold tag for a remote name (dle_pull_<remote>).
func HoldTag(remoteName string) (string, error) {
	if !IsValidRemoteName(remoteName) {
		return "", fmt.Errorf("invalid remote name %q", remoteName)
	}

	return HoldTagPrefix + remoteName, nil
}

// BookmarkName builds the deterministic ZFS bookmark name (<dataset>#dle_pull_<remote>_<snap>).
func BookmarkName(snapshotName, remoteName string) (string, error) {
	if !IsValidSnapshotName(snapshotName) {
		return "", fmt.Errorf("invalid snapshot name %q", snapshotName)
	}

	tag, err := HoldTag(remoteName)
	if err != nil {
		return "", err
	}

	dataset, snap, ok := strings.Cut(snapshotName, "@")
	if !ok || dataset == "" || snap == "" {
		return "", fmt.Errorf("invalid snapshot name %q", snapshotName)
	}

	bookmark := fmt.Sprintf("%s#%s_%s", dataset, tag, snap)
	if !IsValidBookmarkName(bookmark) {
		return "", fmt.Errorf("generated invalid bookmark name %q", bookmark)
	}

	return bookmark, nil
}

// HoldManager manages ZFS holds and bookmarks so retention never breaks incremental pull bases.
type HoldManager struct {
	runner runners.StreamRunner
}

// NewHoldManager creates a HoldManager backed by runner.
func NewHoldManager(runner runners.StreamRunner) *HoldManager {
	return &HoldManager{runner: runner}
}

// AcquireHold places a dle_pull_<remote> hold on snapshot.
func (h *HoldManager) AcquireHold(ctx context.Context, snapshot, remoteName string) (string, error) {
	if !IsValidSnapshotName(snapshot) {
		return "", fmt.Errorf("invalid snapshot name %q", snapshot)
	}

	tag, err := HoldTag(remoteName)
	if err != nil {
		return "", err
	}

	if _, err := runZFSOutput(ctx, h.runner, "hold", tag, snapshot); err != nil {
		// Treat an already-present hold with the same tag as idempotent.
		if strings.Contains(strings.ToLower(err.Error()), "tag already exists") {
			return tag, nil
		}

		return "", fmt.Errorf("failed to acquire zfs hold %s on %s: %w", tag, snapshot, err)
	}

	return tag, nil
}

// ReleaseHold removes a dle_pull_<remote> hold from snapshot.
func (h *HoldManager) ReleaseHold(ctx context.Context, snapshot, remoteName string) error {
	if !IsValidSnapshotName(snapshot) {
		return fmt.Errorf("invalid snapshot name %q", snapshot)
	}

	tag, err := HoldTag(remoteName)
	if err != nil {
		return err
	}

	return h.ReleaseHoldByTag(ctx, snapshot, tag)
}

// ReleaseHoldByTag removes a specific ZFS hold tag from snapshot.
func (h *HoldManager) ReleaseHoldByTag(ctx context.Context, snapshot, tag string) error {
	if !IsValidSnapshotName(snapshot) {
		return fmt.Errorf("invalid snapshot name %q", snapshot)
	}

	if !strings.HasPrefix(tag, HoldTagPrefix) || !IsValidRemoteName(strings.TrimPrefix(tag, HoldTagPrefix)) {
		return fmt.Errorf("invalid pull hold tag %q", tag)
	}

	if _, err := runZFSOutput(ctx, h.runner, "release", tag, snapshot); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "no such tag") {
			return nil
		}

		return fmt.Errorf("failed to release zfs hold %s on %s: %w", tag, snapshot, err)
	}

	return nil
}

// CreateBookmark creates a lightweight ZFS bookmark for snapshot under remoteName.
func (h *HoldManager) CreateBookmark(ctx context.Context, snapshot, remoteName string) (string, error) {
	bookmark, err := BookmarkName(snapshot, remoteName)
	if err != nil {
		return "", err
	}

	if _, err := runZFSOutput(ctx, h.runner, "bookmark", snapshot, bookmark); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "bookmark exists") {
			return bookmark, nil
		}

		return "", fmt.Errorf("failed to create bookmark %s from %s: %w", bookmark, snapshot, err)
	}

	return bookmark, nil
}

// DestroyBookmark removes a ZFS pull bookmark.
func (h *HoldManager) DestroyBookmark(ctx context.Context, bookmark string) error {
	if !IsValidBookmarkName(bookmark) {
		return fmt.Errorf("invalid bookmark name %q", bookmark)
	}

	if _, err := runZFSOutput(ctx, h.runner, "destroy", bookmark); err != nil {
		return fmt.Errorf("failed to destroy bookmark %s: %w", bookmark, err)
	}

	return nil
}

// RotateHold places a hold on newSnapshot before releasing oldSnapshot so no window is left unprotected.
func (h *HoldManager) RotateHold(
	ctx context.Context,
	oldSnapshot string,
	newSnapshot string,
	remoteName string,
	createBookmark bool,
) (string, error) {
	tag, err := h.AcquireHold(ctx, newSnapshot, remoteName)
	if err != nil {
		return "", err
	}

	if createBookmark {
		if _, err := h.CreateBookmark(ctx, newSnapshot, remoteName); err != nil {
			return tag, err
		}
	}

	if oldSnapshot != "" && oldSnapshot != newSnapshot {
		if err := h.ReleaseHold(ctx, oldSnapshot, remoteName); err != nil {
			return tag, err
		}
	}

	return tag, nil
}

// ListHolds returns all dle_pull_* ZFS holds across snapshots under dataset.
func (h *HoldManager) ListHolds(ctx context.Context, dataset string) ([]HoldInfo, error) {
	snaps, err := ListLocalSnapshots(ctx, h.runner, dataset)
	if err != nil {
		return nil, err
	}

	if len(snaps) == 0 {
		return nil, nil
	}

	args := append([]string{"holds", "-H", "-p"}, snapshotNames(snaps)...)

	out, err := runZFSOutput(ctx, h.runner, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to list zfs holds for %s: %w", dataset, err)
	}

	return ParseHolds(out), nil
}

// ParseHolds parses `zfs holds -H -p` output and returns only dle_pull_* holds.
func ParseHolds(raw string) []HoldInfo {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}

	lines := strings.Split(trimmed, "\n")
	holds := make([]HoldInfo, 0, len(lines))

	for _, line := range lines {
		fields := strings.Split(strings.TrimSpace(line), "\t")
		if len(fields) < minHoldFields {
			continue
		}

		snap := strings.TrimSpace(fields[0])
		tag := strings.TrimSpace(fields[1])
		tsRaw := strings.TrimSpace(fields[2])

		if !strings.HasPrefix(tag, HoldTagPrefix) || !IsValidSnapshotName(snap) {
			continue
		}

		unixSec, err := strconv.ParseInt(tsRaw, 10, 64)
		if err != nil {
			continue
		}

		holds = append(holds, HoldInfo{
			Snapshot:  snap,
			Tag:       tag,
			CreatedAt: time.Unix(unixSec, 0).UTC(),
		})
	}

	return holds
}

// ListBookmarks lists all dle_pull_* bookmarks under dataset.
func (h *HoldManager) ListBookmarks(ctx context.Context, dataset string) ([]BookmarkInfo, error) {
	if !IsValidDatasetName(dataset) {
		return nil, fmt.Errorf("invalid dataset name %q", dataset)
	}

	out, err := runZFSOutput(ctx, h.runner, "list", "-H", "-p", "-t", "bookmark", "-o", "name,creation,guid", "-r", dataset)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "dataset does not exist") {
			return nil, nil
		}

		return nil, fmt.Errorf("failed to list bookmarks for %s: %w", dataset, err)
	}

	return ParseBookmarks(out), nil
}

// ParseBookmarks parses `zfs list -H -p -t bookmark -o name,creation,guid` output for dle_pull_* bookmarks.
func ParseBookmarks(raw string) []BookmarkInfo {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}

	lines := strings.Split(trimmed, "\n")
	bookmarks := make([]BookmarkInfo, 0, len(lines))

	for _, line := range lines {
		fields := strings.Split(strings.TrimSpace(line), "\t")
		if len(fields) < minBookmarkFields {
			continue
		}

		name := strings.TrimSpace(fields[0])
		if !IsValidBookmarkName(name) {
			continue
		}

		_, suffix, ok := strings.Cut(name, "#")
		if !ok || !strings.HasPrefix(suffix, HoldTagPrefix) {
			continue
		}

		unixSec, err := strconv.ParseInt(strings.TrimSpace(fields[1]), 10, 64)
		if err != nil {
			continue
		}

		var guid string
		if len(fields) >= bookmarkGUIDFields {
			guid = strings.TrimSpace(fields[2])
		}

		bookmarks = append(bookmarks, BookmarkInfo{
			Name:      name,
			GUID:      guid,
			CreatedAt: time.Unix(unixSec, 0).UTC(),
		})
	}

	return bookmarks
}

// CleanupExpired releases all dle_pull_* holds and destroys all dle_pull_* bookmarks older than ttl.
func (h *HoldManager) CleanupExpired(
	ctx context.Context,
	dataset string,
	ttl time.Duration,
	now time.Time,
) (CleanupReport, error) {
	if ttl <= 0 {
		ttl = DefaultHoldTTL
	}

	if now.IsZero() {
		now = time.Now().UTC()
	}

	var report CleanupReport

	holds, err := h.ListHolds(ctx, dataset)
	if err != nil {
		return report, err
	}

	for _, hold := range holds {
		if now.Sub(hold.CreatedAt) > ttl {
			if err := h.ReleaseHoldByTag(ctx, hold.Snapshot, hold.Tag); err != nil {
				return report, err
			}

			report.ReleasedHolds = append(report.ReleasedHolds, hold)
		}
	}

	bookmarks, err := h.ListBookmarks(ctx, dataset)
	if err != nil {
		return report, err
	}

	for _, bm := range bookmarks {
		if now.Sub(bm.CreatedAt) > ttl {
			if err := h.DestroyBookmark(ctx, bm.Name); err != nil {
				return report, err
			}

			report.DestroyedBookmarks = append(report.DestroyedBookmarks, bm)
		}
	}

	return report, nil
}

func snapshotNames(snaps []LocalSnapshot) []string {
	names := make([]string, 0, len(snaps))

	for _, s := range snaps {
		names = append(names, s.Name)
	}

	return names
}
