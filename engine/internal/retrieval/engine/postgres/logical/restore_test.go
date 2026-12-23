/*
2020 © Postgres.ai
*/

package logical

import (
	"archive/tar"
	"context"
	"io"
	"os"
	"path"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/pool"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/resources"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/thinclones/zfs"
	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/dbmarker"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/config/global"
)

func TestDumpJobValidate(t *testing.T) {
	testCases := []struct {
		name    string
		job     *DumpJob
		wantErr bool
	}{
		{
			name:    "restore disabled with parallel jobs",
			job:     &DumpJob{DumpOptions: DumpOptions{Restore: ImmediateRestore{Enabled: false}, ParallelJobs: 4}},
			wantErr: false,
		},
		{
			name:    "restore enabled with single job",
			job:     &DumpJob{DumpOptions: DumpOptions{Restore: ImmediateRestore{Enabled: true}, ParallelJobs: 1}},
			wantErr: false,
		},
		{
			name:    "restore enabled with parallel jobs",
			job:     &DumpJob{DumpOptions: DumpOptions{Restore: ImmediateRestore{Enabled: true}, ParallelJobs: 4}},
			wantErr: true,
		},
		{
			name:    "restore disabled with zero jobs",
			job:     &DumpJob{DumpOptions: DumpOptions{Restore: ImmediateRestore{Enabled: false}, ParallelJobs: 0}},
			wantErr: false,
		},
		{
			name:    "restore enabled with zero jobs",
			job:     &DumpJob{DumpOptions: DumpOptions{Restore: ImmediateRestore{Enabled: true}, ParallelJobs: 0}},
			wantErr: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.job.validate()
			if tc.wantErr {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), "parallel backup not supported")
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestDumpJobSetDefaults(t *testing.T) {
	testCases := []struct {
		name             string
		opts             DumpOptions
		expectedPort     int
		expectedUsername string
		expectedJobs     int
	}{
		{
			name:             "all zeros use defaults",
			opts:             DumpOptions{},
			expectedPort:     5432,
			expectedUsername: "postgres",
			expectedJobs:     1,
		},
		{
			name:             "custom values preserved",
			opts:             DumpOptions{Source: Source{Connection: Connection{Port: 9999, Username: "admin"}}, ParallelJobs: 8},
			expectedPort:     9999,
			expectedUsername: "admin",
			expectedJobs:     8,
		},
		{
			name:             "partial defaults applied",
			opts:             DumpOptions{Source: Source{Connection: Connection{Port: 3333}}, ParallelJobs: 0},
			expectedPort:     3333,
			expectedUsername: "postgres",
			expectedJobs:     1,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			job := &DumpJob{DumpOptions: tc.opts}
			job.setDefaults()

			assert.Equal(t, tc.expectedPort, job.DumpOptions.Source.Connection.Port)
			assert.Equal(t, tc.expectedUsername, job.DumpOptions.Source.Connection.Username)
			assert.Equal(t, tc.expectedJobs, job.DumpOptions.ParallelJobs)
			assert.Equal(t, job.DumpOptions.Source.Connection, job.config.db)
		})
	}
}

func TestDumpJobContainerName(t *testing.T) {
	job := &DumpJob{engineProps: &global.EngineProps{InstanceID: "abc123"}}
	assert.Equal(t, "dblab_ld_abc123", job.dumpContainerName())

	job.engineProps.InstanceID = ""
	assert.Equal(t, "dblab_ld_", job.dumpContainerName())
}

func TestDumpJobGetContainerNetworkMode(t *testing.T) {
	testCases := []struct {
		name       string
		sourceType string
		expected   string
	}{
		{name: "local source uses host mode", sourceType: "local", expected: "host"},
		{name: "remote source uses default mode", sourceType: "remote", expected: "default"},
		{name: "rds source uses default mode", sourceType: "rdsIam", expected: "default"},
		{name: "empty source uses default mode", sourceType: "", expected: "default"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			job := &DumpJob{DumpOptions: DumpOptions{Source: Source{Type: tc.sourceType}}}
			assert.Equal(t, tc.expected, string(job.getContainerNetworkMode()))
		})
	}
}

func TestRestoreJobSetDefaults(t *testing.T) {
	t.Run("zero parallel jobs defaults to 1", func(t *testing.T) {
		job := &RestoreJob{RestoreOptions: RestoreOptions{ParallelJobs: 0}}
		job.setDefaults()
		assert.Equal(t, 1, job.ParallelJobs)
	})

	t.Run("nonzero parallel jobs preserved", func(t *testing.T) {
		job := &RestoreJob{RestoreOptions: RestoreOptions{ParallelJobs: 8}}
		job.setDefaults()
		assert.Equal(t, 8, job.ParallelJobs)
	})
}

