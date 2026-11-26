/*
2026 © Postgres.ai
*/

package parity

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

const defaultExtendedRepo = "postgresai/extended-postgres"

// MinorVersionPolicy controls how the engine responds when the source and target
// PostgreSQL minor versions differ within the same major release.
type MinorVersionPolicy string

const (
	// StrictMinorMatch blocks provisioning/retrieval whenever Major.Minor differs.
	StrictMinorMatch MinorVersionPolicy = "strict"

	// AutoMatch resolves and recommends an exact minor-pinned container image tag
	// matching the source Major.Minor automatically.
	AutoMatch MinorVersionPolicy = "auto"

	// WarnOnly allows mismatched minor versions within the same major release
	// while surfacing structured diagnostics.
	WarnOnly MinorVersionPolicy = "warn"
)

// ParseMinorVersionPolicy normalizes a policy string, defaulting empty values to AutoMatch.
func ParseMinorVersionPolicy(raw string) (MinorVersionPolicy, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "auto", "automatch", "auto_match":
		return AutoMatch, nil
	case "strict", "strictminormatch", "strict_minor_match":
		return StrictMinorMatch, nil
	case "warn", "warnonly", "warn_only":
		return WarnOnly, nil
	default:
		return "", fmt.Errorf("unknown minor version policy %q (supported: strict, auto, warn)", raw)
	}
}

// MinorDiagnostic describes a concrete risk caused by a PostgreSQL version mismatch.
type MinorDiagnostic struct {
	Code        string `json:"code"`
	Severity    string `json:"severity"` // "info", "warning", "error"
	Summary     string `json:"summary"`
	Risk        string `json:"risk"`
	Remediation string `json:"remediation"`
}

// MinorCheckResult is the structured outcome of comparing source and target PostgreSQL versions.
type MinorCheckResult struct {
	Compatible       bool               `json:"compatible"`
	ExactMatch       bool               `json:"exact_match"`
	Action           string             `json:"action"` // "ok", "warn", "block", "auto_resolve"
	Policy           MinorVersionPolicy `json:"policy"`
	Source           PGVersion          `json:"source"`
	Target           PGVersion          `json:"target"`
	MinorDelta       int                `json:"minor_delta"` // target.Minor - source.Minor (same major)
	RecommendedImage string             `json:"recommended_image,omitempty"`
	Diagnostics      []MinorDiagnostic  `json:"diagnostics"`
}

