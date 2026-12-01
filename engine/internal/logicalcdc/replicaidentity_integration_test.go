//go:build integration
// +build integration

/*
2026 © Postgres.ai
*/

package logicalcdc

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const publicationCount = "select count(*)::text from pg_publication"

func TestPublicationNeedsReplicaIdentity_Integration(t *testing.T) {
	ctx := context.Background()
	cluster := startCDCPostgres(ctx, t)

	t.Run("a table without a usable replica identity refuses the publication and stays writable", func(t *testing.T) {
		src := cluster.createDB(ctx, t, "ri_src")
		dst := cluster.createDB(ctx, t, "ri_dst")

		src.exec(
			"create table keyed (id int primary key)",
			"create table keyless (v int)",
			"create table nothing_identity (id int primary key)",
			"alter table nothing_identity replica identity nothing",
			"create table deferred (id int primary key deferrable)",
			"create table parted (id int, v int) partition by range (id)",
			"create table parted_leaf partition of parted for values from (0) to (10)",
			"create table dropped_index (id int not null)",
			"create unique index dropped_index_key on dropped_index (id)",
			"alter table dropped_index replica identity using index dropped_index_key",
			"drop index dropped_index_key",
			"insert into keyless values (1)",
		)

		_, err := prepareCDC(ctx, t, cdcTestConfig(src, dst, "ri_slot"))
		require.Error(t, err)

		for _, table := range []string{"keyless", "nothing_identity", "deferred", "parted_leaf", "dropped_index"} {
			assert.Contains(t, err.Error(), "public."+table)
		}

		assert.NotContains(t, err.Error(), "public.keyed")
		require.ErrorIs(t, err, ErrNoReplicaIdentity)
		assert.True(t, isPermanentError(err), "retrying cannot add a replica identity")
		assert.Equal(t, "0", src.scalar(publicationCount))
		assert.Equal(t, "0", src.scalar("select count(*)::text from pg_replication_slots where slot_name = 'ri_slot'"))
		src.exec("update keyless set v = 2", "delete from keyless")
	})

	t.Run("an identity on every table lets the publication be created", func(t *testing.T) {
		src := cluster.createDB(ctx, t, "riok_src")
		dst := cluster.createDB(ctx, t, "riok_dst")

		src.exec(
			"create table keyed (id int primary key)",
			"create table whole (v int)",
			"alter table whole replica identity full",
			"create unlogged table scratch (v int)",
			"create table parted (id int primary key) partition by range (id)",
			"create table parted_leaf partition of parted for values from (0) to (10)",
		)

		_, err := prepareCDC(ctx, t, cdcTestConfig(src, dst, "riok_slot"))
		require.NoError(t, err)
		assert.Equal(t, "1", src.scalar(publicationCount+" where pubname = 'riok_slot_pub'"))
	})

	t.Run("a keyless table created after the publication is reported in alerts", func(t *testing.T) {
		src := cluster.createDB(ctx, t, "rilate_src")
		dst := cluster.createDB(ctx, t, "rilate_dst")

		src.exec("create table keyed (id int primary key)")

		running := streamCDC(ctx, t, cdcTestConfig(src, dst, "rilate_slot"))
		src.exec("create table late_keyless (v int)")

		reported := func() bool {
			return strings.Contains(strings.Join(running.consumer.Status().Alerts, "\n"), "public.late_keyless")
		}

		require.Eventually(t, reported, cdcTestWait, cdcTestTick, "alerts: %q", running.consumer.Status().Alerts)

		src.exec("alter table late_keyless add primary key (v)")

		require.Eventually(t, func() bool { return !reported() }, cdcTestWait, cdcTestTick,
			"alerts: %q", running.consumer.Status().Alerts)
	})

	t.Run("a start on an existing publication reports the tables it breaks", func(t *testing.T) {
		src := cluster.createDB(ctx, t, "riold_src")
		dst := cluster.createDB(ctx, t, "riold_dst")

		src.exec("create table keyless (v int)", "create publication riold_slot_pub for all tables")

		consumer, err := prepareCDC(ctx, t, cdcTestConfig(src, dst, "riold_slot"))
		require.NoError(t, err, "nothing is created, so the start is not refused")
		assert.Contains(t, strings.Join(consumer.Status().Alerts, "\n"), "public.keyless")
	})
}