func TestRestoreJobContainerName(t *testing.T) {
	job := &RestoreJob{engineProps: &global.EngineProps{InstanceID: "xyz789"}}
	assert.Equal(t, "dblab_lr_xyz789", job.restoreContainerName())

	job.engineProps.InstanceID = ""
	assert.Equal(t, "dblab_lr_", job.restoreContainerName())
}

func TestDumpJobGetEnvironmentVariables(t *testing.T) {
	testCases := []struct {
		name           string
		opts           DumpOptions
		dataDir        string
		password       string
		expectContains []string
		expectNoPGPORT bool
	}{
		{
			name:     "restore disabled uses tmp pgdata",
			opts:     DumpOptions{Restore: ImmediateRestore{Enabled: false}},
			dataDir:  "/data/pgdata",
			password: "secret",
			expectContains: []string{
				"POSTGRES_PASSWORD=secret",
				"PGDATA=/tmp/dblab_dump",
			},
		},
		{
			name:     "restore enabled uses pool data dir",
			opts:     DumpOptions{Restore: ImmediateRestore{Enabled: true}},
			dataDir:  "/data/pgdata",
			password: "pw123",
			expectContains: []string{
				"POSTGRES_PASSWORD=pw123",
				"PGDATA=/data/pgdata",
			},
		},
		{
			name: "local source with default port adds reserve port",
			opts: DumpOptions{
				Source:  Source{Type: "local", Connection: Connection{Port: 5432}},
				Restore: ImmediateRestore{Enabled: false},
			},
			dataDir:  "/data",
			password: "pw",
			expectContains: []string{
				"PGPORT=9999",
			},
		},
		{
			name: "local source with non-default port skips reserve port",
			opts: DumpOptions{
				Source:  Source{Type: "local", Connection: Connection{Port: 6543}},
				Restore: ImmediateRestore{Enabled: false},
			},
			dataDir:        "/data",
			password:       "pw",
			expectNoPGPORT: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			pool := &resources.Pool{DataSubDir: tc.dataDir}
			job := &DumpJob{DumpOptions: tc.opts, fsPool: pool}
			envs := job.getEnvironmentVariables(tc.password)

			for _, expected := range tc.expectContains {
				assert.Contains(t, envs, expected)
			}

			if tc.expectNoPGPORT {
				for _, env := range envs {
					assert.NotContains(t, env, "PGPORT=")
				}
			}
		})
	}
}

func TestDumpJobSetupDumper(t *testing.T) {
	testCases := []struct {
		name       string
		sourceType string
		wantErr    bool
		dumperType string
	}{
		{name: "empty source type", sourceType: "", wantErr: false, dumperType: "defaultDumper"},
		{name: "local source type", sourceType: "local", wantErr: false, dumperType: "defaultDumper"},
		{name: "remote source type", sourceType: "remote", wantErr: false, dumperType: "defaultDumper"},
		{name: "rds without config", sourceType: "rdsIam", wantErr: true},
		{name: "unknown source type", sourceType: "unknown", wantErr: true},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			job := &DumpJob{DumpOptions: DumpOptions{Source: Source{Type: tc.sourceType}}}
			err := job.setupDumper()
			if tc.wantErr {
				assert.Error(t, err)
				return
			}

			assert.NoError(t, err)
			require.NotNil(t, job.dumper)

			switch tc.dumperType {
			case "defaultDumper":
				assert.IsType(t, &defaultDumper{}, job.dumper)
			case "rdsDumper":
				assert.IsType(t, &rdsDumper{}, job.dumper)
			}
		})
	}
}

