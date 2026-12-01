//go:build integration
// +build integration

/*
2026 © Postgres.ai
*/

package logicalcdc

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

// inCatalogDiff switches cfg to catalog_diff mode without a catalog poll during the test.
func inCatalogDiff(cfg ConsumerConfig) ConsumerConfig {
	cfg.InstallDDLEventTrigger, cfg.DDLCaptureMode, cfg.CatalogPollInterval = false, DDLCaptureModeCatalogDiff, time.Hour

	return cfg
}

// ended waits for the stream to stop by itself and returns its error.
func (r *runningCDC) ended(t *testing.T) error {
	t.Helper()

	select {
	case <-r.done:
		return r.err
	case <-time.After(cdcTestWait):
		require.FailNow(t, "the stream did not stop")

		return nil
	}
}

func fullIdentity(tables ...string) []string {
	out := make([]string, len(tables))
	for i, table := range tables {
		out[i] = "alter table " + table + " replica identity full"
	}

	return out
}

func newPair(ctx context.Context, t *testing.T, cluster cdcCluster, name string, setup ...string) (*cdcDB, *cdcDB) {
	t.Helper()

	src := cluster.createDB(ctx, t, name+"_src")
	dst := cluster.createDB(ctx, t, name+"_dst")
	src.exec(setup...)

	return src, dst
}

var nestedPartitions = []string{
	"create table events (id int primary key, email text, note text) partition by range (id)",
	"create table events_mid partition of events for values from (0) to (100) partition by range (id)",
	"create table events_leaf partition of events_mid for values from (0) to (100)",
	"insert into events values (1, 'raw-email', 'raw-note')",
}

func TestRulesBelowThePartitionRootRefuseTheStart_Integration(t *testing.T) {
	ctx := context.Background()
	cluster := startCDCPostgres(ctx, t)

	cases := []struct {
		name, table string
		rule        models.MaskingRule
	}{
		{name: "leaf_rule", table: "public.events_leaf", rule: redactRule("public.events_leaf", "email")},
		{name: "leaf_exclude", table: "public.events_leaf", rule: excludeRule("public.events_leaf")},
		{name: "mid_rule", table: "public.events_mid", rule: redactRule("public.events_mid", "email")},
		{name: "mid_exclude", table: "public.events_mid", rule: excludeRule("public.events_mid")},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src, dst := newPair(ctx, t, cluster, tc.name, nestedPartitions...)
			cfg := cdcTestConfig(src, dst, tc.name)
			cfg.MaskingConfig.Rules = []models.MaskingRule{tc.rule}

			_, err := prepareCDC(ctx, t, cfg)

			require.ErrorIs(t, err, ErrRuleNotEnforceable)
			assert.Contains(t, err.Error(), tc.table+" (partition of public.events)")
			assert.True(t, isPermanentError(err))
			assert.Equal(t, "0", src.scalar(publicationCount))
			assert.Equal(t, "0", src.scalar("select count(*)::text from pg_replication_slots where slot_name = '"+tc.name+"'"))
			assert.Empty(t, dst.list("select tablename::text from pg_tables where schemaname = 'public'"))
		})
	}

	t.Run("an excluded root takes the rules below it", func(t *testing.T) {
		src, dst := newPair(ctx, t, cluster, "rootless", nestedPartitions...)
		src.exec("create table kept (id int primary key)")
		cfg := cdcTestConfig(src, dst, "rootless_slot")
		cfg.MaskingConfig.Rules = []models.MaskingRule{excludeRule("public.events"), redactRule("public.events_leaf", "email")}

		running := streamCDC(ctx, t, cfg)
		src.exec("insert into events values (2, 'raw-email', 'raw-note')", "insert into kept values (1)")

		running.waitFor(t, dst, "select count(*)::text from kept", "1")
		assert.Equal(t, []string{"kept"}, dst.list("select tablename::text from pg_tables where schemaname = 'public'"))
	})

	t.Run("a publication without publish_via_partition_root applies them on copy and stream", func(t *testing.T) {
		src, dst := newPair(ctx, t, cluster, "byleaf", nestedPartitions...)
		src.exec("create publication byleaf_slot_pub for all tables")
		cfg := cdcTestConfig(src, dst, "byleaf_slot")
		cfg.CreatePublication = false
		cfg.MaskingConfig.Rules = []models.MaskingRule{
			redactRule("public.events_mid", "note"), redactRule("public.events_leaf", "email")}

		running := streamCDC(ctx, t, cfg)
		src.exec("insert into events values (2, 'raw-email', 'raw-note')")

		running.waitFor(t, dst, "select id || ':' || email || ':' || note from events order by id",
			"1:[REDACTED]:[REDACTED]", "2:[REDACTED]:[REDACTED]")
	})
}

