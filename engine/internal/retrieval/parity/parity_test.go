/*
2026 © Postgres.ai
*/

package parity

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubImageResolver struct {
	ref string
	tag string
}

func (s stubImageResolver) ResolveImage(_ context.Context, _ string, _ int, _ string) (string, string) {
	return s.ref, s.tag
}

func TestPG19VersionParsing(t *testing.T) {
	testCases := []struct {
		name        string
		input       string
		wantMajor   int
		wantMinor   int
		wantPre     string
		wantNum     int
		wantPG19    bool
		wantStr     string
		expectError bool
	}{
		{name: "pg19 beta1", input: "19beta1", wantMajor: 19, wantPre: "beta1", wantNum: 190000, wantPG19: true, wantStr: "19beta1"},
		{name: "pg19 rc1 banner", input: "PostgreSQL 19rc1 (Debian 19~rc1-1.pgdg13+1)", wantMajor: 19, wantPre: "rc1", wantNum: 190000, wantPG19: true, wantStr: "19rc1"},
		{name: "pg19 devel", input: "19devel", wantMajor: 19, wantPre: "devel", wantNum: 190000, wantPG19: true, wantStr: "19devel"},
		{name: "pg19.0 GA", input: "19.0", wantMajor: 19, wantNum: 190000, wantPG19: true, wantStr: "19.0"},
		{name: "pg19 version_num", input: "190002", wantMajor: 19, wantMinor: 2, wantNum: 190002, wantPG19: true, wantStr: "19.2"},
		{name: "pg17.6 dotted", input: "PostgreSQL 17.6 (Debian 17.6-1.pgdg12+1)", wantMajor: 17, wantMinor: 6, wantNum: 170006, wantStr: "17.6"},
		{name: "pg18 bare major", input: "18", wantMajor: 18, wantNum: 180000, wantStr: "18.0"},
		{name: "legacy 9.6.24", input: "9.6.24", wantMajor: 9, wantMinor: 6, wantNum: 90624, wantStr: "9.6.24"},
		{name: "legacy 90624 num", input: "90624", wantMajor: 9, wantMinor: 6, wantNum: 90624, wantStr: "9.6.24"},
		{name: "empty version", input: "   ", expectError: true},
		{name: "garbage string", input: "not-a-postgres-version", expectError: true},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			v, err := ParsePGVersion(tc.input)
			if tc.expectError {
				require.Error(t, err)
				return
			}

			require.NoError(t, err)
			assert.Equal(t, tc.wantMajor, v.Major)
			assert.Equal(t, tc.wantMinor, v.Minor)
			assert.Equal(t, tc.wantPre, v.PreRelease)
			assert.Equal(t, tc.wantNum, v.VersionNum)
			assert.Equal(t, tc.wantPG19, v.IsPG19OrNewer())
			assert.Equal(t, tc.wantStr, v.String())
		})
	}

	t.Run("zero version and invalid version_num", func(t *testing.T) {
		var zero PGVersion
		assert.True(t, zero.IsZero())
		assert.Empty(t, zero.String())
		assert.False(t, zero.IsPreRelease())

		_, err := ParseServerVersionNum(80400)
		require.Error(t, err)
	})
}

func TestPG19ExtensionMatrixAndReport(t *testing.T) {
	matrix := PG19ExtensionMatrix()
	require.NotEmpty(t, matrix)

	for _, name := range []string{
		"pg_stat_statements", "amcheck", "pg_trgm",
		"pgvector", "hypopg",
		"postgis", "pg_repack", "timescaledb",
	} {
		_, ok := LookupPG19Extension(name)
		assert.True(t, ok, "expected %s in pg19 matrix", name)
	}

	_, ok := LookupPG19Extension("   ")
	assert.False(t, ok)

	vec, ok := LookupPG19Extension("vector")
	require.True(t, ok)
	assert.Equal(t, "pgvector", vec.Name)
	assert.Equal(t, ExtensionReady, vec.Status)

	readyReport := CheckPG19Extensions([]string{"pg_stat_statements", "amcheck", "pg_trgm", "vector", "hypopg", " "})
	assert.True(t, readyReport.ReadyForPG19)
	assert.Len(t, readyReport.BuiltIn, 3)
	assert.Len(t, readyReport.Ready, 2)
	assert.Empty(t, readyReport.CatchingUp)
	assert.Contains(t, readyReport.Summary, "ready for PostgreSQL 19")

	unknownOnly := CheckPG19Extensions([]string{"pg_stat_statements", "custom_ext"})
	assert.True(t, unknownOnly.ReadyForPG19)
	assert.Len(t, unknownOnly.Unknown, 1)
	assert.Contains(t, unknownOnly.Summary, "manual verification")

	mixedReport := CheckPG19Extensions([]string{
		"pg_stat_statements", "pg_stat_statements",
		"postgis", "pg_repack", "timescaledb", "my_custom_ext",
	})
	assert.False(t, mixedReport.ReadyForPG19)
	assert.Len(t, mixedReport.BuiltIn, 1)
	assert.Len(t, mixedReport.CatchingUp, 3)
	assert.Len(t, mixedReport.Unknown, 1)
	assert.Contains(t, mixedReport.Summary, "catching up")
}