func TestRestoreCommandBuilding(t *testing.T) {
	logicalJob := &RestoreJob{
		globalCfg: &global.Config{
			Database: global.Database{
				Username: "john",
				DBName:   "testdb",
			},
		},
	}

	testCases := []struct {
		copyOptions       RestoreOptions
		command           []string
		isDumpLocationDir bool
	}{
		{
			copyOptions: RestoreOptions{
				ParallelJobs: 1,
				Databases: map[string]DumpDefinition{
					"testDB": {
						Format: customFormat,
					},
				},
				DumpLocation:  "/tmp/db.dump",
				CustomOptions: []string{"--no-privileges", "--no-owner", "--exit-on-error"},
			},
			command: []string{"pg_restore", "--username", "john", "--dbname", "postgres", "--create", "--jobs", "1", "/tmp/db.dump", "--no-privileges", "--no-owner", "--exit-on-error"},
		},
		{
			copyOptions: RestoreOptions{
				ParallelJobs: 4,
			},
			command: []string{"pg_restore", "--username", "john", "--dbname", "postgres", "--create", "--jobs", "4"},
		},
		{
			copyOptions: RestoreOptions{
				ParallelJobs:  2,
				Databases:     map[string]DumpDefinition{"testDB": {}},
				DumpLocation:  "/tmp/db.dump",
				CustomOptions: []string{"--no-privileges", "--no-owner", "--exit-on-error"},
			},
			command: []string{"pg_restore", "--username", "john", "--dbname", "postgres", "--create", "--jobs", "2", "/tmp/db.dump/testDB", "--no-privileges", "--no-owner", "--exit-on-error"},
		},
		{
			copyOptions: RestoreOptions{
				ParallelJobs:  2,
				Databases:     map[string]DumpDefinition{"postgres": {}},
				DumpLocation:  "/tmp/db.dump",
				CustomOptions: []string{"--exit-on-error"},
			},
			command: []string{"pg_restore", "--username", "john", "--dbname", "postgres", "--jobs", "2", "/tmp/db.dump/postgres", "--exit-on-error"},
		},
		{
			copyOptions: RestoreOptions{
				ParallelJobs: 2,
				Databases:    map[string]DumpDefinition{"postgres.dump": {Format: customFormat, dbName: "postgres"}},
				DumpLocation: "/tmp/db.dump",
			},
			isDumpLocationDir: true,
			command:           []string{"pg_restore", "--username", "john", "--dbname", "postgres", "--jobs", "2", "/tmp/db.dump/postgres.dump"},
		},
		{
			copyOptions: RestoreOptions{
				ParallelJobs: 1,
				Databases: map[string]DumpDefinition{
					"testDB": {
						Tables: []string{"test", "users"},
						Format: directoryFormat,
					},
				},
				DumpLocation:  "/tmp/db.dump",
				CustomOptions: []string{"--no-privileges", "--no-owner", "--exit-on-error"},
			},
			command: []string{"pg_restore", "--username", "john", "--dbname", "postgres", "--create", "--jobs", "1", "--table", "test", "--table", "users", "/tmp/db.dump/testDB", "--no-privileges", "--no-owner", "--exit-on-error"},
		},
		{
			copyOptions: RestoreOptions{
				Databases: map[string]DumpDefinition{
					"testDB.dump": {
						Format: plainFormat,
						dbName: "testDB",
					},
				},
				DumpLocation: "/tmp/db.dump",
			},
			isDumpLocationDir: true,
			command:           []string{"sh", "-c", "cat '/tmp/db.dump/testDB.dump' | psql --username john --dbname postgres"},
		},
		{
			copyOptions: RestoreOptions{
				Databases: map[string]DumpDefinition{
					"testDB.dump": {
						Format: plainFormat,
					},
				},
				DumpLocation: "/tmp/db.dump",
			},
			isDumpLocationDir: true,
			command:           []string{"sh", "-c", "cat '/tmp/db.dump/testDB.dump' | psql --username john --dbname testDB"},
		},
		{
			copyOptions: RestoreOptions{
				Databases: map[string]DumpDefinition{
					"testDB.dump": {
						Format: plainFormat,
					},
				},
				DumpLocation: "/tmp/db.dump",
			},
			isDumpLocationDir: false,
			command:           []string{"sh", "-c", "cat '/tmp/db.dump' | psql --username john --dbname testDB"},
		},
		{
			copyOptions: RestoreOptions{
				Databases:    map[string]DumpDefinition{"my app.sql.gz": {Format: plainFormat, Compression: gzipCompression}},
				DumpLocation: "/tmp/db.dump",
			},
			isDumpLocationDir: true,
			command:           []string{"sh", "-c", "gunzip -c '/tmp/db.dump/my app.sql.gz' | psql --username john --dbname my_app_sql"},
		},
	}

	for _, tc := range testCases {
		logicalJob.RestoreOptions = tc.copyOptions
		logicalJob.isDumpLocationDir = tc.isDumpLocationDir
		for dbName, definition := range tc.copyOptions.Databases {
			restoreCommand := logicalJob.buildLogicalRestoreCommand(dbName, definition, restorePass{})
			assert.Equal(t, restoreCommand, tc.command)
		}
	}
}

