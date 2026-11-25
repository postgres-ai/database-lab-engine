package logical

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseVersionNum(t *testing.T) {
	testCases := []struct {
		name     string
		text     string
		expected int
	}{
		{name: "pg_dump of a debian package", text: "pg_dump (PostgreSQL) 17.7 (Debian 17.7-3.pgdg12+1)", expected: 170007},
		{name: "pg_restore without a package suffix", text: "pg_restore (PostgreSQL) 18.4\r\n", expected: 180004},
		{name: "archive header", text: ";     Dumped from database version: 17.12", expected: 170012},
		{name: "archive header with a package suffix", text: ";     Dumped from database version: 16.9 (Debian 16.9-1.pgdg120+1)", expected: 160009},
		{name: "three-part version", text: "pg_dump (PostgreSQL) 9.6.24", expected: 90624},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			versionNum, err := parseVersionNum(tc.text)
			require.NoError(t, err)
			assert.Equal(t, tc.expected, versionNum)
		})
	}

	t.Run("text without a release version", func(t *testing.T) {
		for _, text := range []string{"", "pg_dump (PostgreSQL) 19devel", "bash: pg_dump: command not found"} {
			_, err := parseVersionNum(text)
			assert.Error(t, err, text)
		}
	})
}

func TestFormatVersionNum(t *testing.T) {
	assert.Equal(t, "17.12", formatVersionNum(170012))
	assert.Equal(t, "10.0", formatVersionNum(100000))
	assert.Equal(t, "9.6.24", formatVersionNum(90624))
}

func TestMinorVersionHint(t *testing.T) {
	const image = "postgresai/extended-postgres:17"

	testCases := []struct {
		name         string
		dataVersion  int
		imageVersion int
		hinted       bool
	}{
		{name: "data from a newer minor release", dataVersion: 170012, imageVersion: 170005, hinted: true},
		{name: "data from a newer three-part minor release", dataVersion: 90624, imageVersion: 90620, hinted: true},
		{name: "same release", dataVersion: 170012, imageVersion: 170012, hinted: false},
		{name: "image is ahead", dataVersion: 170005, imageVersion: 170012, hinted: false},
		{name: "image of a newer major version", dataVersion: 160009, imageVersion: 170005, hinted: false},
		{name: "data from a newer major version", dataVersion: 180001, imageVersion: 170012, hinted: false},
		{name: "three-part releases of different major versions", dataVersion: 90624, imageVersion: 90510, hinted: false},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.hinted, minorVersionHint(tc.dataVersion, tc.imageVersion, image) != "")
		})
	}

	t.Run("hint names both versions and the image", func(t *testing.T) {
		hint := minorVersionHint(170012, 170005, image)

		assert.Contains(t, hint, "PostgreSQL 17.12")
		assert.Contains(t, hint, "PostgreSQL 17.5")
		assert.Contains(t, hint, image)
		assert.Contains(t, hint, "docker pull "+image)
		assert.Contains(t, hint, "PostgreSQL 17.12 or a later minor release of the same major version")
	})
}

func TestWithHint(t *testing.T) {
	baseErr := errors.New("restore failed")

	assert.Equal(t, baseErr, withHint(baseErr, ""))

	hinted := withHint(baseErr, "use a newer image")
	assert.ErrorIs(t, hinted, baseErr)
	assert.EqualError(t, hinted, "hint: use a newer image. restore failed")
}

func TestBuildDumpSourceVersionCommand(t *testing.T) {
	assert.Equal(t,
		[]string{"bash", "-c", `pg_restore -l '/var/lib/dblab/dump/it'\''s' | grep -m 1 'Dumped from database version'`},
		buildDumpSourceVersionCommand("/var/lib/dblab/dump/it's"))
}
