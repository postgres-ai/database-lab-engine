/*
2026 © Postgres.ai
*/

package pull

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/runners"
)

const (
	pgVersionFileName     = "PG_VERSION"
	zpoolFeaturePrefix    = "feature@"
	zpoolFeatureActive    = "active"
	zpoolFeatureEnabled   = "enabled"
	minZPoolPropFields    = 2
	minGlibcDigits        = 2
	minImagePGVersionSubs = 2
	minImageMinorSubs     = 3
	minGlibcRegexSubs     = 2
	pgVersionParts        = 2
)

var (
	imagePGTagRegexp    = regexp.MustCompile(`:(\d+)(?:\.(\d+))?(?:[-_]|$)`)
	imageGlibcTagRegexp = regexp.MustCompile(`glibc(\d{2,4})(?:[^0-9]|$)`)
	lddVersionRegexp    = regexp.MustCompile(`(\d+\.\d+)\s*$`)
)

// DetectPGVersionFromDir reads PG_VERSION from a Postgres data directory and returns (major, minor).
func DetectPGVersionFromDir(dataDir string) (int, int) {
	if strings.TrimSpace(dataDir) == "" {
		return 0, 0
	}

	raw, err := os.ReadFile(filepath.Join(dataDir, pgVersionFileName))
	if err != nil {
		return 0, 0
	}

	return parsePGVersionString(strings.TrimSpace(string(raw)))
}

// ParsePGAndGlibcFromImage extracts Postgres major/minor versions and glibc version from a Docker image tag.
// Examples: "postgresai/extended-postgres:18-0.8.0-glibc239" -> (18, 0, "2.39"),
// "postgres:17.2" -> (17, 2, "").
func ParsePGAndGlibcFromImage(dockerImage string) (int, int, string) {
	dockerImage = strings.TrimSpace(dockerImage)
	if dockerImage == "" {
		return 0, 0, ""
	}

	var (
		major int
		minor int
		glibc string
	)

	// Extract the tag portion after the final colon (ignoring registry port colons before '/').
	lastColon := strings.LastIndex(dockerImage, ":")
	lastSlash := strings.LastIndex(dockerImage, "/")

	if lastColon > lastSlash {
		tagPart := dockerImage[lastColon:]

		if matches := imagePGTagRegexp.FindStringSubmatch(tagPart); len(matches) >= minImagePGVersionSubs {
			major, _ = strconv.Atoi(matches[1])

			if len(matches) >= minImageMinorSubs && matches[2] != "" {
				minor, _ = strconv.Atoi(matches[2])
			}
		}

		if matches := imageGlibcTagRegexp.FindStringSubmatch(tagPart); len(matches) >= minGlibcRegexSubs {
			glibc = formatGlibcDigits(matches[1])
		}
	}

	return major, minor, glibc
}

// DetectZFSFeatures queries zpool feature flags for the root pool of dataset.
// When activeOnly is true, only active features (required by source snapshots) are returned;
// when false, both active and enabled features (supported by the local target pool) are returned.
func DetectZFSFeatures(
	ctx context.Context,
	runner runners.StreamRunner,
	dataset string,
	activeOnly bool,
) ([]string, error) {
	if runner == nil {
		return nil, nil
	}

	rootPool, _, _ := strings.Cut(strings.TrimSpace(dataset), "/")
	if !IsValidDatasetName(rootPool) {
		return nil, nil
	}

	var stdout bytes.Buffer

	_, err := runner.RunStream(ctx, "zpool", []string{"get", "-H", "-o", "property,value", "all", rootPool}, runners.StreamOptions{
		Stdout: &stdout,
	})
	if err != nil {
		return nil, err
	}

	return ParseZFSFeatures(stdout.String(), activeOnly), nil
}

