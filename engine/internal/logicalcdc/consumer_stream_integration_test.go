//go:build integration
// +build integration

/*
2026 © Postgres.ai
*/

package logicalcdc

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAResumeAfterALostAcknowledgementAppliesNoRowTwice_Integration(t *testing.T) {
	ctx := context.Background()
	cluster := startCDCPostgres(ctx, t)
	src, dst := newPair(ctx, t, cluster, "lostack",
		"create table keyed (id int primary key)", "create table loose (v int)", "alter table loose replica identity full")
	cfg := cdcTestConfig(src, dst, "lostack")

	consumer, err := NewConsumer(cfg, nil)
	require.NoError(t, err)
	t.Cleanup(func() { consumer.closeConnections(context.Background()) })

	// the replication connection goes away right after the target commits, before the commit is acknowledged.
	hook := &queryHook{match: "commit", atEnd: true, run: func() {
		assert.NoError(t, consumer.replConn.Close(context.Background()))
	}}

	require.NoError(t, consumer.Prepare(ctx))

	targetCfg := consumer.targetConnCfg.Copy()
	targetCfg.Tracer = hook
	require.NoError(t, consumer.targetConn.Close(ctx))
	consumer.targetConn = cluster.connectConfig(ctx, t, targetCfg)

	src.exec("begin", "insert into keyed values (1)", "insert into loose values (1)", "commit")

	require.Error(t, consumer.Run(ctx))
	require.True(t, hook.fired)
	require.Equal(t, []string{"1"}, dst.list("select id::text from keyed"))

	applied := dst.scalar("select applied_lsn from _dblab_cdc.checkpoint")
	require.Equal(t, "t", src.scalar("select (confirmed_flush_lsn < '"+applied+"')::text::char(1) from pg_replication_slots "+
		"where slot_name = 'lostack'"), "the source did not hear of the commit")

	resumed := streamCDC(ctx, t, cfg)
	src.exec("insert into keyed values (2)", "insert into loose values (2)")

	resumed.waitFor(t, dst, "select id::text from keyed order by id", "1", "2")
	assert.Equal(t, []string{"1", "2"}, dst.list("select v::text from loose order by v"))
}
