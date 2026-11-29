/*
2026 © Postgres.ai
*/

package logicalcdc

import (
	"context"
	"encoding/binary"
	"strings"
	"testing"

	"github.com/jackc/pglogrepl"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

func plainTable(name string) models.TableSchema {
	return models.TableSchema{Schema: "public", Name: name, PrimaryKey: []string{"id"}, Columns: []models.ColumnSchema{{Name: "id", DataType: "bigint"}}}
}

func partitionedTable(name string) models.TableSchema {
	tbl := plainTable(name)
	tbl.IsPartitioned = true

	return tbl
}

// eventsPartition is a partition of the partitioned table public.events.
func eventsPartition(name string) models.TableSchema {
	tbl := plainTable(name)
	tbl.IsPartition = true
	tbl.ParentTable = "public.events"
	tbl.ImmediateParentSchema, tbl.ImmediateParentTable = "public", "events"

	return tbl
}

// catalogAnswers scripts the fake target catalog: outside foreign keys, target-only children, and
// which tables have rows.
func catalogAnswers(refs, children [][]any, withRows map[string]bool) func(string, []any) [][]any {
	return func(sql string, _ []any) [][]any {
		switch {
		case strings.Contains(sql, "con.contype = 'f'"):
			return refs
		case strings.Contains(sql, "pg_catalog.pg_inherits"):
			return children
		case strings.HasPrefix(sql, "select exists (select 1 from "):
			for table, has := range withRows {
				if strings.Contains(sql, table) {
					return [][]any{{has}}
				}
			}

			return [][]any{{false}}
		}

		return nil
	}
}

func TestPlanTruncateNamesExactlyTheEmptiedTables(t *testing.T) {
	events, p1, p2 := partitionedTable("events"), eventsPartition("events_p1"), eventsPartition("events_p2")
	localPart := targetOnlyChild{parent: "public.events", child: [2]string{"public", "events_local"}}

	cases := []struct {
		name       string
		members    []models.TableSchema
		targetOnly []targetOnlyChild
		want       string
	}{
		{"plain tables are named with only", []models.TableSchema{plainTable("users"), plainTable("orders")}, nil,
			`truncate table only "public"."users", only "public"."orders" restart identity`},
		{"a partitioned table whose target partitions are all copied is named itself", []models.TableSchema{events, p1, p2}, nil,
			`truncate table "public"."events" restart identity`},
		{"a target-only partition leaves the root out and names the copied partitions", []models.TableSchema{events, p1, p2},
			[]targetOnlyChild{localPart}, `truncate table only "public"."events_p1", only "public"."events_p2" restart identity`},
		{"an inheritance parent and child are each named with only",
			[]models.TableSchema{plainTable("base"), {Schema: "public", Name: "base_child", ParentTable: "public.base"}}, nil,
			`truncate table only "public"."base", only "public"."base_child" restart identity`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, buildTruncateSQL(planTruncate(tc.members, tc.targetOnly).targets, truncateOptRestart))
		})
	}
}

func TestTruncateCopiedTablesEmptiesOnlyWhatTheCopyFills(t *testing.T) {
	ctx := context.Background()
	members := []models.TableSchema{plainTable("users"), partitionedTable("events"), eventsPartition("events_p1")}

	t.Run("a target table outside the copy that references a copied one stops it before anything is emptied", func(t *testing.T) {
		fake := &fakeTargetExec{answer: catalogAnswers([][]any{{"public", "audit_local", "public", "users"}}, nil, nil)}

		err := truncateCopiedTables(ctx, fake, members)
		require.ErrorIs(t, err, ErrTruncateBlocked)
		assert.True(t, isPermanentError(err))
		assert.Contains(t, err.Error(), "public.audit_local references public.users")
		assert.Contains(t, err.Error(), "drop or detach those foreign keys, or empty those tables yourself")
		assert.Empty(t, fake.queries)
	})

	t.Run("a target-only partition with rows stops the copy and is named", func(t *testing.T) {
		children := [][]any{{"public", "events", "public", "events_local"}}
		fake := &fakeTargetExec{answer: catalogAnswers(nil, children, map[string]bool{`"events_local"`: true})}

		err := truncateCopiedTables(ctx, fake, members)
		require.ErrorIs(t, err, ErrTruncateBlocked)
		assert.True(t, isPermanentError(err))
		assert.Contains(t, err.Error(), "public.events_local under public.events")
		assert.Contains(t, err.Error(), "DETACH PARTITION")
		assert.Empty(t, fake.queries)
	})

	t.Run("an empty target-only partition is left alone", func(t *testing.T) {
		children := [][]any{{"public", "events", "public", "events_local"}}
		fake := &fakeTargetExec{answer: catalogAnswers(nil, children, nil)}

		require.NoError(t, truncateCopiedTables(ctx, fake, members))
		assert.Equal(t, []string{`truncate table only "public"."users", only "public"."events_p1" restart identity`}, fake.queries)
	})

	t.Run("without target-only tables the partitioned table is named itself", func(t *testing.T) {
		fake := &fakeTargetExec{}

		require.NoError(t, truncateCopiedTables(ctx, fake, members))
		assert.Equal(t, []string{`truncate table "public"."events", only "public"."users" restart identity`}, fake.queries)
		assert.Len(t, fake.reads, 2, "the foreign keys and the children are looked up first")
	})
}

