/*
2026 © Postgres.ai
*/

package pull

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/runners"
	"gitlab.com/postgres-ai/database-lab/v3/internal/zfscmd"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/util/branching"
)

const (
	branchPropKey           = "dle:branch"
	parentPropKey           = "dle:parent"
	childPropKey            = "dle:child"
	messagePropKey          = "dle:message"
	maskedOnlyPropKey       = "dle:masked_only"
	maskingPolicySHAPropKey = "dle:masking_policy_sha"
	hasBRTSubclonesPropKey  = "dle:has_brt_subclones"
	pgMajorPropKey          = "dle:pg_major"
	pgMinorPropKey          = "dle:pg_minor"
	glibcVersionPropKey     = "dle:glibc_version"
	collationVersionPropKey = "dle:collation_version"
	// ReceivedPropKey marks snapshots accepted via pull/push receive so clone creation strips remote postgresql.auto.conf.
	ReceivedPropKey = "dle:received"
	// ReceivePendingPropKey is set on a dataset while the snapshots a receive adds to it are not all marked
	// with ReceivedPropKey. Its value is the createtxg above which a snapshot of the dataset is a received one.
	ReceivePendingPropKey = "dle:receive_pending"
	dataStateAtKey        = "dblab:datastateat"
	zfsEmptyProperty      = zfscmd.Unset
)

var (
	zfsUserPropKeyRegexp = regexp.MustCompile(`^(dle|dblab):[a-zA-Z0-9_.-]+$`)

	// allowedRemoteDLEProperties is the strict allowlist of metadata properties that may be
	// copied from a remote manifest onto a locally received snapshot. Graph pointers
	// (dle:parent, dle:child, dle:root, dle:branch) are NEVER blindly copied from remote.
	allowedRemoteDLEProperties = map[string]struct{}{
		dataStateAtKey:          {},
		messagePropKey:          {},
		maskedOnlyPropKey:       {},
		maskingPolicySHAPropKey: {},
		pgMajorPropKey:          {},
		pgMinorPropKey:          {},
		glibcVersionPropKey:     {},
		collationVersionPropKey: {},
	}
)

// IsAllowedUserPropertyKey reports whether key is a valid dle:* or dblab:* ZFS user property.
func IsAllowedUserPropertyKey(key string) bool {
	return zfsUserPropKeyRegexp.MatchString(key)
}

// ReadDLEProperties reads locally-set dle:* and dblab:* ZFS user properties from snapshotName.
func ReadDLEProperties(ctx context.Context, runner runners.StreamRunner, snapshotName string) (map[string]string, error) {
	if !IsValidSnapshotName(snapshotName) {
		return nil, fmt.Errorf("invalid snapshot name %q", snapshotName)
	}

	properties, err := zfscmd.New(runner).Get(ctx, zfscmd.GetOptions{
		Scope:      zfscmd.Scope{Targets: []string{snapshotName}},
		Properties: []string{allProperties},
		Sources:    []string{localSource},
	})
	if err != nil {
		return nil, fmt.Errorf("failed to read ZFS user properties for %s: %w", snapshotName, err)
	}

	props := make(map[string]string)

	for _, property := range properties {
		value := strings.TrimSpace(property.Value())

		if !IsAllowedUserPropertyKey(property.Name) || value == "" {
			continue
		}

		props[property.Name] = value
	}

	return props, nil
}

// SanitizeReceivedProperties builds the local ZFS user properties to apply to a received snapshot.
// Only allowlisted metadata properties are copied from remoteProps; foreign dle:parent and dle:child
// snapshot references are NEVER copied. localParent is written to dle:parent only when non-empty
// (verified to exist on the local pool).
func SanitizeReceivedProperties(
	remoteProps map[string]string,
	branch string,
	localParent string,
	dataStateAt string,
) map[string]string {
	out := make(map[string]string, len(remoteProps)+minSnapshotFields)

	for k, v := range remoteProps {
		if _, allowed := allowedRemoteDLEProperties[k]; !allowed {
			continue
		}

		trimmed := strings.TrimSpace(v)
		if trimmed == "" || trimmed == zfsEmptyProperty {
			continue
		}

		out[k] = trimmed
	}

	if dataStateAt != "" && out[dataStateAtKey] == "" {
		out[dataStateAtKey] = strings.TrimSpace(dataStateAt)
	}

	if localParent != "" && IsValidSnapshotName(localParent) {
		out[parentPropKey] = localParent
	}

	out[ReceivedPropKey] = "true"

	return MergeBranchProperty(out, branch)
}

