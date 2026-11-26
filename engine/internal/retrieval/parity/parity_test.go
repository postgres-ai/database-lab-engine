/*
2026 © Postgres.ai
*/

package parity

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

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
		{
			name:      "pg19 beta1",
			input:     "19beta1",
			wantMajor: 19,
			wantMinor: 0,
			wantPre:   "beta1",
			wantNum:   190000,
			wantPG19:  true,
			wantStr:   "19beta1",
		},
		{
			name:      "pg19 rc1 full banner",
			input:     "PostgreSQL 19rc1 (Debian 19~rc1-1.pgdg13+1) on aarch64-unknown-linux-gnu",
			wantMajor: 19,
			wantMinor: 0,
			wantPre:   "rc1",
			wantNum:   190000,
			wantPG19:  true,
			wantStr:   "19rc1",
		},
		{
			name:      "pg19 devel",
			input:     "19devel",
			wantMajor: 19,
			wantMinor: 0,
			wantPre:   "devel",
			wantNum:   190000,
			wantPG19:  true,
			wantStr:   "19devel",
		},
		{
			name:      "pg19.0 GA",
			input:     "19.0",
			wantMajor: 19,
			wantMinor: 0,
			wantNum:   190000,
			wantPG19:  true,
			wantStr:   "19.0",
		},
		{
			name:      "pg19 server_version_num",
			input:     "190002",
			wantMajor: 19,
			wantMinor: 2,
			wantNum:   190002,
			wantPG19:  true,
			wantStr:   "19.2",
		},
		{
			name:      "pg17.6 dotted",
			input:     "PostgreSQL 17.6 (Debian 17.6-1.pgdg12+1)",
			wantMajor: 17,
			wantMinor: 6,
			wantNum:   170006,
			wantPG19:  false,
			wantStr:   "17.6",
		},
		{
			name:      "legacy 9.6.24",
			input:     "9.6.24",
			wantMajor: 9,
			wantMinor: 6,
			wantNum:   90624,
			wantPG19:  false,
			wantStr:   "9.6.24",
		},
		{
			name:        "empty version",
			input:       "   ",
			expectError: true,
		},
		{
			name:        "garbage string",
			input:       "not-a-postgres-version",
			expectError: true,
		},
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
}