func TestDumpCommandBuilding(t *testing.T) {
	logicalJob := &DumpJob{
		config: dumpJobConfig{
			db: Connection{
				Host:     "localhost",
				Port:     5432,
				DBName:   "postgres",
				Username: "john",
				Password: "secret",
			},
		},
		globalCfg: &global.Config{
			Database: global.Database{
				Username: "postgres",
			},
		},
	}

	testCases := []struct {
		copyOptions DumpOptions
		command     []string
	}{
		{
			copyOptions: DumpOptions{
				ParallelJobs: 1,
				DumpLocation: "/tmp/db.dump",
				Databases: map[string]DumpDefinition{
					"testDB": {
						Tables: []string{"test", "users"},
						ExcludeTables: []string{
							"test2",
							"users2",
						},
					},
				},
				CustomOptions: []string{"--exclude-scheme=test-scheme"},
			},
			command: []string{"pg_dump", "--create", "-d", "host='localhost' port='5432' user='john' dbname='testDB'", "--jobs", "1", "--table", "test", "--table", "users", "--exclude-table", "test2", "--exclude-table", "users2", "--exclude-scheme=test-scheme", "--format", "directory", "--file", "/tmp/db.dump/testDB"},
		},
		{
			copyOptions: DumpOptions{

				ParallelJobs: 1,
				DumpLocation: "/tmp/db.dump",
				Databases: map[string]DumpDefinition{
					"testDB": {
						Tables: []string{"test", "users"},
						ExcludeTables: []string{
							"test2",
							"users2",
						},
					},
				},
				Restore: ImmediateRestore{
					Enabled:       true,
					CustomOptions: []string{"--no-privileges", "--no-owner", "--exit-on-error"},
				},
				CustomOptions: []string{"--exclude-scheme=test-scheme"},
			},
			command: []string{"sh", "-c", "pg_dump --create -d " + shellQuote("host='localhost' port='5432' user='john' dbname='testDB'") + " --jobs 1 --table 'test' --table 'users' --exclude-table 'test2' --exclude-table 'users2' --exclude-scheme=test-scheme --format custom | pg_restore --username 'postgres' --dbname postgres --create --no-privileges --no-owner --exit-on-error"},
		},
		{
			copyOptions: DumpOptions{
				DumpLocation: "/tmp/db.dump",
				Databases:    map[string]DumpDefinition{"x; touch /tmp/pwned": {Tables: []string{`public."My Table"`}}},
				Restore:      ImmediateRestore{Enabled: true},
			},
			command: []string{"sh", "-c", "pg_dump --create -d " + shellQuote("host='localhost' port='5432' user='john' dbname='x; touch /tmp/pwned'") + ` --table 'public."My Table"' --format custom | pg_restore --username 'postgres' --dbname postgres --create`},
		},
		{
			copyOptions: DumpOptions{
				DumpLocation: "/tmp/db.dump",
				Databases:    map[string]DumpDefinition{"x; touch pwned": {Tables: []string{`public."My Table"`}}},
			},
			command: []string{"pg_dump", "--create", "-d", "host='localhost' port='5432' user='john' dbname='x; touch pwned'", "--table", `public."My Table"`, "--format", "directory", "--file", "/tmp/db.dump/x; touch pwned"},
		},
		{
			copyOptions: DumpOptions{
				ParallelJobs: 1,
				DumpLocation: "/tmp/db.dump",
				Source:       Source{ConnectionString: "postgres://john@localhost:5432/postgres?sslmode=require&connect_timeout=5"},
				Databases:    map[string]DumpDefinition{"shop": {}},
			},
			command: []string{"pg_dump", "--create", "-d", "postgres://john@localhost:5432/shop?sslmode=require&connect_timeout=5", "--jobs", "1", "--format", "directory", "--file", "/tmp/db.dump/shop"},
		},
		{
			copyOptions: DumpOptions{
				ParallelJobs: 1,
				DumpLocation: "/tmp/db.dump",
				Source:       Source{ConnectionString: "postgres://john@localhost:5432/postgres?sslmode=require"},
				Databases:    map[string]DumpDefinition{"shop": {}},
				Restore:      ImmediateRestore{Enabled: true, CustomOptions: []string{"--no-owner"}},
			},
			command: []string{"sh", "-c", "pg_dump --create -d 'postgres://john@localhost:5432/shop?sslmode=require' --jobs 1 --format custom | pg_restore --username 'postgres' --dbname postgres --create --no-owner"},
		},
		{
			copyOptions: DumpOptions{
				ParallelJobs: 1,
				DumpLocation: "/tmp/db.dump",
				Source:       Source{ConnectionString: "host=localhost port=5432 dbname=postgres sslmode=require connect_timeout=5"},
				Databases:    map[string]DumpDefinition{"shop": {}},
				Restore:      ImmediateRestore{Enabled: true, CustomOptions: []string{"--no-owner"}},
			},
			command: []string{"sh", "-c", `pg_dump --create -d 'host=localhost port=5432 dbname=postgres sslmode=require connect_timeout=5 dbname='\''shop'\''' --jobs 1 --format custom | pg_restore --username 'postgres' --dbname postgres --create --no-owner`},
		},
	}

	for _, tc := range testCases {
		logicalJob.DumpOptions = tc.copyOptions
		for dbName, definition := range tc.copyOptions.Databases {
			dumpCommand, err := logicalJob.buildLogicalDumpCommand(dbName, definition)
			require.NoError(t, err)
			assert.Equal(t, tc.command, dumpCommand)
		}
	}
}