// RewritePoolReferences returns a copy of props with pool prefixes in dle:parent and dle:child
// rewritten from sourcePool to targetPool. Prefer SanitizeReceivedProperties when receiving
// remote snapshots so foreign snapshot IDs that do not exist locally are never copied.
func RewritePoolReferences(props map[string]string, sourcePool, targetPool string) map[string]string {
	out := make(map[string]string, len(props))
	for k, v := range props {
		out[k] = v
	}

	if sourcePool == "" || targetPool == "" || sourcePool == targetPool {
		return out
	}

	for _, refKey := range []string{parentPropKey, childPropKey} {
		val, ok := out[refKey]
		if !ok || val == "" || val == zfsEmptyProperty {
			continue
		}

		parts := branching.SplitPropertySet(val)
		for i, part := range parts {
			parts[i] = rewriteDatasetPrefix(part, sourcePool, targetPool)
		}

		out[refKey] = branching.JoinPropertySet(parts)
	}

	return out
}

func rewriteDatasetPrefix(snapID, sourcePool, targetPool string) string {
	if strings.HasPrefix(snapID, sourcePool+"@") {
		return targetPool + snapID[len(sourcePool):]
	}

	if strings.HasPrefix(snapID, sourcePool+"/") {
		return targetPool + snapID[len(sourcePool):]
	}

	return snapID
}

// ApplyDLEProperties sets dle:* and dblab:* ZFS user properties onto localSnapshot after zfs receive.
// Keys are validated and applied in deterministic sorted order.
func ApplyDLEProperties(
	ctx context.Context,
	runner runners.StreamRunner,
	localSnapshot string,
	props map[string]string,
) (int, error) {
	if !IsValidSnapshotName(localSnapshot) {
		return 0, fmt.Errorf("invalid local snapshot name %q", localSnapshot)
	}

	if len(props) == 0 {
		return 0, nil
	}

	keys := make([]string, 0, len(props))

	for k := range props {
		if !IsAllowedUserPropertyKey(k) {
			return 0, fmt.Errorf("disallowed ZFS user property key %q", k)
		}

		keys = append(keys, k)
	}

	sort.Strings(keys)

	client := zfscmd.New(runner)
	applied := 0

	for _, k := range keys {
		val := strings.TrimSpace(props[k])
		if val == "" {
			val = zfsEmptyProperty
		}

		if containsControlRune(val) {
			return applied, fmt.Errorf("property %q contains disallowed control characters", k)
		}

		if err := client.Set(ctx, localSnapshot, map[string]string{k: val}); err != nil {
			return applied, fmt.Errorf("failed to set ZFS property %s on %s: %w", k, localSnapshot, err)
		}

		applied++
	}

	return applied, nil
}

// MergeBranchProperty ensures branch is present in the comma-separated dle:branch property.
func MergeBranchProperty(props map[string]string, branch string) map[string]string {
	out := make(map[string]string, len(props)+1)
	for k, v := range props {
		out[k] = v
	}

	if branch == "" {
		return out
	}

	out[branchPropKey] = branching.AddToPropertySet(out[branchPropKey], branch)

	return out
}

// RemoveBranchProperty removes branch from a comma-separated dle:branch property,
// returning "-" if no branches remain.
func RemoveBranchProperty(existing, branch string) string {
	remaining := branching.RemoveFromPropertySet(existing, branch)
	if remaining == "" {
		return zfsEmptyProperty
	}

	return remaining
}

// ListLocalBranchHeads reads dle:branch across all snapshots under dataset and returns
// a map of snapshotName -> raw dle:branch value (excluding unset "-" values).
func ListLocalBranchHeads(
	ctx context.Context,
	runner runners.StreamRunner,
	dataset string,
) (map[string]string, error) {
	if !IsValidDatasetName(dataset) {
		return nil, fmt.Errorf("invalid dataset name %q", dataset)
	}

	properties, err := zfscmd.New(runner).Get(ctx, zfscmd.GetOptions{
		Scope:      snapshotsUnder(dataset),
		Properties: []string{branchPropKey},
	})
	if err != nil {
		if errors.Is(err, zfscmd.ErrNotFound) {
			return map[string]string{}, nil
		}

		return nil, fmt.Errorf("failed to list branch heads for %s: %w", dataset, err)
	}

	heads := make(map[string]string)

	for _, property := range properties {
		value := strings.TrimSpace(property.Value())

		if !IsValidSnapshotName(property.Dataset) || value == "" {
			continue
		}

		heads[property.Dataset] = value
	}

	return heads, nil
}

