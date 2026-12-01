//go:build integration
// +build integration

/*
2026 © Postgres.ai
*/

package logicalcdc

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

var usersSetup = []string{
	"create table users (id int primary key, email text, note text)",
	"insert into users values (1, 'a@corp.io', 'first'), (2, 'b@corp.io', 'second')",
}

const publicTables = "select tablename::text from pg_tables where schemaname not in ('pg_catalog', 'information_schema', " +
	"'_dblab_cdc') order by 1"

func TestRenamesKeepTheTargetData_Integration(t *testing.T) {
	ctx := context.Background()
	cluster := startCDCPostgres(ctx, t)

	cases := []struct {
		name, rows string
		change     []string
		tables     []string
		want       []string
	}{
		{name: "table", change: []string{"alter table users rename to accounts", "insert into accounts values (3, 'c', 'third')"},
			tables: []string{"accounts"}, rows: "select id || ':' || note from accounts order by id",
			want: []string{"1:first", "2:second", "3:third"}},
		{name: "column", change: []string{"alter table users rename column note to memo", "insert into users values (3, 'c', 'third')"},
			tables: []string{"users"}, rows: "select id || ':' || memo from users order by id",
			want: []string{"1:first", "2:second", "3:third"}},
		{name: "schema", change: []string{"alter schema public rename to app", "insert into app.users values (3, 'c', 'third')"},
			tables: []string{"users"}, rows: "select id || ':' || note from app.users order by id",
			want: []string{"1:first", "2:second", "3:third"}},
		{name: "set_schema",
			change: []string{"create schema app", "alter table users set schema app", "insert into app.users values (3, 'c', 'third')"},
			tables: []string{"users"}, rows: "select id || ':' || note from app.users order by id",
			want: []string{"1:first", "2:second", "3:third"}},
		{name: "primary_key_column",
			change: []string{"alter table users rename column id to user_id", "update users set note = 'changed' where user_id = 1"},
			tables: []string{"users"}, rows: "select user_id || ':' || note from users order by user_id",
			want: []string{"1:changed", "2:second"}},
		{name: "swapped_columns",
			change: []string{"begin", "alter table users rename column email to tmp", "alter table users rename column note to email",
				"alter table users rename column tmp to note", "commit", "insert into users (id, email, note) values (3, 'third', 'c')"},
			tables: []string{"users"}, rows: "select id || ':' || email from users order by id",
			want: []string{"1:first", "2:second", "3:third"}},
		{name: "swapped_tables",
			change: []string{"begin", "alter table users rename to tmp", "alter table other rename to users",
				"alter table tmp rename to other", "commit", "insert into other values (3, 'c', 'third')"},
			tables: []string{"other", "users"}, rows: "select id || ':' || note from other order by id",
			want: []string{"1:first", "2:second", "3:third"}},
		{name: "changes_before_the_rename_in_its_transaction",
			change: []string{"begin", "insert into users values (3, 'c', 'third')", "alter table users rename column note to memo",
				"alter table users rename to accounts", "insert into accounts values (4, 'd', 'fourth')", "commit"},
			tables: []string{"accounts"}, rows: "select id || ':' || memo from accounts order by id",
			want: []string{"1:first", "2:second", "3:third", "4:fourth"}},
	}

	for _, mode := range []string{"trigger", "diff"} {
		for _, tc := range cases {
			name := mode + "_" + tc.name

			t.Run(name, func(t *testing.T) {
				setup := append([]string{}, usersSetup...)
				if tc.name == "swapped_tables" {
					setup = append(setup, "create table other (id int primary key, email text, note text)")
				}

				src, dst := newPair(ctx, t, cluster, name, setup...)
				cfg := cdcTestConfig(src, dst, name)

				if mode == "diff" {
					cfg = inCatalogDiff(cfg)
				}

				running := streamCDC(ctx, t, cfg)

				for _, stmt := range tc.change {
					src.exec(stmt)
				}

				running.waitFor(t, dst, tc.rows, tc.want...)
				assert.Equal(t, tc.tables, dst.list(publicTables))
				assert.Zero(t, running.consumer.Status().RowsNotFound)
			})
		}
	}
}

