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

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const remainingRows = "select k::text || ':' || qty from t order by qty, k::text"

func TestAKeylessFullIdentityChangeTakesTheExactRow_Integration(t *testing.T) {
	ctx := context.Background()
	cluster := startCDCPostgres(ctx, t)

	// rows are inserted in order and the change aims at the last one, so a match that ignores k takes the first.
	cases := []struct {
		name, column string
		types        []string
		values       [3]string
	}{
		{name: "varchar", column: "varchar(10)", values: [3]string{"alice", "bob", "carol"}},
		{name: "bpchar", column: "char(10)", values: [3]string{"alice", "bob", "carol"}},
		{name: "array", column: "text[]", values: [3]string{"{alice}", "{bob}", "{carol}"}},
		{name: "varchar_array", column: "varchar(10)[]", values: [3]string{"{a}", "{b}", "{a,b}"}},
		{name: "enum", column: "mood", types: []string{"create type mood as enum ('a', 'b', 'c')"}, values: [3]string{"a", "b", "c"}},
		{name: "range", column: "int4range", values: [3]string{"[1,2)", "[2,3)", "[3,4)"}},
		{name: "multirange", column: "int4multirange", values: [3]string{"{[1,2)}", "{[2,3)}", "{[3,4)}"}},
		{name: "cidr", column: "cidr", values: [3]string{"10.0.0.0/8", "11.0.0.0/8", "12.0.0.0/8"}},
		{name: "json", column: "json", values: [3]string{`{"a":1}`, `{"a":2}`, `{"a":3}`}},
		{name: "xml", column: "xml", values: [3]string{"<a/>", "<b/>", "<c/>"}},
		{name: "point", column: "point", values: [3]string{"(1,1)", "(2,2)", "(3,3)"}},
		{name: "box_of_equal_area", column: "box", values: [3]string{"(1,1),(0,0)", "(2,2),(1,1)", "(3,3),(2,2)"}},
		{name: "composite", column: "pair", types: []string{"create type pair as (a int, b json)"},
			values: [3]string{`(1,)`, `(2,)`, `(3,"{}")`}},
		{name: "domain_over_varchar", column: "code", types: []string{"create domain code as varchar(5)"},
			values: [3]string{"a", "b", "c"}},
		{name: "citext_case", column: "public.citext", types: []string{"create extension citext"},
			values: [3]string{"Carol", "CAROL", "carol"}},
		{name: "numeric_scale", column: "numeric", values: [3]string{"1.000", "1.00", "1.0"}},
		{name: "interval_spelling", column: "interval", values: [3]string{"30 days", "1 mon", "720:00:00"}},
		{name: "float_sign", column: "float8", values: [3]string{"0", "5", "-0"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setup := append(append([]string{}, tc.types...), "create table t (k "+tc.column+", qty int)",
				"alter table t replica identity full")
			src, dst := newPair(ctx, t, cluster, "exact_"+tc.name, setup...)
			dst.exec(tc.types...)

			for _, value := range tc.values {
				src.exec("insert into t values ('" + value + "', 1)")
			}

			want := src.list("select k::text || ':1' from (select k, ctid from t order by ctid limit 2) s order by k::text")

			running := streamCDC(ctx, t, cdcTestConfig(src, dst, "exact_"+tc.name))
			src.exec("delete from t where ctid = (select max(ctid) from t)")

			running.waitFor(t, dst, "select count(*)::text from t", "2")
			assert.ElementsMatch(t, want, dst.list(remainingRows), "the first two rows stay")

			src.exec("update t set qty = 2 where ctid = (select max(ctid) from t)")

			running.waitFor(t, dst, "select count(*)::text from t where qty = 2", "1")
			assert.ElementsMatch(t, src.list(remainingRows), dst.list(remainingRows))
			assert.Zero(t, running.consumer.Status().RowsNotFound)
		})
	}
}

