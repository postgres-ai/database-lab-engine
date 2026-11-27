/*
2026 © Postgres.ai
*/

package cloning

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/runners"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

type fakeRow struct {
	val any
	err error
}

func (r fakeRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}

	switch d := dest[0].(type) {
	case *int:
		*d = r.val.(int)
	case *bool:
		*d = r.val.(bool)
	}

	return nil
}

type fakeSubcloneDB struct {
	execs     []string
	execArgs  [][]any
	existing  map[string]bool
	relFiles  int
	versionNm int
	failOn    string
}

func newFakeSubcloneDB() *fakeSubcloneDB {
	return &fakeSubcloneDB{existing: map[string]bool{}, relFiles: 300, versionNm: 180001}
}

func (f *fakeSubcloneDB) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	f.execs = append(f.execs, sql)
	f.execArgs = append(f.execArgs, args)

	if f.failOn != "" && strings.Contains(sql, f.failOn) {
		return pgconn.CommandTag{}, errors.New("boom")
	}

	return pgconn.CommandTag{}, nil
}

func (f *fakeSubcloneDB) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	switch {
	case strings.Contains(sql, "pg_ls_dir"):
		return fakeRow{val: f.relFiles}
	case strings.Contains(sql, "server_version_num"):
		return fakeRow{val: f.versionNm}
	case strings.Contains(sql, "exists"):
		return fakeRow{val: f.existing[args[0].(string)]}
	}

	return fakeRow{err: errors.New("unexpected query")}
}

// fakeProbeRunner answers commands by their binary and subcommand, such as "zpool get".
type fakeProbeRunner struct {
	cmds    []string
	outputs map[string]string
}

func (r *fakeProbeRunner) RunStream(_ context.Context, name string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
	r.cmds = append(r.cmds, name+" "+strings.Join(args, " "))

	out, ok := r.outputs[name+" "+args[0]]
	if !ok {
		return &runners.StreamResult{}, errors.New("unexpected command: " + name)
	}

	_, _ = io.WriteString(opts.Stdout, out)

	return &runners.StreamResult{}, nil
}

func TestSubclone_ValidateName(t *testing.T) {
	valid := []string{"db_1", "a", "app_db", "x" + strings.Repeat("a", 62)}
	invalid := []string{"", "1db", "DB_1", "db-1", "db 1", `db";drop`, "x" + strings.Repeat("a", 63), "_db"}

	for _, name := range valid {
		assert.NoError(t, ValidateSubcloneName(name), name)
	}

	for _, name := range invalid {
		assert.Error(t, ValidateSubcloneName(name), name)
	}
}

func TestSubclone_ValidateTemplateDBSafety(t *testing.T) {
	for _, sysDB := range []string{"postgres", "template0", "template1"} {
		t.Run("refuses_"+sysDB, func(t *testing.T) {
			db := newFakeSubcloneDB()

			require.ErrorContains(t, ValidateTemplateDB(sysDB), "refusing to lock system database")
			require.ErrorContains(t, LockTemplateDB(context.Background(), db, sysDB), "refusing to lock system database")
			assert.Empty(t, db.execs)
		})
	}

	assert.NoError(t, ValidateTemplateDB("app_template"))
}

func TestSubclone_DedicatedTemplateDBName(t *testing.T) {
	got, err := DedicatedTemplateDBName("app")
	require.NoError(t, err)
	assert.Equal(t, "app_template", got)

	got, err = DedicatedTemplateDBName("postgres")
	require.NoError(t, err)
	assert.Equal(t, "postgres_template", got)

	longName := "a" + strings.Repeat("b", 62)
	got, err = DedicatedTemplateDBName(longName)
	require.NoError(t, err)
	assert.LessOrEqual(t, len(got), maxPGIdentLen)
	assert.True(t, strings.HasSuffix(got, "_template"))

	_, err = DedicatedTemplateDBName("Bad-Name")
	require.Error(t, err)
}

func TestSubclone_EnsureTemplateDBLeavesSourceUnlocked(t *testing.T) {
	db := newFakeSubcloneDB()

	require.NoError(t, EnsureTemplateDB(context.Background(), db, "app", "app_template"))
	assert.NotContains(t, db.execs, `alter database "app" with allow_connections = false`)
	assert.Contains(t, db.execs, `create database "app_template" template "app" strategy = file_copy`)
	assert.Contains(t, db.execs, `alter database "app_template" with allow_connections = false`)

	// When template already exists, do not re-create it.
	db2 := newFakeSubcloneDB()
	db2.existing["app_template"] = true

	require.NoError(t, EnsureTemplateDB(context.Background(), db2, "app", "app_template"))
	assert.NotContains(t, db2.execs, `create database "app_template" template "app" strategy = file_copy`)
	assert.Contains(t, db2.execs, `alter database "app_template" with allow_connections = false`)
}

