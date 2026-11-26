/*
2026 © Postgres.ai
*/

// Package parity provides PostgreSQL version parity (PG19+, exact minor version
// pinning), glibc/collation compatibility matrices, and source probe enrichment.
package parity

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

const (
	// PG19Major is the PostgreSQL 19 major release number.
	PG19Major = 19

	// PG19MinVersionNum is the lowest server_version_num for PostgreSQL 19
	// (shared by 19devel, 19betaN, 19rcN, and 19.0).
	PG19MinVersionNum = 190000

	versionNumMajorStep = 10000
	versionNumMinorStep = 100
	firstTwoPartMajor   = 10
	twoPartVersionNum   = 100000
)

// PGVersion represents a parsed PostgreSQL version, including pre-release tags
// such as 19devel, 19beta1, and 19rc1.
type PGVersion struct {
	Major      int    `json:"major"`
	Minor      int    `json:"minor"`
	Patch      int    `json:"patch,omitempty"`
	PreRelease string `json:"pre_release,omitempty"`
	VersionNum int    `json:"version_num"`
	Raw        string `json:"raw,omitempty"`
}

// String formats the version in canonical PostgreSQL form (e.g. "17.6",
// "19beta1", "19.0", "9.6.24").
func (v PGVersion) String() string {
	if v.Major <= 0 {
		return ""
	}

	if v.PreRelease != "" {
		return fmt.Sprintf("%d%s", v.Major, v.PreRelease)
	}

	if v.Major >= firstTwoPartMajor {
		return fmt.Sprintf("%d.%d", v.Major, v.Minor)
	}

	return fmt.Sprintf("%d.%d.%d", v.Major, v.Minor, v.Patch)
}

// IsPG19OrNewer reports whether v is PostgreSQL 19 (including pre-releases) or newer.
func (v PGVersion) IsPG19OrNewer() bool {
	return v.Major >= PG19Major || v.VersionNum >= PG19MinVersionNum
}

// IsPreRelease reports whether v is a devel, alpha, beta, or rc build.
func (v PGVersion) IsPreRelease() bool {
	return v.PreRelease != ""
}

// IsZero reports whether the version has not been populated.
func (v PGVersion) IsZero() bool {
	return v.Major == 0 && v.VersionNum == 0
}

var (
	// preReleasePattern matches strings like "19beta1", "19rc1", "19devel", "19alpha2",
	// optionally preceded by "PostgreSQL " or "pg_dump (PostgreSQL) ".
	preReleasePattern = regexp.MustCompile(`(?i)\b(\d{2,})(devel|alpha\d*|beta\d*|rc\d*)\b`)

	// dottedVersionPattern matches "17.6", "19.0", "9.6.24".
	dottedVersionPattern = regexp.MustCompile(`\b(\d+)\.(\d+)(?:\.(\d+))?\b`)

	// bareMajorPattern matches a bare major version such as "19" or "18".
	bareMajorPattern = regexp.MustCompile(`^\s*(\d{2})\s*$`)

	// serverVersionNumPattern matches a 5- or 6-digit server_version_num such as "190000" or "170006".
	serverVersionNumPattern = regexp.MustCompile(`^\s*(\d{5,6})\s*$`)
)

// ParseServerVersionNum converts a numeric PostgreSQL server_version_num (such as
// 190000 for PG 19.0/19beta1 or 170006 for PG 17.6) into a PGVersion.
func ParseServerVersionNum(num int) (PGVersion, error) {
	if num < 90000 {
		return PGVersion{}, fmt.Errorf("unsupported server_version_num: %d", num)
	}

	if num >= twoPartVersionNum {
		major := num / versionNumMajorStep
		minor := num % versionNumMajorStep

		return PGVersion{
			Major:      major,
			Minor:      minor,
			VersionNum: num,
			Raw:        strconv.Itoa(num),
		}, nil
	}

	major := num / versionNumMajorStep
	minor := (num / versionNumMinorStep) % versionNumMinorStep
	patch := num % versionNumMinorStep

	return PGVersion{
		Major:      major,
		Minor:      minor,
		Patch:      patch,
		VersionNum: num,
		Raw:        strconv.Itoa(num),
	}, nil
}