func TestRenamesWhileCDCIsDownKeepTheTargetData_Integration(t *testing.T) {
	ctx := context.Background()
	cluster := startCDCPostgres(ctx, t)
	src, dst := newPair(ctx, t, cluster, "offline", usersSetup...)
	cfg := cdcTestConfig(src, dst, "offline")

	running := streamCDC(ctx, t, cfg)
	// columns added mid-stream carry dynamic rules, which a rename must keep.
	src.exec("alter table users add column extra text", "create table late (id int primary key, code text)",
		"insert into late values (1, 'abc')", "update users set extra = 'secret' where id = 1")
	running.waitFor(t, dst, "select count(*)::text from users where extra is not null and extra <> 'secret'", "1")
	running.waitFor(t, dst, "select count(*)::text from late", "1")

	masked := dst.scalar("select extra from users where id = 1")
	maskedCode := dst.scalar("select code from late")
	running.stop()

	dst.exec("insert into _dblab_cdc.divergence (table_name, rows_not_found) values ('public.users', 1)")
	src.exec(
		"insert into users values (3, 'c@corp.io', 'third', 'secret')",
		"alter table users rename to accounts",
		"alter table accounts rename column extra to hidden",
		"alter table late rename to later",
		"alter table later rename column code to label",
		"insert into accounts values (4, 'd@corp.io', 'fourth', 'secret')",
		"insert into later values (2, 'abc')",
		"update accounts set note = 'changed' where id = 1",
	)

	resumed := streamCDC(ctx, t, cfg)

	resumed.waitFor(t, dst, "select id || ':' || note from accounts order by id", "1:changed", "2:second", "3:third", "4:fourth")
	resumed.waitFor(t, dst, "select count(*)::text from later", "2")
	assert.Equal(t, []string{masked, masked, masked}, dst.list("select hidden from accounts where id in (1, 3, 4) order by id"),
		"the dynamic rule masks the value the same way after the renames")
	assert.Equal(t, []string{maskedCode, maskedCode}, dst.list("select label from later order by id"))
	assert.Equal(t, []string{"accounts", "later"}, dst.list(publicTables))
	assert.Equal(t, []string{"public.accounts"}, dst.list("select table_name from _dblab_cdc.divergence"))
	assert.Equal(t, int64(1), resumed.consumer.Status().RowsNotFound)
}

func TestARenameTheRulesNameStopsCDC_Integration(t *testing.T) {
	ctx := context.Background()
	cluster := startCDCPostgres(ctx, t)

	cases := []struct {
		name, change, insert string
		rules                []models.MaskingRule
	}{
		{name: "column", change: "alter table users rename column email to contact",
			insert: "insert into users values (3, 'raw@corp.io', 'x')", rules: []models.MaskingRule{redactRule("public.users", "email")}},
		{name: "table", change: "alter table users rename to accounts",
			insert: "insert into accounts values (3, 'raw@corp.io', 'x')", rules: []models.MaskingRule{redactRule("public.users", "email")}},
		{name: "schema", change: "alter schema public rename to app",
			insert: "insert into app.users values (3, 'raw@corp.io', 'x')", rules: []models.MaskingRule{redactRule("public.users", "email")}},
		{name: "excluded", change: "alter table users rename to accounts",
			insert: "insert into accounts values (3, 'raw@corp.io', 'x')", rules: []models.MaskingRule{excludeRule("public.users")}},
	}

	for _, tc := range cases {
		for _, offline := range []bool{false, true} {
			name := "ruled_" + tc.name
			if offline {
				name += "_offline"
			}

			t.Run(name, func(t *testing.T) {
				src, dst := newPair(ctx, t, cluster, name, usersSetup...)
				cfg := cdcTestConfig(src, dst, name)
				cfg.MaskingConfig.Rules = tc.rules

				running := streamCDC(ctx, t, cfg)
				before := dst.list(publicTables)

				var err error

				switch offline {
				case true:
					running.stop()
					src.exec(tc.change, tc.insert)

					_, err = prepareCDC(ctx, t, cfg)
				default:
					src.exec(tc.change, tc.insert)

					err = running.ended(t)
				}

				require.ErrorIs(t, err, ErrRenameNotApplicable)
				assert.True(t, isPermanentError(err))
				assert.Equal(t, before, dst.list(publicTables), "the target keeps its tables")

				if len(before) > 0 {
					assert.Equal(t, "0", dst.scalar("select count(*)::text from users where email = 'raw@corp.io'"))
				}
			})
		}
	}
}