func TestAPartitionWithRulesStopsTheStream_Integration(t *testing.T) {
	ctx := context.Background()
	cluster := startCDCPostgres(ctx, t)

	partitioned := []string{
		"create table events (id int primary key, email text) partition by range (id)",
		"create table events_low partition of events for values from (0) to (100)",
		"create table archive (id int primary key, email text)",
		"insert into events values (1, 'copied')",
	}
	// the target has somewhere to put the rows of a partition the stream does not create there.
	target := []string{
		"create table events (id int primary key, email text) partition by range (id)",
		"create table events_low partition of events for values from (0) to (100)",
		"create table events_rest partition of events default",
		"create table archive (id int primary key, email text)",
	}
	attach := []string{
		"alter table events attach partition archive for values from (500) to (600)",
		"insert into events values (501, 'raw-value')",
	}
	created := []string{
		"create table events_new partition of events for values from (100) to (200)",
		"insert into events values (101, 'raw-value')",
	}
	switched := []string{
		"alter publication switched_pub set (publish_via_partition_root = true)",
		"insert into events values (2, 'raw-value')",
	}

	cases := []struct {
		name, rule, publication string
		catalogDiff             bool
		later                   []string
	}{
		{name: "created", rule: "public.events_new", later: created},
		{name: "created_diff", rule: "public.events_new", catalogDiff: true, later: created},
		{name: "attached", rule: "public.archive", later: attach},
		{name: "attached_diff", rule: "public.archive", catalogDiff: true, later: attach},
		{name: "switched", rule: "public.events_low", publication: "switched_pub", catalogDiff: true, later: switched},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src, dst := newPair(ctx, t, cluster, tc.name, partitioned...)
			dst.exec(target...)

			cfg := cdcTestConfig(src, dst, tc.name)
			cfg.RunInitialCopy = false
			cfg.MaskingConfig.Rules = []models.MaskingRule{redactRule(tc.rule, "email")}

			if tc.publication != "" {
				src.exec("create publication " + tc.publication + " for all tables")
				cfg.PublicationName, cfg.CreatePublication = tc.publication, false
			}

			if tc.catalogDiff {
				cfg = inCatalogDiff(cfg)
			}

			running := streamCDC(ctx, t, cfg)
			src.exec(tc.later...)

			err := running.ended(t)
			require.ErrorIs(t, err, ErrRuleNotEnforceable)
			assert.Contains(t, err.Error(), tc.rule)
			assert.Empty(t, dst.list("select email from events where email = 'raw-value'"))
		})
	}

	t.Run("attached and detached again before the stream replays it", func(t *testing.T) {
		src, dst := newPair(ctx, t, cluster, "detached", partitioned...)
		dst.exec(target...)

		cfg := cdcTestConfig(src, dst, "detached_slot")
		cfg.RunInitialCopy = false
		cfg.MaskingConfig.Rules = []models.MaskingRule{redactRule("public.archive", "email")}

		consumer, err := prepareCDC(ctx, t, cfg)
		require.NoError(t, err)
		src.exec(attach...)
		src.exec("alter table events detach partition archive")

		runCtx, cancel := context.WithTimeout(ctx, cdcTestWait)
		defer cancel()

		require.ErrorIs(t, consumer.Run(runCtx), ErrRuleNotEnforceable)
		assert.Empty(t, dst.list("select email from events where email = 'raw-value'"))
	})

	moved := []string{
		"create table moved (id int primary key, email text) partition by range (id)",
		"create table moved_leaf partition of moved for values from (500) to (600)",
	}
	// a row of moved_leaf is written through events while moved is attached to it, and moved is
	// detached again before the stream replays the row.
	movedAndBack := func(t *testing.T, db string, rule models.MaskingRule, catalogDiff bool) (*cdcDB, *cdcDB, *Consumer) {
		t.Helper()

		src, dst := newPair(ctx, t, cluster, db, append(moved, partitioned...)...)
		dst.exec(append(moved, target...)...)

		cfg := cdcTestConfig(src, dst, db)
		cfg.RunInitialCopy = false
		cfg.MaskingConfig.Rules = []models.MaskingRule{rule}

		if catalogDiff {
			cfg = inCatalogDiff(cfg)
		}

		consumer, err := prepareCDC(ctx, t, cfg)
		require.NoError(t, err)
		src.exec(
			"alter table events attach partition moved for values from (500) to (600)",
			"insert into events values (501, 'raw-value')",
			"alter table events detach partition moved",
		)

		return src, dst, consumer
	}

	for _, catalogDiff := range []bool{false, true} {
		for _, rule := range []models.MaskingRule{redactRule("public.moved", "email"), excludeRule("public.moved")} {
			name := fmt.Sprintf("a partitioned table with %s attached and detached again before the stream replays it, catalog_diff %t",
				rule.Transform, catalogDiff)
			t.Run(name, func(t *testing.T) {
				_, dst, consumer := movedAndBack(t, fmt.Sprintf("moved_%s_%t", rule.Transform, catalogDiff), rule, catalogDiff)

				runCtx, cancel := context.WithTimeout(ctx, cdcTestWait)
				defer cancel()

				err := consumer.Run(runCtx)
				require.ErrorIs(t, err, ErrRuleNotEnforceable)
				assert.Contains(t, err.Error(), "public.moved (above partition public.moved_leaf, published as public.events)")
				assert.Empty(t, dst.list("select email from events where email = 'raw-value'"))
			})
		}

		name := fmt.Sprintf("a partition dropped before the stream replays its rows is skipped, catalog_diff %t", catalogDiff)
		t.Run(name, func(t *testing.T) {
			db := fmt.Sprintf("dropped_leaf_%t", catalogDiff)
			src, dst, consumer := movedAndBack(t, db, redactRule("public.moved", "email"), catalogDiff)
			src.exec("drop table moved", "insert into events values (2, 'after')")

			runCDC(ctx, t, consumer).waitFor(t, dst, "select email from events order by id", "after")
		})
	}

	for _, catalogDiff := range []bool{false, true} {
		name := fmt.Sprintf("the partitioned table with rules is attached under a new one, catalog_diff %t", catalogDiff)
		t.Run(name, func(t *testing.T) {
			db := fmt.Sprintf("nested%t", catalogDiff)
			src, dst := newPair(ctx, t, cluster, db, partitioned...)
			cfg := cdcTestConfig(src, dst, db)
			cfg.MaskingConfig.Rules = []models.MaskingRule{redactRule("public.events", "email")}

			if catalogDiff {
				cfg = inCatalogDiff(cfg)
			}

			running := streamCDC(ctx, t, cfg)
			// the leaf has been announced in this session before its tree moves.
			src.exec("insert into events values (2, 'x')")
			running.waitFor(t, dst, "select count(*)::text from events", "2")
			src.exec(
				"create table bigger (id int primary key, email text) partition by range (id)",
				"alter table bigger attach partition events for values from (0) to (1000)",
				"insert into bigger values (3, 'raw-value')",
			)

			err := running.ended(t)
			require.ErrorIs(t, err, ErrRuleNotEnforceable)
			assert.Contains(t, err.Error(), "public.events (partition of public.bigger)")
			assert.Equal(t, []string{"2"}, dst.list("select count(*)::text from events"))
		})
	}

	t.Run("an excluded subtree is attached after its leaf was streamed, catalog_diff", func(t *testing.T) {
		subtree := []string{
			"create table moved (id int primary key, email text) partition by range (id)",
			"create table moved_leaf partition of moved for values from (500) to (600)",
		}
		src, dst := newPair(ctx, t, cluster, "subtree", append(subtree, partitioned...)...)
		cfg := inCatalogDiff(cdcTestConfig(src, dst, "subtree_slot"))
		cfg.MaskingConfig.Rules = []models.MaskingRule{redactRule("public.moved", "email")}

		running := streamCDC(ctx, t, cfg)
		src.exec("insert into moved values (501, 'raw-value')")
		running.waitFor(t, dst, "select email from moved", "[REDACTED]")
		src.exec("alter table events attach partition moved for values from (500) to (600)",
			"insert into events values (502, 'raw-value')")

		require.ErrorIs(t, running.ended(t), ErrRuleNotEnforceable)
		assert.Empty(t, dst.list("select email from events where email = 'raw-value'"))
	})
}

