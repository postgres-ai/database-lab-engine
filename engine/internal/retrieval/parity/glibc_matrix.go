/*
2026 © Postgres.ai
*/

package parity

import (
	"context"
	"fmt"
	"regexp"
	"strings"
)

const (
	riskNone     = "none"
	riskLow      = "low"
	riskHigh     = "high"
	riskCritical = "critical"

	providerLibc    = "libc"
	providerICU     = "icu"
	providerBuiltin = "builtin"

	archLinuxAMD64 = "linux/amd64"
	archLinuxARM64 = "linux/arm64"
)

// GlibcEntry maps a GNU libc version to the curated LTS OS base image and
// supported CPU architectures for DBLab PostgreSQL containers.
type GlibcEntry struct {
	GlibcVersion    string   `json:"glibc_version"`
	TagSuffix       string   `json:"tag_suffix"`
	Distro          string   `json:"distro"`
	DistroCodename  string   `json:"distro_codename"`
	BaseImage       string   `json:"base_image"`
	SupportedArches []string `json:"supported_arches"`
	LTSUntil        string   `json:"lts_until"`
	Deprecated      bool     `json:"deprecated,omitempty"`
	Notes           string   `json:"notes"`
}

// curatedGlibcMatrix lists the supported layered LTS OS/glibc targets for DBLab 5.
var curatedGlibcMatrix = []GlibcEntry{
	{
		GlibcVersion:    "2.31",
		TagSuffix:       "glibc231",
		Distro:          "debian-11",
		DistroCodename:  "bullseye",
		BaseImage:       "debian:bullseye-slim",
		SupportedArches: []string{archLinuxAMD64, archLinuxARM64},
		LTSUntil:        "2026-08",
		Deprecated:      true,
		Notes:           "Matches Debian 11 Bullseye and Ubuntu 20.04 Focal (glibc 2.31). Legacy LTS; plan collation reindex and OS upgrade.",
	},
	{
		GlibcVersion:    "2.35",
		TagSuffix:       "glibc235",
		Distro:          "ubuntu-22.04",
		DistroCodename:  "jammy",
		BaseImage:       "ubuntu:22.04",
		SupportedArches: []string{archLinuxAMD64, archLinuxARM64},
		LTSUntil:        "2027-04",
		Notes:           "Matches Ubuntu 22.04 Jammy LTS (glibc 2.35).",
	},
	{
		GlibcVersion:    "2.36",
		TagSuffix:       "glibc236",
		Distro:          "debian-12",
		DistroCodename:  "bookworm",
		BaseImage:       "debian:bookworm-slim",
		SupportedArches: []string{archLinuxAMD64, archLinuxARM64},
		LTSUntil:        "2028-06",
		Notes:           "Matches Debian 12 Bookworm LTS (glibc 2.36); default base for PostgreSQL 14–18.",
	},
	{
		GlibcVersion:    "2.39",
		TagSuffix:       "glibc239",
		Distro:          "ubuntu-24.04",
		DistroCodename:  "noble",
		BaseImage:       "ubuntu:24.04",
		SupportedArches: []string{archLinuxAMD64, archLinuxARM64},
		LTSUntil:        "2029-05",
		Notes:           "Matches Ubuntu 24.04 Noble Numbat LTS (glibc 2.39).",
	},
	{
		GlibcVersion:    "2.41",
		TagSuffix:       "glibc241",
		Distro:          "debian-13",
		DistroCodename:  "trixie",
		BaseImage:       "debian:trixie-slim",
		SupportedArches: []string{archLinuxAMD64, archLinuxARM64},
		LTSUntil:        "2030-06",
		Notes:           "Matches Debian 13 Trixie (glibc 2.41); recommended base for PostgreSQL 18 and 19.",
	},
}

// GlibcMatrix returns a copy of the curated OS/glibc matrix.
func GlibcMatrix() []GlibcEntry {
	out := make([]GlibcEntry, len(curatedGlibcMatrix))

	for i, entry := range curatedGlibcMatrix {
		cp := entry
		cp.SupportedArches = append([]string(nil), entry.SupportedArches...)
		out[i] = cp
	}

	return out
}

var (
	glibcDottedPattern = regexp.MustCompile(`(\d+\.\d+)`)
	glibcDigitsPattern = regexp.MustCompile(`^(?:glibc)?(\d)(\d{2})$`)
)

