//go:build integration
// +build integration

/*
2026 © Postgres.ai
*/

package logicalcdc

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

func TestTheFirstRelationMessageSeesARecreatedColumn_Integration(t *testing.T) {
	ctx := context.Background()
	cluster := startCDCPostgres(ctx, t)

	plain := []string{"create table t (id int primary key, note text)"}
	partitioned := []string{
		"create table t (id int primary key, note text) partition by range (id)",
		"create table t_low partition of t for values from (0) to (100)",
	}
	child := []string{
		"create table base (id int)", "create table t (note text) inherits (base)",
		"alter table base replica identity full", "alter table t replica identity full",
	}

	cases := []struct {
		name, policy string
		setup        []string
	}{
		{name: "auto", setup: plain},
		{name: "closed", policy: models.NewColumnPolicyFailClosed, setup: plain},
		{name: "auto_partitioned", setup: partitioned},
		{name: "closed_partitioned", policy: models.NewColumnPolicyFailClosed, setup: partitioned},
		{name: "auto_child", setup: child},
		{name: "closed_child", policy: models.NewColumnPolicyFailClosed, setup: child},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src, dst := newPair(ctx, t, cluster, tc.name, tc.setup...)
			src.exec("insert into t (id, note) values (1, 'copied')")

			cfg := inCatalogDiff(cdcTestConfig(src, dst, tc.name))
			cfg.MaskingConfig.NewColumnPolicy = tc.policy

			running := streamCDC(ctx, t, cfg)
			// the session has seen no change of t, so the next message of it is its first one.
			src.exec("alter table t drop column note", "alter table t add column note text",
				"insert into t (id, note) values (2, 'raw-note')")

			if tc.policy == models.NewColumnPolicyFailClosed {
				require.ErrorIs(t, running.ended(t), ErrSnapshotPromotionHeld)
				require.Equal(t, []string{"1"}, dst.list("select id::text from t"))

				return
			}

			running.waitFor(t, dst, "select (note is distinct from 'raw-note')::text from t where id = 2", "true")
		})
	}
}