func TestDiscoverDumpDirectories(t *testing.T) {
	t.Skip("docker client is required")

	tmpDirRoot, err := os.MkdirTemp("", "dblab_test_restore_")
	require.Nil(t, err)
	defer func() { _ = os.Remove(tmpDirRoot) }()

	tmpDirDB1, err := os.MkdirTemp(tmpDirRoot, "db_")
	require.Nil(t, err)
	defer func() { _ = os.Remove(tmpDirDB1) }()

	tmpTOCFile1, err := os.Create(path.Join(tmpDirDB1, "toc.dat"))
	require.Nil(t, err)
	err = tmpTOCFile1.Close()
	require.Nil(t, err)
	defer func() { _ = os.Remove(tmpTOCFile1.Name()) }()

	tmpDirDB2, err := os.MkdirTemp(tmpDirRoot, "db_")
	require.Nil(t, err)
	defer func() { _ = os.Remove(tmpDirDB2) }()

	tmpTOCFile2, err := os.Create(path.Join(tmpDirDB2, "toc.dat"))
	require.Nil(t, err)
	err = tmpTOCFile2.Close()
	require.Nil(t, err)
	defer func() { _ = os.Remove(tmpTOCFile2.Name()) }()

	tmpDirDB3, err := os.MkdirTemp(tmpDirRoot, "db_")
	require.Nil(t, err)
	defer func() { _ = os.Remove(tmpDirDB3) }()

	tmpTOCFile3, err := os.Create(path.Join(tmpDirDB3, "toc.dat"))
	require.Nil(t, err)
	err = tmpTOCFile3.Close()
	require.Nil(t, err)
	defer func() { _ = os.Remove(tmpTOCFile3.Name()) }()

	expectedMap := map[string]DumpDefinition{
		path.Base(tmpDirDB1): {Format: directoryFormat},
		path.Base(tmpDirDB2): {Format: directoryFormat},
		path.Base(tmpDirDB3): {Format: directoryFormat},
	}

	r := &RestoreJob{
		RestoreOptions: RestoreOptions{
			DumpLocation: tmpDirRoot,
		},
	}

	dumpDirectories, err := r.discoverDumpLocation(context.Background(), "contID")
	assert.Nil(t, err)

	assert.Equal(t, expectedMap, dumpDirectories)
}

func TestExtractDBNameCommandBuilding(t *testing.T) {
	testCases := []struct{ dumpPath, expected string }{
		{dumpPath: "/dump/app", expected: "set -o pipefail; pg_restore --list '/dump/app' | grep dbname: | tr -d '[;]'"},
		{dumpPath: "/dump/my app.dump", expected: "set -o pipefail; pg_restore --list '/dump/my app.dump' | grep dbname: | tr -d '[;]'"},
	}

	for _, tc := range testCases {
		assert.Equal(t, tc.expected, buildExtractDBNameCommand(tc.dumpPath))
	}
}

func TestDumpLocation(t *testing.T) {
	testCases := []struct {
		format            string
		isDumpLocationDir bool
		dbname            string
		expectedLocation  string
	}{
		{format: directoryFormat, dbname: "postgresDir", expectedLocation: "/tmp/dblab_test/postgresDir"},
		{format: customFormat, dbname: "postgresCustom", isDumpLocationDir: true, expectedLocation: "/tmp/dblab_test/postgresCustom"},
		{format: customFormat, dbname: "postgresCustom", expectedLocation: "/tmp/dblab_test"},
		{format: plainFormat, dbname: "postgresPlain", isDumpLocationDir: true, expectedLocation: "/tmp/dblab_test/postgresPlain"},
		{format: plainFormat, dbname: "postgresPlain", expectedLocation: "/tmp/dblab_test"},
	}

	for _, tc := range testCases {
		r := &RestoreJob{}
		r.RestoreOptions.DumpLocation = "/tmp/dblab_test"
		r.isDumpLocationDir = tc.isDumpLocationDir
		dumpLocation := r.getDumpLocation(tc.format, tc.dbname)
		assert.Equal(t, tc.expectedLocation, dumpLocation)
	}
}

func TestListCommandBuilding(t *testing.T) {
	testCases := []struct {
		name              string
		dbName            string
		definition        DumpDefinition
		dumpLocation      string
		isDumpLocationDir bool
		expectedArchive   string
	}{
		{name: "explicit database", dbName: "app", definition: DumpDefinition{}, dumpLocation: "/dump", isDumpLocationDir: true, expectedArchive: "/dump/app"},
		{name: "discovered directory", dbName: "app", definition: DumpDefinition{Format: directoryFormat, dbName: "app"}, dumpLocation: "/dump", isDumpLocationDir: true, expectedArchive: "/dump/app"},
		{name: "root directory dump", dbName: "", definition: DumpDefinition{Format: directoryFormat, dbName: "app"}, dumpLocation: "/dump", isDumpLocationDir: true, expectedArchive: "/dump"},
		{name: "custom file in directory", dbName: "app.dump", definition: DumpDefinition{Format: customFormat, dbName: "app"}, dumpLocation: "/dump", isDumpLocationDir: true, expectedArchive: "/dump/app.dump"},
		{name: "single custom file", dbName: "app.dump", definition: DumpDefinition{Format: customFormat, dbName: "app"}, dumpLocation: "/dump/app.dump", expectedArchive: "/dump/app.dump"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			r := &RestoreJob{isDumpLocationDir: tc.isDumpLocationDir, globalCfg: &global.Config{Database: global.Database{Username: "john"}}}
			r.RestoreOptions.DumpLocation = tc.dumpLocation

			restoreCmd := r.buildLogicalRestoreCommand(tc.dbName, tc.definition, restorePass{})
			assert.Equal(t, tc.expectedArchive, restoreCmd[len(restoreCmd)-1])

			listCmd := r.buildListCommand(tc.dbName, tc.definition)
			assert.Equal(t, []string{"pg_restore", "--create", "--list", tc.expectedArchive}, listCmd)
		})
	}
}

