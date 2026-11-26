/*
2026 © Postgres.ai
*/

package pull

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/runners"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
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
	dataStateAtKey          = "dblab:datastateat"
	zfsEmptyProperty        = "-"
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

	out, err := runZFSOutput(ctx, runner, "get", "-H", "-o", "property,value", "-s", "local", "all", snapshotName)
	if err != nil {
		return nil, fmt.Errorf("failed to read ZFS user properties for %s: %w", snapshotName, err)
	}

	return ParseDLEProperties(out), nil
}

// ParseDLEProperties parses `zfs get -H -o property,value` output, keeping only dle:* and dblab:* keys.
func ParseDLEProperties(raw string) map[string]string {
	props := make(map[string]string)

	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}

		key, val, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}

		key = strings.TrimSpace(key)
		val = strings.TrimSpace(val)

		if !IsAllowedUserPropertyKey(key) || val == "" || val == zfsEmptyProperty {
			continue
		}

		props[key] = val
	}

	return props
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

		parts := strings.Split(val, ",")
		for i, part := range parts {
			parts[i] = rewriteDatasetPrefix(strings.TrimSpace(part), sourcePool, targetPool)
		}

		out[refKey] = strings.Join(parts, ",")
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

	applied := 0

	for _, k := range keys {
		val := strings.TrimSpace(props[k])
		if val == "" {
			val = zfsEmptyProperty
		}

		if containsControlRune(val) {
			return applied, fmt.Errorf("property %q contains disallowed control characters", k)
		}

		if _, err := runZFSOutput(ctx, runner, "set", k+"="+val, localSnapshot); err != nil {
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

	existing := out[branchPropKey]
	if existing == "" || existing == zfsEmptyProperty {
		out[branchPropKey] = branch
		return out
	}

	for _, part := range strings.Split(existing, ",") {
		if strings.TrimSpace(part) == branch {
			return out
		}
	}

	out[branchPropKey] = existing + "," + branch

	return out
}

// RemoveBranchProperty removes branch from a comma-separated dle:branch property,
// returning "-" if no branches remain.
func RemoveBranchProperty(existing, branch string) string {
	trimmed := strings.TrimSpace(existing)
	if trimmed == "" || trimmed == zfsEmptyProperty {
		return zfsEmptyProperty
	}

	parts := strings.Split(trimmed, ",")
	remaining := make([]string, 0, len(parts))

	for _, part := range parts {
		b := strings.TrimSpace(part)
		if b == "" || b == zfsEmptyProperty || b == branch {
			continue
		}

		remaining = append(remaining, b)
	}

	if len(remaining) == 0 {
		return zfsEmptyProperty
	}

	return strings.Join(remaining, ",")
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

	out, err := runZFSOutput(ctx, runner, "get", "-H", "-t", "snapshot", "-o", "name,value", branchPropKey, "-r", dataset)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "dataset does not exist") {
			return map[string]string{}, nil
		}

		return nil, fmt.Errorf("failed to list branch heads for %s: %w", dataset, err)
	}

	return ParseBranchHeads(out), nil
}

// ParseBranchHeads parses `zfs get -H -t snapshot -o name,value dle:branch` output.
func ParseBranchHeads(raw string) map[string]string {
	heads := make(map[string]string)

	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}

		snap, val, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}

		snap = strings.TrimSpace(snap)
		val = strings.TrimSpace(val)

		if !IsValidSnapshotName(snap) || val == "" || val == zfsEmptyProperty {
			continue
		}

		heads[snap] = val
	}

	return heads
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
		raw := branchProps[snap]
		for _, part := range strings.Split(raw, ",") {
			if strings.TrimSpace(part) == branch {
				return snap, raw
			}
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
	if _, err := runZFSOutput(ctx, runner, "set", branchPropKey+"="+updated, prevHeadSnap); err != nil {
		return fmt.Errorf("failed to clear branch %q from previous head %s: %w", branch, prevHeadSnap, err)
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

	existing, err := runZFSOutput(ctx, runner, "get", "-H", "-o", "value", childPropKey, localParent)
	if err != nil {
		return fmt.Errorf("failed to read %s on %s: %w", childPropKey, localParent, err)
	}

	existing = strings.TrimSpace(existing)

	var nextVal string

	if existing == "" || existing == zfsEmptyProperty {
		nextVal = localChild
	} else {
		for _, part := range strings.Split(existing, ",") {
			if strings.TrimSpace(part) == localChild {
				return nil
			}
		}

		nextVal = existing + "," + localChild
	}

	if _, err := runZFSOutput(ctx, runner, "set", childPropKey+"="+nextVal, localParent); err != nil {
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

	guidOut, err := runZFSOutput(ctx, runner, "get", "-H", "-p", "-o", "value", "guid", snapshotName)
	if err != nil {
		return models.SnapshotManifest{}, fmt.Errorf("failed to read snapshot guid for %s: %w", snapshotName, err)
	}

	guid := strings.TrimSpace(guidOut)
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

	return models.SnapshotManifest{
		GUID:               guid,
		SnapshotName:       snapshotName,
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

func containsControlRune(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}

	return false
}