// CheckMinorVersion compares source and target PostgreSQL versions under the given policy.
// When baseImage is empty, defaultExtendedRepo is used to construct RecommendedImage.
func CheckMinorVersion(
	source, target PGVersion,
	policy MinorVersionPolicy,
	baseImage string,
	glibcSuffix string,
	pinnedDigest string,
) MinorCheckResult {
	if policy == "" {
		policy = AutoMatch
	}

	repo := extractRepo(baseImage)
	if repo == "" {
		repo = defaultExtendedRepo
	}

	recommended := ResolveImageTag(repo, source, glibcSuffix, pinnedDigest)

	res := MinorCheckResult{
		Policy:           policy,
		Source:           source,
		Target:           target,
		RecommendedImage: recommended,
		Diagnostics:      []MinorDiagnostic{},
	}

	if source.IsZero() || target.IsZero() {
		res.Compatible = false
		res.Action = "block"
		res.Diagnostics = append(res.Diagnostics, MinorDiagnostic{
			Code:        "version_missing",
			Severity:    "error",
			Summary:     "Source or target PostgreSQL version is missing.",
			Risk:        "Cannot verify catalog, dump/restore, or planner parity without both versions.",
			Remediation: "Provide both source and target PostgreSQL versions (e.g. 17.6).",
		})

		return res
	}

	// Major version mismatch is always incompatible for parity.
	if source.Major != target.Major {
		res.Compatible = false
		res.Action = "block"
		res.Diagnostics = append(res.Diagnostics, MinorDiagnostic{
			Code:     "major_version_mismatch",
			Severity: "error",
			Summary: fmt.Sprintf("PostgreSQL major version mismatch: source is %s, target is %s.",
				source.String(), target.String()),
			Risk:        "Physical data directories, pg_control, and system catalogs are binary-incompatible across major versions, and planner behavior diverges significantly.",
			Remediation: fmt.Sprintf("Use a PostgreSQL %s image such as %s.", source.String(), recommended),
		})

		return res
	}

	// Pre-release mismatch within the same major (e.g. 19beta1 vs 19rc1 or 19.0).
	if source.PreRelease != target.PreRelease {
		res.ExactMatch = false
		res.Diagnostics = append(res.Diagnostics, MinorDiagnostic{
			Code:     "prerelease_mismatch",
			Severity: "warning",
			Summary: fmt.Sprintf("Pre-release mismatch within PostgreSQL %d: source is %s, target is %s.",
				source.Major, source.String(), target.String()),
			Risk:        "Catalog version (catversion) and WAL page formats can change between devel, beta, rc, and GA releases.",
			Remediation: fmt.Sprintf("Pin the target image to %s to match the source build.", recommended),
		})

		applyPolicy(&res, policy)

		return res
	}

	res.MinorDelta = target.Minor - source.Minor

	if source.VersionNum == target.VersionNum {
		res.Compatible = true
		res.ExactMatch = true
		res.Action = "ok"

		return res
	}

	// Same major, different minor release.
	if source.VersionNum > target.VersionNum {
		// Source is newer than target (e.g., source 17.11 -> target 17.6): highest risk.
		res.Diagnostics = append(res.Diagnostics,
			MinorDiagnostic{
				Code:     "dump_restore_minor_regression",
				Severity: "error",
				Summary: fmt.Sprintf("Target PostgreSQL %s is behind source %s by %d minor release(s).",
					target.String(), source.String(), source.Minor-target.Minor),
				Risk: "pg_dump from a newer minor release can emit syntax, catalog defaults, or pg_attver/catalog metadata that an older minor server rejects during pg_restore.",
				Remediation: fmt.Sprintf("Upgrade or pin the DBLab image to %s (or at least PostgreSQL %s).",
					recommended, source.String()),
			},
			MinorDiagnostic{
				Code:        "pg_attver_catalog_drift",
				Severity:    "warning",
				Summary:     "Potential pg_attver / catalog and security-fix drift between minor releases.",
				Risk:        "Minor releases include catalog bugfixes and attribute-version handling adjustments; running an older minor server against newer-minor dumps or WAL can trigger restore errors or subtle behavioral drift.",
				Remediation: fmt.Sprintf("Pin exact minor image %s to eliminate catalog drift.", recommended),
			},
			MinorDiagnostic{
				Code:     "planner_behavior_drift",
				Severity: "warning",
				Summary: fmt.Sprintf("Query planner parity risk between %s and %s.",
					source.String(), target.String()),
				Risk:        "Minor releases backport optimizer fixes, selectivity corrections, and partition-pruning changes; EXPLAIN plans on the clone may differ from production.",
				Remediation: fmt.Sprintf("Use StrictMinorMatch or AutoMatch with %s for exact EXPLAIN plan parity.", recommended),
			},
		)
	} else {
		// Target is newer than source (e.g., source 17.6 -> target 17.11): restore usually works,
		// but exact planner & pg_attver/catalog parity is not guaranteed.
		res.Diagnostics = append(res.Diagnostics,
			MinorDiagnostic{
				Code:     "minor_version_ahead",
				Severity: "warning",
				Summary: fmt.Sprintf("Target PostgreSQL %s is ahead of source %s by %d minor release(s).",
					target.String(), source.String(), target.Minor-source.Minor),
				Risk:        "While pg_restore from an older minor usually succeeds, backported planner fixes and pg_attver/catalog behavior changes can produce different EXPLAIN plans or mask bugs present in production.",
				Remediation: fmt.Sprintf("Pin the clone image to %s if you require bug-for-bug production parity.", recommended),
			},
			MinorDiagnostic{
				Code:     "planner_behavior_drift",
				Severity: "info",
				Summary: fmt.Sprintf("Planner fixes in %s are not yet present on source %s.",
					target.String(), source.String()),
				Risk:        "Plan verification results on clones may look better or different than on the older production minor release.",
				Remediation: fmt.Sprintf("Pin to %s or upgrade production to %s.", recommended, target.String()),
			},
		)
	}

	applyPolicy(&res, policy)

	return res
}