const (
	contentPlain = `
-- PostgreSQL database dump

SET statement_timeout = 0;
SET default_tablespace = '';

CREATE TABLE public.pgbench_accounts (
    aid integer NOT NULL,
    bid integer,
    abalance integer,
    filler character(84)
)
WITH (fillfactor='100');`

	contentPlainWithCreateOption = `
-- PostgreSQL database dump
SET statement_timeout = 0;

CREATE DATABASE test WITH TEMPLATE = template0 ENCODING = 'UTF8' LC_COLLATE = 'en_US.utf8' LC_CTYPE = 'en_US.utf8';
ALTER DATABASE test OWNER TO postgres;

\connect test

SET statement_timeout = 0;
SET default_tablespace = '';

-- Name: pgbench_accounts; Type: TABLE; Schema: public; Owner: postgres
CREATE TABLE public.pgbench_accounts (
    aid integer NOT NULL,
    bid integer,
    abalance integer,
    filler character(84)
)
WITH (fillfactor='100');
`

	contentDumpAll = `
-- PostgreSQL database cluster dump
\connect postgres

SET statement_timeout = 0;
SET default_tablespace = '';

-- Name: abc; Type: TABLE; Schema: public; Owner: postgres

CREATE TABLE public.abc (
    a integer
);
`

	invalidDump = `
-- PostgreSQL database cluster dump
\connect 

CREATE TABLE public.abc (
    a integer
);
`
)

func TestParsingPlainFile(t *testing.T) {
	testCases := []struct {
		name    string
		content string
		dbname  string
		err     error
	}{
		{
			name:    "plain",
			content: contentPlain,
			dbname:  "",
			err:     errDBNameNotFound,
		},
		{
			name:    "plainWithCreateOption",
			content: contentPlainWithCreateOption,
			dbname:  "test",
			err:     nil,
		},
		{
			name:    "dumpAll",
			content: contentDumpAll,
			dbname:  "postgres",
			err:     nil,
		},
	}

	for _, tc := range testCases {
		t.Log(tc.name)

		f, err := os.CreateTemp("", "plain_dump_*")
		require.Nil(t, err)

		// There no many test cases.
		defer func() {
			_ = f.Close()
			_ = os.Remove(f.Name())
		}()

		err = os.WriteFile(f.Name(), []byte(tc.content), 0666)
		require.Nil(t, err)

		r := &RestoreJob{}

		dbName, err := r.parsePlainFile(f.Name())
		assert.Equal(t, tc.err, err)
		assert.Equal(t, tc.dbname, dbName)
	}
}

func TestParsingInvalidPlainFile(t *testing.T) {
	testCases := []struct {
		name    string
		content string
		dbname  string
	}{
		{
			name:    "invalid",
			content: invalidDump,
			dbname:  "",
		},
	}

	for _, tc := range testCases {
		t.Log(tc.name)

		f, err := os.CreateTemp("", "plain_dump_*")
		require.Nil(t, err)

		// There no many test cases.
		defer func() {
			_ = f.Close()
			_ = os.Remove(f.Name())
		}()

		err = os.WriteFile(f.Name(), []byte(tc.content), 0666)
		require.Nil(t, err)

		r := &RestoreJob{}

		dbName, err := r.parsePlainFile(f.Name())
		assert.Error(t, err)
		assert.Equal(t, tc.dbname, dbName)
	}
}

func TestDBNameFormatter(t *testing.T) {
	testCases := []struct {
		filename string
		dbname   string
	}{
		{
			filename: "",
			dbname:   "",
		},
		{
			filename: "testDB",
			dbname:   "testDB",
		},
		{
			filename: "test.dump",
			dbname:   "test",
		},
		{
			filename: "test-dump-2021-07.dump",
			dbname:   "test_dump_2021_07",
		},
	}

	for _, tc := range testCases {
		formattedDB := formatDBName(tc.filename)
		assert.Equal(t, tc.dbname, formattedDB)
	}
}

