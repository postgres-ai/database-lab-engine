/*
2026 © Postgres.ai
*/

package logical

import (
	"context"
	"fmt"
	"regexp"
	"strconv"

	"github.com/moby/moby/client"

	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/engine/postgres/tools"
)

const (
	// versionNumQuery returns the server version in the server_version_num form.
	versionNumQuery = "select current_setting('server_version_num')::int"

	// twoPartVersionNum is the lowest server_version_num of the two-part version numbering (PostgreSQL 10).
	twoPartVersionNum = 100000

	// versionNumMajorStep is the weight of the first version part in server_version_num.
	versionNumMajorStep = 10000

	// versionNumMinorStep is the weight of the second part of a three-part version in server_version_num.
	versionNumMinorStep = 100

	// firstTwoPartMajor is the first major version that uses the two-part version numbering.
	firstTwoPartMajor = 10

	// dumpSourceVersionLabel marks the archive header line that holds the version of the dumped server.
	dumpSourceVersionLabel = "Dumped from database version"
)

var versionPattern = regexp.MustCompile(`(\d+)\.(\d+)(?:\.(\d+))?`)

// parseVersionNum converts the first version found in the text to the server_version_num form,
// for example "pg_dump (PostgreSQL) 17.7 (Debian 17.7-3.pgdg12+1)" to 170007.
func parseVersionNum(text string) (int, error) {
	match := versionPattern.FindStringSubmatch(text)
	if match == nil {
		return 0, fmt.Errorf("no version found in %q", text)
	}

	parts := make([]int, 0, len(match)-1)

	for _, part := range match[1:] {
		if part == "" {
			parts = append(parts, 0)
			continue
		}

		number, err := strconv.Atoi(part)
		if err != nil {
			return 0, fmt.Errorf("invalid version in %q: %w", text, err)
		}

		parts = append(parts, number)
	}

	if parts[0] >= firstTwoPartMajor {
		return parts[0]*versionNumMajorStep + parts[1], nil
	}

	return parts[0]*versionNumMajorStep + parts[1]*versionNumMinorStep + parts[2], nil
}

// majorVersionNum drops the minor release from a server_version_num value.
func majorVersionNum(versionNum int) int {
	if versionNum >= twoPartVersionNum {
		return versionNum / versionNumMajorStep
	}

	return versionNum / versionNumMinorStep
}

// formatVersionNum renders a server_version_num value in the dotted form.
func formatVersionNum(versionNum int) string {
	if versionNum >= twoPartVersionNum {
		return fmt.Sprintf("%d.%d", versionNum/versionNumMajorStep, versionNum%versionNumMajorStep)
	}

	return fmt.Sprintf("%d.%d.%d", versionNum/versionNumMajorStep,
		versionNum/versionNumMinorStep%versionNumMinorStep, versionNum%versionNumMinorStep)
}

// minorVersionHint returns advice when the data comes from a newer minor release than the one the image provides.
// A newer minor release may write catalog entries that the tools of an older one dump as is and its server rejects.
// The engine never pulls an image that exists locally, so the image may also be a stale copy of an updated tag.
// It returns an empty string when the image is not behind or the major versions differ.
func minorVersionHint(dataVersionNum, imageVersionNum int, image string) string {
	if dataVersionNum <= imageVersionNum || majorVersionNum(dataVersionNum) != majorVersionNum(imageVersionNum) {
		return ""
	}

	return fmt.Sprintf("the data comes from PostgreSQL %s, while the image %q provides PostgreSQL %s; "+
		"a dump of a newer minor release may not be restorable by an older one. "+
		"Pull the image again if its tag has been updated (docker pull %s), "+
		"or switch to an image with PostgreSQL %s or a later minor release of the same major version",
		formatVersionNum(dataVersionNum), image, formatVersionNum(imageVersionNum), image, formatVersionNum(dataVersionNum))
}

// withHint puts a hint in front of the error message when there is one. The message of a failed dump or restore
// ends with the tool output, which can run to thousands of characters, so a hint after it is easy to miss.
func withHint(err error, hint string) error {
	if hint == "" {
		return err
	}

	return fmt.Errorf("hint: %s. %w", hint, err)
}

// toolVersionNum returns the version of a PostgreSQL client tool installed in the container.
func toolVersionNum(ctx context.Context, dockerClient *client.Client, contID, tool string) (int, error) {
	output, err := tools.ExecCommandWithOutput(ctx, dockerClient, contID, client.ExecCreateOptions{Cmd: []string{tool, "--version"}})
	if err != nil {
		return 0, fmt.Errorf("failed to get the version of %s: %w", tool, err)
	}

	return parseVersionNum(output)
}

// buildDumpSourceVersionCommand prints the archive header line that holds the version of the dumped server.
func buildDumpSourceVersionCommand(dumpLocation string) []string {
	return []string{"bash", "-c", "pg_restore -l " + shellQuote(dumpLocation) + " | grep -m 1 " + shellQuote(dumpSourceVersionLabel)}
}