func applyPolicy(res *MinorCheckResult, policy MinorVersionPolicy) {
	switch policy {
	case StrictMinorMatch:
		res.Compatible = false
		res.Action = "block"
	case AutoMatch:
		res.Compatible = true
		res.Action = "auto_resolve"
	case WarnOnly:
		// Even under WarnOnly, a target behind source is flagged as incompatible for strict safety
		// only if caller inspects diagnostics; allow operation with warnings.
		res.Compatible = true
		res.Action = "warn"
	default:
		res.Compatible = true
		res.Action = "auto_resolve"
	}
}

// ResolveImageTag builds an exact minor-pinned container image reference, e.g.:
//   - postgresai/extended-postgres:17.6
//   - postgresai/extended-postgres:17.6-glibc236
//   - postgresai/extended-postgres:19beta1-glibc241
//   - postgresai/extended-postgres:17.6-glibc236@sha256:abcdef...
func ResolveImageTag(baseRepo string, ver PGVersion, glibcSuffix string, pinnedDigest string) string {
	repo := extractRepo(baseRepo)
	if repo == "" {
		repo = defaultExtendedRepo
	}

	tag := ver.String()
	if tag == "" {
		return repo
	}

	suffix := normalizeGlibcTagSuffix(glibcSuffix)
	if suffix != "" {
		tag += "-" + suffix
	}

	ref := repo + ":" + tag

	digest := strings.TrimSpace(pinnedDigest)
	if digest != "" {
		if !strings.HasPrefix(digest, "sha256:") {
			digest = "sha256:" + digest
		}

		ref += "@" + digest
	}

	return ref
}

var imageTagVersionPattern = regexp.MustCompile(`^(\d{2,})(?:\.(\d+)|((?:devel|alpha\d*|beta\d*|rc\d*)))(?:[-_]|$)`)

// ParseMinorFromImage extracts the PostgreSQL version from a container image reference
// such as "postgresai/extended-postgres:17.6-0.8.0-glibc236", "postgres:17.11",
// or "postgresai/extended-postgres:19beta1-glibc241".
func ParseMinorFromImage(image string) (PGVersion, bool) {
	ref := strings.TrimSpace(image)
	if ref == "" {
		return PGVersion{}, false
	}

	// Strip digest if present.
	if at := strings.Index(ref, "@"); at >= 0 {
		ref = ref[:at]
	}

	colon := strings.LastIndex(ref, ":")
	if colon < 0 || colon < strings.LastIndex(ref, "/") {
		return PGVersion{}, false
	}

	tag := ref[colon+1:]

	if m := imageTagVersionPattern.FindStringSubmatch(tag); m != nil {
		major, err := strconv.Atoi(m[1])
		if err != nil {
			return PGVersion{}, false
		}

		if m[3] != "" {
			pre := strings.ToLower(m[3])

			return PGVersion{
				Major:      major,
				Minor:      0,
				PreRelease: pre,
				VersionNum: major * versionNumMajorStep,
				Raw:        tag,
			}, true
		}

		minor, err := strconv.Atoi(m[2])
		if err != nil {
			return PGVersion{}, false
		}

		return PGVersion{
			Major:      major,
			Minor:      minor,
			VersionNum: major*versionNumMajorStep + minor,
			Raw:        tag,
		}, true
	}

	return PGVersion{}, false
}

func extractRepo(image string) string {
	ref := strings.TrimSpace(image)
	if ref == "" {
		return ""
	}

	if at := strings.Index(ref, "@"); at >= 0 {
		ref = ref[:at]
	}

	colon := strings.LastIndex(ref, ":")
	if colon >= 0 && colon > strings.LastIndex(ref, "/") {
		ref = ref[:colon]
	}

	return ref
}

func normalizeGlibcTagSuffix(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return ""
	}

	s = strings.TrimPrefix(s, "-")
	s = strings.TrimPrefix(s, "glibc")

	// Extract major.minor digits (e.g. "2.36-9+deb12u8" -> "236").
	if entry, ok := LookupGlibc(s); ok {
		return entry.TagSuffix
	}

	digits := strings.ReplaceAll(s, ".", "")
	for _, r := range digits {
		if r < '0' || r > '9' {
			return ""
		}
	}

	if digits == "" {
		return ""
	}

	return "glibc" + digits
}