// FindBranchHead returns the snapshot name and raw dle:branch value for branch, or ("", "") if not found.
func FindBranchHead(branchProps map[string]string, branch string) (string, string) {
	if branch == "" || len(branchProps) == 0 {
		return "", ""
	}

	snaps := make([]string, 0, len(branchProps))
	for snap := range branchProps {
		snaps = append(snaps, snap)
	}

	sort.Strings(snaps)

	for _, snap := range snaps {
		if raw := branchProps[snap]; branching.InPropertySet(raw, branch) {
			return snap, raw
		}
	}

	return "", ""
}

// AdvanceBranchHead removes branch from prevHeadSnap's dle:branch property after newHeadSnap
// has received the branch pointer, leaving any other branch tags on prevHeadSnap intact.
func AdvanceBranchHead(
	ctx context.Context,
	runner runners.StreamRunner,
	prevHeadSnap string,
	prevHeadBranches string,
	newHeadSnap string,
	branch string,
) error {
	if prevHeadSnap == "" || prevHeadSnap == newHeadSnap || branch == "" {
		return nil
	}

	if !IsValidSnapshotName(prevHeadSnap) {
		return fmt.Errorf("invalid previous branch head snapshot %q", prevHeadSnap)
	}

	updated := RemoveBranchProperty(prevHeadBranches, branch)
	if err := zfscmd.New(runner).Set(ctx, prevHeadSnap, map[string]string{branchPropKey: updated}); err != nil {
		return fmt.Errorf("failed to clear branch %q from previous head %s: %w", branch, prevHeadSnap, err)
	}

	return nil
}

// ErrBranchOwnedLocally is returned when a receive would replace a local branch or create another head.
var ErrBranchOwnedLocally = errors.New("branch is already owned by a local snapshot")

type branchHeadInfo struct {
	branches string
	received bool
}

// poolRootOf returns the root ZFS pool name before the first '/'.
func poolRootOf(dataset string) string {
	root, _, _ := strings.Cut(strings.TrimSpace(dataset), "/")

	return root
}

// listDatasetBranchHeads reads dle:branch and dle:received across all snapshots under dataset.
func listDatasetBranchHeads(
	ctx context.Context,
	runner runners.StreamRunner,
	dataset string,
) (map[string]branchHeadInfo, error) {
	if !IsValidDatasetName(dataset) {
		return nil, fmt.Errorf("invalid dataset name %q", dataset)
	}

	properties, err := zfscmd.New(runner).Get(ctx, zfscmd.GetOptions{
		Scope:      snapshotsUnder(dataset),
		Properties: []string{branchPropKey, ReceivedPropKey},
	})
	if err != nil {
		if errors.Is(err, zfscmd.ErrNotFound) {
			return map[string]branchHeadInfo{}, nil
		}

		return nil, fmt.Errorf("failed to list branch heads for %s: %w", dataset, err)
	}

	bySnap := make(map[string]branchHeadInfo)

	for _, property := range properties {
		if !IsValidSnapshotName(property.Dataset) {
			continue
		}

		value := strings.TrimSpace(property.Value())
		if value == "" {
			continue
		}

		info := bySnap[property.Dataset]

		switch property.Name {
		case branchPropKey:
			info.branches = value
		case ReceivedPropKey:
			if strings.EqualFold(value, "true") {
				info.received = true
			}
		}

		bySnap[property.Dataset] = info
	}

	heads := make(map[string]branchHeadInfo, len(bySnap))

	for snap, info := range bySnap {
		if info.branches != "" {
			heads[snap] = info
		}
	}

	return heads, nil
}

