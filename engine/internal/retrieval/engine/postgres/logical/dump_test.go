/*
2026 © Postgres.ai
*/

package logical

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/config/global"
)

const testDumpLocation = "/var/lib/dblab/dblab_pool/dump"

func TestDumpDirectory(t *testing.T) {
	d := &DumpJob{DumpOptions: DumpOptions{DumpLocation: testDumpLocation}}

	testCases := []struct{ name, dbName, want string }{
		{name: "plain name", dbName: "shop", want: testDumpLocation + "/shop"},
		{name: "dots and spaces inside the name", dbName: "a..b c", want: testDumpLocation + "/a..b c"},
		{name: "name that starts with two dots", dbName: "..shop", want: testDumpLocation + "/..shop"},
		{name: "empty name", dbName: ""},
		{name: "current directory", dbName: "."},
		{name: "parent directory", dbName: ".."},
		{name: "slash inside the name", dbName: "a/b"},
		{name: "parent path", dbName: "../data"},
		{name: "absolute path", dbName: "/etc"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			dumpDir, err := d.dumpDirectory(tc.dbName)

			if tc.want == "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "cannot be a directory name in the dump location")
				assert.Empty(t, dumpDir)

				return
			}

			require.NoError(t, err)
			assert.Equal(t, tc.want, dumpDir)
		})
	}
}

func TestCleanupDumpLocation_RefusesNameOutsideDumpLocation(t *testing.T) {
	d := &DumpJob{DumpOptions: DumpOptions{DumpLocation: testDumpLocation}}

	err := d.cleanupDumpLocation(context.Background(), "dump-container", map[string]DumpDefinition{"shop": {}, "..": {}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), `database name ".."`)
}

func TestCleanupDumpLocation_ImmediateRestoreAcceptsAnyName(t *testing.T) {
	d := &DumpJob{DumpOptions: DumpOptions{DumpLocation: testDumpLocation}}
	d.DumpOptions.Restore.Enabled = true

	err := d.cleanupDumpLocation(context.Background(), "dump-container", map[string]DumpDefinition{"..": {}, "a/b": {}})
	assert.NoError(t, err, "immediate restore writes no dump directory")
}

func TestBuildLogicalDumpCommand_DatabaseNameAsDirectory(t *testing.T) {
	d := &DumpJob{
		config:    dumpJobConfig{db: Connection{Host: "localhost", Port: 5432, Username: "john"}},
		globalCfg: &global.Config{Database: global.Database{Username: "postgres"}},
	}

	d.DumpOptions = DumpOptions{DumpLocation: testDumpLocation}

	_, err := d.buildLogicalDumpCommand("..", DumpDefinition{})
	require.Error(t, err)

	d.DumpOptions.Restore.Enabled = true

	cmd, err := d.buildLogicalDumpCommand("a/b", DumpDefinition{})
	require.NoError(t, err, "immediate restore writes no dump directory")
	assert.Equal(t, "sh", cmd[0])
}
