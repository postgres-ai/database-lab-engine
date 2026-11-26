/*
2026 © Postgres.ai
*/

package parity

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/probe"
)

const (
	defaultExtendedRepo   = "postgresai/extended-postgres"
	multiArchDockerfile   = "engine/Dockerfile.dblab-postgres-multiarch"
	maxCustomBuildReasons = 3

	actionOK          = "ok"
	actionWarn        = "warn"
	actionBlock       = "block"
	actionAutoResolve = "auto_resolve"

	severityInfo    = "info"
	severityWarning = "warning"
	severityError   = "error"
)

// ImageResolver resolves pullable container image references from a registry
// or offline catalog. *probe.Registry implements this interface.
type ImageResolver interface {
	ResolveImage(ctx context.Context, providerKey string, major int, collationVersion string) (resolvedRef, dockerTag string)
}

// CustomBuildArgs captures Dockerfile.dblab-postgres-multiarch build arguments
// required when an exact PostgreSQL minor release or OS/glibc base is not
// satisfied by a pre-published registry tag.
type CustomBuildArgs struct {
	Dockerfile string `json:"dockerfile"`
	PGMajor    int    `json:"pg_major"`
	PGMinor    string `json:"pg_minor,omitempty"`
	OSDistro   string `json:"os_distro,omitempty"`
	Glibc      string `json:"glibc,omitempty"`
	Arch       string `json:"arch,omitempty"`
	Reason     string `json:"reason,omitempty"`
}

// MinorVersionPolicy controls how the engine responds when the source and target
// PostgreSQL minor versions differ within the same major release.
type MinorVersionPolicy string

const (
	// StrictMinorMatch blocks provisioning/retrieval whenever Major.Minor differs.
	StrictMinorMatch MinorVersionPolicy = "strict"

	// AutoMatch resolves and recommends a matching container image and custom build
	// arguments for the source Major.Minor automatically.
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
	CustomBuildArgs  *CustomBuildArgs   `json:"custom_build_args,omitempty"`
	Diagnostics      []MinorDiagnostic  `json:"diagnostics"`
}

// CheckMinorVersion compares source and target PostgreSQL versions under the given policy.
// It resolves RecommendedImage against the offline probe fallback catalog and emits
// CustomBuildArgs whenever an exact minor release or OS/glibc build is needed.
func CheckMinorVersion(
	source, target PGVersion,
	policy MinorVersionPolicy,
	baseImage string,
	glibcSuffix string,
	pinnedDigest string,
) MinorCheckResult {
	return CheckMinorVersionWithResolver(context.Background(), nil, "", source, target, policy, baseImage, glibcSuffix, "", pinnedDigest)
}