func TestCreateTarArchive(t *testing.T) {
	// create a temporary file with test content
	tempFile, err := os.CreateTemp("", "test-archive-*.sql")
	require.NoError(t, err)
	defer os.Remove(tempFile.Name())

	testContent := []byte("SELECT 1; -- test database dump content\n")
	_, err = tempFile.Write(testContent)
	require.NoError(t, err)

	// call the actual function being tested
	dstPath := "/tmp/testdb.sql"
	archiveReader, err := createTarArchive(tempFile, dstPath)
	require.NoError(t, err)
	require.NotNil(t, archiveReader)

	// verify the tar archive is valid and contains expected file
	tarReader := tar.NewReader(archiveReader)
	tarHeader, err := tarReader.Next()
	require.NoError(t, err)

	assert.Equal(t, "testdb.sql", tarHeader.Name)
	assert.Equal(t, int64(len(testContent)), tarHeader.Size)

	// read and verify content
	content, err := io.ReadAll(tarReader)
	require.NoError(t, err)
	assert.Equal(t, testContent, content)

	// verify no more files in the tar
	_, err = tarReader.Next()
	assert.Equal(t, io.EOF, err)
}

func TestRestoreJob_UpdateDataStateAtWritesPoolServedAfterReload(t *testing.T) {
	startupPool := &resources.Pool{Name: "dblab_pool", Mode: zfs.PoolMode, DataSubDir: "data"}
	reloadedPool := &resources.Pool{Name: "dblab_pool", Mode: zfs.PoolMode, DataSubDir: "data", DSA: time.Date(2026, 10, 8, 11, 55, 58, 0, time.UTC)}

	fsm := zfs.NewFSManager(nil, zfs.Config{Pool: startupPool})
	job := &RestoreJob{fsPool: startupPool, cloneManager: fsm, dbMark: &dbmarker.Config{DataStateAt: "20261027212755"}}

	_, err := pool.BuildFromExistingManager(fsm, pool.ManagerConfig{Pool: reloadedPool})
	require.NoError(t, err)

	job.updateDataStateAt()

	assert.Equal(t, time.Date(2026, 10, 27, 21, 27, 55, 0, time.UTC), fsm.Pool().DSA)
}

func TestRestoreFiltersReload(t *testing.T) {
	r := &RestoreJob{}
	dir := t.TempDir()
	require.NoError(t, r.Reload(map[string]any{"dumpLocation": dir, "restoreFirst": []string{"vars"}, "skipEntries": []string{"idx"}}))

	for _, key := range []string{"restoreFirst", "skipEntries"} {
		err := r.Reload(map[string]any{"dumpLocation": dir, key: []string{"["}})
		require.ErrorContains(t, err, key)
		require.Len(t, r.filters.first, 1)
		require.Len(t, r.filters.skip, 1)
	}
	require.NoError(t, r.Reload(map[string]any{"dumpLocation": dir}))
	assert.Empty(t, r.filters)
}

func TestSplitRestoreList(t *testing.T) {
	const (
		header   = ";     dbname: app\n; Selected TOC Entries:\n"
		metadata = "1; 1262 42 DATABASE - app user\n2; 0 0 COMMENT - DATABASE app user\n" +
			"3; 0 0 ACL - DATABASE app user\n4; 0 0 DATABASE PROPERTIES - app user\n5; 0 0 SECURITY LABEL - DATABASE app user\n"
		schema     = "6; 2615 1 SCHEMA - settings user\n"
		requests   = "7; 1259 2 TABLE public requests user\n"
		vars       = "8; 1259 3 TABLE settings vars user\n"
		data       = "9; 0 3 TABLE DATA settings vars user\n"
		idx        = "10; 1259 4 INDEX public skip_me user\n"
		policy     = "11; 3256 5 POLICY public requests read user\n"
		archive    = header + metadata + schema + requests + vars + data + idx + policy
		allIDs     = "6;\n7;\n8;\n9;\n10;\n11;\n"
		noPolicies = "6;\n7;\n8;\n9;\n10;\n"
	)
	for _, tc := range []struct {
		name        string
		opts        RestoreOptions
		first, rest string
	}{
		{"skip wins", RestoreOptions{
			RestoreFirst: []string{"settings", "skip_me", "POLICY"}, SkipEntries: []string{"skip_me"}, SkipPolicies: true,
		},
			metadata + schema + vars + data, "7;\n"},
		{"table alone", RestoreOptions{RestoreFirst: []string{" TABLE settings vars "}}, metadata + vars, "6;\n7;\n9;\n10;\n11;\n"},
		{"no match", RestoreOptions{RestoreFirst: []string{"missing"}}, "", metadata + allIDs},
		{"skip policies", RestoreOptions{SkipPolicies: true}, "", metadata + noPolicies},
		{"all first", RestoreOptions{RestoreFirst: []string{".*"}}, strings.TrimPrefix(archive, header), ""},
		{"skip database metadata", RestoreOptions{SkipEntries: []string{" DATABASE "}}, "",
			"1; 1262 42 DATABASE - app user\n4; 0 0 DATABASE PROPERTIES - app user\n" + allIDs},
	} {
		t.Run(tc.name, func(t *testing.T) {
			filters, err := compileRestoreFilters(tc.opts)
			require.NoError(t, err)
			r := RestoreJob{RestoreOptions: tc.opts, filters: filters}
			assert.Equal(t, restoreLists{first: tc.first, rest: tc.rest}, r.splitRestoreList(archive, true))
		})
	}

	r := RestoreJob{}
	assert.Equal(t, restoreLists{rest: allIDs}, r.splitRestoreList(archive, false))
	assert.Equal(t, restoreLists{rest: metadata + allIDs}, r.splitRestoreList(strings.Replace(archive, "app", "postgres", 1), true))
}