// checkReceiveBranchOwnership refuses to overwrite local work or establish a branch head in a second dataset.
func checkReceiveBranchOwnership(
	ctx context.Context,
	runner runners.StreamRunner,
	targetDataset string,
	branch string,
) error {
	if runner == nil || branch == "" {
		return nil
	}

	scope := targetDataset
	if poolRoot := poolRootOf(targetDataset); poolRoot != "" && poolRoot != targetDataset {
		scope = poolRoot
	}

	heads, err := listDatasetBranchHeads(ctx, runner, scope)
	if err != nil {
		return err
	}

	snaps := make([]string, 0, len(heads))
	for snap := range heads {
		snaps = append(snaps, snap)
	}

	sort.Strings(snaps)

	hasTargetHead := findReceivedBranchHeadInDataset(heads, targetDataset, branch) != ""

	for _, snap := range snaps {
		info := heads[snap]
		if branching.InPropertySet(info.branches, branch) && (!info.received || !hasTargetHead) {
			return fmt.Errorf("%w: branch %q is owned by local snapshot %s", ErrBranchOwnedLocally, branch, snap)
		}
	}

	return nil
}

// findReceivedBranchHeadInDataset returns the received snapshot directly belonging to targetDataset
// that carries branch in its dle:branch property, or empty if none exists.
func findReceivedBranchHeadInDataset(heads map[string]branchHeadInfo, targetDataset, branch string) string {
	if branch == "" || len(heads) == 0 {
		return ""
	}

	snaps := make([]string, 0, len(heads))
	for snap := range heads {
		snaps = append(snaps, snap)
	}

	sort.Strings(snaps)

	for _, snap := range snaps {
		if SnapshotDataset(snap) != targetDataset {
			continue
		}

		info := heads[snap]
		if info.received && branching.InPropertySet(info.branches, branch) {
			return snap
		}
	}

	return ""
}

// ClearStaleBranchHeads removes branch from every received snapshot directly belonging to
// targetDataset other than newHeadSnap that carries branch in its dle:branch property.
// Current branch heads are read right before updating so concurrent deletions are not overwritten,
// and snapshots outside targetDataset or without dle:received=true are never modified.
func ClearStaleBranchHeads(
	ctx context.Context,
	runner runners.StreamRunner,
	targetDataset string,
	newHeadSnap string,
	branch string,
) error {
	if branch == "" || targetDataset == "" {
		return nil
	}

	heads, err := listDatasetBranchHeads(ctx, runner, targetDataset)
	if err != nil {
		return err
	}

	snaps := make([]string, 0, len(heads))
	for snap := range heads {
		snaps = append(snaps, snap)
	}

	sort.Strings(snaps)

	for _, snap := range snaps {
		if snap == newHeadSnap || SnapshotDataset(snap) != targetDataset {
			continue
		}

		info := heads[snap]
		if !info.received || !branching.InPropertySet(info.branches, branch) {
			continue
		}

		if err := AdvanceBranchHead(ctx, runner, snap, info.branches, newHeadSnap, branch); err != nil {
			if errors.Is(err, zfscmd.ErrNotFound) {
				continue
			}

			return err
		}
	}

	return nil
}

// LinkLocalChild appends localChild to localParent's comma-separated dle:child property.
func LinkLocalChild(
	ctx context.Context,
	runner runners.StreamRunner,
	localParent string,
	localChild string,
) error {
	if localParent == "" || localChild == "" || localParent == localChild {
		return nil
	}

	if !IsValidSnapshotName(localParent) || !IsValidSnapshotName(localChild) {
		return fmt.Errorf("invalid snapshot names for parent-child link: %q -> %q", localParent, localChild)
	}

	client := zfscmd.New(runner)

	existing, err := client.GetValue(ctx, localParent, childPropKey)
	if err != nil {
		return fmt.Errorf("failed to read %s on %s: %w", childPropKey, localParent, err)
	}

	if branching.InPropertySet(existing, localChild) {
		return nil
	}

	nextVal := branching.AddToPropertySet(existing, localChild)

	if err := client.Set(ctx, localParent, map[string]string{childPropKey: nextVal}); err != nil {
		return fmt.Errorf("failed to update %s on %s: %w", childPropKey, localParent, err)
	}

	return nil
}

// MarshalManifest encodes a SnapshotManifest as JSON for transport.
func MarshalManifest(m models.SnapshotManifest) ([]byte, error) {
	data, err := json.Marshal(m)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal snapshot manifest: %w", err)
	}

	return data, nil
}