func TestARenameFollowedByTheRulesKeepsTheMaskedValues_Integration(t *testing.T) {
	ctx := context.Background()
	cluster := startCDCPostgres(ctx, t)
	src, dst := newPair(ctx, t, cluster, "rerule", usersSetup...)
	cfg := cdcTestConfig(src, dst, "rerule")
	cfg.MaskingConfig.Rules = []models.MaskingRule{maskRule("public.users", "email", models.TransformSaltedHash)}

	running := streamCDC(ctx, t, cfg)
	masked := dst.scalar("select email from users where id = 1")
	running.stop()

	src.exec("alter table users rename to accounts", "alter table accounts rename column email to contact",
		"insert into accounts values (3, 'a@corp.io', 'third')")

	_, err := prepareCDC(ctx, t, cfg)
	require.ErrorIs(t, err, ErrRenameNotApplicable)
	assert.Contains(t, err.Error(), "the rule of public.users.email is not on public.accounts.contact")

	updated := cdcTestConfig(src, dst, "rerule")
	updated.MaskingConfig.Rules = []models.MaskingRule{maskRule("public.accounts", "contact", models.TransformSaltedHash)}

	resumed := streamCDC(ctx, t, updated)

	resumed.waitFor(t, dst, "select count(*)::text from accounts", "3")
	assert.Equal(t, []string{masked, masked}, dst.list("select contact from accounts where id in (1, 3) order by id"),
		"a value masks as it did before the rename")
	assert.NotContains(t, strings.Join(resumed.consumer.Status().Alerts, "\n"), "it did not have before")
}

func TestRenamesInHierarchies_Integration(t *testing.T) {
	ctx := context.Background()
	cluster := startCDCPostgres(ctx, t)

	t.Run("a partitioned table, its partition and its column", func(t *testing.T) {
		src, dst := newPair(ctx, t, cluster, "ren_parts",
			"create table events (id int primary key, note text) partition by range (id)",
			"create table events_low partition of events for values from (0) to (100)",
			"insert into events values (1, 'first')")

		running := streamCDC(ctx, t, cdcTestConfig(src, dst, "ren_parts"))
		src.exec("alter table events rename to actions", "alter table events_low rename to actions_low",
			"alter table actions rename column note to memo", "insert into actions values (2, 'second')")

		running.waitFor(t, dst, "select id || ':' || memo from actions_low order by id", "1:first", "2:second")
		assert.Equal(t, []string{"actions", "actions_low"}, dst.list(publicTables))
	})

	t.Run("a column of an inheritance parent", func(t *testing.T) {
		setup := append([]string{"create table base (id int, note text)", "create table child (extra text) inherits (base)"},
			fullIdentity("base", "child")...)
		src, dst := newPair(ctx, t, cluster, "ren_inherit",
			append(setup, "insert into base values (1, 'first')", "insert into child values (2, 'second', 'x')")...)

		running := streamCDC(ctx, t, cdcTestConfig(src, dst, "ren_inherit"))
		src.exec("alter table base rename column note to memo", "insert into child values (3, 'third', 'y')")

		running.waitFor(t, dst, "select id || ':' || memo from child order by id", "2:second", "3:third")
		assert.Equal(t, []string{"1:first"}, dst.list("select id || ':' || memo from base"))
	})
}