func TestMinorPinPoliciesAndDiagnostics(t *testing.T) {
	src176, err := ParsePGVersion("17.6")
	require.NoError(t, err)
	tgt1711, err := ParsePGVersion("17.11")
	require.NoError(t, err)
	pg180, err := ParsePGVersion("18.0")
	require.NoError(t, err)

	t.Run("parse minor policies", func(t *testing.T) {
		p, err := ParseMinorVersionPolicy("")
		require.NoError(t, err)
		assert.Equal(t, AutoMatch, p)

		p, err = ParseMinorVersionPolicy("strict_minor_match")
		require.NoError(t, err)
		assert.Equal(t, StrictMinorMatch, p)

		p, err = ParseMinorVersionPolicy("warn_only")
		require.NoError(t, err)
		assert.Equal(t, WarnOnly, p)

		_, err = ParseMinorVersionPolicy("invalid")
		require.Error(t, err)
	})

	t.Run("exact minor match resolves real fallback tag plus custom build args", func(t *testing.T) {
		res := CheckMinorVersion(src176, src176, StrictMinorMatch, "", "2.36", "")
		assert.True(t, res.Compatible)
		assert.True(t, res.ExactMatch)
		assert.Equal(t, "ok", res.Action)
		assert.Empty(t, res.Diagnostics)
		assert.Equal(t, "postgresai/extended-postgres:17-0.7.0", res.RecommendedImage)
		require.NotNil(t, res.CustomBuildArgs)
		assert.Equal(t, 17, res.CustomBuildArgs.PGMajor)
		assert.Equal(t, "6", res.CustomBuildArgs.PGMinor)
		assert.Equal(t, "bookworm", res.CustomBuildArgs.OSDistro)
		assert.Equal(t, "2.36", res.CustomBuildArgs.Glibc)
	})

	t.Run("source ahead of target under StrictMinorMatch blocks with accurate minor diagnostics", func(t *testing.T) {
		res := CheckMinorVersion(tgt1711, src176, StrictMinorMatch, "postgresai/extended-postgres:17.6", "2.36", "abcdef123456")
		assert.False(t, res.Compatible)
		assert.False(t, res.ExactMatch)
		assert.Equal(t, "block", res.Action)
		assert.Equal(t, -5, res.MinorDelta)
		assert.Equal(t, "postgresai/extended-postgres:17-0.7.0@sha256:abcdef123456", res.RecommendedImage)

		codes := make([]string, 0, len(res.Diagnostics))
		for _, d := range res.Diagnostics {
			codes = append(codes, d.Code)
			assert.NotEmpty(t, d.Summary)
			assert.NotEmpty(t, d.Risk)
			assert.NotEmpty(t, d.Remediation)
		}

		assert.Contains(t, codes, "dump_restore_minor_regression")
		assert.Contains(t, codes, "minor_catalog_drift")
		assert.Contains(t, codes, "planner_behavior_drift")
	})

	t.Run("target ahead of source under AutoMatch and WarnOnly", func(t *testing.T) {
		res := CheckMinorVersion(src176, tgt1711, AutoMatch, "", "glibc236", "")
		assert.True(t, res.Compatible)
		assert.False(t, res.ExactMatch)
		assert.Equal(t, "auto_resolve", res.Action)
		assert.Equal(t, 5, res.MinorDelta)
		assert.Equal(t, "postgresai/extended-postgres:17-0.7.0", res.RecommendedImage)
		assert.NotEmpty(t, res.Diagnostics)

		warnRes := CheckMinorVersion(src176, tgt1711, WarnOnly, "", "", "")
		assert.True(t, warnRes.Compatible)
		assert.Equal(t, "warn", warnRes.Action)
	})

	t.Run("missing version and major version mismatch block", func(t *testing.T) {
		missing := CheckMinorVersion(PGVersion{}, src176, "", "", "", "")
		assert.False(t, missing.Compatible)
		assert.Equal(t, "block", missing.Action)
		require.Len(t, missing.Diagnostics, 1)
		assert.Equal(t, "version_missing", missing.Diagnostics[0].Code)

		major := CheckMinorVersion(src176, pg180, AutoMatch, "", "", "")
		assert.False(t, major.Compatible)
		assert.Equal(t, "block", major.Action)
		require.Len(t, major.Diagnostics, 1)
		assert.Equal(t, "major_version_mismatch", major.Diagnostics[0].Code)
	})

	t.Run("prerelease mismatch within PG19", func(t *testing.T) {
		beta1, _ := ParsePGVersion("19beta1")
		rc1, _ := ParsePGVersion("19rc1")

		res := CheckMinorVersion(beta1, rc1, StrictMinorMatch, "", "2.41", "")
		assert.False(t, res.Compatible)
		assert.Equal(t, "block", res.Action)
		require.Len(t, res.Diagnostics, 1)
		assert.Equal(t, "prerelease_mismatch", res.Diagnostics[0].Code)
		assert.Equal(t, "postgresai/extended-postgres:19", res.RecommendedImage)
		require.NotNil(t, res.CustomBuildArgs)
		assert.Equal(t, "beta1", res.CustomBuildArgs.PGMinor)
		assert.Equal(t, "trixie", res.CustomBuildArgs.OSDistro)
	})

	t.Run("resolver with matching glibc tag omits custom build when exact minor not required", func(t *testing.T) {
		res := stubImageResolver{ref: "postgresai/extended-postgres:17-0.8.0-glibc236", tag: "17-0.8.0-glibc236"}
		pg170, _ := ParsePGVersion("17.0")

		ref, build := ResolveImagePlan(context.Background(), res, "generic", "", pg170, "2.36", "amd64", "", false)
		assert.Equal(t, "postgresai/extended-postgres:17-0.8.0-glibc236", ref)
		assert.Nil(t, build)

		customRef := ResolveImageTag("mycorp.io/pg:17.6", src176, "", "sha256:1122")
		assert.Equal(t, "mycorp.io/pg:17@sha256:1122", customRef)

		emptyRef := ResolveImageTag("", PGVersion{}, "", "")
		assert.Equal(t, defaultExtendedRepo, emptyRef)
	})

	t.Run("parse minor from image tags", func(t *testing.T) {
		v, ok := ParseMinorFromImage("postgresai/extended-postgres:17.6-0.8.0-glibc236")
		require.True(t, ok)
		assert.Equal(t, 17, v.Major)
		assert.Equal(t, 6, v.Minor)

		vPre, ok := ParseMinorFromImage("postgresai/extended-postgres:19beta1-glibc241@sha256:deadbeef")
		require.True(t, ok)
		assert.Equal(t, 19, vPre.Major)
		assert.Equal(t, "beta1", vPre.PreRelease)

		_, ok = ParseMinorFromImage("postgresai/extended-postgres")
		assert.False(t, ok)

		_, ok = ParseMinorFromImage("")
		assert.False(t, ok)
	})
}