func TestSubclone_LockTemplateDB(t *testing.T) {
	db := newFakeSubcloneDB()

	require.NoError(t, LockTemplateDB(context.Background(), db, "app_template"))
	require.Len(t, db.execs, 2)
	assert.Equal(t, `alter database "app_template" with allow_connections = false`, db.execs[0])
	assert.Contains(t, db.execs[1], "pg_terminate_backend")
	assert.Equal(t, []any{"app_template"}, db.execArgs[1])

	assert.Error(t, LockTemplateDB(context.Background(), db, "App"))
}

func TestSubclone_MintRunsSetAndCreateSeparately(t *testing.T) {
	db := newFakeSubcloneDB()

	require.NoError(t, MintSubclone(context.Background(), db, "app_template", "db_1"))
	assert.Equal(t, []string{
		"set file_copy_method = clone",
		`create database "db_1" template "app_template" strategy = file_copy`,
	}, db.execs)
}

func TestSubclone_MintRejectsBadInput(t *testing.T) {
	tests := []struct{ name, target, db string }{
		{name: "same as template", target: "app_template", db: "app_template"},
		{name: "bad subclone name", target: "app_template", db: "db-1"},
		{name: "bad template name", target: "App", db: "db_1"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			db := newFakeSubcloneDB()

			require.Error(t, MintSubclone(context.Background(), db, tc.target, tc.db))
			assert.Empty(t, db.execs)
		})
	}
}

func TestSubclone_MintReportsSetFailure(t *testing.T) {
	db := newFakeSubcloneDB()
	db.failOn = "file_copy_method"

	err := MintSubclone(context.Background(), db, "app_template", "db_1")
	require.ErrorContains(t, err, "postgres 18+ required")
	assert.Len(t, db.execs, 1)
}

func TestSubclone_PreCreate(t *testing.T) {
	db := newFakeSubcloneDB()
	db.existing["db_2"] = true

	names, err := PreCreateSubclones(context.Background(), db, "app_template", 3, 0)
	require.NoError(t, err)
	assert.Equal(t, []string{"db_1", "db_2", "db_3"}, names)

	creates := make([]string, 0)
	for _, sql := range db.execs {
		if strings.HasPrefix(sql, "create database") {
			creates = append(creates, sql)
		}
	}

	assert.Equal(t, []string{
		`create database "db_1" template "app_template" strategy = file_copy`,
		`create database "db_3" template "app_template" strategy = file_copy`,
	}, creates)
	assert.Equal(t, `alter database "app_template" with allow_connections = false`, db.execs[0])
}

func TestSubclone_PreCreatePartialHookRegistersImmediately(t *testing.T) {
	db := newFakeSubcloneDB()
	db.failOn = `create database "db_2"`

	var registered []string

	names, err := PreCreateSubclonesWithHook(
		context.Background(), db, "app_template", 3, 0,
		func(name string) { registered = append(registered, name) },
	)
	require.Error(t, err)
	assert.Equal(t, []string{"db_1"}, names)
	assert.Equal(t, []string{"db_1"}, registered)
}

func TestSubclone_PreCreateEnforcesBudget(t *testing.T) {
	tests := []struct {
		name     string
		count    int
		maxFiles int
		wantErr  string
	}{
		{name: "zero count", count: 0, wantErr: "between 1 and"},
		{name: "too many", count: MaxSubcloneCount + 1, wantErr: "between 1 and"},
		{name: "over relation budget", count: 4, maxFiles: 1000, wantErr: "over the budget of 1000"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			db := newFakeSubcloneDB()

			_, err := PreCreateSubclones(context.Background(), db, "app_template", tc.count, tc.maxFiles)
			require.ErrorContains(t, err, tc.wantErr)
			assert.Empty(t, db.execs)
		})
	}
}

func TestSubclone_Reset(t *testing.T) {
	db := newFakeSubcloneDB()

	require.NoError(t, ResetSubclone(context.Background(), db, "app_template", "db_2"))
	require.Len(t, db.execs, 4)
	assert.Contains(t, db.execs[0], "pg_terminate_backend")
	assert.Equal(t, []any{"db_2"}, db.execArgs[0])
	assert.Equal(t, `drop database if exists "db_2" with (force)`, db.execs[1])
	assert.Equal(t, "set file_copy_method = clone", db.execs[2])
	assert.Equal(t, `create database "db_2" template "app_template" strategy = file_copy`, db.execs[3])

	assert.Error(t, ResetSubclone(context.Background(), newFakeSubcloneDB(), "app_template", "app_template"))
}