func TestChangesWrittenBetweenRenamesWhileCDCIsDown_Integration(t *testing.T) {
	ctx := context.Background()
	cluster := startCDCPostgres(ctx, t)

	cases := []struct {
		name    string
		change  []string
		rows    string
		want    []string
		stopped bool
	}{
		{name: "a column renamed twice",
			change: []string{"alter table users rename column note to memo", "insert into users values (3, 'c', 'third')",
				"alter table users rename column memo to remark"},
			rows: "select id || ':' || remark from users order by id", want: []string{"1:first", "2:second", "3:third"}},
		{name: "a name taken by a new column",
			change: []string{"insert into users values (3, 'c', 'third')", "alter table users rename column note to old_note",
				"alter table users add column note text"},
			rows: "select id || ':' || old_note from users order by id", want: []string{"1:first", "2:second", "3:third"}},
		{name: "a column dropped and another renamed to its name",
			change: []string{"insert into users values (3, 'third', 'note')", "alter table users drop column note",
				"alter table users rename column email to note"},
			stopped: true},
		{name: "a column that can be a dropped or a new one",
			change: []string{"alter table users add column tmp text", "insert into users values (3, 'c', 'third', 'x')",
				"alter table users drop column tmp", "alter table users add column other text",
				"alter table users rename column note to memo"},
			stopped: true},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			name := "between_" + strconv.Itoa(i)
			src, dst := newPair(ctx, t, cluster, name, usersSetup...)
			cfg := cdcTestConfig(src, dst, name)

			streamCDC(ctx, t, cfg).stop()
			src.exec(tc.change...)

			if !tc.stopped {
				streamCDC(ctx, t, cfg).waitFor(t, dst, tc.rows, tc.want...)

				return
			}

			consumer, err := prepareCDC(ctx, t, cfg)
			if err == nil {
				err = consumer.Run(ctx)
			}

			require.ErrorIs(t, err, ErrRenameNotApplicable)
			assert.True(t, isPermanentError(err))
			assert.Equal(t, "2", dst.scalar("select count(*)::text from users"), "no row of an ambiguous layout is written")
		})
	}
}

func TestARenameOntoAnotherTargetTableStopsCDC_Integration(t *testing.T) {
	ctx := context.Background()
	cluster := startCDCPostgres(ctx, t)
	src, dst := newPair(ctx, t, cluster, "ren_taken", usersSetup...)
	dst.exec("create table accounts (id int)", "insert into accounts values (7)")

	running := streamCDC(ctx, t, cdcTestConfig(src, dst, "ren_taken"))
	src.exec("alter table users rename to accounts")

	err := running.ended(t)

	require.ErrorIs(t, err, ErrRenameNotApplicable)
	assert.Contains(t, err.Error(), "the target has another relation named public.accounts")
	assert.Equal(t, "2", dst.scalar("select count(*)::text from users"))
	assert.Equal(t, []string{"7"}, dst.list("select id::text from accounts"))
}

func TestARenameInATransactionThatIsHeld_Integration(t *testing.T) {
	ctx := context.Background()
	cluster := startCDCPostgres(ctx, t)
	src, dst := newPair(ctx, t, cluster, "ren_held", usersSetup...)
	cfg := cdcTestConfig(src, dst, "ren_held")
	cfg.MaskingConfig.NewColumnPolicy = models.NewColumnPolicyFailClosed

	running := streamCDC(ctx, t, cfg)
	src.exec("begin", "insert into users values (3, 'c', 'third')", "alter table users rename to accounts",
		"alter table accounts add column secret text", "insert into accounts values (4, 'd', 'fourth', 'raw')", "commit")

	require.ErrorIs(t, running.ended(t), ErrSnapshotPromotionHeld)
	assert.Equal(t, []string{"accounts"}, dst.list(publicTables), "the target follows the state, which names the new table")
	assert.Equal(t, "2", dst.scalar("select count(*)::text from accounts"))

	require.NoError(t, running.consumer.ApproveColumn(ctx, "public.accounts", "secret"))

	resumed := streamCDC(ctx, t, cfg)

	resumed.waitFor(t, dst, "select id || ':' || note from accounts order by id", "1:first", "2:second", "3:third", "4:fourth")
	assert.Equal(t, []string{"accounts"}, dst.list(publicTables))
}

