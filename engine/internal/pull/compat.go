/*
2026 © Postgres.ai
*/

// Package pull implements cloud-to-local incremental ZFS send/recv synchronization.
package pull

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

// Compatibility and provenance HTTP headers exchanged during pull/push streaming.
const (
	HeaderArch             = "X-DLE-Arch"
	HeaderPGMajor          = "X-DLE-PG-Major"
	HeaderPGMinor          = "X-DLE-PG-Minor"
	HeaderGlibcVersion     = "X-DLE-Glibc-Version"
	HeaderCollationVersion = "X-DLE-Collation-Version"
	HeaderZFSFeatures      = "X-DLE-ZFS-Features"
	HeaderRequireMasked    = "X-DLE-Require-Masked"
	HeaderMaskedOnly       = "X-DLE-Masked-Only"
	HeaderMaskingPolicySHA = "X-DLE-Masking-Policy-SHA"
	HeaderHasBRTSubclones  = "X-DLE-Has-BRT-Subclones"
	HeaderSnapshotGUID     = "X-DLE-Snapshot-GUID"
	HeaderSnapshotName     = "X-DLE-Snapshot-Name"
	HeaderPullMode         = "X-DLE-Pull-Mode"
	HeaderDataStateAt      = "X-DLE-Data-State-At"
	HeaderDLEProperties    = "X-DLE-Properties"
)

const (
	severityError         = "error"
	severityWarning       = "warning"
	maxDLEPropsHeaderSize = 16 * 1024
)

// IsValidMaskingPolicySHA reports whether sha is a valid SHA-256 hex digest (with optional sha256: prefix).
func IsValidMaskingPolicySHA(sha string) bool {
	return models.IsValidMaskingPolicySHA(sha)
}

func containsNormalizedMaskingSHA(allowed []string, target string) bool {
	normTarget := models.NormalizeMaskingPolicySHA(target)
	for _, entry := range allowed {
		if models.NormalizeMaskingPolicySHA(entry) == normTarget {
			return true
		}
	}

	return false
}

// LocalEnv describes the local host, Postgres, ZFS pool, and masking policy requirements.
type LocalEnv struct {
	Arch                     string
	PGMajor                  int
	PGMinor                  int
	GlibcVersion             string
	CollationVersion         string
	ZFSFeatures              []string
	RequireMasked            bool
	AllowedMaskingPolicySHAs []string
}