func TestCreatedDatabase(t *testing.T) {
	before := map[string]string{"1": "postgres", "2": "app"}
	for _, tc := range []struct {
		name          string
		after         map[string]string
		want, failure string
	}{
		{"literal name", map[string]string{"1": "postgres", "2": "app", "3": " app = 'x' "}, " app = 'x' ", ""},
		{"recreated", map[string]string{"1": "postgres", "3": "app"}, "app", ""},
		{"unchanged", before, "", "no database created"},
		{"ambiguous", map[string]string{"3": "left", "4": "right"}, "", "multiple databases created"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := createdDatabase(before, tc.after)
			if tc.failure != "" {
				require.ErrorContains(t, err, tc.failure)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestRestoreCreateDecision(t *testing.T) {
	r := RestoreJob{globalCfg: &global.Config{Database: global.Database{Username: "john"}}}
	for _, tc := range []struct {
		key, archive string
		create       bool
	}{
		{"postgres", "app", false},
		{"app", "postgres", true},
	} {
		t.Run(tc.key, func(t *testing.T) {
			def := DumpDefinition{Format: customFormat}
			list := ";     dbname: " + tc.archive + "\n1; 1262 42 DATABASE - " + tc.archive + " owner\n"
			lists := r.splitRestoreList(list, shouldCreateDatabase(tc.key, def))
			assert.Equal(t, tc.create, lists.rest != "")
			for _, pass := range []restorePass{{}, {listFile: "/tmp/list"}} {
				args := r.buildPGRestoreCommand(tc.key, def, pass)
				assert.Equal(t, tc.create, slices.Contains(args, "--create"))
			}
		})
	}
}

func TestRestoreListCommands(t *testing.T) {
	r := RestoreJob{globalCfg: &global.Config{Database: global.Database{Username: "john"}}}
	r.DumpLocation = "/dump"
	r.ParallelJobs = 8
	r.CustomOptions = []string{"-L", "x", "--use-list", "y", "-Lz", "--use-list=old", "--create", "-C", "--dbname=other", "-d", "alias", "--no-owner"}
	def := DumpDefinition{Format: directoryFormat, dbName: "app=one's"}
	pass := restorePass{listFile: "/tmp/list"}
	args := []string{"--jobs", "8", "/dump/alias", "--use-list=/tmp/list", "--no-owner"}
	base := []string{"pg_restore", "--username", "john", "--dbname"}
	assert.Equal(t, append(append(base, "postgres", "--create"), args...), r.buildLogicalRestoreCommand("alias", def, pass))
	pass.reconnect = def.dbName
	assert.Equal(t, append(append(base, `dbname='app=one\'s'`), args...), r.buildLogicalRestoreCommand("alias", def, pass))
}

func TestListRestoreOptions(t *testing.T) {
	options := []string{
		"-vC", "-cC", "-vLother.list", "-vd", "postgres", "--dbn=app", "--creat", "--use-l", "other.list",
		"-tCity", "-nData", "--use-set-session-authorization", "--clean", "--no-owner",
	}
	want := []string{"-v", "-c", "-v", "-v", "-tCity", "-nData", "--use-set-session-authorization", "--clean", "--no-owner"}
	assert.Equal(t, want, listRestoreOptions(options, false))

	options = []string{"-c", "-ce", "-cCtCity", "-nc", "--cl", "--clean", "--if-exists", "--create", "--index=c", "--no-owner"}
	want = []string{"-ce", "-ctCity", "-nc", "--cl", "--clean", "--if-exists", "--index=c", "--no-owner"}
	assert.Equal(t, append([]string{"-c"}, want...), listRestoreOptions(options, false))
	assert.Equal(t, []string{"-e", "-tCity", "-nc", "--index=c", "--no-owner"}, listRestoreOptions(options, true))
}