// CheckMinorVersionWithResolver compares source and target PostgreSQL versions using resolver
// (or the embedded probe fallback snapshot when resolver is nil) to pick a real base image tag.
func CheckMinorVersionWithResolver(
	ctx context.Context,
	resolver ImageResolver,
	provider string,
	source, target PGVersion,
	policy MinorVersionPolicy,
	baseImage string,
	glibcVersion string,
	arch string,
	pinnedDigest string,
) MinorCheckResult {
	if policy == "" {
		policy = AutoMatch
	}

	providerKey := resolveProviderKey(provider, baseImage)
	requireMinorBuild := !source.IsZero() && (source.Minor > 0 || source.PreRelease != "")
	recommended, customBuild := ResolveImagePlan(
		ctx, resolver, providerKey, baseImage, source, glibcVersion, arch, pinnedDigest, requireMinorBuild,
	)

	res := MinorCheckResult{
		Policy:           policy,
		Source:           source,
		Target:           target,
		RecommendedImage: recommended,
		CustomBuildArgs:  customBuild,
		Diagnostics:      []MinorDiagnostic{},
	}

	if source.IsZero() || target.IsZero() {
		res.Compatible = false
		res.Action = actionBlock
		res.Diagnostics = append(res.Diagnostics, MinorDiagnostic{
			Code:        "version_missing",
			Severity:    severityError,
			Summary:     "Source or target PostgreSQL version is missing.",
			Risk:        "Cannot verify catalog, dump/restore, or planner parity without both versions.",
			Remediation: "Provide both source and target PostgreSQL versions (e.g. 17.6).",
		})

		return res
	}

	// major version mismatch is always incompatible for parity.
	if source.Major != target.Major {
		res.Compatible = false
		res.Action = actionBlock
		res.Diagnostics = append(res.Diagnostics, MinorDiagnostic{
			Code:     "major_version_mismatch",
			Severity: severityError,
			Summary: fmt.Sprintf("PostgreSQL major version mismatch: source is %s, target is %s.",
				source.String(), target.String()),
			Risk: "Physical data directories, pg_control, and system catalogs are binary-incompatible across major versions, " +
				"and planner behavior diverges significantly.",
			Remediation: fmt.Sprintf("Use a PostgreSQL %s image such as %s.", source.String(), recommended),
		})

		return res
	}

	// pre-release mismatch within the same major (e.g. 19beta1 vs 19rc1 or 19.0).
	if source.PreRelease != target.PreRelease {
		res.ExactMatch = false
		res.Diagnostics = append(res.Diagnostics, MinorDiagnostic{
			Code:     "prerelease_mismatch",
			Severity: severityWarning,
			Summary: fmt.Sprintf("Pre-release mismatch within PostgreSQL %d: source is %s, target is %s.",
				source.Major, source.String(), target.String()),
			Risk:        "Catalog version (catversion) and WAL page formats can change between devel, beta, rc, and GA releases.",
			Remediation: fmt.Sprintf("Use %s and matching custom_build_args to match the source pre-release build.", recommended),
		})

		applyPolicy(&res, policy)

		return res
	}

	res.MinorDelta = target.Minor - source.Minor

	if source.VersionNum == target.VersionNum {
		res.Compatible = true
		res.ExactMatch = true
		res.Action = actionOK

		return res
	}

	// same major, different minor release.
	if source.VersionNum > target.VersionNum {
		res.Diagnostics = append(res.Diagnostics, buildTargetBehindDiagnostics(source, target, recommended)...)
		applyPolicy(&res, policy)

		return res
	}

	res.Diagnostics = append(res.Diagnostics, buildTargetAheadDiagnostics(source, target, recommended)...)
	applyPolicy(&res, policy)

	return res
}

func buildTargetBehindDiagnostics(source, target PGVersion, recommended string) []MinorDiagnostic {
	return []MinorDiagnostic{
		{
			Code:     "dump_restore_minor_regression",
			Severity: severityError,
			Summary: fmt.Sprintf("Target PostgreSQL %s is behind source %s by %d minor release(s).",
				target.String(), source.String(), source.Minor-target.Minor),
			Risk: "pg_dump from a newer minor release can emit new options, search_path/security directives, or DDL constructs " +
				"that an older minor server or pg_restore rejects.",
			Remediation: fmt.Sprintf("Upgrade to %s or build an exact PostgreSQL %s image via custom_build_args.",
				recommended, source.String()),
		},
		{
			Code:     "minor_catalog_drift",
			Severity: severityWarning,
			Summary:  "Potential system catalog, security-fix, and WAL recovery drift between minor releases.",
			Risk: "Minor releases ship security fixes, system view/catalog corrections, and WAL recovery fixes; " +
				"running an older minor server against newer-minor dumps or WAL can trigger restore errors or subtle behavioral drift.",
			Remediation: fmt.Sprintf("Build and pin an exact PostgreSQL %s image via custom_build_args to eliminate minor-version drift.",
				source.String()),
		},
		{
			Code:     "planner_behavior_drift",
			Severity: severityWarning,
			Summary: fmt.Sprintf("Query planner parity risk between %s and %s.",
				source.String(), target.String()),
			Risk: "Minor releases backport optimizer fixes, selectivity corrections, and partition-pruning changes; " +
				"EXPLAIN plans on the clone may differ from production.",
			Remediation: fmt.Sprintf("Use StrictMinorMatch or AutoMatch with PostgreSQL %s for exact EXPLAIN plan parity.",
				source.String()),
		},
	}
}