// ParsePGVersion parses PostgreSQL version strings in any common format:
//   - server_version_num: "190000", "170006"
//   - pre-release strings: "19beta1", "19rc1", "19devel", "PostgreSQL 19beta1 (Debian 19~beta1-1.pgdg13+1)"
//   - dotted releases: "19.0", "17.6", "PostgreSQL 17.11 on x86_64-pc-linux-gnu", "9.6.24"
//   - bare two-digit majors: "19", "18"
func ParsePGVersion(raw string) (PGVersion, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return PGVersion{}, fmt.Errorf("empty PostgreSQL version string")
	}

	if m := serverVersionNumPattern.FindStringSubmatch(trimmed); m != nil {
		num, err := strconv.Atoi(m[1])
		if err != nil {
			return PGVersion{}, fmt.Errorf("invalid server_version_num %q: %w", raw, err)
		}

		v, err := ParseServerVersionNum(num)
		if err != nil {
			return PGVersion{}, err
		}

		v.Raw = trimmed

		return v, nil
	}

	if m := preReleasePattern.FindStringSubmatch(trimmed); m != nil {
		major, err := strconv.Atoi(m[1])
		if err != nil {
			return PGVersion{}, fmt.Errorf("invalid major version in %q: %w", raw, err)
		}

		pre := strings.ToLower(m[2])

		return PGVersion{
			Major:      major,
			Minor:      0,
			PreRelease: pre,
			VersionNum: major * versionNumMajorStep,
			Raw:        trimmed,
		}, nil
	}

	if m := dottedVersionPattern.FindStringSubmatch(trimmed); m != nil {
		major, err := strconv.Atoi(m[1])
		if err != nil {
			return PGVersion{}, fmt.Errorf("invalid major version in %q: %w", raw, err)
		}

		minor, err := strconv.Atoi(m[2])
		if err != nil {
			return PGVersion{}, fmt.Errorf("invalid minor version in %q: %w", raw, err)
		}

		var patch int
		if m[3] != "" {
			patch, err = strconv.Atoi(m[3])
			if err != nil {
				return PGVersion{}, fmt.Errorf("invalid patch version in %q: %w", raw, err)
			}
		}

		vNum := major*versionNumMajorStep + minor
		if major < firstTwoPartMajor {
			vNum = major*versionNumMajorStep + minor*versionNumMinorStep + patch
		}

		return PGVersion{
			Major:      major,
			Minor:      minor,
			Patch:      patch,
			VersionNum: vNum,
			Raw:        trimmed,
		}, nil
	}

	if m := bareMajorPattern.FindStringSubmatch(trimmed); m != nil {
		major, err := strconv.Atoi(m[1])
		if err != nil {
			return PGVersion{}, fmt.Errorf("invalid major version in %q: %w", raw, err)
		}

		return PGVersion{
			Major:      major,
			Minor:      0,
			VersionNum: major * versionNumMajorStep,
			Raw:        trimmed,
		}, nil
	}

	return PGVersion{}, fmt.Errorf("unrecognized PostgreSQL version %q", raw)
}

// ExtensionStatus classifies an extension's readiness for PostgreSQL 19.
type ExtensionStatus string

const (
	// ExtensionBuiltIn marks contrib/core extensions shipped directly with PostgreSQL 19.
	ExtensionBuiltIn ExtensionStatus = "builtin"

	// ExtensionReady marks third-party extensions with confirmed PostgreSQL 19 packages/builds.
	ExtensionReady ExtensionStatus = "ready"

	// ExtensionCatchingUp marks third-party extensions whose PostgreSQL 19 support lags
	// behind core releases and requires verification or a later extension release.
	ExtensionCatchingUp ExtensionStatus = "catching_up"

	// ExtensionUnknown marks extensions not tracked in the built-in PG19 compatibility matrix.
	ExtensionUnknown ExtensionStatus = "unknown"
)

// ExtensionCompatibility describes a single extension's PostgreSQL 19 status.
type ExtensionCompatibility struct {
	Name       string          `json:"name"`
	Aliases    []string        `json:"aliases,omitempty"`
	Status     ExtensionStatus `json:"status"`
	BuiltIn    bool            `json:"built_in"`
	MinVersion string          `json:"min_version,omitempty"`
	Notes      string          `json:"notes"`
}