var inheritanceTree = []string{
	"create table people (id int, email text)",
	"create table staff (dept text) inherits (people)",
	"create table admins () inherits (staff)",
	"create table pa (x text)",
	"create table pb (y text)",
	"create table pc () inherits (pa, pb)",
	"create table logs (msg text)",
	"create table audit () inherits (logs)",
	"create table audit_deep () inherits (audit)",
	"create table g (z text)",
	"create table d1 () inherits (g)",
	"create table d2 () inherits (g)",
	"create table d3 () inherits (d1, d2)",
}

var inheritanceTables = []string{"people", "staff", "admins", "pa", "pb", "pc", "logs", "audit", "audit_deep", "g", "d1", "d2", "d3"}

func TestInheritedRulesReachEveryChild_Integration(t *testing.T) {
	ctx := context.Background()
	cluster := startCDCPostgres(ctx, t)
	src, dst := newPair(ctx, t, cluster, "tree", inheritanceTree...)
	src.exec(fullIdentity(inheritanceTables...)...)

	insert := func(id int) []string {
		return []string{
			fmt.Sprintf("insert into admins values (%d, 'raw-email', 'raw-dept')", id),
			fmt.Sprintf("insert into pc (x, y) values ('%d', 'raw-y')", id),
			"insert into audit_deep values ('raw-msg')",
			fmt.Sprintf("insert into d3 values ('raw-z%d')", id),
		}
	}
	src.exec(insert(1)...)

	cfg := cdcTestConfig(src, dst, "tree_slot")
	cfg.MaskingConfig.Rules = []models.MaskingRule{
		redactRule("public.people", "email"),
		{Table: "public.staff", Column: "email", Transform: models.TransformNullify},
		redactRule("public.staff", "dept"),
		redactRule("public.pb", "y"),
		redactRule("public.g", "z"),
		excludeRule("public.audit"),
	}

	running := streamCDC(ctx, t, cfg)
	src.exec(insert(2)...)

	running.waitFor(t, dst, "select id || ':' || coalesce(email, 'null') || ':' || dept from admins order by id",
		"1:null:[REDACTED]", "2:null:[REDACTED]")
	running.waitFor(t, dst, "select x || ':' || y from pc order by x", "1:[REDACTED]", "2:[REDACTED]")
	running.waitFor(t, dst, "select z from d3", "[REDACTED]", "[REDACTED]")
	assert.Empty(t, dst.list("select tablename::text from pg_tables where tablename in ('audit', 'audit_deep')"))
}