// CheckCompatibility enforces all B4 pre-transfer compatibility and provenance checks.
func CheckCompatibility(local LocalEnv, remote models.SnapshotManifest) models.CompatibilityReport {
	report := models.CompatibilityReport{
		Compatible: true,
	}

	addError := func(check, localVal, remoteVal, msg string) {
		report.Compatible = false
		report.Issues = append(report.Issues, models.CompatibilityIssue{
			Check:    check,
			Severity: severityError,
			Local:    localVal,
			Remote:   remoteVal,
			Message:  msg,
		})
	}

	addWarning := func(check, localVal, remoteVal, msg string) {
		report.Issues = append(report.Issues, models.CompatibilityIssue{
			Check:    check,
			Severity: severityWarning,
			Local:    localVal,
			Remote:   remoteVal,
			Message:  msg,
		})
	}

	// 1. CPU architecture match (arm64 vs amd64).
	localArch := normalizeArch(local.Arch)
	remoteArch := normalizeArch(remote.Arch)

	if remoteArch == "" {
		addError("arch", localArch, remoteArch, "remote snapshot manifest is missing CPU architecture")
	} else if localArch != "" && localArch != remoteArch {
		addError("arch", localArch, remoteArch,
			fmt.Sprintf("CPU architecture mismatch: local %s != remote %s", localArch, remoteArch))
	}

	// 2. Postgres major version match.
	switch {
	case remote.PGMajor <= 0:
		addError("pg_major", strconv.Itoa(local.PGMajor), strconv.Itoa(remote.PGMajor),
			"remote snapshot manifest is missing Postgres major version")
	case local.PGMajor <= 0:
		addError("pg_major", "", strconv.Itoa(remote.PGMajor),
			"local Postgres major version could not be detected from the target data directory or clone image")
	case local.PGMajor != remote.PGMajor:
		addError("pg_major", strconv.Itoa(local.PGMajor), strconv.Itoa(remote.PGMajor),
			fmt.Sprintf("Postgres major version mismatch: local PG %d != remote PG %d", local.PGMajor, remote.PGMajor))
	case local.PGMinor > 0 && remote.PGMinor > 0 && local.PGMinor != remote.PGMinor:
		addWarning("pg_minor", strconv.Itoa(local.PGMinor), strconv.Itoa(remote.PGMinor),
			fmt.Sprintf("Postgres minor version differs: local %d.%d vs remote %d.%d",
				local.PGMajor, local.PGMinor, remote.PGMajor, remote.PGMinor))
	}

	// 3. glibc & collation version match (fail closed when either side cannot be verified).
	localGlibc := strings.TrimSpace(local.GlibcVersion)
	remoteGlibc := strings.TrimSpace(remote.GlibcVersion)

	switch {
	case remoteGlibc == "":
		addError("glibc_version", localGlibc, remoteGlibc,
			"remote snapshot manifest is missing glibc version")
	case localGlibc == "":
		addError("glibc_version", localGlibc, remoteGlibc,
			fmt.Sprintf(
				"local glibc version could not be detected; set server.pull.glibcVersion or %s "+
					"to verify compatibility with remote glibc %s (risk of index corruption)",
				glibcVersionEnvVar,
				remoteGlibc,
			))
	case localGlibc != remoteGlibc:
		addError("glibc_version", localGlibc, remoteGlibc,
			fmt.Sprintf("glibc version mismatch: local %s != remote %s (risk of index corruption)", localGlibc, remoteGlibc))
	}

	localCollation := strings.TrimSpace(local.CollationVersion)
	remoteCollation := strings.TrimSpace(remote.CollationVersion)

	if localCollation != "" {
		if remoteCollation == "" {
			addError("collation_version", localCollation, remoteCollation,
				"remote snapshot manifest is missing collation version")
		} else if localCollation != remoteCollation {
			addError("collation_version", localCollation, remoteCollation,
				fmt.Sprintf("collation version mismatch: local %s != remote %s", localCollation, remoteCollation))
		}
	}

	// 4. Required ZFS feature flags compatibility.
	if len(remote.ZFSFeatures) > 0 {
		localSet := make(map[string]struct{}, len(local.ZFSFeatures))

		for _, f := range local.ZFSFeatures {
			norm := normalizeFeature(f)
			if norm != "" {
				localSet[norm] = struct{}{}
			}
		}

		missing := make([]string, 0)

		for _, f := range remote.ZFSFeatures {
			norm := normalizeFeature(f)
			if norm == "" {
				continue
			}

			if _, ok := localSet[norm]; !ok {
				missing = append(missing, norm)
			}
		}

		if len(missing) > 0 {
			slices.Sort(missing)
			addError("zfs_features",
				strings.Join(local.ZFSFeatures, ","),
				strings.Join(missing, ","),
				fmt.Sprintf("local ZFS pool is missing required feature flags: %s", strings.Join(missing, ", ")))
		}
	}

	// 5. Masking provenance check: never blindly trust remote's self-reported masked_only
	// without verifying masking_policy_sha against local allowed policy SHAs.
	if local.RequireMasked {
		remotePolicySHA := strings.TrimSpace(remote.MaskingPolicySHA)
		normRemoteSHA := models.NormalizeMaskingPolicySHA(remotePolicySHA)
		dlePolicySHA := strings.TrimSpace(remote.DLEProperties[maskingPolicySHAPropKey])
		normDLESHA := models.NormalizeMaskingPolicySHA(dlePolicySHA)

		switch {
		case !remote.MaskedOnly:
			addError("masking_provenance", "masked_only=true", "masked_only=false",
				"unmasked snapshot rejected: local/organization policy requires masked-only snapshots")
		case remotePolicySHA == "":
			addError("masking_provenance", "masking_policy_sha required", "",
				"snapshot rejected: masked_only is set but masking_policy_sha provenance is missing")
		case !IsValidMaskingPolicySHA(remotePolicySHA):
			addError("masking_provenance", "valid sha256 digest", remotePolicySHA,
				fmt.Sprintf("snapshot rejected: masking_policy_sha %q is not a valid sha256 digest", remotePolicySHA))
		case dlePolicySHA != "" && normDLESHA != normRemoteSHA:
			addError("masking_provenance", dlePolicySHA, remotePolicySHA,
				"snapshot rejected: manifest masking_policy_sha does not match dle:masking_policy_sha property")
		case len(local.AllowedMaskingPolicySHAs) == 0:
			addError("masking_provenance", "allowed_masking_policy_shas required", remotePolicySHA,
				"snapshot rejected: local masked-only policy has no allowed masking_policy_sha configured")
		case !containsNormalizedMaskingSHA(local.AllowedMaskingPolicySHAs, normRemoteSHA):
			addError("masking_provenance",
				strings.Join(local.AllowedMaskingPolicySHAs, ","),
				remotePolicySHA,
				fmt.Sprintf("snapshot masking policy SHA %q is not in the allowed policy list", remotePolicySHA))
		}
	}

	// 6. PG18 BRT subclone collapse check.
	if remote.HasBRTSubclones {
		addError("brt_subclones", "collapsed", "uncollapsed",
			"remote snapshot has uncollapsed PG18 BRT subclones; collapse subclones before zfs send")
	}

	return report
}

