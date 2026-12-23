//go:build integration

package logical

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
	"github.com/stretchr/testify/require"

	dockerutils "gitlab.com/postgres-ai/database-lab/v3/internal/provision/docker"
	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/engine/postgres/tools"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/config/global"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/log"
)

func TestArchiveRestore_Integration(t *testing.T) {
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
	sql(t, "app", `
        revoke connect on database app from public;
        comment on database app is 'retained';
        alter database app set work_mem = '7MB';
        create schema settings;
        create table settings.vars (name text primary key, value text);
        insert into settings.vars values ('prefix','url-');
        create function settings.prefix(integer) returns text language sql immutable set search_path = pg_catalog
            as $$ select value || $1 from settings.vars where name = 'prefix' $$;
        create table public.requests (id int, url text generated always as (settings.prefix(id)) stored);
        insert into public.requests(id) select generate_series(1,10000);
        create index skip_me on public.requests(url);
        create policy read_policy on public.requests for select using (true);
        comment on policy read_policy on public.requests is 'policy comment';
    `)
	exec(t, "pg_dump", "-U", "postgres", "-Fd", "-j8", "-f", "/tmp/alias", "app")
	exec(t, "pg_dump", "-U", "postgres", "-Fc", "-f", "/tmp/app.dump", "app")
	sql(t, "postgres", "drop database app")

	prerequisites := []string{" SCHEMA - settings ", " FUNCTION settings ", " TABLE (DATA )?settings vars "}
	job := func(t *testing.T, location string, first []string) *RestoreJob {
		t.Helper()
		r := &RestoreJob{dockerClient: docker, globalCfg: &global.Config{Database: global.Database{Username: "postgres"}}}
		require.NoError(t, r.Reload(map[string]any{
			"dumpLocation": t.TempDir(), "restoreFirst": first, "customOptions": []string{"--exit-on-error"},
		}))
		r.DumpLocation, r.isDumpLocationDir = location, false
		return r
	}

	checkMetadata := func(t *testing.T) {
		t.Helper()
		require.Equal(t, "retained|7MB|t", sql(t, "app", `
                select shobj_description(oid,'pg_database'),current_setting('work_mem'),
                    not exists (select from aclexplode(coalesce(datacl,acldefault('d',datdba)))
                                where grantee=0 and privilege_type='CONNECT')
                from pg_database where datname=current_database()`))
	}

	t.Run("serial restore without prerequisites loads incorrect urls", func(t *testing.T) {
		t.Cleanup(func() { sql(t, "postgres", "drop database if exists app") })
		r := job(t, "/tmp/app.dump", nil)
		require.NoError(t, r.restoreArchive(ctx, created.ID, "app", DumpDefinition{Format: customFormat}))
		require.Equal(t, "10000|0", sql(t, "app", "select count(*),count(*) filter(where url='url-'||id) from requests"))
	})

	t.Run("skip policies alone keeps database metadata", func(t *testing.T) {
		t.Cleanup(func() { sql(t, "postgres", "drop database if exists app") })
		r := job(t, "/tmp/app.dump", nil)
		r.SkipPolicies = true
		require.NoError(t, r.restoreArchive(ctx, created.ID, "app", DumpDefinition{Format: customFormat}))
		require.Equal(t, "0", sql(t, "app", "select count(*) from pg_policy"))
		checkMetadata(t)
	})

	for _, tc := range []struct {
		name  string
		first []string
	}{
		{"skip policies into postgres", nil},
		{"two passes into postgres", prerequisites},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Cleanup(func() {
				sql(t, "postgres", "drop table if exists public.requests; drop schema if exists settings cascade")
				sql(t, "postgres", "drop database if exists app")
			})
			r := job(t, "/tmp/app.dump", tc.first)
			r.SkipPolicies = true
			require.NoError(t, r.restoreArchive(ctx, created.ID, "postgres", DumpDefinition{Format: customFormat}))
			require.Equal(t, "0", sql(t, "postgres", "select count(*) from pg_database where datname='app'"))
			require.Equal(t, "10000", sql(t, "postgres", "select count(*) from requests"))
			if len(tc.first) > 0 {
				require.Equal(t, "10000", sql(t, "postgres", "select count(*) from requests where url = 'url-' || id"))
			}
		})
	}

	t.Run("pooler alias in header differs from created database", func(t *testing.T) {
		t.Cleanup(func() { sql(t, "postgres", "drop database if exists app") })
		// replace only the header with a same-length alias, preserving the archive offsets.
		exec(t, "sh", "-c", "LC_ALL=C sed '0,/app/s//alt/' /tmp/app.dump > /tmp/alt.dump")
		list := exec(t, "pg_restore", "-Cl", "/tmp/alt.dump")
		require.Contains(t, list, "dbname: alt")
		require.Contains(t, list, "DATABASE - app ")
		r := job(t, "/tmp/alt.dump", prerequisites)
		r.IgnoreErrors = true
		require.NoError(t, r.restoreArchive(ctx, created.ID, "alt", DumpDefinition{Format: customFormat}))
		require.Equal(t, "10000", sql(t, "app", "select count(url) from requests"))
	})

	t.Run("recreated database with spaces in its name and owner", func(t *testing.T) {
		sql(t, "postgres", `create role "app owner"`)
		sql(t, "postgres", `create database "app name" owner "app owner"`)
		t.Cleanup(func() {
			sql(t, "postgres", `drop database if exists "app name"`)
			sql(t, "postgres", `drop role "app owner"`)
		})
		sql(t, "app name", "create table sample(id int); insert into sample values (42)")
		exec(t, "pg_dump", "-U", "postgres", "-Fc", "-f", "/tmp/spaces.dump", "app name")
		r := job(t, "/tmp/spaces.dump", []string{" TABLE public sample "})
		r.CustomOptions = append(r.CustomOptions, "--clean", "--if-exists")
		require.NoError(t, r.restoreArchive(ctx, created.ID, "alias", DumpDefinition{Format: customFormat}))
		require.Equal(t, "42", sql(t, "app name", "select id from sample"))
	})

	t.Run("clean options apply only to the pass that creates the database", func(t *testing.T) {
		t.Cleanup(func() { sql(t, "postgres", "drop database if exists app") })
		sql(t, "postgres", "create database app")
		// pg_restore drops a view grouped by a primary key by replacing it, which needs its schema.
		sql(t, "app", `
            create table sample(id int); insert into sample values (42);
            create schema shop; create type shop.state as enum ('new');
            create table shop.orders(id int primary key, state shop.state); insert into shop.orders values (1,'new');
            create view shop.totals as select id, state, count(*) from shop.orders group by id`)
		exec(t, "pg_dump", "-U", "postgres", "-Fc", "-f", "/tmp/clean.dump", "app")
		r := job(t, "/tmp/clean.dump", []string{" TABLE (DATA )?public sample "})
		r.CustomOptions = append(r.CustomOptions, "-c", "--if-exists")
		require.NoError(t, r.restoreArchive(ctx, created.ID, "app", DumpDefinition{Format: customFormat}))
		require.Equal(t, "42|1", sql(t, "app", "select (select id from sample),(select count(*) from shop.totals)"))
	})

	t.Run("archive path with shell characters", func(t *testing.T) {
		const location = "/tmp/app 'dump;file"
		exec(t, "cp", "/tmp/app.dump", location)
		r := job(t, location, nil)
		got, err := r.retrieveDataStateAt(ctx, created.ID, location)
		require.NoError(t, err)
		require.NotEmpty(t, got)
	})

	for _, tc := range []struct{ format, location string }{
		{directoryFormat, "/tmp"}, {customFormat, "/tmp/app.dump"},
	} {
		t.Run(tc.format, func(t *testing.T) {
			t.Cleanup(func() { sql(t, "postgres", "drop database if exists app") })
			r := &RestoreJob{dockerClient: docker, globalCfg: &global.Config{Database: global.Database{Username: "postgres"}}}
			require.NoError(t, r.Reload(map[string]any{
				"dumpLocation": t.TempDir(), "parallelJobs": 8, "skipPolicies": true,
				"customOptions": []string{"--exit-on-error", "-OC", "-OL/dev/null", "--dbn=missing"},
				"restoreFirst":  prerequisites,
				"skipEntries":   []string{" INDEX public skip_me "},
			}))
			// both archives live only inside the container.
			r.DumpLocation = tc.location
			r.isDumpLocationDir = tc.format == directoryFormat
			require.NoError(t, r.restoreArchive(ctx, created.ID, "alias", DumpDefinition{Format: tc.format}))
			require.Equal(t, "10000|10000", sql(t, "app", "select count(*),count(*) filter(where url='url-'||id) from requests"))
			require.Equal(t, "t|t", sql(t, "app", `select to_regclass('public.skip_me') is null, not exists(select from pg_policy)`))
			checkMetadata(t)
		})
	}

	t.Run("failed prerequisite stops the restore", func(t *testing.T) {
		t.Cleanup(func() { sql(t, "postgres", "drop database if exists app") })
		r := job(t, "/tmp/app.dump", []string{" TABLE DATA settings vars "})
		r.IgnoreErrors = true
		err := r.restoreArchive(ctx, created.ID, "alias", DumpDefinition{Format: customFormat})
		require.ErrorContains(t, err, "first restore pass failed")
		require.Equal(t, "t", sql(t, "app", "select to_regnamespace('settings') is null"))
	})

	sql(t, "postgres", "create table public.sample(id integer); insert into public.sample values (42)")
	sql(t, "postgres", "create index sample_idx on sample(id)")
	exec(t, "pg_dump", "-U", "postgres", "-Fc", "-f", "/tmp/default.dump", "postgres")
	exec(t, "pg_dump", "-U", "postgres", "-Fp", "-f", "/tmp/default.sql", "postgres")
	sql(t, "postgres", "drop table public.sample")

	t.Run("nondefault key keeps create for a postgres archive", func(t *testing.T) {
		r := job(t, "/tmp/default.dump", nil)
		r.SkipPolicies = true
		err := r.restoreArchive(ctx, created.ID, "app", DumpDefinition{Format: customFormat})
		require.ErrorContains(t, err, `database "postgres" already exists`)
	})

	for _, ignore := range []bool{false, true} {
		t.Run(fmt.Sprintf("second pass failure with ignoreErrors=%t", ignore), func(t *testing.T) {
			sql(t, "postgres", "create table sample_idx(id int)")
			t.Cleanup(func() { sql(t, "postgres", "drop table sample_idx, sample") })
			r := job(t, "/tmp/default.dump", []string{" TABLE public sample "})
			r.IgnoreErrors = ignore
			err := r.restoreArchive(ctx, created.ID, "postgres", DumpDefinition{Format: customFormat})
			if ignore {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "failed to exec restore command")
			}
			require.Equal(t, "42", sql(t, "postgres", "select id from public.sample"))
			require.Equal(t, "0", sql(t, "postgres", "select count(*) from pg_indexes where tablename='sample'"))
		})
	}

	for _, tc := range []struct {
		name, format, location string
		first                  []string
		wantNoMatch            bool
	}{
		{"postgres two passes", customFormat, "/tmp/default.dump", []string{" TABLE public sample "}, false},
		{"no matches", customFormat, "/tmp/default.dump", []string{"absent"}, true},
		{"no filters", customFormat, "/tmp/default.dump", nil, false},
		{"plain dump", plainFormat, "/tmp/default.sql", []string{".*"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Cleanup(func() { sql(t, "postgres", "drop table if exists public.sample") })
			r := job(t, tc.location, tc.first)
			var logs bytes.Buffer
			log.SetOutput(&logs)
			t.Cleanup(log.ResetOutput)
			require.NoError(t, r.restoreArchive(ctx, created.ID, "postgres", DumpDefinition{Format: tc.format, dbName: "postgres"}))
			require.Equal(t, tc.wantNoMatch, strings.Contains(logs.String(), "restoreFirst selected no entries for postgres"))
			require.Equal(t, "42", sql(t, "postgres", "select id from public.sample"))
		})
	}
}