func TestGlibcMatrixAndCollationParity(t *testing.T) {
	matrix := GlibcMatrix()
	require.GreaterOrEqual(t, len(matrix), 5)

	for _, ver := range []string{"2.31", "2.35", "2.36", "2.39", "2.41"} {
		entry, ok := LookupGlibc(ver)
		require.True(t, ok, "missing glibc %s", ver)
		assert.True(t, entry.SupportsArch("linux/amd64"))
		assert.True(t, entry.SupportsArch("linux/arm64"))
		assert.True(t, entry.SupportsArch(""))
		assert.False(t, entry.SupportsArch("linux/s390x"))
	}

	e, ok := LookupGlibc("2.36-9+deb12u8")
	require.True(t, ok)
	assert.Equal(t, "bookworm", e.DistroCodename)

	e2, ok := LookupGlibc("trixie")
	require.True(t, ok)
	assert.Equal(t, "2.41", e2.GlibcVersion)

	assert.Equal(t, "2.36", NormalizeGlibcVersion("glibc236"))
	assert.Empty(t, NormalizeGlibcVersion(""))
	assert.Empty(t, NormalizeGlibcVersion("unknown"))

	_, ok = LookupGlibc("")
	assert.False(t, ok)
	_, ok = LookupGlibc("2.99")
	assert.False(t, ok)

	pg176, _ := ParsePGVersion("17.6")
	pg190, _ := ParsePGVersion("19.0")

	t.Run("glibc mismatch flags critical B-tree index corruption risk and emits real base tag", func(t *testing.T) {
		res := CheckCollationParity(CollationCheckInput{
			SourceProvider:       "c",
			SourceLocale:         "en_US.UTF-8",
			SourceDatCollVersion: "2.36",
			TargetGlibcVersion:   "2.41",
			SourceVersion:        pg176,
			Arch:                 "linux/arm64",
		})
		assert.False(t, res.Match)
		assert.Equal(t, "critical", res.RiskLevel)
		assert.True(t, res.IndexCorruptionRisk)
		require.NotNil(t, res.RecommendedEntry)
		assert.Equal(t, "debian:bookworm-slim", res.RecommendedEntry.BaseImage)
		assert.Equal(t, "postgresai/extended-postgres:17-0.7.0", res.RecommendedImage)
		require.NotNil(t, res.CustomBuildArgs)
		assert.Equal(t, "bookworm", res.CustomBuildArgs.OSDistro)
		assert.Equal(t, "2.36", res.CustomBuildArgs.Glibc)
	})

	t.Run("matching glibc passes cleanly and deprecated glibc warns", func(t *testing.T) {
		res := CheckCollationParity(CollationCheckInput{
			SourceProvider:       "libc",
			SourceDatCollVersion: "2.39",
			TargetGlibcVersion:   "2.39",
			SourceVersion:        pg176,
			Arch:                 "linux/amd64",
		})
		assert.True(t, res.Match)
		assert.Equal(t, "none", res.RiskLevel)
		assert.False(t, res.IndexCorruptionRisk)
		require.NotNil(t, res.RecommendedEntry)
		assert.Equal(t, "ubuntu:24.04", res.RecommendedEntry.BaseImage)

		dep := CheckCollationParity(CollationCheckInput{
			SourceProvider:       "libc",
			SourceDatCollVersion: "2.31",
			TargetGlibcVersion:   "2.31",
			SourceVersion:        pg176,
		})
		assert.True(t, dep.Match)
		assert.Equal(t, "low", dep.RiskLevel)
		assert.Contains(t, dep.Remediation, "EOL")
	})

	t.Run("unsupported arch and unknown glibc cases", func(t *testing.T) {
		archRes := CheckCollationParity(CollationCheckInput{
			SourceProvider:       "libc",
			SourceDatCollVersion: "2.36",
			SourceVersion:        pg176,
			Arch:                 "linux/ppc64le",
		})
		assert.False(t, archRes.Match)
		assert.Equal(t, "high", archRes.RiskLevel)

		recOnly := CheckCollationParity(CollationCheckInput{
			SourceProvider:       "libc",
			SourceDatCollVersion: "2.36",
			SourceVersion:        pg176,
		})
		assert.True(t, recOnly.Match)
		assert.Equal(t, "none", recOnly.RiskLevel)

		unknownRec := CheckCollationParity(CollationCheckInput{
			SourceProvider:       "libc",
			SourceDatCollVersion: "2.28",
			SourceVersion:        pg176,
		})
		assert.False(t, unknownRec.Match)
		assert.Equal(t, "high", unknownRec.RiskLevel)

		unknownMismatch := CheckCollationParity(CollationCheckInput{
			SourceProvider:       "libc",
			SourceDatCollVersion: "2.28",
			TargetGlibcVersion:   "2.36",
			SourceVersion:        pg176,
		})
		assert.False(t, unknownMismatch.Match)
		assert.Equal(t, "critical", unknownMismatch.RiskLevel)
		assert.True(t, unknownMismatch.IndexCorruptionRisk)

		emptySrc := CheckCollationParity(CollationCheckInput{SourceProvider: "libc", SourceVersion: pg190})
		assert.True(t, emptySrc.Match)
		assert.Equal(t, "low", emptySrc.RiskLevel)
		require.NotNil(t, emptySrc.RecommendedEntry)
		assert.Equal(t, "2.41", emptySrc.RecommendedEntry.GlibcVersion)
	})

	t.Run("C locale and builtin provider are immune to glibc drift", func(t *testing.T) {
		res := CheckCollationParity(CollationCheckInput{
			SourceProvider:       "c",
			SourceLocale:         "C",
			SourceDatCollVersion: "2.31",
			TargetGlibcVersion:   "2.41",
			SourceVersion:        pg176,
		})
		assert.True(t, res.Match)
		assert.Equal(t, "none", res.RiskLevel)
		assert.False(t, res.IndexCorruptionRisk)

		builtin := CheckCollationParity(CollationCheckInput{
			SourceProvider:     "builtin",
			TargetGlibcVersion: "2.41",
			SourceVersion:      pg176,
		})
		assert.True(t, builtin.Match)
		assert.Equal(t, "none", builtin.RiskLevel)
	})

	t.Run("ICU collation never compares against TargetGlibcVersion and never raises false glibc alarm", func(t *testing.T) {
		icuWithTargetGlibc := CheckCollationParity(CollationCheckInput{
			SourceProvider:       "icu",
			SourceDatCollVersion: "153.120",
			TargetGlibcVersion:   "2.36",
			SourceVersion:        pg176,
		})
		assert.True(t, icuWithTargetGlibc.Match)
		assert.False(t, icuWithTargetGlibc.IndexCorruptionRisk)
		assert.Equal(t, "none", icuWithTargetGlibc.RiskLevel)
		assert.Empty(t, icuWithTargetGlibc.TargetVersion)
		assert.Equal(t, "postgresai/extended-postgres:17-0.7.0", icuWithTargetGlibc.RecommendedImage)
		assert.Nil(t, icuWithTargetGlibc.CustomBuildArgs)

		icuMatch := CheckCollationParity(CollationCheckInput{
			SourceProvider:       "i",
			SourceDatCollVersion: "153.120",
			TargetDatCollVersion: "153.120",
			SourceVersion:        pg176,
		})
		assert.True(t, icuMatch.Match)
		assert.False(t, icuMatch.IndexCorruptionRisk)

		icuMismatch := CheckCollationParity(CollationCheckInput{
			SourceProvider:       "icu",
			SourceDatCollVersion: "153.120",
			TargetDatCollVersion: "153.128",
			SourceVersion:        pg176,
		})
		assert.False(t, icuMismatch.Match)
		assert.True(t, icuMismatch.IndexCorruptionRisk)
		assert.Equal(t, "high", icuMismatch.RiskLevel)
	})
}