func TestAKeylessPartitionedFullIdentityChangeTakesOneRow_Integration(t *testing.T) {
	ctx := context.Background()
	cluster := startCDCPostgres(ctx, t)
	src, dst := newPair(ctx, t, cluster, "ctid_parts",
		"create table events (id int, note text) partition by range (id)",
		"create table events_low partition of events for values from (0) to (10)",
		"create table events_high partition of events for values from (10) to (20)",
		"alter table events replica identity full",
		"alter table events_low replica identity full",
		"alter table events_high replica identity full",
		// both rows are the first tuple of their partition, so they share a ctid.
		"insert into events values (1, 'low'), (11, 'high')",
	)

	running := streamCDC(ctx, t, cdcTestConfig(src, dst, "ctid_parts"))
	src.exec("update events set note = 'low again' where id = 1")

	running.waitFor(t, dst, "select id || ':' || note from events order by id", "1:low again", "11:high")

	src.exec("delete from events where id = 11")

	running.waitFor(t, dst, "select id || ':' || note from events order by id", "1:low again")
	require.Zero(t, running.consumer.Status().RowsNotFound)
}

func TestAKeylessChangeFindsItsMaskedRow_Integration(t *testing.T) {
	ctx := context.Background()
	cluster := startCDCPostgres(ctx, t)

	types := []string{"create type mood as enum ('low', 'high')"}
	src, dst := newPair(ctx, t, cluster, "masked_rows", append(types,
		"create table t (n int, email text, code char(40), score numeric(10,2), at timestamptz(0), m mood, ratio real, "+
			"tags text[], doc json, flag boolean)",
		"alter table t replica identity full",
		"insert into t values (1, 'a@corp.io', 'x', 1.5, '2026-03-04 05:06:07+03', 'low', 0.25, '{a}', '{}', true)",
		"insert into t values (2, null, null, null, null, null, null, null, null, null)",
	)...)
	dst.exec(types...)

	cfg := cdcTestConfig(src, dst, "masked_rows")
	cfg.MaskingConfig.Rules = []models.MaskingRule{
		{Table: "public.t", Column: "email", Transform: models.TransformFormatPreservingEmail},
		{Table: "public.t", Column: "code", Transform: models.TransformRedact},
	}

	for _, column := range []string{"score", "at", "m", "ratio", "tags", "doc", "flag"} {
		cfg.MaskingConfig.Rules = append(cfg.MaskingConfig.Rules, maskRule("public.t", column, models.TransformAutoObfuscate))
	}

	running := streamCDC(ctx, t, cfg)
	src.exec("insert into t values (3, 'c@corp.io', 'y', 2.25, '2026-01-01', 'high', 7, '{b}', '{\"a\":1}', false)",
		"update t set n = n + 10", "delete from t where n = 11", "delete from t where n = 13")

	running.waitFor(t, dst, "select n::text from t order by n", "12")
	assert.Zero(t, running.consumer.Status().RowsNotFound)
}

func TestAKeylessChangeBindsEveryColumnType_Integration(t *testing.T) {
	ctx := context.Background()
	cluster := startCDCPostgres(ctx, t)

	columns := []string{"seq int"}
	names := []string{"seq"}
	values := []string{"1"}

	for _, form := range textForms {
		columns = append(columns, form.column+" "+form.columnType)
		names = append(names, form.column)
		values = append(values, "'"+form.value+"'")
	}

	insert := "insert into t (" + strings.Join(names, ", ") + ") values (" + strings.Join(values, ", ") + ")"
	src, dst := newPair(ctx, t, cluster, "every_type", "create table t ("+strings.Join(columns, ", ")+")",
		"alter table t replica identity full", insert)

	running := streamCDC(ctx, t, cdcTestConfig(src, dst, "every_type"))
	src.exec(insert, "update t set seq = 2 where ctid = (select max(ctid) from t)", "delete from t where seq = 1")

	running.waitFor(t, dst, "select seq::text from t", "2")
	assert.Zero(t, running.consumer.Status().RowsNotFound)
}