func buildTargetAheadDiagnostics(source, target PGVersion, recommended string) []MinorDiagnostic {
	return []MinorDiagnostic{
		{
			Code:     "minor_version_ahead",
			Severity: severityWarning,
			Summary: fmt.Sprintf("Target PostgreSQL %s is ahead of source %s by %d minor release(s).",
				target.String(), source.String(), target.Minor-source.Minor),
			Risk: "While pg_restore from an older minor usually succeeds, backported planner fixes and catalog/bugfix changes " +
				"can produce different EXPLAIN plans or mask bugs present in production.",
			Remediation: fmt.Sprintf("Use %s with custom_build_args pinned to PostgreSQL %s if bug-for-bug production parity is required.",
				recommended, source.String()),
		},
		{
			Code:     "planner_behavior_drift",
			Severity: severityInfo,
			Summary: fmt.Sprintf("Planner fixes in %s are not yet present on source %s.",
				target.String(), source.String()),
			Risk:        "Plan verification results on clones may look better or different than on the older production minor release.",
			Remediation: fmt.Sprintf("Pin the clone build to PostgreSQL %s or upgrade production to %s.", source.String(), target.String()),
		},
	}
}

func applyPolicy(res *MinorCheckResult, policy MinorVersionPolicy) {
	switch policy {
	case StrictMinorMatch:
		res.Compatible = false
		res.Action = actionBlock
	case WarnOnly:
		res.Compatible = true
		res.Action = actionWarn
	default:
		res.Compatible = true
		res.Action = actionAutoResolve
	}
}

// ResolveImageTag resolves a real, pullable container image reference for ver using
// the embedded probe fallback catalog (never fabricating nonexistent minor-glibc tags).
// When pinnedDigest is provided, the sha256 digest is appended to the reference.
func ResolveImageTag(baseRepo string, ver PGVersion, glibcSuffix string, pinnedDigest string) string {
	ref, _ := ResolveImagePlan(context.Background(), nil, "", baseRepo, ver, glibcSuffix, "", pinnedDigest, false)

	return ref
}

// ResolveImagePlan resolves a real pullable container image reference via resolver
// (falling back to probe.ResolveFallbackImage) and produces CustomBuildArgs whenever
// an exact minor release or OS/glibc base is not matched by the published registry tag.
func ResolveImagePlan(
	ctx context.Context,
	resolver ImageResolver,
	provider string,
	baseImage string,
	ver PGVersion,
	glibcVersion string,
	arch string,
	pinnedDigest string,
	requireExactMinor bool,
) (string, *CustomBuildArgs) {
	normGlibc := NormalizeGlibcVersion(glibcVersion)
	repo := extractRepo(baseImage)

	if ver.IsZero() {
		if repo != "" {
			return appendPinnedDigest(repo, pinnedDigest), nil
		}

		return defaultExtendedRepo, nil
	}

	var (
		ref       string
		dockerTag string
	)

	if repo != "" && !isKnownDBLabRepo(repo) {
		ref = fmt.Sprintf("%s:%d", repo, ver.Major)
	} else {
		providerKey := resolveProviderKey(provider, baseImage)

		if resolver != nil {
			ref, dockerTag = resolver.ResolveImage(ctx, providerKey, ver.Major, normGlibc)
		} else {
			ref, dockerTag = probe.ResolveFallbackImage(providerKey, ver.Major, normGlibc)
		}
	}

	ref = appendPinnedDigest(ref, pinnedDigest)
	customBuild := buildCustomBuildArgs(ver, normGlibc, dockerTag, arch, requireExactMinor)

	return ref, customBuild
}