func TestParityProbeEnrichment(t *testing.T) {
	t.Run("PG19 prerelease with glibc mismatch, catching-up extension, and PII", func(t *testing.T) {
		result := EnrichProbe(SourceProbeInput{
			PGVersion:         "19beta1",
			CollationProvider: "c",
			CollationVersion:  "2.41",
			TargetGlibc:       "2.36",
			TargetImage:       "postgresai/extended-postgres:19.0-glibc236",
			MinorPolicy:       AutoMatch,
			Extensions:        []string{"pg_stat_statements", "pgvector", "timescaledb"},
			DatabaseSizeBytes: 250 * giB,
			Provider:          "self-managed",
			Arch:              "linux/arm64",
			Columns: []ColumnMeta{
				{Schema: "public", Table: "users", Column: "id", DataType: "bigint"},
				{Schema: "public", Table: "users", Column: "email", DataType: "text"},
				{Schema: "public", Table: "users", Column: "phone_number", DataType: "varchar"},
				{Schema: "public", Table: "users", Column: "ssn", DataType: "text"},
				{Schema: "public", Table: "audit_log", Column: "client_addr", DataType: "inet"},
			},
		})

		assert.Equal(t, "physical", result.RecommendedMode)
		assert.Greater(t, result.EstimatedMonthlyUSD, 0.0)
		assert.Equal(t, "postgresai/extended-postgres:19", result.RecommendedImage)
		require.NotNil(t, result.CustomBuildArgs)
		assert.Equal(t, 19, result.CustomBuildArgs.PGMajor)
		assert.Equal(t, "beta1", result.CustomBuildArgs.PGMinor)
		assert.Equal(t, "trixie", result.CustomBuildArgs.OSDistro)
		assert.Len(t, result.PIIHints, 4)

		require.NotNil(t, result.PG19ExtensionReport)
		assert.False(t, result.PG19ExtensionReport.ReadyForPG19)
		assert.Len(t, result.PG19ExtensionReport.CatchingUp, 1)

		require.NotNil(t, result.CollationCheck)
		assert.False(t, result.CollationCheck.Match)
		assert.True(t, result.CollationCheck.IndexCorruptionRisk)
		assert.GreaterOrEqual(t, len(result.ParityWarnings), 4)
	})

	t.Run("ICU collation provider does not treat ICU version as glibc or raise false alarm", func(t *testing.T) {
		result := EnrichProbe(SourceProbeInput{
			PGVersion:         "17.6",
			CollationProvider: "icu",
			CollationVersion:  "153.120",
			TargetGlibc:       "2.36",
			DatabaseSizeBytes: 20 * giB,
		})

		require.NotNil(t, result.CollationCheck)
		assert.True(t, result.CollationCheck.Match)
		assert.False(t, result.CollationCheck.IndexCorruptionRisk)
		assert.Equal(t, "none", result.CollationCheck.RiskLevel)
		assert.Equal(t, "postgresai/extended-postgres:17-0.7.0", result.RecommendedImage)
		assert.Nil(t, result.GlibcEntry)
		require.NotNil(t, result.CustomBuildArgs)
		assert.Empty(t, result.CustomBuildArgs.Glibc)
		assert.Empty(t, result.CustomBuildArgs.OSDistro)
		assert.Equal(t, "6", result.CustomBuildArgs.PGMinor)
	})

	t.Run("PII word-boundary matching avoids false positives like rating and settings", func(t *testing.T) {
		result := EnrichProbe(SourceProbeInput{
			PGVersion: "17.6",
			Columns: []ColumnMeta{
				{Table: "products", Column: "rating", DataType: "int"},
				{Table: "accounts", Column: "settings", DataType: "jsonb"},
				{Table: "orders", Column: "listing_status", DataType: "text"},
				{Table: "events", Column: "updating_flag", DataType: "bool"},
				{Table: "network", Column: "routing_key", DataType: "text"},
				{Table: "media", Column: "adobe_id", DataType: "text"},
				{Table: "empty", Column: "   ", DataType: "text"},
				{Table: "taxpayers", Column: "tin", DataType: "text"},
				{Table: "taxpayers", Column: "user_tin", DataType: "text"},
				{Table: "taxpayers", Column: "companyTin", DataType: "text"},
				{Table: "taxpayers", Column: "tin_number", DataType: "text"},
				{Table: "users", Column: "user_dob", DataType: "date"},
			},
		})

		matchedCols := make([]string, 0, len(result.PIIHints))
		for _, h := range result.PIIHints {
			matchedCols = append(matchedCols, h.Column)
		}

		assert.Equal(t, []string{"tin", "user_tin", "companyTin", "tin_number", "user_dob"}, matchedCols)
	})

	t.Run("managed RDS provider resolves real SE fallback image and handles cost tiers", func(t *testing.T) {
		rdsResult := EnrichProbe(SourceProbeInput{
			PGVersion:         "17.6",
			GlibcVersion:      "2.36",
			DatabaseSizeBytes: 200 * giB,
			Provider:          "rds",
		})
		assert.Equal(t, "logical", rdsResult.RecommendedMode)
		assert.Equal(t, "registry.gitlab.com/postgres-ai/se-images/rds:17-0.8.0", rdsResult.RecommendedImage)
		require.NotNil(t, rdsResult.CustomBuildArgs)
		assert.Equal(t, "bookworm", rdsResult.CustomBuildArgs.OSDistro)

		huge := EnrichProbe(SourceProbeInput{
			ServerVersionNum:  170006,
			DatabaseSizeBytes: 1500 * giB,
			Provider:          "cloudsql",
		})
		assert.Equal(t, "registry.gitlab.com/postgres-ai/se-images/google-cloud-sql:17-0.8.0", huge.RecommendedImage)
		assert.Equal(t, "xlarge (16 vCPU, 64 GiB RAM)", huge.CostBreakdown.ComputeTier)

		badVer := EnrichProbe(SourceProbeInput{PGVersion: "invalid", DatabaseSizeBytes: -10})
		assert.True(t, badVer.ParsedVersion.IsZero())
		assert.NotEmpty(t, badVer.ParityWarnings)
	})
}