// ParseZFSFeatures parses `zpool get -H -o property,value all <pool>` output.
func ParseZFSFeatures(raw string, activeOnly bool) []string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}

	lines := strings.Split(trimmed, "\n")
	features := make([]string, 0, len(lines))

	for _, line := range lines {
		fields := strings.Split(strings.TrimSpace(line), "\t")
		if len(fields) < minZPoolPropFields {
			continue
		}

		prop := strings.TrimSpace(fields[0])
		val := strings.ToLower(strings.TrimSpace(fields[1]))

		if !strings.HasPrefix(prop, zpoolFeaturePrefix) {
			continue
		}

		if activeOnly && val != zpoolFeatureActive {
			continue
		}

		if !activeOnly && val != zpoolFeatureActive && val != zpoolFeatureEnabled {
			continue
		}

		if norm := normalizeFeature(prop); norm != "" {
			features = append(features, norm)
		}
	}

	slices.Sort(features)

	return features
}

// DetectGlibcVersion probes glibc version via `ldd --version` on Linux hosts.
func DetectGlibcVersion(ctx context.Context, runner runners.StreamRunner) string {
	if runtime.GOOS != "linux" || runner == nil {
		return ""
	}

	var stdout bytes.Buffer

	if _, err := runner.RunStream(ctx, "ldd", []string{"--version"}, runners.StreamOptions{
		Stdout: &stdout,
	}); err != nil {
		return ""
	}

	return ParseLddGlibcVersion(stdout.String())
}

// ParseLddGlibcVersion extracts the glibc version (e.g. "2.39") from `ldd --version` output.
func ParseLddGlibcVersion(raw string) string {
	firstLine, _, _ := strings.Cut(strings.TrimSpace(raw), "\n")
	firstLine = strings.TrimSpace(firstLine)

	if firstLine == "" {
		return ""
	}

	matches := lddVersionRegexp.FindStringSubmatch(firstLine)
	if len(matches) < minGlibcRegexSubs {
		return ""
	}

	return matches[1]
}

// DetectBRTSubclones checks whether snapshotName has uncollapsed PG18 BRT subclones
// using snapshot ZFS properties and live `zfs get clones` inspection.
func DetectBRTSubclones(
	ctx context.Context,
	runner runners.StreamRunner,
	snapshotName string,
	props map[string]string,
) bool {
	if strings.EqualFold(strings.TrimSpace(props[hasBRTSubclonesPropKey]), "true") {
		return true
	}

	if runner == nil || !IsValidSnapshotName(snapshotName) {
		return false
	}

	out, err := runZFSOutput(ctx, runner, "get", "-H", "-o", "value", "clones", snapshotName)
	if err != nil {
		return false
	}

	return HasBRTCloneNames(out)
}

// HasBRTCloneNames reports whether a comma-separated ZFS clones property lists any BRT subclone dataset.
func HasBRTCloneNames(clonesOutput string) bool {
	clonesOutput = strings.TrimSpace(clonesOutput)
	if clonesOutput == "" || clonesOutput == zfsEmptyProperty {
		return false
	}

	for _, cloneName := range strings.Split(clonesOutput, ",") {
		lower := strings.ToLower(strings.TrimSpace(cloneName))
		if lower == "" {
			continue
		}

		for _, seg := range strings.Split(lower, "/") {
			if seg == "brt" || strings.HasPrefix(seg, "brt_") || strings.HasPrefix(seg, "brt-") ||
				strings.Contains(seg, "_brt_") || strings.Contains(seg, "-brt-") || strings.HasSuffix(seg, "_brt") {
				return true
			}
		}
	}

	return false
}

func parsePGVersionString(s string) (int, int) {
	if s == "" {
		return 0, 0
	}

	parts := strings.SplitN(s, ".", pgVersionParts)

	major, err := strconv.Atoi(strings.TrimSpace(parts[0]))
	if err != nil || major <= 0 {
		return 0, 0
	}

	var minor int
	if len(parts) == pgVersionParts {
		minor, _ = strconv.Atoi(strings.TrimSpace(parts[1]))
	}

	return major, minor
}

func formatGlibcDigits(digits string) string {
	if len(digits) < minGlibcDigits {
		return ""
	}

	return digits[:1] + "." + digits[1:]
}