// pg19ExtensionCatalog is the curated PostgreSQL 19 extension availability matrix.
var pg19ExtensionCatalog = []ExtensionCompatibility{
	{
		Name:    "pg_stat_statements",
		Status:  ExtensionBuiltIn,
		BuiltIn: true,
		Notes:   "Shipped in PostgreSQL 19 contrib; includes PG19 query stats enhancements. Requires shared_preload_libraries.",
	},
	{
		Name:    "amcheck",
		Status:  ExtensionBuiltIn,
		BuiltIn: true,
		Notes:   "Shipped in PostgreSQL 19 contrib; supports B-tree and heap/GIN verification.",
	},
	{
		Name:    "pg_trgm",
		Status:  ExtensionBuiltIn,
		BuiltIn: true,
		Notes:   "Shipped in PostgreSQL 19 contrib; no external package required.",
	},
	{
		Name:    "btree_gin",
		Status:  ExtensionBuiltIn,
		BuiltIn: true,
		Notes:   "Shipped in PostgreSQL 19 contrib.",
	},
	{
		Name:    "btree_gist",
		Status:  ExtensionBuiltIn,
		BuiltIn: true,
		Notes:   "Shipped in PostgreSQL 19 contrib.",
	},
	{
		Name:    "citext",
		Status:  ExtensionBuiltIn,
		BuiltIn: true,
		Notes:   "Shipped in PostgreSQL 19 contrib.",
	},
	{
		Name:    "hstore",
		Status:  ExtensionBuiltIn,
		BuiltIn: true,
		Notes:   "Shipped in PostgreSQL 19 contrib.",
	},
	{
		Name:    "pgcrypto",
		Status:  ExtensionBuiltIn,
		BuiltIn: true,
		Notes:   "Shipped in PostgreSQL 19 contrib.",
	},
	{
		Name:    "uuid-ossp",
		Status:  ExtensionBuiltIn,
		BuiltIn: true,
		Notes:   "Shipped in PostgreSQL 19 contrib; PG18+ also provides core uuidv7().",
	},
	{
		Name:    "pg_buffercache",
		Status:  ExtensionBuiltIn,
		BuiltIn: true,
		Notes:   "Shipped in PostgreSQL 19 contrib.",
	},
	{
		Name:       "pgvector",
		Aliases:    []string{"vector"},
		Status:     ExtensionReady,
		BuiltIn:    false,
		MinVersion: "0.8.1",
		Notes:      "PGDG packages and source builds track PG19 early; verify HNSW/IVFFlat index compatibility.",
	},
	{
		Name:       "hypopg",
		Status:     ExtensionReady,
		BuiltIn:    false,
		MinVersion: "1.4.2",
		Notes:      "Lightweight planner hook extension; PG19 builds available via PGDG.",
	},
	{
		Name:       "pgaudit",
		Status:     ExtensionReady,
		BuiltIn:    false,
		MinVersion: "19.0",
		Notes:      "Tracks PostgreSQL major releases via PGDG; requires shared_preload_libraries.",
	},
	{
		Name:       "pg_partman",
		Status:     ExtensionReady,
		BuiltIn:    false,
		MinVersion: "5.2.0",
		Notes:      "SQL/BGW extension; PG19 compatible via PGDG.",
	},
	{
		Name:       "pg_cron",
		Status:     ExtensionReady,
		BuiltIn:    false,
		MinVersion: "1.6.5",
		Notes:      "PGDG package available for PG19; requires shared_preload_libraries.",
	},
	{
		Name:       "postgis",
		Aliases:    []string{"postgis_topology", "postgis_raster"},
		Status:     ExtensionCatchingUp,
		BuiltIn:    false,
		MinVersion: "3.6.0",
		Notes:      "Major PG19 catalog/planner API updates often land in PostGIS minor/major releases after PG19 beta/GA; pin image with verified PostGIS 3.6+ build.",
	},
	{
		Name:       "pg_repack",
		Status:     ExtensionCatchingUp,
		BuiltIn:    false,
		MinVersion: "1.5.3",
		Notes:      "Uses internal heap/trigger APIs; PG19 support typically follows GA by several weeks. Confirm PGDG package before upgrading.",
	},
	{
		Name:       "timescaledb",
		Status:     ExtensionCatchingUp,
		BuiltIn:    false,
		MinVersion: "2.20.0",
		Notes:      "Deeply hooks planner and executor internals; PG19 support lags GA. Keep source on PG17/18 until Timescale announces PG19 GA support.",
	},
	{
		Name:       "pg_stat_kcache",
		Status:     ExtensionCatchingUp,
		BuiltIn:    false,
		MinVersion: "2.3.0",
		Notes:      "Depends on pg_stat_statements hook ABI; verify matching PG19 PGDG build.",
	},
	{
		Name:       "pg_hint_plan",
		Status:     ExtensionCatchingUp,
		BuiltIn:    false,
		MinVersion: "1.9.0",
		Notes:      "Tied tightly to planner internals; each PostgreSQL major version requires a dedicated release.",
	},
	{
		Name:       "citus",
		Status:     ExtensionCatchingUp,
		BuiltIn:    false,
		MinVersion: "13.1",
		Notes:      "Requires major-version-specific release after PG19 GA.",
	},
}