func TestRulesFromSeveralParentsNeedARuleOnTheChild_Integration(t *testing.T) {
	ctx := context.Background()
	cluster := startCDCPostgres(ctx, t)

	setup := append([]string{
		"create table pa (x text)", "create table pb (x text)", "create table pc () inherits (pa, pb)",
		"create table late (x text)",
	}, fullIdentity("pa", "pb", "pc", "late")...)
	rules := []models.MaskingRule{redactRule("public.pa", "x"), {Table: "public.pb", Column: "x", Transform: models.TransformNullify}}

	t.Run("the start is refused without one", func(t *testing.T) {
		src, dst := newPair(ctx, t, cluster, "both", setup...)
		cfg := cdcTestConfig(src, dst, "both_slot")
		cfg.MaskingConfig.Rules = rules

		_, err := prepareCDC(ctx, t, cfg)

		require.ErrorIs(t, err, ErrRuleNotEnforceable)
		assert.Contains(t, err.Error(), "public.pc.x (rules on public.pa and public.pb)")
	})

	t.Run("the rule of the child decides", func(t *testing.T) {
		src, dst := newPair(ctx, t, cluster, "own", setup...)
		src.exec("insert into pc values ('raw-x')")
		cfg := cdcTestConfig(src, dst, "own_slot")
		cfg.MaskingConfig.Rules = append([]models.MaskingRule{redactRule("public.pc", "x")}, rules...)

		running := streamCDC(ctx, t, cfg)
		src.exec("insert into pc values ('raw-x')")

		running.waitFor(t, dst, "select x from pc", "[REDACTED]", "[REDACTED]")
	})

	for _, catalogDiff := range []bool{false, true} {
		name := fmt.Sprintf("a second parent gained later stops the stream, catalog_diff %t", catalogDiff)
		t.Run(name, func(t *testing.T) {
			db := fmt.Sprintf("gained%t", catalogDiff)
			src, dst := newPair(ctx, t, cluster, db, setup...)
			src.exec("create table child () inherits (pa)", "alter table child replica identity full")
			cfg := cdcTestConfig(src, dst, db)
			cfg.MaskingConfig.Rules = rules[:1]
			cfg.MaskingConfig.Rules = append(cfg.MaskingConfig.Rules,
				models.MaskingRule{Table: "public.late", Column: "x", Transform: models.TransformNullify},
				redactRule("public.pc", "x"))

			if catalogDiff {
				cfg = inCatalogDiff(cfg)
			}

			running := streamCDC(ctx, t, cfg)
			src.exec("insert into child values ('raw-x')")
			running.waitFor(t, dst, "select x from child", "[REDACTED]")
			src.exec("alter table child inherit late", "insert into child values ('raw-x')")

			require.ErrorIs(t, running.ended(t), ErrRuleNotEnforceable)
			assert.Equal(t, []string{"[REDACTED]"}, dst.list("select x from child"))
		})
	}
}