// CompatibilityError formats a blocking error when a CompatibilityReport fails, or nil if compatible.
func CompatibilityError(report models.CompatibilityReport) error {
	if report.Compatible {
		return nil
	}

	msgs := make([]string, 0, len(report.Issues))

	for _, issue := range report.Issues {
		if issue.Severity == severityError {
			msgs = append(msgs, fmt.Sprintf("[%s] %s", issue.Check, issue.Message))
		}
	}

	if len(msgs) == 0 {
		return fmt.Errorf("snapshot compatibility check failed")
	}

	return fmt.Errorf("snapshot compatibility check failed: %s", strings.Join(msgs, "; "))
}

// ApplyEnvHeaders attaches local environment and policy headers to an outgoing HTTP request.
func ApplyEnvHeaders(h http.Header, env LocalEnv) {
	if env.Arch != "" {
		h.Set(HeaderArch, normalizeArch(env.Arch))
	}

	if env.PGMajor > 0 {
		h.Set(HeaderPGMajor, strconv.Itoa(env.PGMajor))
	}

	if env.PGMinor > 0 {
		h.Set(HeaderPGMinor, strconv.Itoa(env.PGMinor))
	}

	if env.GlibcVersion != "" {
		h.Set(HeaderGlibcVersion, env.GlibcVersion)
	}

	if env.CollationVersion != "" {
		h.Set(HeaderCollationVersion, env.CollationVersion)
	}

	if len(env.ZFSFeatures) > 0 {
		h.Set(HeaderZFSFeatures, strings.Join(env.ZFSFeatures, ","))
	}

	if env.RequireMasked {
		h.Set(HeaderRequireMasked, "true")
	}

	if len(env.AllowedMaskingPolicySHAs) > 0 {
		h.Set(HeaderMaskingPolicySHA, strings.Join(env.AllowedMaskingPolicySHAs, ","))
	}
}