// PG19ExtensionMatrix returns a copy of the curated PostgreSQL 19 extension matrix.
func PG19ExtensionMatrix() []ExtensionCompatibility {
	out := make([]ExtensionCompatibility, len(pg19ExtensionCatalog))
	for i, item := range pg19ExtensionCatalog {
		cp := item
		if len(item.Aliases) > 0 {
			cp.Aliases = append([]string(nil), item.Aliases...)
		}

		out[i] = cp
	}

	return out
}

// LookupPG19Extension finds the compatibility entry for an extension name or alias.
func LookupPG19Extension(name string) (ExtensionCompatibility, bool) {
	needle := strings.ToLower(strings.TrimSpace(name))
	if needle == "" {
		return ExtensionCompatibility{}, false
	}

	for _, item := range pg19ExtensionCatalog {
		if item.Name == needle {
			return item, true
		}

		for _, alias := range item.Aliases {
			if alias == needle {
				return item, true
			}
		}
	}

	return ExtensionCompatibility{}, false
}

// PG19ExtensionReport summarizes PG19 readiness for a set of extensions used by a source database.
type PG19ExtensionReport struct {
	ReadyForPG19 bool                     `json:"ready_for_pg19"`
	Summary      string                   `json:"summary"`
	BuiltIn      []ExtensionCompatibility `json:"built_in"`
	Ready        []ExtensionCompatibility `json:"ready"`
	CatchingUp   []ExtensionCompatibility `json:"catching_up"`
	Unknown      []ExtensionCompatibility `json:"unknown"`
}

// CheckPG19Extensions evaluates a list of extension names against the PG19 matrix.
func CheckPG19Extensions(extensions []string) PG19ExtensionReport {
	report := PG19ExtensionReport{
		ReadyForPG19: true,
		BuiltIn:      []ExtensionCompatibility{},
		Ready:        []ExtensionCompatibility{},
		CatchingUp:   []ExtensionCompatibility{},
		Unknown:      []ExtensionCompatibility{},
	}

	seen := make(map[string]struct{}, len(extensions))

	for _, raw := range extensions {
		name := strings.ToLower(strings.TrimSpace(raw))
		if name == "" {
			continue
		}

		if _, dup := seen[name]; dup {
			continue
		}

		seen[name] = struct{}{}

		entry, found := LookupPG19Extension(name)
		if !found {
			report.Unknown = append(report.Unknown, ExtensionCompatibility{
				Name:    name,
				Status:  ExtensionUnknown,
				BuiltIn: false,
				Notes:   "Not in the curated PG19 matrix; verify availability in your target container image before migrating.",
			})

			continue
		}

		// Preserve the requested name if an alias was supplied (e.g. "vector" -> "pgvector").
		if entry.Name != name {
			entry.Notes = fmt.Sprintf("Matched via alias %q. %s", name, entry.Notes)
		}

		switch entry.Status {
		case ExtensionBuiltIn:
			report.BuiltIn = append(report.BuiltIn, entry)
		case ExtensionReady:
			report.Ready = append(report.Ready, entry)
		case ExtensionCatchingUp:
			report.CatchingUp = append(report.CatchingUp, entry)
			report.ReadyForPG19 = false
		default:
			report.Unknown = append(report.Unknown, entry)
		}
	}

	switch {
	case len(report.CatchingUp) > 0:
		names := make([]string, 0, len(report.CatchingUp))
		for _, ext := range report.CatchingUp {
			names = append(names, ext.Name)
		}

		report.Summary = fmt.Sprintf("%d extension(s) are still catching up on PostgreSQL 19 (%s); verify container packages before switching.",
			len(report.CatchingUp), strings.Join(names, ", "))
	case len(report.Unknown) > 0:
		report.Summary = fmt.Sprintf("All known extensions are PG19-ready; %d custom/untracked extension(s) need manual verification.",
			len(report.Unknown))
	default:
		report.Summary = "All reported extensions are built into or ready for PostgreSQL 19."
	}

	return report
}