// UnmarshalManifest decodes a JSON SnapshotManifest payload.
func UnmarshalManifest(data []byte) (models.SnapshotManifest, error) {
	var m models.SnapshotManifest
	if err := json.Unmarshal(data, &m); err != nil {
		return models.SnapshotManifest{}, fmt.Errorf("failed to unmarshal snapshot manifest: %w", err)
	}

	return m, nil
}

// BuildManifest assembles a SnapshotManifest for snapshotName using live ZFS properties and environment info.
func BuildManifest(
	ctx context.Context,
	runner runners.StreamRunner,
	snapshotName string,
	branch string,
	env LocalEnv,
	maskedOnly bool,
	maskingPolicySHA string,
	hasBRTSubclones bool,
	repo *models.Repo,
	available []models.SnapshotEntry,
) (models.SnapshotManifest, error) {
	if !IsValidSnapshotName(snapshotName) {
		return models.SnapshotManifest{}, fmt.Errorf("invalid snapshot name %q", snapshotName)
	}

	guid, err := zfscmd.New(runner).GetValue(ctx, snapshotName, guidColumn)
	if err != nil {
		return models.SnapshotManifest{}, fmt.Errorf("failed to read snapshot guid for %s: %w", snapshotName, err)
	}

	if !IsValidGUID(guid) {
		return models.SnapshotManifest{}, fmt.Errorf("invalid guid %q returned for %s", guid, snapshotName)
	}

	props, err := ReadDLEProperties(ctx, runner, snapshotName)
	if err != nil {
		return models.SnapshotManifest{}, err
	}

	pgMajor := env.PGMajor
	if pgMajor <= 0 {
		pgMajor, _ = strconv.Atoi(strings.TrimSpace(props[pgMajorPropKey]))
	}

	pgMinor := env.PGMinor
	if pgMinor <= 0 {
		pgMinor, _ = strconv.Atoi(strings.TrimSpace(props[pgMinorPropKey]))
	}

	glibcVersion := strings.TrimSpace(env.GlibcVersion)
	if glibcVersion == "" {
		glibcVersion = strings.TrimSpace(props[glibcVersionPropKey])
	}

	collationVersion := strings.TrimSpace(env.CollationVersion)
	if collationVersion == "" {
		collationVersion = strings.TrimSpace(props[collationVersionPropKey])
	}

	if collationVersion == "" {
		collationVersion = glibcVersion
	}

	if maskingPolicySHA == "" {
		maskingPolicySHA = strings.TrimSpace(props[maskingPolicySHAPropKey])
	}

	if !maskedOnly && strings.EqualFold(strings.TrimSpace(props[maskedOnlyPropKey]), "true") {
		maskedOnly = true
	}

	if !hasBRTSubclones {
		hasBRTSubclones = DetectBRTSubclones(ctx, runner, snapshotName, props)
	}

	dataStateAt := props[dataStateAtKey]
	originSnapshot := ReadDatasetOrigin(ctx, runner, SnapshotDataset(snapshotName))

	return models.SnapshotManifest{
		GUID:               guid,
		SnapshotName:       snapshotName,
		OriginSnapshot:     originSnapshot,
		Branch:             branch,
		DataStateAt:        dataStateAt,
		Arch:               normalizeArch(env.Arch),
		PGMajor:            pgMajor,
		PGMinor:            pgMinor,
		GlibcVersion:       glibcVersion,
		CollationVersion:   collationVersion,
		ZFSFeatures:        append([]string(nil), env.ZFSFeatures...),
		MaskingPolicySHA:   maskingPolicySHA,
		MaskedOnly:         maskedOnly,
		HasBRTSubclones:    hasBRTSubclones,
		DLEProperties:      props,
		RepoMetadata:       repo,
		AvailableSnapshots: available,
	}, nil
}

// SnapshotEntryMetadata holds per-snapshot provenance metadata read from ZFS properties.
type SnapshotEntryMetadata struct {
	DataStateAt      string
	MaskedOnly       *bool
	MaskingPolicySHA string
}

const dblabDataStateAtLayout = "20060102150405"

// FormatDataStateAtRFC3339 normalizes a DBLab dblab:datastateat value (YYYYMMDDHHMMSS or RFC 3339)
// into an RFC 3339 UTC timestamp, returning "" if it cannot be parsed (fail-closed against untrusted inputs).
func FormatDataStateAtRFC3339(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == zfsEmptyProperty || containsControlRune(trimmed) {
		return ""
	}

	if parsed, err := time.Parse(time.RFC3339Nano, trimmed); err == nil {
		return parsed.UTC().Format(time.RFC3339)
	}

	if parsed, err := time.Parse(dblabDataStateAtLayout, trimmed); err == nil {
		return parsed.UTC().Format(time.RFC3339)
	}

	return ""
}