// LocalEnvFromHeaders parses client compatibility headers on a server stream endpoint.
func LocalEnvFromHeaders(h http.Header) (LocalEnv, error) {
	env := LocalEnv{
		Arch:             normalizeArch(h.Get(HeaderArch)),
		GlibcVersion:     strings.TrimSpace(h.Get(HeaderGlibcVersion)),
		CollationVersion: strings.TrimSpace(h.Get(HeaderCollationVersion)),
	}

	if raw := strings.TrimSpace(h.Get(HeaderPGMajor)); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v <= 0 {
			return LocalEnv{}, fmt.Errorf("invalid %s header %q", HeaderPGMajor, raw)
		}

		env.PGMajor = v
	}

	if raw := strings.TrimSpace(h.Get(HeaderPGMinor)); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v < 0 {
			return LocalEnv{}, fmt.Errorf("invalid %s header %q", HeaderPGMinor, raw)
		}

		env.PGMinor = v
	}

	if raw := strings.TrimSpace(h.Get(HeaderZFSFeatures)); raw != "" {
		for _, part := range strings.Split(raw, ",") {
			if norm := normalizeFeature(part); norm != "" {
				env.ZFSFeatures = append(env.ZFSFeatures, norm)
			}
		}
	}

	if raw := strings.TrimSpace(h.Get(HeaderRequireMasked)); raw != "" {
		v, err := strconv.ParseBool(raw)
		if err != nil {
			return LocalEnv{}, fmt.Errorf("invalid %s header %q", HeaderRequireMasked, raw)
		}

		env.RequireMasked = v
	}

	if raw := strings.TrimSpace(h.Get(HeaderMaskingPolicySHA)); raw != "" {
		for _, part := range strings.Split(raw, ",") {
			if sha := strings.TrimSpace(part); sha != "" {
				env.AllowedMaskingPolicySHAs = append(env.AllowedMaskingPolicySHAs, sha)
			}
		}
	}

	return env, nil
}

// ApplyManifestHeaders writes snapshot provenance and compatibility headers onto a stream response.
func ApplyManifestHeaders(h http.Header, m models.SnapshotManifest, mode models.PullMode) {
	if m.GUID != "" {
		h.Set(HeaderSnapshotGUID, m.GUID)
	}

	if m.SnapshotName != "" {
		h.Set(HeaderSnapshotName, m.SnapshotName)
	}

	if mode != "" {
		h.Set(HeaderPullMode, string(mode))
	}

	if m.Arch != "" {
		h.Set(HeaderArch, normalizeArch(m.Arch))
	}

	if m.PGMajor > 0 {
		h.Set(HeaderPGMajor, strconv.Itoa(m.PGMajor))
	}

	if m.PGMinor > 0 {
		h.Set(HeaderPGMinor, strconv.Itoa(m.PGMinor))
	}

	if m.GlibcVersion != "" {
		h.Set(HeaderGlibcVersion, m.GlibcVersion)
	}

	if m.CollationVersion != "" {
		h.Set(HeaderCollationVersion, m.CollationVersion)
	}

	h.Set(HeaderMaskedOnly, strconv.FormatBool(m.MaskedOnly))

	if m.MaskingPolicySHA != "" {
		h.Set(HeaderMaskingPolicySHA, m.MaskingPolicySHA)
	}

	h.Set(HeaderHasBRTSubclones, strconv.FormatBool(m.HasBRTSubclones))

	if m.DataStateAt != "" {
		h.Set(HeaderDataStateAt, m.DataStateAt)
	}
}

// ApplyPushManifestHeaders writes all snapshot provenance, compatibility, ZFS feature, and DLE
// property headers onto an outgoing push stream request to POST /pull/receive.
func ApplyPushManifestHeaders(h http.Header, m models.SnapshotManifest, mode models.PullMode) {
	ApplyManifestHeaders(h, m, mode)

	if len(m.ZFSFeatures) > 0 {
		h.Set(HeaderZFSFeatures, strings.Join(m.ZFSFeatures, ","))
	}

	if len(m.DLEProperties) > 0 {
		filtered := make(map[string]string, len(m.DLEProperties))

		for k, v := range m.DLEProperties {
			if IsAllowedUserPropertyKey(k) {
				filtered[k] = strings.TrimSpace(v)
			}
		}

		if len(filtered) > 0 {
			if encoded, err := json.Marshal(filtered); err == nil && len(encoded) <= maxDLEPropsHeaderSize {
				h.Set(HeaderDLEProperties, string(encoded))
			}
		}
	}
}