func TestARefusedStartLeavesTheTargetAsItIs_Integration(t *testing.T) {
	ctx := context.Background()
	cluster := startCDCPostgres(ctx, t)
	const (
		storedState = "select state_json::text from _dblab_cdc.masking_state"
		renaming    = "select count(*)::text from pg_class where relname like 'dblab\\_cdc\\_renaming\\_%'"
		userColumns = "select column_name::text from information_schema.columns where table_schema = 'public' " +
			"and table_name = 'users' order by ordinal_position"
	)

	cases := []struct {
		name, slot, publication string
		forceResync             bool
		setup                   []string
		wantErr                 error
	}{
		{name: "another_slot", slot: "_b", wantErr: ErrTargetFollowsAnotherSlot},
		{name: "unrecorded_slot", slot: "_b", forceResync: true,
			setup: []string{"select pg_create_logical_replication_slot('%s', 'pgoutput')"}, wantErr: ErrSlotNotRecorded},
		{name: "no_replica_identity", publication: "_other_pub", setup: []string{"create table loose (v int)"},
			wantErr: ErrNoReplicaIdentity},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			name := "refused_" + tc.name
			src, dst := newPair(ctx, t, cluster, name, usersSetup...)
			cfg := cdcTestConfig(src, dst, name)

			streamCDC(ctx, t, cfg).stop()
			src.exec("alter table users rename to accounts", "alter table accounts rename column note to memo",
				"insert into accounts values (3, 'c', 'third')")

			refused := cdcTestConfig(src, dst, name+tc.slot)
			refused.PublicationName = name + tc.slot + "_pub" + tc.publication
			refused.ForceResync = tc.forceResync

			for _, stmt := range tc.setup {
				src.exec(strings.ReplaceAll(stmt, "%s", refused.SlotName))
			}

			before := dst.scalar(storedState)

			_, err := prepareCDC(ctx, t, refused)

			require.ErrorIs(t, err, tc.wantErr)
			assert.Equal(t, []string{"users"}, dst.list(publicTables), "the target keeps its table name")
			assert.Equal(t, []string{"id", "email", "note"}, dst.list(userColumns), "the target keeps its column names")
			assert.Equal(t, before, dst.scalar(storedState), "the masking state is not saved")
			assert.Equal(t, "0", dst.scalar(renaming))
			assert.Equal(t, "0", src.scalar("select count(*)::text from pg_publication where pubname = '"+refused.PublicationName+"'"))

			running := streamCDC(ctx, t, cfg)

			running.waitFor(t, dst, "select id || ':' || memo from accounts order by id", "1:first", "2:second", "3:third")
			assert.NotContains(t, dst.list(publicTables), "users")
		})
	}
}

func TestAHeldStartFollowsTheRenamesWhileCDCWasDown_Integration(t *testing.T) {
	ctx := context.Background()
	cluster := startCDCPostgres(ctx, t)
	src, dst := newPair(ctx, t, cluster, "held_offline", usersSetup...)
	cfg := cdcTestConfig(src, dst, "held_offline")
	cfg.MaskingConfig.NewColumnPolicy = models.NewColumnPolicyFailClosed

	running := streamCDC(ctx, t, cfg)
	src.exec("alter table users add column secret text", "insert into users values (3, 'c', 'third', 'raw')")
	require.ErrorIs(t, running.ended(t), ErrSnapshotPromotionHeld)

	src.exec("alter table users rename to accounts", "alter table accounts rename column note to memo")

	held, err := prepareCDC(ctx, t, cfg)

	require.NoError(t, err)
	assert.Equal(t, "held", held.Status().State)
	assert.Equal(t, []string{"accounts"}, dst.list(publicTables), "a held start renames the target")
	assert.Equal(t, "1", dst.scalar("select count(*)::text from information_schema.columns where table_name = 'accounts' "+
		"and column_name = 'memo'"))
	assert.Equal(t, "true", dst.scalar("select (state_json->'held_columns' ? 'public.accounts')::text from _dblab_cdc.masking_state"))

	require.NoError(t, held.ApproveColumn(ctx, "public.accounts", "secret"))
	held.closeConnections(ctx)

	resumed := streamCDC(ctx, t, cfg)

	resumed.waitFor(t, dst, "select id || ':' || memo from accounts order by id", "1:first", "2:second", "3:third")
	assert.Equal(t, []string{"accounts"}, dst.list(publicTables))
}