func TestInheritanceChildrenKeepTheirOwnColumns_Integration(t *testing.T) {
	ctx := context.Background()
	cluster := startCDCPostgres(ctx, t)

	setup := append([]string{
		"create table vehicles (id int)",
		"create table cars (color text) inherits (vehicles)",
		"create table bikes () inherits (vehicles)",
		"insert into bikes values (1)",
	}, fullIdentity("vehicles", "cars", "bikes")...)
	addColumn := []string{"alter table bikes add column color text", "insert into bikes values (2, 'raw-color')"}

	cases := []struct {
		name, policy         string
		catalogDiff, offline bool
	}{
		{name: "auto"},
		{name: "auto_diff", catalogDiff: true},
		{name: "auto_offline", offline: true},
		{name: "closed", policy: models.NewColumnPolicyFailClosed},
		{name: "closed_diff", policy: models.NewColumnPolicyFailClosed, catalogDiff: true},
		{name: "closed_offline", policy: models.NewColumnPolicyFailClosed, offline: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src, dst := newPair(ctx, t, cluster, tc.name, setup...)
			cfg := cdcTestConfig(src, dst, tc.name)
			cfg.MaskingConfig.NewColumnPolicy = tc.policy

			if tc.catalogDiff {
				cfg = inCatalogDiff(cfg)
			}

			if tc.offline {
				require.NoError(t, startAndClose(ctx, t, cfg))
				src.exec(addColumn...)

				cfg.RunInitialCopy = false
			}

			running := streamCDC(ctx, t, cfg)
			if !tc.offline {
				src.exec(addColumn...)
			}

			if tc.policy == models.NewColumnPolicyFailClosed {
				require.ErrorIs(t, running.ended(t), ErrSnapshotPromotionHeld)
				assert.Equal(t, []string{"1"}, dst.list("select id::text from bikes"))

				return
			}

			running.waitFor(t, dst, "select (color <> 'raw-color')::text from bikes where id = 2", "true")
		})
	}
}

func TestReparentedTablesTakeTheRulesOfTheirNewParents_Integration(t *testing.T) {
	ctx := context.Background()
	cluster := startCDCPostgres(ctx, t)

	setup := append([]string{
		"create table base (secret text)",
		"create table mid (secret text)",
		"create table leaf () inherits (mid)",
	}, fullIdentity("base", "mid", "leaf")...)

	for _, catalogDiff := range []bool{false, true} {
		t.Run(fmt.Sprintf("a parent of the parent, catalog_diff %t", catalogDiff), func(t *testing.T) {
			db := fmt.Sprintf("reparent%t", catalogDiff)
			src, dst := newPair(ctx, t, cluster, db, setup...)
			cfg := cdcTestConfig(src, dst, db)
			cfg.MaskingConfig.Rules = []models.MaskingRule{redactRule("public.base", "secret")}

			if catalogDiff {
				cfg = inCatalogDiff(cfg)
			}

			running := streamCDC(ctx, t, cfg)
			src.exec("insert into leaf values ('before')")
			running.waitFor(t, dst, "select secret from leaf", "before")

			// neither the parent change nor the row sends a new relation message for leaf.
			src.exec("alter table mid inherit base", "insert into leaf values ('raw-secret')")

			running.waitFor(t, dst, "select secret from leaf order by secret collate \"C\"", "[REDACTED]", "before")
		})
	}

	t.Run("a child taken out of a ruled parent while down is new", func(t *testing.T) {
		src, dst := newPair(ctx, t, cluster, "leaving",
			"create table base (secret text)", "create table child () inherits (base)",
			"alter table base replica identity full", "alter table child replica identity full")
		cfg := cdcTestConfig(src, dst, "leaving_slot")
		cfg.MaskingConfig.Rules = []models.MaskingRule{redactRule("public.base", "secret")}

		require.NoError(t, startAndClose(ctx, t, cfg))
		src.exec("alter table child no inherit base", "insert into child values ('raw-secret')")

		cfg.RunInitialCopy = false
		running := streamCDC(ctx, t, cfg)

		running.waitFor(t, dst, "select (secret <> 'raw-secret')::text from child", "true")
		assert.Contains(t, running.consumer.Status().PendingResyncTables, "public.child")
	})
}