func TestPG19ExtensionMatrixAndReport(t *testing.T) {
	matrix := PG19ExtensionMatrix()
	require.NotEmpty(t, matrix)

	// Ensure all requested extensions are represented in the matrix.
	for _, name := range []string{
		"pg_stat_statements", "amcheck", "pg_trgm",
		"pgvector", "hypopg",
		"postgis", "pg_repack", "timescaledb",
	} {
		_, ok := LookupPG19Extension(name)
		assert.True(t, ok, "expected %s in PG19 matrix", name)
	}

	// Alias lookup ("vector" -> "pgvector").
	vec, ok := LookupPG19Extension("vector")
	require.True(t, ok)
	assert.Equal(t, "pgvector", vec.Name)
	assert.Equal(t, ExtensionReady, vec.Status)

	// Report with only built-in and ready extensions should be PG19-ready.
	readyReport := CheckPG19Extensions([]string{"pg_stat_statements", "amcheck", "pg_trgm", "vector", "hypopg"})
	assert.True(t, readyReport.ReadyForPG19)
	assert.Len(t, readyReport.BuiltIn, 3)
	assert.Len(t, readyReport.Ready, 2)
	assert.Empty(t, readyReport.CatchingUp)

	// Report including catching-up and custom extensions should flag not ready.
	mixedReport := CheckPG19Extensions([]string{
		"pg_stat_statements", "pg_stat_statements", // duplicate ignored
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

	t.Run("exact minor match", func(t *testing.T) {
		res := CheckMinorVersion(src176, src176, StrictMinorMatch, "", "2.36", "")
		assert.True(t, res.Compatible)
		assert.True(t, res.ExactMatch)
		assert.Equal(t, "ok", res.Action)
		assert.Empty(t, res.Diagnostics)
		assert.Equal(t, "postgresai/extended-postgres:17.6-glibc236", res.RecommendedImage)
	})

	t.Run("source ahead of target under StrictMinorMatch blocks with pg_attver/dump/planner diagnostics", func(t *testing.T) {
		res := CheckMinorVersion(tgt1711, src176, StrictMinorMatch, "postgresai/extended-postgres:17.6", "2.36", "abcdef123456")
		assert.False(t, res.Compatible)
		assert.False(t, res.ExactMatch)
		assert.Equal(t, "block", res.Action)
		assert.Equal(t, -5, res.MinorDelta)
		assert.Equal(t, "postgresai/extended-postgres:17.11-glibc236@sha256:abcdef123456", res.RecommendedImage)

		codes := make([]string, 0, len(res.Diagnostics))
		for _, d := range res.Diagnostics {
			codes = append(codes, d.Code)
		}

		assert.Contains(t, codes, "dump_restore_minor_regression")
		assert.Contains(t, codes, "pg_attver_catalog_drift")
		assert.Contains(t, codes, "planner_behavior_drift")
	})

	t.Run("target ahead of source under AutoMatch resolves exact pin", func(t *testing.T) {
		res := CheckMinorVersion(src176, tgt1711, AutoMatch, "", "glibc236", "")
		assert.True(t, res.Compatible)
		assert.False(t, res.ExactMatch)
		assert.Equal(t, "auto_resolve", res.Action)
		assert.Equal(t, 5, res.MinorDelta)
		assert.Equal(t, "postgresai/extended-postgres:17.6-glibc236", res.RecommendedImage)
		assert.NotEmpty(t, res.Diagnostics)
	})

	t.Run("prerelease mismatch within PG19", func(t *testing.T) {
		beta1, _ := ParsePGVersion("19beta1")
		rc1, _ := ParsePGVersion("19rc1")

		res := CheckMinorVersion(beta1, rc1, StrictMinorMatch, "", "2.41", "")
		assert.False(t, res.Compatible)
		assert.Equal(t, "block", res.Action)
		require.Len(t, res.Diagnostics, 1)
		assert.Equal(t, "prerelease_mismatch", res.Diagnostics[0].Code)
		assert.Equal(t, "postgresai/extended-postgres:19beta1-glibc241", res.RecommendedImage)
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
	}

	// Normalization of debian package strings, suffixes, and codenames.
	e, ok := LookupGlibc("2.36-9+deb12u8")
	require.True(t, ok)
	assert.Equal(t, "bookworm", e.DistroCodename)

	e2, ok := LookupGlibc("trixie")
	require.True(t, ok)
	assert.Equal(t, "2.41", e2.GlibcVersion)

	pg176, _ := ParsePGVersion("17.6")

	t.Run("glibc mismatch flags critical B-tree index corruption risk", func(t *testing.T) {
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
		assert.Equal(t, "postgresai/extended-postgres:17.6-glibc236", res.RecommendedImage)
	})

	t.Run("matching glibc passes cleanly", func(t *testing.T) {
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
	})

	t.Run("C locale is immune to glibc drift", func(t *testing.T) {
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
	})

	t.Run("ICU collation mismatch detected", func(t *testing.T) {
		res := CheckCollationParity(CollationCheckInput{
			SourceProvider:       "icu",
			SourceDatCollVersion: "153.120",
			TargetDatCollVersion: "153.128",
			SourceVersion:        pg176,
		})
		assert.False(t, res.Match)
		assert.True(t, res.IndexCorruptionRisk)
		assert.Equal(t, "high", res.RiskLevel)
	})
}

func TestParityProbeEnrichment(t *testing.T) {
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
	assert.Equal(t, "postgresai/extended-postgres:19beta1-glibc241", result.RecommendedImage)
	assert.Len(t, result.PIIHints, 4)

	require.NotNil(t, result.PG19ExtensionReport)
	assert.False(t, result.PG19ExtensionReport.ReadyForPG19)
	assert.Len(t, result.PG19ExtensionReport.CatchingUp, 1)

	require.NotNil(t, result.CollationCheck)
	assert.False(t, result.CollationCheck.Match)
	assert.True(t, result.CollationCheck.IndexCorruptionRisk)

	// Warnings should cover collation mismatch, prerelease, catching-up extension, and PII.
	assert.GreaterOrEqual(t, len(result.ParityWarnings), 4)

	// Managed cloud provider (RDS) defaults to logical mode even when large.
	rdsResult := EnrichProbe(SourceProbeInput{
		PGVersion:         "17.6",
		GlibcVersion:      "2.36",
		DatabaseSizeBytes: 200 * giB,
		Provider:          "rds",
	})
	assert.Equal(t, "logical", rdsResult.RecommendedMode)
	assert.Equal(t, "registry.gitlab.com/postgres-ai/se-images/rds:17.6-glibc236", rdsResult.RecommendedImage)
}