func TestSubclone_ServerMajor(t *testing.T) {
	major, err := ServerMajor(context.Background(), newFakeSubcloneDB())
	require.NoError(t, err)
	assert.Equal(t, 18, major)
}

func TestSubclone_RootPoolName(t *testing.T) {
	assert.Equal(t, "dblab_pool", RootPoolName("dblab_pool/dataset_1"))
	assert.Equal(t, "dblab_pool", RootPoolName("dblab_pool/dataset_1/branch/main"))
	assert.Equal(t, "dblab_pool", RootPoolName("dblab_pool"))
	assert.Equal(t, "dblab_pool", RootPoolName("  dblab_pool/ds  "))
	assert.Equal(t, "", RootPoolName(""))
}

func TestSubclone_ProbeBlockCloningExtractsRootPool(t *testing.T) {
	paramFile := filepath.Join(t.TempDir(), "zfs_bclone_enabled")
	require.NoError(t, os.WriteFile(paramFile, []byte("1\n"), 0o600))

	prevPath := bcloneParamPath
	bcloneParamPath = paramFile
	t.Cleanup(func() { bcloneParamPath = prevPath })

	runner := &fakeProbeRunner{
		outputs: map[string]string{
			"zfs version": "zfs-2.3.1-1\nzfs-kmod-2.3.1-1",
			"zpool get":   "dblab_pool\tfeature@block_cloning\tenabled\tlocal\n",
		},
	}

	probed, err := ProbeBlockCloning(runner, "dblab_pool/dataset_1")
	require.NoError(t, err)
	assert.Equal(t, "enabled", probed.BlockCloning)
	assert.Equal(t, "1", probed.BcloneEnabled)
	require.Len(t, runner.cmds, 2)
	assert.Equal(t, "zpool get -H -p -o name,property,value,source feature@block_cloning dblab_pool", runner.cmds[1])

	_, err = ProbeBlockCloning(runner, "bad;pool/ds")
	require.Error(t, err)
}

func TestSubclone_Preflight(t *testing.T) {
	ok := SubclonePreflightInput{
		PGMajor:       18,
		ZFSVersion:    "zfs-2.3.1-1\nzfs-kmod-2.3.1-1",
		BlockCloning:  "enabled",
		BcloneEnabled: "1",
		RelationFiles: 300,
		Count:         5,
	}

	tests := []struct {
		name     string
		mutate   func(in *SubclonePreflightInput)
		wantErr  string
		warnings int
	}{
		{name: "recommended setup", mutate: func(*SubclonePreflightInput) {}},
		{name: "active feature", mutate: func(in *SubclonePreflightInput) { in.BlockCloning = "active" }},
		{name: "pg 17 rejected", mutate: func(in *SubclonePreflightInput) { in.PGMajor = 17 }, wantErr: "postgres 18+"},
		{
			name:    "corrupting kmod 2.2.2 rejected even with 2.3.0 userland",
			mutate:  func(in *SubclonePreflightInput) { in.ZFSVersion = "zfs-2.3.0-1\nzfs-kmod-2.2.2-1" },
			wantErr: "2.2.4+",
		},
		{
			name:    "corrupting kmod 2.2.3 rejected even with 2.3.1 userland",
			mutate:  func(in *SubclonePreflightInput) { in.ZFSVersion = "zfs-2.3.1-1\nzfs-kmod-2.2.3-1ubuntu1" },
			wantErr: "2.2.4+",
		},
		{
			name:   "safe kmod 2.3.0 allowed even with older userland",
			mutate: func(in *SubclonePreflightInput) { in.ZFSVersion = "zfs-2.2.2-1\nzfs-kmod-2.3.0-1" },
		},
		{
			name:    "zfs 2.2.3 rejected",
			mutate:  func(in *SubclonePreflightInput) { in.ZFSVersion = "zfs-2.2.3-1" },
			wantErr: "2.2.4+",
		},
		{
			name:     "zfs 2.2.4 warns",
			mutate:   func(in *SubclonePreflightInput) { in.ZFSVersion = "zfs-2.2.4-1" },
			warnings: 1,
		},
		{
			name:    "zfs 2.1 rejected",
			mutate:  func(in *SubclonePreflightInput) { in.ZFSVersion = "zfs-2.1.14" },
			wantErr: "2.2.4+",
		},
		{
			name:    "unparsable zfs version",
			mutate:  func(in *SubclonePreflightInput) { in.ZFSVersion = "unknown" },
			wantErr: "cannot parse",
		},
		{
			name:    "feature disabled",
			mutate:  func(in *SubclonePreflightInput) { in.BlockCloning = "disabled" },
			wantErr: "feature@block_cloning",
		},
		{
			name:     "bclone kernel param off warns",
			mutate:   func(in *SubclonePreflightInput) { in.BcloneEnabled = "0" },
			warnings: 1,
		},
		{
			name:    "relation budget",
			mutate:  func(in *SubclonePreflightInput) { in.MaxRelationFiles = 1000 },
			wantErr: "over the budget",
		},
		{
			name:    "bad recordsize",
			mutate:  func(in *SubclonePreflightInput) { in.RecordSize = 3000 },
			wantErr: "power of two",
		},
		{
			name:     "large recordsize warns",
			mutate:   func(in *SubclonePreflightInput) { in.RecordSize = 1 << 20 },
			warnings: 1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			in := ok
			tc.mutate(&in)

			warnings, err := SubclonePreflight(in)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}

			require.NoError(t, err)
			assert.Len(t, warnings, tc.warnings)
		})
	}
}

