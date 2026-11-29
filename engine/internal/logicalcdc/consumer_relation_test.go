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

func insertWire(relID uint32, vals ...string) []byte {
	ptrs := make([]*string, len(vals))
	for i := range vals {
		ptrs[i] = &vals[i]
	}

	return append(binary.BigEndian.AppendUint32([]byte{'I'}, relID), append([]byte{'N'}, encodeNullableTuple(ptrs)...)...)
}

func commitAt(lsn uint64) []byte {
	wire := make([]byte, 1+1+8+8+8)
	wire[0] = 'C'
	binary.BigEndian.PutUint64(wire[10:18], lsn)

	return wire
}

func liveUsers(oid uint32) *models.DatabaseSchema {
	return &models.DatabaseSchema{Tables: []models.TableSchema{{Schema: "public", Name: "users", PrimaryKey: []string{"id"}, OID: oid,
		Columns: []models.ColumnSchema{{Name: "id", DataType: "bigint", AttNum: 1}, {Name: "email", DataType: "text", AttNum: 2}}}}}
}

func TestBacklogValuesOfADroppedColumnAreNeverEvaluated(t *testing.T) {
	ctx := context.Background()

	for _, policy := range []string{models.NewColumnPolicyFailClosed, models.NewColumnPolicyAutoObfuscate} {
		t.Run(policy, func(t *testing.T) {
			cfg := &models.MaskingConfig{Version: "1", SaltEnv: "SALT", NewColumnPolicy: policy}
			c, fake := newFakeTargetConsumer(t, cfg, liveUsers(100))

			for _, wal := range [][]byte{
				encodeRelation(100, "users", 'd', []string{"id", "email", "ssn"}, map[string]bool{"id": true}),
				insertWire(100, "1", "a@corp.io", "123-45-6789"),
			} {
				_, err := c.handleWALData(ctx, nil, pglogrepl.XLogData{WALData: wal})
				require.NoError(t, err)
			}

			assert.False(t, c.pipeline.IsHeld(), "a value of a dropped column is not drift")

			snap := c.pipeline.ExportState()
			assert.NotContains(t, snap.DynamicRules["public.users"], "ssn", "no rule is inferred for a dropped column")
			assert.NotContains(t, snap.HeldColumns["public.users"], "ssn")

			require.Len(t, fake.queries, 1)
			assert.NotContains(t, fake.queries[0], "ssn")
			assert.NotContains(t, fake.args[0], "123-45-6789")
		})
	}
}

func TestBacklogChangesOfADroppedTableAreSkipped(t *testing.T) {
	ctx := context.Background()

	for _, policy := range []string{models.NewColumnPolicyFailClosed, models.NewColumnPolicyAutoObfuscate} {
		t.Run(policy, func(t *testing.T) {
			cfg := &models.MaskingConfig{Version: "1", SaltEnv: "SALT", NewColumnPolicy: policy}
			c, fake := newFakeTargetConsumer(t, cfg, liveUsers(100))

			for _, wal := range [][]byte{
				encodeRelation(7, "legacy_contacts", 'd', []string{"id", "phone"}, map[string]bool{"id": true}),
				append([]byte{'B'}, make([]byte, 20)...),
				insertWire(7, "1", "+1-555-0100"),
				commitAt(0x42),
			} {
				_, err := c.handleWALData(ctx, nil, pglogrepl.XLogData{WALData: wal})
				require.NoError(t, err)
			}

			assert.False(t, c.pipeline.IsHeld())
			assert.NotContains(t, c.pipeline.ExportState().DynamicRules, "public.legacy_contacts")

			for _, q := range fake.queries {
				assert.NotContains(t, q, "legacy_contacts", "nothing is written for a table the source dropped")
			}

			st := c.Status()
			assert.Empty(t, st.PendingResyncTables, "the table exists only on the target")
			assert.Contains(t, strings.Join(st.Alerts, "\n"), "source table public.legacy_contacts before it was dropped are skipped")
		})
	}
}

func TestBacklogChangesOfARecreatedTableAreSkippedAndCounted(t *testing.T) {
	ctx := context.Background()
	cfg := &models.MaskingConfig{Version: "1", SaltEnv: "SALT", NewColumnPolicy: models.NewColumnPolicyFailClosed}
	c, fake := newFakeTargetConsumer(t, cfg, liveUsers(200))

	for _, wal := range [][]byte{
		encodeRelation(100, "users", 'd', []string{"id", "email"}, map[string]bool{"id": true}),
		append([]byte{'B'}, make([]byte, 20)...),
		insertWire(100, "1", "a@corp.io"),
	} {
		_, err := c.handleWALData(ctx, nil, pglogrepl.XLogData{WALData: wal})
		require.NoError(t, err)
	}

	require.Len(t, fake.queries, 1)
	assert.Contains(t, fake.queries[0], "insert into _dblab_cdc.divergence")
	assert.Equal(t, []any{"public.users", int64(0), int64(1)}, fake.args[0])
	assert.Empty(t, c.Status().PendingResyncTables, "the count joins the view when its transaction commits")

	_, err := c.handleWALData(ctx, nil, pglogrepl.XLogData{WALData: commitAt(0x42)})
	require.NoError(t, err)

	st := c.Status()
	assert.Equal(t, []string{"public.users"}, st.PendingResyncTables)
	assert.Contains(t, strings.Join(st.Alerts, "\n"), "1 change(s) written to source table public.users before it was dropped and created again")
	assert.False(t, c.pipeline.IsHeld())
}

func TestAttnumsDiffer(t *testing.T) {
	tbl := liveUsers(100).Tables[0]

	cases := []struct {
		name string
		live map[string]int
		want bool
	}{
		{"same columns and attnums", map[string]int{"id": 1, "email": 2}, false},
		{"column dropped and added again", map[string]int{"id": 1, "email": 3}, true},
		{"column added", map[string]int{"id": 1, "email": 2, "note": 3}, true},
		{"column dropped", map[string]int{"id": 1}, true},
		{"column renamed", map[string]int{"id": 1, "mail": 2}, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, attnumsDiffer(tbl, tc.live))
		})
	}
}

func TestRelationStalenessComparesTheRelationIDWithTheLiveOID(t *testing.T) {
	c, _ := newFakeTargetConsumer(t, &models.MaskingConfig{Version: "1", SaltEnv: "SALT"}, liveUsers(200))

	cases := []struct {
		name          string
		table         string
		relID         uint32
		stale, recrea bool
	}{
		{"live table", "public.users", 200, false, false},
		{"table dropped and created again", "public.users", 100, true, true},
		{"table dropped", "public.gone", 300, true, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stale, recreated := c.relationStaleness(tc.table, tc.relID)
			assert.Equal(t, tc.stale, stale)
			assert.Equal(t, tc.recrea, recreated)
		})
	}

	assert.True(t, c.relationRequiresSchemaSync("public.users", &pglogrepl.RelationMessage{RelationID: 100}),
		"a relation id that is not the cached oid reads the schema again")
}
