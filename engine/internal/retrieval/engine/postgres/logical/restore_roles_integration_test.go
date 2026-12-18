//go:build integration

package logical

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
	"github.com/stretchr/testify/require"

	dockerutils "gitlab.com/postgres-ai/database-lab/v3/internal/provision/docker"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/resources"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/thinclones/zfs"
	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/dbmarker"
	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/engine/postgres/tools"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/config/global"
)

func TestRestoreDatabaseRolesIntegration(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()

	docker, err := client.New(client.FromEnv)
	require.NoError(t, err)
	defer docker.Close()

	const image = "postgres:17"
	require.NoError(t, dockerutils.PrepareImage(ctx, docker, image))
	created, err := docker.ContainerCreate(ctx, client.ContainerCreateOptions{
		Config:     &container.Config{Image: image, Entrypoint: []string{"sleep", "infinity"}},
		HostConfig: &container.HostConfig{NetworkMode: "none"},
	})
	require.NoError(t, err)
	defer tools.RemoveContainer(context.Background(), docker, created.ID, 1)

	_, err = docker.ContainerStart(ctx, created.ID, client.ContainerStartOptions{})
	require.NoError(t, err)
	exec := func(t *testing.T, cmd ...string) string {
		t.Helper()
		out, err := tools.ExecCommandWithOutput(ctx, docker, created.ID, client.ExecCreateOptions{Cmd: cmd})
		require.NoError(t, err, "%s", out)
		return out
	}
	exec(t, "gosu", "postgres", "initdb", "-D", "/tmp/pg", "--no-sync", "-A", "trust")
	exec(t, "gosu", "postgres", "pg_ctl", "-D", "/tmp/pg", "-l", "/tmp/postgres.log", "-w", "start")
	sql := func(t *testing.T, db, statement string) string {
		t.Helper()
		return exec(t, "psql", "-XAt", "-U", "postgres", "-d", db, "-v", "ON_ERROR_STOP=1", "-c", statement)
	}

	sql(t, "postgres", "create database app")
	sql(t, "app", "create table sample as select generate_series(1,10000) id")
	exec(t, "pg_dump", "-U", "postgres", "-Fc", "-f", "/tmp/ordinary.dump", "app")
	sql(t, "app", `
		create role "service@example.iam" login createdb;
		create role "O'Brién ""$$""";
		create role existing login;
		alter database app set work_mem = '7MB';
		alter database app set app.note = 'first line
ALTER ROLE spurious IN DATABASE app SET work_mem TO ''3MB'';
last line';
		alter role "service@example.iam" in database app set plan_cache_mode = force_custom_plan;
		alter role "service@example.iam" in database app set statement_timeout = '10s';
		alter role "O'Brién ""$$""" in database app set work_mem = '8MB';
		alter role existing in database app set work_mem = '9MB';
	`)
	exec(t, "pg_dump", "-U", "postgres", "-Fd", "-f", "/tmp/alias", "app")
	exec(t, "pg_dump", "-U", "postgres", "-Fc", "-E", "LATIN1", "-f", "/tmp/app.dump", "app")
	sql(t, "postgres", "drop database app")
	const dropRoles = `drop role if exists "service@example.iam", "O'Brién ""$$"""`
	sql(t, "postgres", dropRoles)
	job := func(t *testing.T) *RestoreJob {
		return &RestoreJob{
			dockerClient: docker, globalCfg: &global.Config{Database: global.Database{Username: "postgres"}},
			dbMarker: dbmarker.NewMarker(t.TempDir()), dbMark: &dbmarker.Config{},
			cloneManager: zfs.NewFSManager(nil, zfs.Config{Pool: &resources.Pool{}}),
			RestoreOptions: RestoreOptions{
				DumpLocation: "/tmp/app.dump", ParallelJobs: 4,
				CustomOptions: []string{"--no-owner", "--no-privileges", "--exit-on-error"},
			},
		}
	}

	t.Run("no database properties", func(t *testing.T) {
		defer sql(t, "postgres", "drop database if exists app")
		r := job(t)
		r.DumpLocation = "/tmp/ordinary.dump"
		require.NoError(t, r.restoreDB(ctx, created.ID, "alias", DumpDefinition{Format: customFormat}))
		require.Equal(t, "10000", sql(t, "app", "select count(*) from sample"))
	})

	t.Run("no create into postgres", func(t *testing.T) {
		r := job(t)
		require.NoError(t, r.restoreDB(ctx, created.ID, "alias", DumpDefinition{Format: customFormat, dbName: "postgres"}))
		require.Equal(t, "10000", sql(t, "postgres", "select count(*) from sample"))
		require.Equal(t, "0", sql(t, "postgres", "select count(*) from pg_roles where rolname = 'service@example.iam'"))
	})

	t.Run("unreadable archive", func(t *testing.T) {
		r := job(t)
		r.DumpLocation = "/tmp/missing.dump"
		err := r.restoreDB(ctx, created.ID, "alias", DumpDefinition{Format: customFormat})
		require.ErrorContains(t, err, "failed to read database properties")
		_, err = r.dbMarker.GetConfig()
		require.ErrorIs(t, err, os.ErrNotExist)
	})

	t.Run("insufficient permissions stop before restore", func(t *testing.T) {
		r := job(t)
		r.globalCfg.Database.Username = "existing"
		r.IgnoreErrors = true
		err := r.restoreDB(ctx, created.ID, "alias", DumpDefinition{Format: customFormat})
		require.ErrorContains(t, err, "create missing roles")
		_, err = r.dbMarker.GetConfig()
		require.ErrorIs(t, err, os.ErrNotExist)
	})

	for _, format := range []string{directoryFormat, customFormat} {
		t.Run(format, func(t *testing.T) {
			defer sql(t, "postgres", dropRoles)
			defer sql(t, "postgres", "drop database if exists app")
			r := job(t)
			if format == directoryFormat {
				r.DumpLocation = "/tmp"
			}
			def := DumpDefinition{Format: format, dbName: "app"}
			require.NoError(t, r.restoreDB(ctx, created.ID, "alias", def))
			require.Equal(t, "10000|50005000|7MB", sql(t, "app", "select count(*),sum(id),current_setting('work_mem') from sample"))
			require.Equal(t, "0", sql(t, "app", "select count(*) from pg_roles where rolname = 'spurious'"))
			require.Equal(t, "f|f|t|t", sql(t, "app", `
				select rolcanlogin, rolcreatedb, 'plan_cache_mode=force_custom_plan'=any(setconfig),
					'statement_timeout=10s'=any(setconfig)
				from pg_roles join pg_db_role_setting on setrole=oid where rolname='service@example.iam'`))
			require.Equal(t, "t|{work_mem=9MB}", sql(t, "app", `
				select rolcanlogin,setconfig from pg_roles join pg_db_role_setting on setrole=oid where rolname='existing'`))
			require.Equal(t, "f|{work_mem=8MB}", sql(t, "app", `
				select rolcanlogin,setconfig from pg_roles join pg_db_role_setting on setrole=oid where rolname='O''Brién "$$"'`))
			require.ErrorContains(t, r.restoreDB(ctx, created.ID, "alias", def), "failed to exec restore command")
		})
	}
}