// NormalizeGlibcVersion turns inputs like "2.36", "2.36-9+deb12u8", "glibc236",
// or "236" into the canonical "X.YY" form ("2.36").
func NormalizeGlibcVersion(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return ""
	}

	if m := glibcDottedPattern.FindStringSubmatch(s); m != nil {
		return m[1]
	}

	if m := glibcDigitsPattern.FindStringSubmatch(s); m != nil {
		return m[1] + "." + m[2]
	}

	return ""
}

// LookupGlibc returns the curated matrix entry matching a glibc version, tag
// suffix, or distro codename (e.g. "2.36", "glibc236", "bookworm", "noble").
func LookupGlibc(query string) (GlibcEntry, bool) {
	trimmed := strings.ToLower(strings.TrimSpace(query))
	if trimmed == "" {
		return GlibcEntry{}, false
	}

	norm := NormalizeGlibcVersion(trimmed)

	for _, entry := range curatedGlibcMatrix {
		if (norm != "" && entry.GlibcVersion == norm) ||
			entry.TagSuffix == trimmed ||
			entry.Distro == trimmed ||
			entry.DistroCodename == trimmed {
			cp := entry
			cp.SupportedArches = append([]string(nil), entry.SupportedArches...)

			return cp, true
		}
	}

	return GlibcEntry{}, false
}

// SupportsArch reports whether the entry has multi-arch image builds for arch.
func (e GlibcEntry) SupportsArch(arch string) bool {
	target := normalizeArch(arch)
	if target == "" {
		return true
	}

	for _, a := range e.SupportedArches {
		if a == target {
			return true
		}
	}

	return false
}

func normalizeArch(arch string) string {
	switch strings.ToLower(strings.TrimSpace(arch)) {
	case "":
		return ""
	case "amd64", "x86_64", archLinuxAMD64:
		return archLinuxAMD64
	case "arm64", "aarch64", archLinuxARM64:
		return archLinuxARM64
	default:
		return strings.ToLower(strings.TrimSpace(arch))
	}
}

// CollationCheckInput captures source and target collation/glibc metadata
// (from pg_database.datcollversion and pg_collation.collversion).
type CollationCheckInput struct {
	SourceProvider       string        `json:"source_provider"`       // "c"/"libc", "icu", "builtin"
	SourceLocale         string        `json:"source_locale"`         // e.g. "en_US.UTF-8", "C", "POSIX"
	SourceDatCollVersion string        `json:"source_datcollversion"` // pg_database.datcollversion
	SourceCollVersion    string        `json:"source_collversion"`    // pg_collation.collversion
	TargetProvider       string        `json:"target_provider"`
	TargetGlibcVersion   string        `json:"target_glibc_version"`
	TargetDatCollVersion string        `json:"target_datcollversion"`
	TargetCollVersion    string        `json:"target_collversion"`
	SourceVersion        PGVersion     `json:"source_version"`
	Provider             string        `json:"provider,omitempty"`
	Arch                 string        `json:"arch"`
	BaseRepo             string        `json:"base_repo"`
	PinnedDigest         string        `json:"pinned_digest"`
	Resolver             ImageResolver `json:"-"`
}

// CollationCheckResult reports whether source and target collation/glibc versions
// match, whether B-tree index corruption is a risk, and which image to select.
type CollationCheckResult struct {
	Match               bool             `json:"match"`
	RiskLevel           string           `json:"risk_level"` // "none", "low", "high", "critical"
	IndexCorruptionRisk bool             `json:"index_corruption_risk"`
	SourceVersion       string           `json:"source_collation_version,omitempty"`
	TargetVersion       string           `json:"target_collation_version,omitempty"`
	MismatchReason      string           `json:"mismatch_reason,omitempty"`
	RecommendedEntry    *GlibcEntry      `json:"recommended_entry,omitempty"`
	RecommendedImage    string           `json:"recommended_image,omitempty"`
	CustomBuildArgs     *CustomBuildArgs `json:"custom_build_args,omitempty"`
	Remediation         string           `json:"remediation,omitempty"`
}