func TestSubclone_ParseZFSVersion(t *testing.T) {
	v, err := ParseZFSVersion("zfs-2.3.0-1\nzfs-kmod-2.2.2-1")
	require.NoError(t, err)
	assert.Equal(t, ZFSVersion{Major: 2, Minor: 2, Patch: 2}, v)

	v, err = ParseZFSVersion("zfs-2.2.4-1")
	require.NoError(t, err)
	assert.Equal(t, ZFSVersion{Major: 2, Minor: 2, Patch: 4}, v)

	v, err = ParseZFSVersion("2.3")
	require.NoError(t, err)
	assert.Equal(t, "2.3.0", v.String())
	assert.True(t, ZFSVersion{Major: 2, Minor: 2, Patch: 9}.Less(v))
}

func TestSubclone_MaintenanceDB(t *testing.T) {
	assert.Equal(t, "postgres", MaintenanceDB("app"))
	assert.Equal(t, "template1", MaintenanceDB("postgres"))
}

func TestSubclone_JoeBenchmarkWarning(t *testing.T) {
	assert.Contains(t, JoeBenchmarkWarning(), "dedicated zfs clone")
}

func TestSubclone_DSN(t *testing.T) {
	clone := &models.Clone{DB: models.Database{Host: "localhost", Port: "6000", Username: "dblab", DBName: "app"}}

	assert.Equal(t, "host=localhost port=6000 user=dblab dbname=db_1", SubcloneDSN(clone, "db_1"))
	assert.Equal(t, "app", clone.DB.DBName)
}

func TestSubclone_Registry(t *testing.T) {
	r := NewSubcloneRegistry()
	t0 := time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC)

	r.Put(models.SubcloneInfo{Name: "db_2", CloneID: "c1", CreatedAt: t0})
	r.Put(models.SubcloneInfo{Name: "db_1", CloneID: "c1", CreatedAt: t0})
	r.Put(models.SubcloneInfo{Name: "db_1", CloneID: "c2", CreatedAt: t0})

	list := r.List("c1")
	require.Len(t, list, 2)
	assert.Equal(t, "db_1", list[0].Name)

	r.Touch("c1", "db_1", t0.Add(time.Hour))
	assert.Equal(t, "db_2", r.List("c1")[0].Name)

	r.Delete("c1", "db_1")
	_, err := r.Get("c1", "db_1")
	require.ErrorIs(t, err, ErrSubcloneNotFound)

	r.DeleteClone("c1")
	assert.Empty(t, r.List("c1"))

	_, err = r.Get("c2", "db_1")
	require.NoError(t, err)
	assert.Empty(t, r.List("missing"))
}

func TestSubclone_RegistryLockSerializesSameSubclone(t *testing.T) {
	r := NewSubcloneRegistry()

	var active atomic.Int32
	var overlap atomic.Bool
	var wg sync.WaitGroup

	for range 8 {
		wg.Add(1)

		go func() {
			defer wg.Done()

			unlock := r.LockSubclone("c1", "db_1")
			defer unlock()

			if active.Add(1) > 1 {
				overlap.Store(true)
			}

			time.Sleep(2 * time.Millisecond)
			active.Add(-1)
		}()
	}

	wg.Wait()
	assert.False(t, overlap.Load())

	r.locksMu.Lock()
	assert.Empty(t, r.locks)
	r.locksMu.Unlock()
}