func buildCustomBuildArgs(
	ver PGVersion,
	normGlibc string,
	dockerTag string,
	arch string,
	requireExactMinor bool,
) *CustomBuildArgs {
	needsGlibcBuild := normGlibc != "" && !tagMatchesGlibc(dockerTag, normGlibc)
	needsMinorBuild := requireExactMinor && (ver.Minor > 0 || ver.PreRelease != "")
	needsPreReleaseBuild := ver.IsPreRelease()

	if !needsGlibcBuild && !needsMinorBuild && !needsPreReleaseBuild {
		return nil
	}

	args := &CustomBuildArgs{
		Dockerfile: multiArchDockerfile,
		PGMajor:    ver.Major,
		Arch:       normalizeArch(arch),
	}

	reasons := make([]string, 0, maxCustomBuildReasons)

	switch {
	case needsPreReleaseBuild:
		args.PGMinor = ver.PreRelease
		reasons = append(reasons, fmt.Sprintf("pre-release build %s is not published as a pinned release tag", ver.String()))
	case needsMinorBuild:
		args.PGMinor = strconv.Itoa(ver.Minor)
		reasons = append(reasons, fmt.Sprintf("exact minor pin PG %s requires custom minor-pinned build", ver.String()))
	}

	if needsGlibcBuild {
		args.Glibc = normGlibc
		if entry, ok := LookupGlibc(normGlibc); ok {
			args.OSDistro = entry.DistroCodename
		}

		reasons = append(reasons, fmt.Sprintf("no published tag carries glibc %s suffix for PG %d", normGlibc, ver.Major))
	}

	args.Reason = strings.Join(reasons, "; ")

	return args
}

func tagMatchesGlibc(tag, normGlibc string) bool {
	if tag == "" || normGlibc == "" {
		return false
	}

	digits := strings.ReplaceAll(normGlibc, ".", "")

	return strings.HasSuffix(tag, "-glibc"+digits)
}

func appendPinnedDigest(ref, pinnedDigest string) string {
	digest := strings.TrimSpace(pinnedDigest)
	if digest == "" {
		return ref
	}

	if !strings.HasPrefix(digest, "sha256:") {
		digest = "sha256:" + digest
	}

	return ref + "@" + digest
}

func isKnownDBLabRepo(repo string) bool {
	return repo == defaultExtendedRepo || strings.HasPrefix(repo, "registry.gitlab.com/postgres-ai/se-images/")
}

func resolveProviderKey(provider, baseImage string) string {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "", "generic", "self-managed", "azure":
		// fall through to inspect baseImage if provider was empty.
	case "rds", "aurora", "supabase", "cloudsql", "heroku", "timescale":
		return strings.ToLower(strings.TrimSpace(provider))
	default:
		return strings.ToLower(strings.TrimSpace(provider))
	}

	repo := extractRepo(baseImage)
	if strings.HasPrefix(repo, "registry.gitlab.com/postgres-ai/se-images/") {
		suffix := strings.TrimPrefix(repo, "registry.gitlab.com/postgres-ai/se-images/")
		switch suffix {
		case "google-cloud-sql":
			return "cloudsql"
		case "timescale-cloud":
			return "timescale"
		default:
			return suffix
		}
	}

	return string(probe.ProviderGeneric)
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

	// strip digest if present.
	if at := strings.Index(ref, "@"); at >= 0 {
		ref = ref[:at]
	}

	colon := strings.LastIndex(ref, ":")
	if colon < 0 || colon < strings.LastIndex(ref, "/") {
		return PGVersion{}, false
	}

	tag := ref[colon+1:]

	m := imageTagVersionPattern.FindStringSubmatch(tag)
	if m == nil {
		return PGVersion{}, false
	}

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