// ReadSnapshotEntriesMetadata reads per-snapshot dblab:datastateat, dle:masked_only, and
// dle:masking_policy_sha across all snapshots under dataset.
func ReadSnapshotEntriesMetadata(
	ctx context.Context,
	runner runners.StreamRunner,
	dataset string,
) map[string]SnapshotEntryMetadata {
	if runner == nil || !IsValidDatasetName(dataset) {
		return nil
	}

	properties, err := zfscmd.New(runner).Get(ctx, zfscmd.GetOptions{
		Scope:      snapshotsUnder(dataset),
		Properties: []string{dataStateAtKey, maskedOnlyPropKey, maskingPolicySHAPropKey},
		Sources:    []string{localSource},
	})
	if err != nil {
		return nil
	}

	out := make(map[string]SnapshotEntryMetadata)

	for _, property := range properties {
		if !IsValidSnapshotName(property.Dataset) {
			continue
		}

		val := strings.TrimSpace(property.Value())
		if val == "" {
			continue
		}

		meta := out[property.Dataset]

		switch property.Name {
		case dataStateAtKey:
			meta.DataStateAt = FormatDataStateAtRFC3339(val)
		case maskedOnlyPropKey:
			masked := strings.EqualFold(val, "true")
			meta.MaskedOnly = &masked
		case maskingPolicySHAPropKey:
			meta.MaskingPolicySHA = val
		}

		out[property.Dataset] = meta
	}

	return out
}

// SelectSnapshotEntry retargets manifest onto a specific entry from AvailableSnapshots.
// When entry differs from the branch head, head-only metadata (DataStateAt, MaskedOnly,
// MaskingPolicySHA, and head-specific DLEProperties) is replaced strictly with entry's own
// metadata or cleared so an older snapshot never inherits the branch head's provenance.
func SelectSnapshotEntry(manifest models.SnapshotManifest, entry models.SnapshotEntry) models.SnapshotManifest {
	if entry.SnapshotName == manifest.SnapshotName && (entry.GUID == "" || entry.GUID == manifest.GUID) {
		return manifest
	}

	origDataset := SnapshotDataset(manifest.SnapshotName)

	manifest.SnapshotName = entry.SnapshotName
	if IsValidGUID(entry.GUID) {
		manifest.GUID = entry.GUID
	} else {
		manifest.GUID = ""
	}

	manifest.DataStateAt = FormatDataStateAtRFC3339(entry.DataStateAt)
	manifest.MaskedOnly = entry.MaskedOnly != nil && *entry.MaskedOnly

	rawSHA := strings.TrimSpace(entry.MaskingPolicySHA)
	if rawSHA != "" && !containsControlRune(rawSHA) && models.IsValidMaskingPolicySHA(rawSHA) {
		manifest.MaskingPolicySHA = rawSHA
	} else {
		manifest.MaskingPolicySHA = ""
	}

	if SnapshotDataset(entry.SnapshotName) != origDataset {
		origin := strings.TrimSpace(entry.OriginSnapshot)
		if origin != "" && IsValidSnapshotName(origin) {
			manifest.OriginSnapshot = origin
		} else {
			manifest.OriginSnapshot = ""
		}
	}

	props := make(map[string]string, len(manifest.DLEProperties))

	for k, v := range manifest.DLEProperties {
		switch k {
		case dataStateAtKey,
			maskedOnlyPropKey,
			maskingPolicySHAPropKey,
			messagePropKey,
			branchPropKey,
			parentPropKey,
			childPropKey,
			hasBRTSubclonesPropKey:
			continue
		default:
			props[k] = v
		}
	}

	if manifest.DataStateAt != "" {
		props[dataStateAtKey] = manifest.DataStateAt
	}

	if manifest.MaskedOnly {
		props[maskedOnlyPropKey] = "true"
	}

	if manifest.MaskingPolicySHA != "" {
		props[maskingPolicySHAPropKey] = manifest.MaskingPolicySHA
	}

	manifest.DLEProperties = props

	return manifest
}

func containsControlRune(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}

	return false
}