// CheckCollationParity detects glibc/collation mismatches (datcollversion / collversion)
// and recommends a pullable base image from the registry/fallback catalog plus custom
// multi-arch build args when an exact OS/glibc build is needed.
func CheckCollationParity(in CollationCheckInput) CollationCheckResult {
	return CheckCollationParityWithContext(context.Background(), in)
}

// CheckCollationParityWithContext runs CheckCollationParity using ctx for registry image resolution.
func CheckCollationParityWithContext(ctx context.Context, in CollationCheckInput) CollationCheckResult {
	provider := normalizeCollationProvider(in.SourceProvider)
	locale := strings.ToUpper(strings.TrimSpace(in.SourceLocale))
	providerKey := resolveProviderKey(in.Provider, in.BaseRepo)

	// c, posix, and builtin locales do not depend on glibc collation sort order.
	if isImmuneLocale(locale) || provider == providerBuiltin {
		return buildImmuneCollationResult(ctx, in, providerKey)
	}

	sourceColl := firstNonEmpty(in.SourceDatCollVersion, in.SourceCollVersion)

	if provider == providerICU {
		return checkICUCollationParity(ctx, in, providerKey, sourceColl)
	}

	return checkLibcCollationParity(ctx, in, providerKey, sourceColl)
}

func isImmuneLocale(locale string) bool {
	switch locale {
	case "C", "POSIX", "C.UTF-8", "C.UTF8":
		return true
	default:
		return false
	}
}

func buildImmuneCollationResult(ctx context.Context, in CollationCheckInput, providerKey string) CollationCheckResult {
	res := CollationCheckResult{
		Match:               true,
		RiskLevel:           riskNone,
		IndexCorruptionRisk: false,
		Remediation:         "C/POSIX or builtin collation provider is immune to glibc collation drift.",
	}

	if !in.SourceVersion.IsZero() {
		res.RecommendedImage, res.CustomBuildArgs = ResolveImagePlan(
			ctx, in.Resolver, providerKey, in.BaseRepo, in.SourceVersion, "", in.Arch, in.PinnedDigest, false,
		)
	}

	return res
}

func checkICUCollationParity(
	ctx context.Context,
	in CollationCheckInput,
	providerKey string,
	sourceColl string,
) CollationCheckResult {
	// icu collations are independent of glibc; never compare against TargetGlibcVersion.
	targetColl := firstNonEmpty(in.TargetDatCollVersion, in.TargetCollVersion)

	res := CollationCheckResult{
		SourceVersion: sourceColl,
		TargetVersion: targetColl,
	}

	switch {
	case sourceColl == "" || targetColl == "":
		res.Match = true
		res.RiskLevel = riskNone
		res.Remediation = "ICU collation provider does not depend on glibc; ensure container libicu version matches the source."
	case sourceColl == targetColl:
		res.Match = true
		res.RiskLevel = riskNone
	default:
		res.Match = false
		res.RiskLevel = riskHigh
		res.IndexCorruptionRisk = true
		res.MismatchReason = fmt.Sprintf(
			"ICU collation version mismatch: source datcollversion/collversion is %q, target is %q.",
			sourceColl, targetColl,
		)
		res.Remediation = "Match libicu versions between source and container image, or run REINDEX DATABASE after clone/upgrade."
	}

	if !in.SourceVersion.IsZero() {
		res.RecommendedImage, res.CustomBuildArgs = ResolveImagePlan(
			ctx, in.Resolver, providerKey, in.BaseRepo, in.SourceVersion, "", in.Arch, in.PinnedDigest, false,
		)
	}

	return res
}

