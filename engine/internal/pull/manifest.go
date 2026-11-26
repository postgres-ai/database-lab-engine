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
	"strings"
	"unicode"

	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/runners"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const (
	dlePropPrefix    = "dle:"
	dblabPropPrefix  = "dblab:"
	branchPropKey    = "dle:branch"
	parentPropKey    = "dle:parent"
	childPropKey     = "dle:child"
	dataStateAtKey   = "dblab:datastateat"
	zfsEmptyProperty = "-"
)

var zfsUserPropKeyRegexp = regexp.MustCompile(`^(dle|dblab):[a-zA-Z0-9_.-]+$`)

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

// RewritePoolReferences returns a copy of props with pool prefixes in dle:parent and dle:child
// rewritten from sourcePool to targetPool so received metadata resolves on the local pool.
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

	dataStateAt := props[dataStateAtKey]

	return models.SnapshotManifest{
		GUID:               guid,
		SnapshotName:       snapshotName,
		Branch:             branch,
		DataStateAt:        dataStateAt,
		Arch:               normalizeArch(env.Arch),
		PGMajor:            env.PGMajor,
		PGMinor:            env.PGMinor,
		GlibcVersion:       env.GlibcVersion,
		CollationVersion:   env.CollationVersion,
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