// ManifestFromHeaders parses incoming snapshot compatibility and provenance headers on a push receive endpoint.
func ManifestFromHeaders(h http.Header, branch string) (models.SnapshotManifest, error) {
	m := models.SnapshotManifest{
		Branch:           strings.TrimSpace(branch),
		GUID:             strings.TrimSpace(h.Get(HeaderSnapshotGUID)),
		SnapshotName:     strings.TrimSpace(h.Get(HeaderSnapshotName)),
		DataStateAt:      strings.TrimSpace(h.Get(HeaderDataStateAt)),
		Arch:             normalizeArch(h.Get(HeaderArch)),
		GlibcVersion:     strings.TrimSpace(h.Get(HeaderGlibcVersion)),
		CollationVersion: strings.TrimSpace(h.Get(HeaderCollationVersion)),
		MaskingPolicySHA: strings.TrimSpace(h.Get(HeaderMaskingPolicySHA)),
		DLEProperties:    make(map[string]string),
	}

	if raw := strings.TrimSpace(h.Get(HeaderPGMajor)); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v <= 0 {
			return models.SnapshotManifest{}, fmt.Errorf("invalid %s header %q", HeaderPGMajor, raw)
		}

		m.PGMajor = v
	}

	if raw := strings.TrimSpace(h.Get(HeaderPGMinor)); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v < 0 {
			return models.SnapshotManifest{}, fmt.Errorf("invalid %s header %q", HeaderPGMinor, raw)
		}

		m.PGMinor = v
	}

	if raw := strings.TrimSpace(h.Get(HeaderZFSFeatures)); raw != "" {
		for _, part := range strings.Split(raw, ",") {
			if norm := normalizeFeature(part); norm != "" {
				m.ZFSFeatures = append(m.ZFSFeatures, norm)
			}
		}
	}

	if raw := strings.TrimSpace(h.Get(HeaderMaskedOnly)); raw != "" {
		v, err := strconv.ParseBool(raw)
		if err != nil {
			return models.SnapshotManifest{}, fmt.Errorf("invalid %s header %q", HeaderMaskedOnly, raw)
		}

		m.MaskedOnly = v
	}

	if raw := strings.TrimSpace(h.Get(HeaderHasBRTSubclones)); raw != "" {
		v, err := strconv.ParseBool(raw)
		if err != nil {
			return models.SnapshotManifest{}, fmt.Errorf("invalid %s header %q", HeaderHasBRTSubclones, raw)
		}

		m.HasBRTSubclones = v
	}

	if raw := strings.TrimSpace(h.Get(HeaderDLEProperties)); raw != "" {
		if len(raw) > maxDLEPropsHeaderSize {
			return models.SnapshotManifest{}, fmt.Errorf("%s header exceeds maximum size", HeaderDLEProperties)
		}

		var parsed map[string]string
		if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
			return models.SnapshotManifest{}, fmt.Errorf("invalid %s JSON header: %w", HeaderDLEProperties, err)
		}

		for k, v := range parsed {
			if !IsAllowedUserPropertyKey(k) {
				return models.SnapshotManifest{}, fmt.Errorf("disallowed ZFS property key %q in %s", k, HeaderDLEProperties)
			}

			m.DLEProperties[k] = strings.TrimSpace(v)
		}
	}

	if m.MaskedOnly {
		m.DLEProperties[maskedOnlyPropKey] = "true"
	}

	if m.MaskingPolicySHA != "" {
		if _, exists := m.DLEProperties[maskingPolicySHAPropKey]; !exists {
			m.DLEProperties[maskingPolicySHAPropKey] = m.MaskingPolicySHA
		}
	}

	if m.DataStateAt != "" {
		if _, exists := m.DLEProperties[dataStateAtKey]; !exists {
			m.DLEProperties[dataStateAtKey] = m.DataStateAt
		}
	}

	return m, nil
}

func normalizeArch(arch string) string {
	switch strings.ToLower(strings.TrimSpace(arch)) {
	case "x86_64", "amd64":
		return "amd64"
	case "aarch64", "arm64":
		return "arm64"
	default:
		return strings.ToLower(strings.TrimSpace(arch))
	}
}

func normalizeFeature(feature string) string {
	f := strings.ToLower(strings.TrimSpace(feature))
	f = strings.TrimPrefix(f, "feature@")

	return f
}