func checkLibcCollationParity(
	ctx context.Context,
	in CollationCheckInput,
	providerKey string,
	sourceColl string,
) CollationCheckResult {
	targetColl := firstNonEmpty(in.TargetDatCollVersion, in.TargetCollVersion, in.TargetGlibcVersion)
	srcGlibc := NormalizeGlibcVersion(sourceColl)
	tgtGlibc := NormalizeGlibcVersion(targetColl)

	res := CollationCheckResult{
		SourceVersion: firstNonEmpty(srcGlibc, sourceColl),
		TargetVersion: firstNonEmpty(tgtGlibc, targetColl),
	}

	if srcGlibc == "" {
		return buildUnknownSourceGlibcResult(ctx, in, providerKey, res)
	}

	entry, known := LookupGlibc(srcGlibc)
	if known {
		if !entry.SupportsArch(in.Arch) {
			res.Match = false
			res.RiskLevel = riskHigh
			res.MismatchReason = fmt.Sprintf("Architecture %q is not supported for glibc %s (%s).",
				in.Arch, entry.GlibcVersion, entry.Distro)
			res.Remediation = "Run on linux/amd64 or linux/arm64, or build a custom multi-arch image from Dockerfile.dblab-postgres-multiarch."

			return res
		}

		res.RecommendedEntry = &entry
	}

	if !in.SourceVersion.IsZero() {
		res.RecommendedImage, res.CustomBuildArgs = ResolveImagePlan(
			ctx, in.Resolver, providerKey, in.BaseRepo, in.SourceVersion, srcGlibc, in.Arch, in.PinnedDigest, false,
		)
	}

	if tgtGlibc == "" {
		return finalizeRecommendationOnly(res, srcGlibc, entry, known)
	}

	if srcGlibc == tgtGlibc {
		res.Match = true
		res.RiskLevel = riskNone

		if known && entry.Deprecated {
			res.RiskLevel = riskLow
			res.Remediation = fmt.Sprintf(
				"glibc %s matches, but %s is nearing EOL (%s); schedule an OS upgrade with REINDEX.",
				entry.GlibcVersion, entry.Distro, entry.LTSUntil,
			)
		}

		return res
	}

	// mismatched glibc versions carry silent b-tree index corruption risk.
	res.Match = false
	res.RiskLevel = riskCritical
	res.IndexCorruptionRisk = true
	res.MismatchReason = fmt.Sprintf(
		"glibc collation mismatch: source datcollversion/collversion is %s while target container uses glibc %s.",
		srcGlibc, tgtGlibc,
	)

	if known {
		res.Remediation = fmt.Sprintf(
			"Use a container built on %s (%s, glibc %s) via custom_build_args or matching base %s to avoid B-tree index corruption; "+
				"otherwise rebuild affected indexes with REINDEX.",
			entry.BaseImage, entry.Distro, entry.GlibcVersion, firstNonEmpty(res.RecommendedImage, entry.BaseImage),
		)

		return res
	}

	res.Remediation = fmt.Sprintf(
		"Build a container image with glibc %s to match source collation order, or run REINDEX DATABASE and "+
			"ALTER DATABASE ... REFRESH COLLATION VERSION.",
		srcGlibc,
	)

	return res
}

func buildUnknownSourceGlibcResult(
	ctx context.Context,
	in CollationCheckInput,
	providerKey string,
	res CollationCheckResult,
) CollationCheckResult {
	res.Match = true
	res.RiskLevel = riskLow
	res.MismatchReason = "Source glibc/datcollversion was not reported (e.g. PG<15 or empty datcollversion); " +
		"verify glibc manually for physical clones."

	if !in.SourceVersion.IsZero() {
		defaultEntry, _ := LookupGlibc("2.36")
		if in.SourceVersion.IsPG19OrNewer() {
			defaultEntry, _ = LookupGlibc("2.41")
		}

		res.RecommendedEntry = &defaultEntry
		res.RecommendedImage, _ = ResolveImagePlan(
			ctx, in.Resolver, providerKey, in.BaseRepo, in.SourceVersion, "", in.Arch, in.PinnedDigest, false,
		)
	}

	return res
}

func finalizeRecommendationOnly(
	res CollationCheckResult,
	srcGlibc string,
	entry GlibcEntry,
	known bool,
) CollationCheckResult {
	res.Match = known

	if known {
		res.RiskLevel = riskNone
		res.Remediation = fmt.Sprintf(
			"Use %s (%s, glibc %s) to preserve exact collation sort order.",
			entry.BaseImage, entry.Distro, entry.GlibcVersion,
		)

		return res
	}

	res.RiskLevel = riskHigh
	res.MismatchReason = fmt.Sprintf("Source glibc %s is not in the curated LTS matrix.", srcGlibc)
	res.Remediation = "Build a custom image matching the source OS glibc or switch to logical mode / ICU collations."

	return res
}

func normalizeCollationProvider(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "c", providerLibc:
		return providerLibc
	case "i", providerICU:
		return providerICU
	case "b", providerBuiltin:
		return providerBuiltin
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}

	return ""
}