func streamTruncateMessage(option uint8, relIDs ...uint32) []byte {
	b := binary.BigEndian.AppendUint32([]byte{'T'}, uint32(len(relIDs)))
	b = append(b, option)

	for _, id := range relIDs {
		b = binary.BigEndian.AppendUint32(b, id)
	}

	return b
}

func TestStreamTruncateEmptiesOnlyTheTablesTheSourceTruncated(t *testing.T) {
	schema := &models.DatabaseSchema{Tables: []models.TableSchema{
		plainTable("base"), {Schema: "public", Name: "base_child", ParentTable: "public.base", PrimaryKey: []string{"id"},
			Columns: []models.ColumnSchema{{Name: "id", DataType: "bigint"}}},
		partitionedTable("events"), eventsPartition("events_p1"), eventsPartition("events_p2"),
	}}
	ctx := context.Background()
	cfg := &models.MaskingConfig{Version: "1", SaltEnv: "SALT"}

	relate := func(t *testing.T, c *Consumer) {
		t.Helper()

		for id, name := range map[uint32]string{1: "base", 2: "events"} {
			_, err := c.handleWALData(ctx, nil, pglogrepl.XLogData{WALData: encodeRelation(id, name, 'd', []string{"id"}, map[string]bool{"id": true})})
			require.NoError(t, err)
		}
	}

	cases := []struct {
		name     string
		children [][]any
		relIDs   []uint32
		want     string
	}{
		{"an inheritance parent truncated alone leaves its children", nil, []uint32{1}, `truncate table only "public"."base"`},
		{"a partitioned table is named itself when the target has only its partitions", nil, []uint32{2}, `truncate table "public"."events"`},
		{"a target-only partition is left alone", [][]any{{"public", "events", "public", "events_local"}}, []uint32{2},
			`truncate table only "public"."events_p1", only "public"."events_p2"`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, fake := newFakeTargetConsumer(t, cfg, schema)
			fake.answer = catalogAnswers(nil, tc.children, nil)
			relate(t, c)

			_, err := c.handleWALData(ctx, nil, pglogrepl.XLogData{WALData: streamTruncateMessage(truncateOptCascade, tc.relIDs...)})
			require.NoError(t, err)
			assert.Equal(t, []string{tc.want}, fake.queries)
		})
	}

	t.Run("a target table outside the truncate that references a truncated one stops the stream", func(t *testing.T) {
		c, fake := newFakeTargetConsumer(t, cfg, schema)
		fake.answer = catalogAnswers([][]any{{"public", "audit_local", "public", "base"}}, nil, nil)
		relate(t, c)

		_, err := c.handleWALData(ctx, nil, pglogrepl.XLogData{WALData: streamTruncateMessage(0, 1)})
		require.ErrorIs(t, err, ErrStreamTruncateBlocked)
		assert.True(t, isPermanentError(err))
		assert.Contains(t, err.Error(), "public.audit_local references public.base")
		assert.Contains(t, err.Error(), "add the referencing tables to the publication")
		assert.Contains(t, err.Error(), "POST /cdc/start")
		assert.Empty(t, fake.queries)
	})
}
