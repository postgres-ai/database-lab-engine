/*
2026 © Postgres.ai
*/

package logicalcdc

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pglogrepl"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/internal/masking"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

func boolPtr(v bool) *bool { return &v }

func TestBuildRelationInfoReplicaIdentityFullAndDecodeTuple(t *testing.T) {
	relMsg := &pglogrepl.RelationMessage{
		RelationID:      42,
		Namespace:       "public",
		RelationName:    "profiles",
		ReplicaIdentity: replicaIdentByteFull,
		Columns: []*pglogrepl.RelationMessageColumn{
			{Flags: 1, Name: "id", DataType: 20},
			{Flags: 1, Name: "email", DataType: 25},
			{Flags: 1, Name: "bio", DataType: 25},
			{Flags: 1, Name: "prefs", DataType: 114},
			{Flags: 1, Name: "avatar", DataType: 17},
		},
	}

	// table with a primary key under replica identity full: the primary key finds the row.
	metaWithPK := buildTableMeta(models.TableSchema{
		Schema:     "public",
		Name:       "profiles",
		PrimaryKey: []string{"id"},
		Columns: []models.ColumnSchema{
			{Name: "id", DataType: "bigint", SupportsEquality: boolPtr(true)},
			{Name: "email", DataType: "text", SupportsEquality: boolPtr(true)},
			{Name: "prefs", DataType: "json", SupportsEquality: boolPtr(false)},
		},
	})

	rel := buildRelationInfo(relMsg, metaWithPK)
	assert.Equal(t, []string{"id"}, metaWithPK.UniqueCols)
	assert.Equal(t, []string{"id"}, rel.IdentityColumns)
	assert.False(t, rel.SingleRow)
	assert.True(t, rel.NonComparableCols["prefs"])

	// table without a primary key under replica identity full: every column of the old row finds the row.
	metaNoPK := buildTableMeta(models.TableSchema{
		Schema: "public",
		Name:   "profiles",
		Columns: []models.ColumnSchema{
			{Name: "id", DataType: "bigint", SupportsEquality: boolPtr(true)},
			{Name: "prefs", DataType: "json", SupportsEquality: boolPtr(false)},
		},
	})
	relNoPK := buildRelationInfo(relMsg, metaNoPK)
	assert.Empty(t, metaNoPK.UniqueCols)
	assert.Equal(t, []string{"id", "email", "bio", "prefs", "avatar"}, relNoPK.IdentityColumns)
	assert.True(t, relNoPK.SingleRow)

	tuple := &pglogrepl.TupleData{
		ColumnNum: 5,
		Columns: []*pglogrepl.TupleDataColumn{
			{DataType: pglogrepl.TupleDataTypeText, Data: []byte("101")},
			{DataType: pglogrepl.TupleDataTypeText, Data: []byte("alice@example.com")},
			{DataType: pglogrepl.TupleDataTypeToast},
			{DataType: pglogrepl.TupleDataTypeNull},
			{DataType: pglogrepl.TupleDataTypeBinary, Data: []byte{0xde, 0xad}},
		},
	}

	decoded, err := decodeTupleData(rel, tuple)
	require.NoError(t, err)
	assert.Equal(t, "101", decoded.Values["id"])
	assert.Equal(t, "alice@example.com", decoded.Values["email"])
	assert.Equal(t, []byte{0xde, 0xad}, decoded.Values["avatar"])
	assert.Nil(t, decoded.Values["prefs"])
	assert.True(t, decoded.UnchangedToast["bio"])
	_, hasBioVal := decoded.Values["bio"]
	assert.False(t, hasBioVal)
}

func TestBuildInsertSQLGeneratedAndIdentityAlways(t *testing.T) {
	q, args, err := buildInsertSQL(
		"public",
		"items",
		map[string]any{"id": "10", "label": "masked", "full_label": "computed"},
		map[string]bool{"full_label": true},
		map[string]bool{"id": true},
	)
	require.NoError(t, err)
	// no on conflict clause: a colliding row fails instead of overwriting the one on the target.
	assert.Equal(t, `insert into "public"."items" ("id", "label") overriding system value values ($1, $2)`, q)
	assert.Equal(t, []any{"10", "masked"}, args)

	qNoPK, argsNoPK, err := buildInsertSQL("public", "logs", map[string]any{"msg": "hi"}, nil, nil)
	require.NoError(t, err)
	assert.Equal(t, `insert into "public"."logs" ("msg") values ($1)`, qNoPK)
	assert.Equal(t, []any{"hi"}, argsNoPK)
}

func TestBuildUpdateAndDeleteSkipToastGeneratedIdentityAndNonComparable(t *testing.T) {
	q, args, err := buildUpdateSQL(
		"public",
		"profiles",
		map[string]any{"id": "20", "email": "new@masked.invalid", "bio": "skip-toast", "full_label": "skip-gen"},
		map[string]any{"id": "10", "prefs": `{"a":1}`},
		[]string{"id"},
		map[string]bool{"bio": true},
		map[string]bool{"full_label": true},
		map[string]bool{"id": true},
		map[string]bool{"prefs": true},
		nil,
		false,
	)
	require.NoError(t, err)
	assert.Equal(t, `update "public"."profiles" set "email" = $1 where "id" = $2`, q)
	assert.Equal(t, []any{"new@masked.invalid", "10"}, args)

	delQ, delArgs, err := buildDeleteSQL(
		"public",
		"profiles",
		map[string]any{"id": "99", "prefs": `{"a":1}`, "tenant_id": nil},
		[]string{"id"},
		map[string]bool{"prefs": true},
		nil,
		false,
	)
	require.NoError(t, err)
	assert.Equal(t, `delete from "public"."profiles" where "id" = $1`, delQ)
	assert.Equal(t, []any{"99"}, delArgs)

	profileColumns := map[string]targetColumn{
		"id": {DataType: "bigint"}, "prefs": {DataType: "json"}, "tenant_id": {DataType: "integer"},
	}
	join := ` where dblab_row.tableoid = dblab_match.tableoid and dblab_row.ctid = dblab_match.ctid`

	// a whole-row match compares the stored image of every column, uses = only where the type has it,
	// and changes one tuple of one partition.
	wholeDelQ, wholeDelArgs, err := buildDeleteSQL(
		"public",
		"profiles",
		map[string]any{"id": "99", "prefs": `{"a":1}`, "tenant_id": nil},
		[]string{"id", "prefs", "tenant_id"},
		map[string]bool{"prefs": true},
		profileColumns,
		true,
	)
	require.NoError(t, err)
	assert.Equal(t, `with dblab_match as (select tableoid, ctid from "public"."profiles" where "id" = $1 and "tenant_id" is null and `+
		`pg_catalog.record_image_eq(row("id", "prefs", "tenant_id"), row($2::bigint, $3::json, null::integer)) limit 1) `+
		`delete from "public"."profiles" as dblab_row using dblab_match`+join, wholeDelQ)
	assert.Equal(t, []any{"99", "99", `{"a":1}`}, wholeDelArgs)

	_, _, err = buildDeleteSQL("public", "profiles", map[string]any{"other": "1"}, []string{"other"}, nil, profileColumns, true)
	require.ErrorContains(t, err, "the target has no column other")

	noteColumns := map[string]targetColumn{"body": {DataType: "text"}}
	noteMatch := `with dblab_match as (select tableoid, ctid from "public"."notes" where "body" = $%d and ` +
		`pg_catalog.record_image_eq(row("body"), row($%d::text)) limit 1) `

	// a PK-less REPLICA IDENTITY FULL table changes one of the rows that are alike.
	singleUpdQ, singleUpdArgs, err := buildUpdateSQL(
		"public",
		"notes",
		map[string]any{"body": "updated"},
		map[string]any{"body": "dup"},
		[]string{"body"},
		nil, nil, nil, nil, noteColumns,
		true,
	)
	require.NoError(t, err)
	assert.Equal(t, fmt.Sprintf(noteMatch, 2, 3)+`update "public"."notes" as dblab_row set "body" = $1 from dblab_match`+join,
		singleUpdQ)
	assert.Equal(t, []any{"updated", "dup", "dup"}, singleUpdArgs)

	singleDelQ, singleDelArgs, err := buildDeleteSQL(
		"public",
		"notes",
		map[string]any{"body": "dup"},
		[]string{"body"},
		nil, noteColumns,
		true,
	)
	require.NoError(t, err)
	assert.Equal(t, fmt.Sprintf(noteMatch, 1, 2)+`delete from "public"."notes" as dblab_row using dblab_match`+join, singleDelQ)
	assert.Equal(t, []any{"dup", "dup"}, singleDelArgs)

	// an = operator outside pg_catalog is named with its schema.
	extQ, _, err := buildDeleteSQL("public", "nodes", map[string]any{"path": "a.b", "n": "1"}, []string{"path", "n"},
		nil, map[string]targetColumn{"path": {DataType: "public.ltree", OperatorSchema: "public"}}, false)
	require.NoError(t, err)
	assert.Equal(t, `delete from "public"."nodes" where "path" operator("public".=) $1 and "n" = $2`, extQ)
}

func TestBuildDDLSQLHelpersPreserveOriginalCase(t *testing.T) {
	tbl := models.TableSchema{
		Schema:     "App",
		Name:       "Users",
		PrimaryKey: []string{"id"},
		Columns: []models.ColumnSchema{
			{Name: "id", DataType: "bigint", Nullable: false},
			{Name: "email", DataType: "text", Nullable: false},
			{Name: "secret", DataType: "text", Nullable: false},
			{Name: "computed", DataType: "text", Nullable: true, Generated: true},
		},
	}

	assert.Equal(t, `create schema if not exists "App"`, buildCreateSchemaSQL("App"))
	assert.Empty(t, buildCreateSchemaSQL("public"))
	assert.Equal(
		t,
		`create table if not exists "App"."Users" ("id" bigint not null, "email" text not null, primary key ("id"))`,
		buildCreateTableSQL(tbl, map[string]bool{"secret": true}),
	)

	partParent := models.TableSchema{
		Schema:        "public",
		Name:          "events",
		IsPartitioned: true,
		PartitionKey:  "RANGE (created_day)",
		PrimaryKey:    []string{"id", "created_day"},
		Columns: []models.ColumnSchema{
			{Name: "id", DataType: "bigint", Nullable: false},
			{Name: "created_day", DataType: "date", Nullable: false},
		},
	}
	assert.Equal(
		t,
		`create table if not exists "public"."events" ("id" bigint not null, "created_day" date not null, primary key ("id", "created_day")) partition by RANGE (created_day)`,
		buildCreateTableSQL(partParent, nil),
	)

	partChild := models.TableSchema{
		Schema:                "public",
		Name:                  "events_2026_12",
		IsPartition:           true,
		ImmediateParentSchema: "public",
		ImmediateParentTable:  "events",
		PartitionBound:        "FOR VALUES FROM ('2026-12-01') TO ('2027-01-01')",
	}
	assert.Equal(
		t,
		`create table if not exists "public"."events_2026_12" partition of "public"."events" FOR VALUES FROM ('2026-12-01') TO ('2027-01-01')`,
		buildCreateTableSQL(partChild, nil),
	)

	assert.Equal(t, `alter table "App"."Users" add column if not exists "note" text`, buildAddColumnSQL("App", "Users", models.ColumnSchema{Name: "note", DataType: "text"}))
	assert.Equal(t, `alter table "App"."Users" drop column if exists "note"`, buildDropColumnSQL("App", "Users", "note"))
	assert.Equal(t, `alter table "App"."Users" alter column "score" type numeric using "score"::numeric`, buildAlterColumnTypeSQL("App", "Users", "score", "numeric"))
	assert.Equal(t, `drop table if exists "App"."Users"`, buildDropTableSQL("App", "Users"))
}

func TestPartitionRuleAndExclusionInheritance(t *testing.T) {
	cfg := &models.MaskingConfig{
		Version:         "1",
		SaltEnv:         "DBLAB_TEST_SALT",
		NewColumnPolicy: models.NewColumnPolicyFailClosed,
		Rules: []models.MaskingRule{
			{Table: "public.events", Column: "actor_email", Transform: models.TransformFormatPreservingEmail, Domain: "masked.invalid"},
			{Table: "public.events", Column: "secret_tok", Transform: models.TransformDropColumn},
			{Table: "public.raw_events", Transform: models.TransformExcludeTable},
		},
	}

	schema := &models.DatabaseSchema{
		Tables: []models.TableSchema{
			{Schema: "public", Name: "events", IsPartitioned: true, Columns: []models.ColumnSchema{
				{Name: "id", DataType: "bigint"}, {Name: "actor_email", DataType: "text"}, {Name: "secret_tok", DataType: "text"},
			}},
			{Schema: "public", Name: "events_2026_11", IsPartition: true, ParentTable: "public.events", Columns: []models.ColumnSchema{
				{Name: "id", DataType: "bigint"}, {Name: "actor_email", DataType: "text"}, {Name: "secret_tok", DataType: "text"},
			}},
			{Schema: "public", Name: "raw_events", IsPartitioned: true, Columns: []models.ColumnSchema{{Name: "id", DataType: "bigint"}}},
			{Schema: "public", Name: "raw_events_2026_11", IsPartition: true, ParentTable: "public.raw_events", Columns: []models.ColumnSchema{{Name: "id", DataType: "bigint"}}},
		},
	}

	eng, err := masking.NewEngine(cfg, "part-salt")
	require.NoError(t, err)

	pipe, err := NewPipeline(cfg, eng, schema, nil, DDLCaptureModeEventTrigger)
	require.NoError(t, err)

	// Leaf partition must inherit root email masking and drop_column identically to root.
	rootRes, err := pipe.ProcessInitialRow("public.events", map[string]any{"id": "1", "actor_email": "alice@corp.io", "secret_tok": "raw"})
	require.NoError(t, err)
	leafRes, err := pipe.ProcessCDCEvent(CDCEvent{
		Operation: OpInsert,
		Table:     "public.events_2026_11",
		NewRow:    map[string]any{"id": "1", "actor_email": "alice@corp.io", "secret_tok": "raw"},
	})
	require.NoError(t, err)
	assert.Equal(t, rootRes.MaskedNewRow["actor_email"], leafRes.MaskedNewRow["actor_email"])
	assert.Contains(t, leafRes.MaskedNewRow["actor_email"], "@masked.invalid")
	_, hasSecret := leafRes.MaskedNewRow["secret_tok"]
	assert.False(t, hasSecret, "drop_column on root must drop column on partition leaf")

	// Leaf partition of excluded root must be excluded on both initial copy and CDC.
	exclInit, err := pipe.ProcessInitialRow("public.raw_events_2026_11", map[string]any{"id": "1"})
	require.NoError(t, err)
	assert.True(t, exclInit.Excluded)

	exclCDC, err := pipe.ProcessCDCEvent(CDCEvent{Operation: OpInsert, Table: "public.raw_events_2026_11", NewRow: map[string]any{"id": "1"}})
	require.NoError(t, err)
	assert.True(t, exclCDC.Excluded)
}

func TestPipelineStateSurvivesRestartAutoObfuscateAndFailClosed(t *testing.T) {
	baseSchema := &models.DatabaseSchema{
		Tables: []models.TableSchema{
			{Schema: "public", Name: "users", Columns: []models.ColumnSchema{
				{Name: "id", DataType: "bigint"},
				{Name: "email", DataType: "text"},
			}},
		},
	}

	driftedSchema := &models.DatabaseSchema{
		Tables: []models.TableSchema{
			{Schema: "public", Name: "users", Columns: []models.ColumnSchema{
				{Name: "id", DataType: "bigint"},
				{Name: "email", DataType: "text"},
				{Name: "loyalty_note", DataType: "text", Nullable: true},
				{Name: "checked_at", DataType: "timestamp with time zone", Nullable: true},
				{Name: "is_vip", DataType: "boolean", Nullable: true},
				{Name: "ext_uid", DataType: "uuid", Nullable: true},
				{Name: "score", DataType: "numeric", Nullable: true},
				{Name: "meta", DataType: "jsonb", Nullable: true},
			}},
		},
	}

	// 1. auto_obfuscate: drifted columns of varied PG types get type-safe dynamic rules and stay masked after restart.
	autoCfg := &models.MaskingConfig{
		Version: "1", SaltEnv: "SALT", NewColumnPolicy: models.NewColumnPolicyAutoObfuscate,
		Rules: []models.MaskingRule{{Table: "public.users", Column: "email", Transform: models.TransformFormatPreservingEmail}},
	}
	eng1, err := masking.NewEngine(autoCfg, "restart-salt")
	require.NoError(t, err)
	pipe1, err := NewPipeline(autoCfg, eng1, baseSchema, nil, DDLCaptureModeEventTrigger)
	require.NoError(t, err)

	_, _, err = pipe1.HandleSchemaSnapshot(driftedSchema)
	require.NoError(t, err)

	persisted := pipe1.ExportState()

	// Simulate restart: new Pipeline initialized against live driftedSchema, then restored from _dblab_cdc.pipeline_state.
	eng2, err := masking.NewEngine(autoCfg, "restart-salt")
	require.NoError(t, err)
	pipe2, err := NewPipeline(autoCfg, eng2, driftedSchema, nil, DDLCaptureModeEventTrigger)
	require.NoError(t, err)
	pipe2.RestoreState(persisted)

	res, err := pipe2.ProcessCDCEvent(CDCEvent{
		Operation: OpInsert,
		Table:     "public.users",
		NewRow: map[string]any{
			"id": "5", "email": "eve@corp.io", "loyalty_note": "offline-note",
			"checked_at": "2026-11-27T10:00:00Z", "is_vip": "true",
			"ext_uid": "11111111-1111-1111-1111-111111111111", "score": "99.5", "meta": `{"secret":"yes"}`,
		},
	})
	require.NoError(t, err)
	assert.NotEqual(t, "offline-note", res.MaskedNewRow["loyalty_note"])
	assert.NotEmpty(t, res.MaskedNewRow["loyalty_note"])
	assert.NotEqual(t, "2026-11-27T10:00:00Z", res.MaskedNewRow["checked_at"])
	assert.Contains(t, res.MaskedNewRow["checked_at"], "T")
	_, isBool := res.MaskedNewRow["is_vip"].(bool)
	assert.True(t, isBool)
	assert.NotEqual(t, "11111111-1111-1111-1111-111111111111", res.MaskedNewRow["ext_uid"])
	_, isFloat := res.MaskedNewRow["score"].(float64)
	assert.True(t, isFloat)
	assert.Contains(t, res.MaskedNewRow["meta"], `"obfuscated"`)

	// 2. fail_closed: hold persists across restart and blocks rows until ApproveColumn is called.
	fcCfg := &models.MaskingConfig{
		Version: "1", SaltEnv: "SALT", NewColumnPolicy: models.NewColumnPolicyFailClosed,
		Rules: []models.MaskingRule{{Table: "public.users", Column: "email", Transform: models.TransformFormatPreservingEmail}},
	}
	fcSchema := &models.DatabaseSchema{
		Tables: []models.TableSchema{{Schema: "public", Name: "users", Columns: []models.ColumnSchema{
			{Name: "id", DataType: "bigint"}, {Name: "email", DataType: "text"}, {Name: "ssn_unmapped", DataType: "text", Nullable: true},
		}}},
	}

	engFC1, err := masking.NewEngine(fcCfg, "fc-salt")
	require.NoError(t, err)
	pipeFC1, err := NewPipeline(fcCfg, engFC1, baseSchema, nil, DDLCaptureModeEventTrigger)
	require.NoError(t, err)
	_, _, err = pipeFC1.HandleSchemaSnapshot(fcSchema)
	require.NoError(t, err)
	require.True(t, pipeFC1.IsHeld())

	fcState := pipeFC1.ExportState()

	engFC2, err := masking.NewEngine(fcCfg, "fc-salt")
	require.NoError(t, err)
	pipeFC2, err := NewPipeline(fcCfg, engFC2, fcSchema, nil, DDLCaptureModeEventTrigger)
	require.NoError(t, err)
	pipeFC2.RestoreState(fcState)

	assert.True(t, pipeFC2.IsHeld())
	_, err = pipeFC2.ProcessCDCEvent(CDCEvent{
		Operation: OpInsert, Table: "public.users",
		NewRow: map[string]any{"id": "6", "email": "frank@corp.io", "ssn_unmapped": "123-45-6789"},
	})
	require.ErrorIs(t, err, ErrSnapshotPromotionHeld)

	pipeFC2.ApproveColumn("public.users", "ssn_unmapped")
	assert.False(t, pipeFC2.IsHeld())
}

type fakeTargetExec struct {
	mu      sync.Mutex
	queries []string
	args    [][]any
	noRows  bool
	reads   []string
	answer  func(sql string, args []any) [][]any
	// affected overrides the row count of a statement when it is above zero.
	affected int
	// fail returns the error a statement fails with, nil to run it.
	fail func(sql string) error
}

// Query records a catalog read and answers it with the rows answer returns, none by default.
func (f *fakeTargetExec) Query(_ context.Context, sql string, args ...any) (pgx.Rows, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.reads = append(f.reads, sql)

	var data [][]any
	if f.answer != nil {
		data = f.answer(sql, args)
	}

	return &fakeRows{data: data, pos: -1}, nil
}

// fakeRows is a pgx.Rows over fixed values, scanned into *string, *bool and *int destinations.
type fakeRows struct {
	data [][]any
	pos  int
	err  error
}

func (r *fakeRows) Close()                                       {}
func (r *fakeRows) Err() error                                   { return r.err }
func (r *fakeRows) CommandTag() pgconn.CommandTag                { return pgconn.NewCommandTag("SELECT") }
func (r *fakeRows) FieldDescriptions() []pgconn.FieldDescription { return nil }
func (r *fakeRows) RawValues() [][]byte                          { return nil }
func (r *fakeRows) Conn() *pgx.Conn                              { return nil }
func (r *fakeRows) TypeMap() *pgtype.Map                         { return nil }
func (r *fakeRows) Values() ([]any, error)                       { return r.data[r.pos], nil }

func (r *fakeRows) Next() bool {
	r.pos++

	return r.pos < len(r.data)
}

func (r *fakeRows) Scan(dest ...any) error {
	row := r.data[r.pos]
	if len(row) != len(dest) {
		return fmt.Errorf("fake row has %d values, scan wants %d", len(row), len(dest))
	}

	for i, d := range dest {
		switch v := d.(type) {
		case *string:
			*v = row[i].(string)
		case *bool:
			*v = row[i].(bool)
		case *int:
			*v = row[i].(int)
		default:
			return fmt.Errorf("fake rows cannot scan into %T", d)
		}
	}

	return nil
}

func (f *fakeTargetExec) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.queries = append(f.queries, sql)
	f.args = append(f.args, args)

	if f.fail != nil {
		if err := f.fail(sql); err != nil {
			return pgconn.CommandTag{}, err
		}
	}

	rows := 1
	if f.noRows {
		rows = 0
	}

	if f.affected > 0 {
		rows = f.affected
	}

	verb := strings.ToUpper(strings.Fields(sql)[0])
	if verb == "INSERT" {
		return pgconn.NewCommandTag(fmt.Sprintf("INSERT 0 %d", rows)), nil
	}

	return pgconn.NewCommandTag(fmt.Sprintf("%s %d", verb, rows)), nil
}

func encodeRelationWire(relID uint32, schema, table string, cols []string) []byte {
	var b []byte
	b = append(b, 'R')
	b = binary.BigEndian.AppendUint32(b, relID)
	b = append(b, schema...)
	b = append(b, 0)
	b = append(b, table...)
	b = append(b, 0, 'd')
	b = binary.BigEndian.AppendUint16(b, uint16(len(cols)))

	for i, c := range cols {
		flags := byte(0)
		if i == 0 {
			flags = 1
		}
		b = append(b, flags)
		b = append(b, c...)
		b = append(b, 0)
		b = binary.BigEndian.AppendUint32(b, 25)
		b = binary.BigEndian.AppendUint32(b, 0xffffffff)
	}

	return b
}

func encodeTupleWire(vals []string) []byte {
	var b []byte
	b = binary.BigEndian.AppendUint16(b, uint16(len(vals)))
	for _, v := range vals {
		b = append(b, 't')
		b = binary.BigEndian.AppendUint32(b, uint32(len(v)))
		b = append(b, v...)
	}

	return b
}

func TestHandleWALDataScriptedBeginInsertUpdateDeleteCommit(t *testing.T) {
	cfg := &models.MaskingConfig{
		Version: "1", SaltEnv: "SALT",
		Rules: []models.MaskingRule{
			{Table: "public.users", Column: "email", Transform: models.TransformFormatPreservingEmail, Domain: "masked.invalid"},
		},
	}
	schema := &models.DatabaseSchema{
		Tables: []models.TableSchema{{
			Schema: "public", Name: "users", PrimaryKey: []string{"id"},
			Columns: []models.ColumnSchema{{Name: "id", DataType: "bigint"}, {Name: "email", DataType: "text"}},
		}},
	}

	c, err := NewConsumer(ConsumerConfig{
		SourceDSN: "postgres://src", TargetDSN: "postgres://dst",
		MaskingConfig: cfg, MaskingSalt: "wal-salt",
	}, nil)
	require.NoError(t, err)

	pipe, err := NewPipeline(cfg, c.engine, schema, c.guard, DDLCaptureModeEventTrigger)
	require.NoError(t, err)
	c.pipeline = pipe
	c.indexSchema(schema)

	fake := &fakeTargetExec{}
	c.targetOverride = fake

	ctx := context.Background()

	// Relation
	_, err = c.handleWALData(ctx, nil, pglogrepl.XLogData{WALData: encodeRelationWire(100, "public", "users", []string{"id", "email"})})
	require.NoError(t, err)

	// Begin
	beginWire := append([]byte{'B'}, make([]byte, 20)...)
	_, err = c.handleWALData(ctx, nil, pglogrepl.XLogData{WALData: beginWire})
	require.NoError(t, err)

	// Insert
	insWire := []byte{'I'}
	insWire = binary.BigEndian.AppendUint32(insWire, 100)
	insWire = append(insWire, 'N')
	insWire = append(insWire, encodeTupleWire([]string{"1", "alice@corp.io"})...)
	_, err = c.handleWALData(ctx, nil, pglogrepl.XLogData{WALStart: pglogrepl.LSN(0x10), WALData: insWire})
	require.NoError(t, err)

	// Before Commit, eventsApplied must still be 0.
	assert.Equal(t, int64(0), c.Status().EventsApplied)

	// Commit with TransactionEndLSN = 0x42
	commitWire := make([]byte, 1+1+8+8+8)
	commitWire[0] = 'C'
	binary.BigEndian.PutUint64(commitWire[2:10], 0x40)
	binary.BigEndian.PutUint64(commitWire[10:18], 0x42)
	_, err = c.handleWALData(ctx, nil, pglogrepl.XLogData{WALData: commitWire})
	require.NoError(t, err)

	st := c.Status()
	assert.Equal(t, int64(1), st.EventsApplied)
	assert.Equal(t, pglogrepl.LSN(0x42).String(), st.AppliedLSN)
	require.Len(t, fake.queries, 1)
	assert.Contains(t, fake.queries[0], `insert into "public"."users"`)
	assert.Contains(t, fake.args[0][0], "@masked.invalid")
}

func TestDecideStartActionBranches(t *testing.T) {
	// inputs: hasCheckpoint, slotExists, createSlot, runInitialCopy, forceResync, copyPending, explicitStartLSN, followsOtherSlot.
	cases := []struct {
		name       string
		in         startInputs
		wantAction startAction
		wantErr    error
	}{
		{"missing slot with checkpoint fails closed", startInputs{true, false, true, false, false, false, false, false}, startActionFailSlotLost, ErrSlotLostResyncRequired},
		{"resume existing checkpoint and slot", startInputs{true, true, true, true, false, false, false, false}, startActionResume, nil},
		{"unrecorded slot is not dropped for a copy",
			startInputs{false, true, true, true, false, false, false, false}, startActionFailUnrecorded, ErrSlotNotRecorded},
		{"unrecorded slot is not dropped by force_resync",
			startInputs{false, true, true, true, true, false, false, false}, startActionFailUnrecorded, ErrSlotNotRecorded},
		{"unrecorded slot is not dropped by force_resync without a copy",
			startInputs{false, true, true, false, true, false, false, false}, startActionFailUnrecorded, ErrSlotNotRecorded},
		{"unrecorded slot is not taken over with create_slot",
			startInputs{false, true, true, false, false, false, false, false}, startActionFailUnrecorded, ErrSlotNotRecorded},
		{"force resync without create_slot uses the slot as is",
			startInputs{false, true, false, false, true, false, false, false}, startActionUseExistingRaw, nil},
		{"new slot name on a target with state needs force resync",
			startInputs{false, false, true, true, false, false, false, true}, startActionFailOtherSlot, ErrTargetFollowsAnotherSlot},
		{"new slot name without a copy needs force resync",
			startInputs{false, false, true, false, false, false, false, true}, startActionFailOtherSlot, ErrTargetFollowsAnotherSlot},
		{"pre-created slot on a target with state needs force resync",
			startInputs{false, true, false, false, false, false, false, true}, startActionFailOtherSlot, ErrTargetFollowsAnotherSlot},
		{"earlier slot is not resumed after another one",
			startInputs{true, true, true, true, false, false, false, true}, startActionFailOtherSlot, ErrTargetFollowsAnotherSlot},
		{"overtaken pending copy needs force resync",
			startInputs{false, true, true, true, false, true, false, true}, startActionFailOtherSlot, ErrTargetFollowsAnotherSlot},
		{"force resync copies over the other slot's state",
			startInputs{false, false, true, true, true, false, false, true}, startActionCreateAndCopy, nil},
		{"force resync without a copy moves to a new slot",
			startInputs{false, false, true, false, true, false, false, true}, startActionCreateNoCopy, nil},
		{"force resync returns to an earlier slot",
			startInputs{true, true, true, true, true, false, false, true}, startActionRecreateCopy, nil},
		{"start_lsn names the position whatever the target follows",
			startInputs{false, true, false, false, false, false, true, true}, startActionExplicitLSN, nil},
		{"fresh slot with initial copy", startInputs{false, false, true, true, false, false, false, false}, startActionCreateAndCopy, nil},
		{"fresh slot without copy", startInputs{false, false, true, false, false, false, false, false}, startActionCreateNoCopy, nil},
		{"force resync drops and recreates existing slot", startInputs{true, true, true, true, true, false, false, false}, startActionRecreateCopy, nil},
		{"force resync without copy recreates the slot only", startInputs{true, true, true, false, true, false, false, false}, startActionRecreateNoCopy, nil},
		{"force resync creates missing slot for copy", startInputs{true, false, true, true, true, false, false, false}, startActionCreateAndCopy, nil},
		{"missing slot without create_slot fails permanently", startInputs{false, false, false, true, false, false, false, false}, startActionFailNoSlot, ErrSlotMissing},
		{"force resync with missing slot and no create_slot fails permanently", startInputs{true, false, false, true, true, false, false, false}, startActionFailNoSlot, ErrSlotMissing},
		{"missing slot with checkpoint stays slot lost without create_slot", startInputs{true, false, false, false, false, false, false, false}, startActionFailSlotLost, ErrSlotLostResyncRequired},
		{"existing slot without create_slot is used as is", startInputs{false, true, false, false, false, false, false, false}, startActionUseExistingRaw, nil},
		{"existing slot without checkpoint never copies without a snapshot", startInputs{false, true, false, true, false, false, false, false}, startActionFailCopyNeedsSlot, ErrCopyNeedsNewSlot},
		{"force resync copy without create_slot fails permanently", startInputs{true, true, false, true, true, false, false, false}, startActionFailCopyNeedsSlot, ErrCopyNeedsNewSlot},
		{"pending copy with old checkpoint recreates instead of resuming", startInputs{true, true, true, false, false, true, false, false}, startActionRecreateCopy, nil},
		{"pending copy without checkpoint recreates the leftover slot", startInputs{false, true, true, false, false, true, false, false}, startActionRecreateCopy, nil},
		{"pending copy with the slot gone creates and copies", startInputs{true, false, true, false, false, true, false, false}, startActionCreateAndCopy, nil},
		{"pending copy without create_slot fails permanently", startInputs{true, true, false, true, false, true, false, false}, startActionFailCopyNeedsSlot, ErrCopyNeedsNewSlot},
		{"start_lsn streams from the named position", startInputs{true, true, false, false, false, false, true, false}, startActionExplicitLSN, nil},
		{"start_lsn is refused while a copy is pending", startInputs{true, true, true, false, false, true, true, false}, startActionFailStartLSN, ErrInvalidConfig},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			act, err := decideStartAction(tc.in)
			assert.Equal(t, tc.wantAction, act)
			if tc.wantErr != nil {
				assert.ErrorIs(t, err, tc.wantErr)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

type stubWorker struct {
	prepareFn  func(ctx context.Context) error
	runFn      func(ctx context.Context) error
	teardownCh chan TeardownOptions
	state      string
	appliedLSN pglogrepl.LSN
	copyDone   bool
	mu         sync.Mutex
}

func (w *stubWorker) setAppliedLSN(lsn pglogrepl.LSN) {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.appliedLSN = lsn
}

func (w *stubWorker) Prepare(ctx context.Context) error {
	if w.prepareFn != nil {
		return w.prepareFn(ctx)
	}

	return nil
}

func (w *stubWorker) Run(ctx context.Context) error {
	if w.runFn != nil {
		return w.runFn(ctx)
	}

	<-ctx.Done()

	return ctx.Err()
}

func (w *stubWorker) Status() models.CDCStatus {
	w.mu.Lock()
	defer w.mu.Unlock()

	st := models.CDCStatus{State: w.state, InitialCopyCompleted: w.copyDone}
	if w.appliedLSN > 0 {
		st.AppliedLSN = w.appliedLSN.String()
	}

	return st
}

func (w *stubWorker) ApproveColumn(_ context.Context, _, _ string) error { return nil }

func (w *stubWorker) Teardown(_ context.Context, opts TeardownOptions) error {
	if w.teardownCh != nil {
		w.teardownCh <- opts
	}

	return nil
}

func TestRunnerAsyncStartCancelPrepareReconnectAndTeardown(t *testing.T) {
	cfg := ConsumerConfig{
		SourceDSN: "postgres://src", TargetDSN: "postgres://dst",
		MaskingConfig: &models.MaskingConfig{Version: "1", SaltEnv: "SALT"},
		MaskingSalt:   "s",
	}

	// 1. Stop cancels in-flight Prepare; duplicate Start returns ErrConsumerAlreadyRunning.
	prepStarted := make(chan struct{})
	teardownCh := make(chan TeardownOptions, 1)

	runner := NewRunner(nil)
	runner.reconnectInitial = 5 * time.Millisecond
	runner.workerFactory = func(_ ConsumerConfig, _ *StatusTracker) (Worker, error) {
		return &stubWorker{
			state:      "initial_copy",
			teardownCh: teardownCh,
			prepareFn: func(ctx context.Context) error {
				close(prepStarted)
				<-ctx.Done()

				return ctx.Err()
			},
		}, nil
	}

	_, err := runner.Start(cfg)
	require.NoError(t, err)
	<-prepStarted

	_, err = runner.Start(cfg)
	assert.ErrorIs(t, err, ErrConsumerAlreadyRunning)

	_, err = runner.Stop(context.Background(), TeardownOptions{DropSlot: true})
	require.NoError(t, err)
	assert.Equal(t, TeardownOptions{DropSlot: true}, <-teardownCh)

	// 2. Transient error triggers reconnect; ErrSnapshotPromotionHeld stops supervision.
	var attempts atomic.Int32
	heldReached := make(chan struct{})

	runner2 := NewRunner(nil)
	runner2.reconnectInitial = 5 * time.Millisecond
	runner2.reconnectMax = 10 * time.Millisecond
	runner2.workerFactory = func(_ ConsumerConfig, _ *StatusTracker) (Worker, error) {
		return &stubWorker{
			state: "streaming",
			runFn: func(_ context.Context) error {
				if attempts.Add(1) == 1 {
					return errors.New("transient network reset")
				}

				close(heldReached)

				return ErrSnapshotPromotionHeld
			},
		}, nil
	}

	_, err = runner2.Start(cfg)
	require.NoError(t, err)

	select {
	case <-heldReached:
	case <-time.After(2 * time.Second):
		t.Fatal("expected supervisor to reconnect once and stop on ErrSnapshotPromotionHeld")
	}

	assert.Equal(t, int32(2), attempts.Load())
}

func TestConsumerConfigRejectsUnsupportedSubsetting(t *testing.T) {
	cfg := ConsumerConfig{
		SourceDSN: "postgres://src", TargetDSN: "postgres://dst",
		MaskingConfig: &models.MaskingConfig{
			Version:    "1",
			SaltEnv:    "SALT",
			Subsetting: &models.SubsettingConfig{Mode: models.SubsettingModeTimeWindow, Days: 30},
		},
		MaskingSalt: "s",
	}

	_, err := NewConsumer(cfg, nil)
	assert.ErrorIs(t, err, ErrSubsettingNotSupported)
}

func TestFilterCurrentTargetColumnsOmitsAlreadyDroppedColumns(t *testing.T) {
	c, err := NewConsumer(ConsumerConfig{
		SourceDSN:     "postgres://src",
		TargetDSN:     "postgres://dst",
		MaskingConfig: &models.MaskingConfig{Version: "1", SaltEnv: "SALT"},
		MaskingSalt:   "s",
	}, nil)
	require.NoError(t, err)

	c.indexSchema(&models.DatabaseSchema{
		Tables: []models.TableSchema{{
			Schema: "public", Name: "users",
			Columns: []models.ColumnSchema{{Name: "id", DataType: "bigint"}, {Name: "email", DataType: "text"}},
		}},
	})

	filtered := c.filterCurrentTargetColumns("public.users", map[string]any{
		"id": "4", "email": "masked@masked.invalid", "is_flagged": true,
	})
	assert.Equal(t, map[string]any{"id": "4", "email": "masked@masked.invalid"}, filtered)
}

func TestConsumerStatusClearsHeldPhaseWhenApproved(t *testing.T) {
	cfg := &models.MaskingConfig{
		Version: "1", SaltEnv: "SALT", NewColumnPolicy: models.NewColumnPolicyFailClosed,
	}
	base := &models.DatabaseSchema{
		Tables: []models.TableSchema{{
			Schema: "public", Name: "users",
			Columns: []models.ColumnSchema{{Name: "id", DataType: "bigint"}},
		}},
	}
	drifted := &models.DatabaseSchema{
		Tables: []models.TableSchema{{
			Schema: "public", Name: "users",
			Columns: []models.ColumnSchema{{Name: "id", DataType: "bigint"}, {Name: "ssn_unmapped", DataType: "text"}},
		}},
	}

	c, err := NewConsumer(ConsumerConfig{
		SourceDSN: "postgres://src", TargetDSN: "postgres://127.0.0.1:1/dst",
		MaskingConfig: cfg, MaskingSalt: "s",
	}, nil)
	require.NoError(t, err)

	pipe, err := NewPipeline(cfg, c.engine, base, c.guard, DDLCaptureModeEventTrigger)
	require.NoError(t, err)
	c.pipeline = pipe
	c.tracker.AttachPipeline(pipe)

	_, _, err = pipe.HandleSchemaSnapshot(drifted)
	require.NoError(t, err)
	c.setPhase(cdcStateHeld)
	require.True(t, c.Status().HeldPromotion)
	require.Equal(t, cdcStateHeld, c.Status().State)

	// ApproveColumn updates pipeline + consumer phase before attempting target persistence.
	_ = c.ApproveColumn(context.Background(), "public.users", "ssn_unmapped")
	st := c.Status()
	assert.False(t, st.HeldPromotion)
	assert.Equal(t, cdcStateStopped, st.State)
}

func TestRestoreStateAutoReleasesHoldWhenGitOpsPRAddsMaskingRule(t *testing.T) {
	baseSchema := &models.DatabaseSchema{
		Tables: []models.TableSchema{{
			Schema: "public", Name: "users",
			Columns: []models.ColumnSchema{{Name: "id", DataType: "bigint"}, {Name: "email", DataType: "text"}},
		}},
	}
	driftedSchema := &models.DatabaseSchema{
		Tables: []models.TableSchema{{
			Schema: "public", Name: "users",
			Columns: []models.ColumnSchema{
				{Name: "id", DataType: "bigint"},
				{Name: "email", DataType: "text"},
				{Name: "tax_id", DataType: "text", Nullable: true},
			},
		}},
	}

	cfgBefore := &models.MaskingConfig{
		Version: "1", SaltEnv: "SALT", NewColumnPolicy: models.NewColumnPolicyFailClosed,
		Rules: []models.MaskingRule{{Table: "public.users", Column: "email", Transform: models.TransformFormatPreservingEmail}},
	}
	eng1, err := masking.NewEngine(cfgBefore, "gitops-salt")
	require.NoError(t, err)
	pipe1, err := NewPipeline(cfgBefore, eng1, baseSchema, nil, DDLCaptureModeEventTrigger)
	require.NoError(t, err)

	_, _, err = pipe1.HandleSchemaSnapshot(driftedSchema)
	require.NoError(t, err)
	require.True(t, pipe1.IsHeld())
	heldState := pipe1.ExportState()

	// GitOps PR lands: new MaskingConfig explicitly masks public.users.tax_id with format_preserving_ssn.
	cfgAfterPR := &models.MaskingConfig{
		Version: "1", SaltEnv: "SALT", NewColumnPolicy: models.NewColumnPolicyFailClosed,
		Rules: []models.MaskingRule{
			{Table: "public.users", Column: "email", Transform: models.TransformFormatPreservingEmail},
			{Table: "public.users", Column: "tax_id", Transform: models.TransformFormatPreservingSSN},
		},
	}
	eng2, err := masking.NewEngine(cfgAfterPR, "gitops-salt")
	require.NoError(t, err)
	pipe2, err := NewPipeline(cfgAfterPR, eng2, driftedSchema, nil, DDLCaptureModeEventTrigger)
	require.NoError(t, err)
	pipe2.RestoreState(heldState)

	assert.False(t, pipe2.IsHeld(), "explicit GitOps rule covering all held columns must release fail_closed hold")
	assert.False(t, pipe2.PolicySHAMismatched(), "adding only the held column rule preserves the prior policy")

	changedConfig := *cfgAfterPR
	changedConfig.Rules = slices.Clone(cfgAfterPR.Rules)
	changedConfig.Rules[0].Transform = models.TransformRedact
	changedEngine, err := masking.NewEngine(&changedConfig, "gitops-salt")
	require.NoError(t, err)
	changedPipeline, err := NewPipeline(&changedConfig, changedEngine, driftedSchema, nil, DDLCaptureModeEventTrigger)
	require.NoError(t, err)
	changedPipeline.RestoreState(heldState)
	assert.False(t, changedPipeline.IsHeld())
	assert.True(t, changedPipeline.PolicySHAMismatched(), "releasing the hold must not hide changes to existing rules")

	res, err := pipe2.ProcessCDCEvent(CDCEvent{
		Operation: OpInsert,
		Table:     "public.users",
		NewRow:    map[string]any{"id": "7", "email": "grace@corp.io", "tax_id": "999-88-7777"},
	})
	require.NoError(t, err)
	assert.Contains(t, res.MaskedNewRow["tax_id"], "000-00-")
	assert.NotEqual(t, "999-88-7777", res.MaskedNewRow["tax_id"])

	released := pipe2.ExportState()
	assert.NotContains(t, released.BaselineColumns["public.users"], "tax_id", "a configured rule is not an approval")

	for _, policy := range []string{models.NewColumnPolicyFailClosed, models.NewColumnPolicyAutoObfuscate} {
		t.Run("the rule is removed, "+policy, func(t *testing.T) {
			cfg := &models.MaskingConfig{Version: "1", SaltEnv: "SALT", NewColumnPolicy: policy, Rules: cfgBefore.Rules}
			eng, err := masking.NewEngine(cfg, "gitops-salt")
			require.NoError(t, err)
			pipe, err := NewPipeline(cfg, eng, driftedSchema, nil, DDLCaptureModeEventTrigger)
			require.NoError(t, err)
			pipe.RestoreState(released)

			row := map[string]any{"id": "8", "email": "ada@corp.io", "tax_id": "999-88-7777"}
			res, err := pipe.ProcessCDCEvent(CDCEvent{Operation: OpInsert, Table: "public.users", NewRow: row})

			if policy == models.NewColumnPolicyFailClosed {
				require.ErrorIs(t, err, ErrSnapshotPromotionHeld)
				assert.True(t, pipe.IsHeld())

				return
			}

			require.NoError(t, err)
			assert.NotEqual(t, "999-88-7777", res.MaskedNewRow["tax_id"], "without the rule the column is new again, not raw")
			assert.Contains(t, pipe.ExportState().DynamicRules["public.users"], "tax_id")
		})
	}
}

// firstStartPipeline starts a pipeline over live without stored masking state.
func firstStartPipeline(t *testing.T, live *models.DatabaseSchema, policy string, rules ...models.MaskingRule) *Pipeline {
	t.Helper()

	cfg := &models.MaskingConfig{Version: "1", SaltEnv: "SALT", NewColumnPolicy: policy, Rules: rules}
	eng, err := masking.NewEngine(cfg, "first-start-salt")
	require.NoError(t, err)
	pipe, err := NewPipeline(cfg, eng, live, nil, DDLCaptureModeEventTrigger)
	require.NoError(t, err)

	return pipe
}

func TestTheFirstStartLeavesRuledColumnsOutOfTheBaseline(t *testing.T) {
	live := &models.DatabaseSchema{Tables: []models.TableSchema{
		{Schema: "public", Name: "users", Columns: []models.ColumnSchema{{Name: "id", DataType: "bigint"},
			{Name: "email", DataType: "text"}, {Name: "note", DataType: "text"}}},
		{Schema: "public", Name: "orders", Columns: []models.ColumnSchema{{Name: "id", DataType: "bigint"}}},
	}}
	row := CDCEvent{Operation: OpInsert, Table: "public.users",
		NewRow: map[string]any{"id": "1", "email": "ada@corp.io", "note": "plain"}}

	first := firstStartPipeline(t, live, models.NewColumnPolicyFailClosed, redactRule("public.users", "email"))
	stored := first.ExportState()

	assert.Equal(t, map[string]map[string]bool{"public.users": {"id": true, "note": true}, "public.orders": {"id": true}},
		stored.BaselineColumns, "a configured rule is not a review")

	res, err := first.ProcessCDCEvent(row)
	require.NoError(t, err)
	assert.False(t, first.IsHeld(), "nothing is held at the first start")
	assert.Equal(t, "[REDACTED]", res.MaskedNewRow["email"])
	assert.Equal(t, "plain", res.MaskedNewRow["note"])

	for _, policy := range []string{models.NewColumnPolicyFailClosed, models.NewColumnPolicyAutoObfuscate} {
		t.Run("the rule is removed, "+policy, func(t *testing.T) {
			pipe := firstStartPipeline(t, live, policy)
			restoreState(t, pipe, stored, true, live)
			require.False(t, pipe.IsHeld())

			res, err := pipe.ProcessCDCEvent(row)

			if policy == models.NewColumnPolicyFailClosed {
				require.ErrorIs(t, err, ErrSnapshotPromotionHeld)
				assert.Equal(t, map[string]map[string]bool{"public.users": {"email": true}}, pipe.ExportState().HeldColumns)

				return
			}

			require.NoError(t, err)
			assert.NotEqual(t, "ada@corp.io", res.MaskedNewRow["email"], "without the rule the column is new, not raw")
			assert.Equal(t, "plain", res.MaskedNewRow["note"])

			dynamic := pipe.ExportState().DynamicRules["public.users"]
			assert.Contains(t, dynamic, "email")
			assert.Len(t, dynamic, 1, "the other columns stay baseline")
		})
	}
}

func TestTheFirstStartGivesAnExcludedTableNoBaseline(t *testing.T) {
	live := &models.DatabaseSchema{Tables: []models.TableSchema{
		{Schema: "public", Name: "users", Columns: []models.ColumnSchema{{Name: "id", DataType: "bigint"}}},
		{Schema: "public", Name: "audit", Columns: []models.ColumnSchema{{Name: "id", DataType: "bigint"},
			{Name: "secret", DataType: "text"}}},
	}}
	row := CDCEvent{Operation: OpInsert, Table: "public.audit", NewRow: map[string]any{"id": "1", "secret": "raw-secret"}}

	first := firstStartPipeline(t, live, models.NewColumnPolicyFailClosed, excludeRule("public.audit"))
	stored := first.ExportState()

	assert.Equal(t, map[string]map[string]bool{"public.users": {"id": true}}, stored.BaselineColumns)

	res, err := first.ProcessCDCEvent(row)
	require.NoError(t, err)
	assert.True(t, res.Excluded)
	assert.False(t, first.IsHeld())

	for _, policy := range []string{models.NewColumnPolicyFailClosed, models.NewColumnPolicyAutoObfuscate} {
		t.Run("the exclusion is removed, "+policy, func(t *testing.T) {
			pipe := firstStartPipeline(t, live, policy)
			restoreState(t, pipe, stored, true, live)

			res, err := pipe.ProcessCDCEvent(row)

			if policy == models.NewColumnPolicyFailClosed {
				require.ErrorIs(t, err, ErrSnapshotPromotionHeld, "the table is new")
				return
			}

			require.NoError(t, err)
			assert.NotEqual(t, "raw-secret", res.MaskedNewRow["secret"], "the table is new, not raw")
		})
	}
}

func TestAutoObfuscateBoundedVarcharNumericAndNetworkTypes(t *testing.T) {
	cfg := &models.MaskingConfig{
		Version: "1", SaltEnv: "SALT", NewColumnPolicy: models.NewColumnPolicyAutoObfuscate,
	}
	eng, err := masking.NewEngine(cfg, "types-salt")
	require.NoError(t, err)

	v8 := eng.AutoObfuscateTypedValue("public.t", "tag", "character varying(8)", "secret-long-tag")
	assert.LessOrEqual(t, len(v8.(string)), 8)
	assert.NotEqual(t, "secret-long-tag", v8)

	v3 := eng.AutoObfuscateTypedValue("public.t", "code", "varchar(3)", "ABC")
	assert.Len(t, v3.(string), 3)

	num := eng.AutoObfuscateTypedValue("public.t", "rate", "numeric(4,2)", "99.95")
	assert.Regexp(t, `^\d{1,2}\.\d{2}$`, num.(string))

	ip := eng.AutoObfuscateTypedValue("public.t", "client_ip", "inet", "10.0.0.42")
	assert.Regexp(t, `^198\.51\.100\.\d+$`, ip.(string))

	cidr := eng.AutoObfuscateTypedValue("public.t", "net", "cidr", "10.0.0.0/24")
	assert.Regexp(t, `^198\.51\.100\.\d+/32$`, cidr.(string))

	mac := eng.AutoObfuscateTypedValue("public.t", "hw", "macaddr", "aa:bb:cc:dd:ee:ff")
	assert.Regexp(t, `^02:00:00:[0-9a-f]{2}:[0-9a-f]{2}:[0-9a-f]{2}$`, mac.(string))

	// Short PII-classified column (home_address varchar(6)) must clamp to <= 6 chars.
	drift := masking.HandleNewColumn(cfg, "public.users", models.ColumnSchema{Name: "home_address", DataType: "character varying(6)"})
	require.NotNil(t, drift.AppliedRule)
	mv, err := eng.TransformValue(*drift.AppliedRule, "123 Main Street")
	require.NoError(t, err)
	assert.LessOrEqual(t, len(mv.(string)), 6)
}

func TestRelationRequiresSchemaSyncAndOrderAddTableChanges(t *testing.T) {
	c, err := NewConsumer(ConsumerConfig{
		SourceDSN: "postgres://src", TargetDSN: "postgres://dst",
		MaskingConfig: &models.MaskingConfig{
			Version: "1", SaltEnv: "SALT",
			Rules: []models.MaskingRule{{Table: "public.excluded_tbl", Transform: models.TransformExcludeTable}},
		},
		MaskingSalt: "s",
	}, nil)
	require.NoError(t, err)

	c.indexSchema(&models.DatabaseSchema{
		Tables: []models.TableSchema{
			{Schema: "public", Name: "users", Columns: []models.ColumnSchema{{Name: "id", DataType: "bigint"}}},
			{Schema: "public", Name: "events", IsPartitioned: true},
			{Schema: "public", Name: "events_2026", IsPartition: true, IsPartitioned: true},
			{Schema: "public", Name: "events_2026_12", IsPartition: true},
		},
	})

	assert.False(t, c.relationRequiresSchemaSync("public.excluded_tbl", &pglogrepl.RelationMessage{RelationName: "excluded_tbl"}))
	assert.True(t, c.relationRequiresSchemaSync("public.brand_new", &pglogrepl.RelationMessage{RelationName: "brand_new"}))
	assert.False(t, c.relationRequiresSchemaSync("public.users", &pglogrepl.RelationMessage{
		RelationName: "users", Columns: []*pglogrepl.RelationMessageColumn{{Name: "id"}},
	}))
	assert.True(t, c.relationRequiresSchemaSync("public.users", &pglogrepl.RelationMessage{
		RelationName: "users", Columns: []*pglogrepl.RelationMessageColumn{{Name: "id"}, {Name: "new_col"}},
	}))

	ordered := orderAddTableChanges([]DDLChange{
		{Table: "public.events_2026_12", Kind: "add_table"},
		{Table: "public.events_2026", Kind: "add_table"},
		{Table: "public.events", Kind: "add_table"},
	}, c.getTableSchema)
	require.Len(t, ordered, 3)
	assert.Equal(t, "public.events", ordered[0].Table)
	assert.Equal(t, "public.events_2026", ordered[1].Table)
	assert.Equal(t, "public.events_2026_12", ordered[2].Table)
}

// restoreState is restoreTargetState for a source that renamed nothing; it reports whether the
// state changed.
func restoreState(t *testing.T, pipe *Pipeline, saved PipelineStateSnapshot, hasSaved bool, live *models.DatabaseSchema) bool {
	t.Helper()

	restored, err := restoreTargetState(pipe, saved, hasSaved, live)
	require.NoError(t, err)
	require.Empty(t, restored.renames.renames)

	return restored.changed
}

func newFakeTargetConsumer(t *testing.T, cfg *models.MaskingConfig, schema *models.DatabaseSchema) (*Consumer, *fakeTargetExec) {
	t.Helper()

	c, err := NewConsumer(ConsumerConfig{
		SourceDSN: "postgres://src", TargetDSN: "postgres://dst",
		MaskingConfig: cfg, MaskingSalt: "fake-target-salt",
	}, nil)
	require.NoError(t, err)

	pipe, err := NewPipeline(cfg, c.engine, schema, c.guard, DDLCaptureModeEventTrigger)
	require.NoError(t, err)

	c.pipeline = pipe
	c.tracker.AttachPipeline(pipe)
	c.indexSchema(schema)

	fake := &fakeTargetExec{}
	c.targetOverride = fake

	return c, fake
}

func TestMergeLegacyPipelineStatesKeepsRulesAndHoldsOfEverySlot(t *testing.T) {
	noteRule := models.MaskingRule{Table: "public.users", Column: "loyalty_note", Transform: models.TransformRedact}
	olderNoteRule := models.MaskingRule{Table: "public.users", Column: "loyalty_note", Transform: models.TransformNullify}
	codeRule := models.MaskingRule{Table: "public.users", Column: "offline_code", Transform: models.TransformRedact}

	merged := mergeLegacyPipelineStates([]PipelineStateSnapshot{
		{
			BaselineColumns: map[string]map[string]bool{
				"public.users": {"id": true, "email": true, "loyalty_note": true, "offline_code": true, "ssn": true, "nickname": true},
			},
			PolicySHA: "sha-new-slot",
		},
		{
			BaselineColumns: map[string]map[string]bool{"public.users": {"id": true, "email": true, "nickname": true}},
			DynamicRules: map[string]map[string]models.MaskingRule{
				"public.users": {"loyalty_note": noteRule, "offline_code": codeRule},
			},
			HeldPromotion: true,
			HeldColumns:   map[string]map[string]bool{"public.users": {"ssn": true}},
			HoldReasons:   []string{"ssn held"},
			PolicySHA:     "sha-old-slot",
		},
		{
			BaselineColumns: map[string]map[string]bool{"public.users": {"id": true, "email": true}, "public.orders": {"id": true}},
			DynamicRules:    map[string]map[string]models.MaskingRule{"public.users": {"loyalty_note": olderNoteRule}},
			HoldReasons:     []string{"ssn held", "orders held"},
		},
	})

	assert.Equal(t, map[string]map[string]bool{"public.users": {"id": true, "email": true}}, merged.BaselineColumns)
	assert.Equal(t, noteRule, merged.DynamicRules["public.users"]["loyalty_note"])
	assert.Equal(t, codeRule, merged.DynamicRules["public.users"]["offline_code"])
	assert.True(t, merged.HeldPromotion)
	assert.Equal(t, map[string]map[string]bool{"public.users": {"ssn": true}}, merged.HeldColumns)
	assert.Equal(t, []string{"ssn held", "orders held"}, merged.HoldReasons)
	assert.Equal(t, "sha-new-slot", merged.PolicySHA)

	// nickname is baseline in two slots only, so it may never have been reviewed: under fail_closed it is held.
	cfg := &models.MaskingConfig{Version: "1", SaltEnv: "SALT", NewColumnPolicy: models.NewColumnPolicyFailClosed}
	eng, err := masking.NewEngine(cfg, "merge-salt")
	require.NoError(t, err)
	pipe, err := NewPipeline(cfg, eng, &models.DatabaseSchema{}, nil, DDLCaptureModeEventTrigger)
	require.NoError(t, err)
	pipe.RestoreState(merged)

	_, err = pipe.ProcessCDCEvent(CDCEvent{Operation: OpInsert, Table: "public.users",
		NewRow: map[string]any{"id": "1", "email": "a@corp.io", "nickname": "raw-nick"}})
	require.ErrorIs(t, err, ErrSnapshotPromotionHeld)
}

func TestTargetMaskingStateAppliesToInitialCopyOfAnySlot(t *testing.T) {
	base := &models.DatabaseSchema{Tables: []models.TableSchema{{Schema: "public", Name: "users", Columns: []models.ColumnSchema{
		{Name: "id", DataType: "bigint"}, {Name: "email", DataType: "text"},
	}}}}
	live := &models.DatabaseSchema{Tables: []models.TableSchema{{Schema: "public", Name: "users", Columns: []models.ColumnSchema{
		{Name: "id", DataType: "bigint"}, {Name: "email", DataType: "text"},
		{Name: "loyalty_note", DataType: "text", Nullable: true}, {Name: "ssn_unmapped", DataType: "text", Nullable: true},
	}}}}
	row := map[string]any{"id": "1", "email": "eve@corp.io", "loyalty_note": "vip-secret", "ssn_unmapped": "123-45-6789"}

	t.Run("dynamic rule recorded under another slot masks every copied row", func(t *testing.T) {
		cfg := &models.MaskingConfig{Version: "1", SaltEnv: "SALT", NewColumnPolicy: models.NewColumnPolicyAutoObfuscate}

		oldEng, err := masking.NewEngine(cfg, "copy-salt")
		require.NoError(t, err)
		oldSlot, err := NewPipeline(cfg, oldEng, base, nil, DDLCaptureModeEventTrigger)
		require.NoError(t, err)
		_, _, err = oldSlot.HandleSchemaSnapshot(live)
		require.NoError(t, err)

		state := mergeLegacyPipelineStates([]PipelineStateSnapshot{oldSlot.ExportState()})

		eng, err := masking.NewEngine(cfg, "copy-salt")
		require.NoError(t, err)
		resync, err := NewPipeline(cfg, eng, live, nil, DDLCaptureModeEventTrigger)
		require.NoError(t, err)
		resync.RestoreState(state)

		res, err := resync.ProcessInitialRow("public.users", row)
		require.NoError(t, err)
		assert.NotEmpty(t, res.MaskedNewRow["loyalty_note"])
		assert.NotEqual(t, "vip-secret", res.MaskedNewRow["loyalty_note"])
		assert.NotEqual(t, "123-45-6789", res.MaskedNewRow["ssn_unmapped"])

		freshEng, err := masking.NewEngine(cfg, "copy-salt")
		require.NoError(t, err)
		fresh, err := NewPipeline(cfg, freshEng, live, nil, DDLCaptureModeEventTrigger)
		require.NoError(t, err)
		rawRes, err := fresh.ProcessInitialRow("public.users", row)
		require.NoError(t, err)
		assert.Equal(t, "vip-secret", rawRes.MaskedNewRow["loyalty_note"], "without the target state the live schema is the baseline")
	})

	t.Run("fail_closed copy refuses a column the target baseline does not know", func(t *testing.T) {
		cfg := &models.MaskingConfig{Version: "1", SaltEnv: "SALT", NewColumnPolicy: models.NewColumnPolicyFailClosed}

		eng, err := masking.NewEngine(cfg, "copy-salt")
		require.NoError(t, err)
		resync, err := NewPipeline(cfg, eng, live, nil, DDLCaptureModeEventTrigger)
		require.NoError(t, err)
		resync.RestoreState(PipelineStateSnapshot{
			BaselineColumns: map[string]map[string]bool{"public.users": {"id": true, "email": true, "loyalty_note": true}},
		})

		res, err := resync.ProcessInitialRow("public.users", row)
		require.ErrorIs(t, err, ErrSnapshotPromotionHeld)
		assert.Nil(t, res.MaskedNewRow)
		assert.True(t, resync.IsHeld())
		assert.True(t, resync.ExportState().HeldColumns["public.users"]["ssn_unmapped"])
	})
}

func TestHandleWALDataKeepsApplyingWhileSlotLagIsCritical(t *testing.T) {
	cfg := &models.MaskingConfig{
		Version: "1", SaltEnv: "SALT",
		Rules: []models.MaskingRule{{Table: "public.users", Column: "email", Transform: models.TransformFormatPreservingEmail, Domain: "masked.invalid"}},
	}
	schema := &models.DatabaseSchema{Tables: []models.TableSchema{{
		Schema: "public", Name: "users", PrimaryKey: []string{"id"},
		Columns: []models.ColumnSchema{{Name: "id", DataType: "bigint"}, {Name: "email", DataType: "text"}},
	}}}

	c, fake := newFakeTargetConsumer(t, cfg, schema)
	c.tracker.RecordSample(SlotLagSnapshot{SlotName: "dblab_cdc_slot", RestartLSN: "0/1", LagBytes: 950, MaxSlotWALKeepBytes: 1000})

	ctx := context.Background()
	insWire := binary.BigEndian.AppendUint32([]byte{'I'}, 100)
	insWire = append(insWire, 'N')
	insWire = append(insWire, encodeTupleWire([]string{"1", "alice@corp.io"})...)
	commitWire := make([]byte, 1+1+8+8+8)
	commitWire[0] = 'C'
	binary.BigEndian.PutUint64(commitWire[2:10], 0x40)
	binary.BigEndian.PutUint64(commitWire[10:18], 0x42)

	for _, wal := range [][]byte{
		encodeRelationWire(100, "public", "users", []string{"id", "email"}),
		append([]byte{'B'}, make([]byte, 20)...),
		insWire,
		commitWire,
	} {
		_, err := c.handleWALData(ctx, nil, pglogrepl.XLogData{WALStart: pglogrepl.LSN(0x10), WALData: wal})
		require.NoError(t, err)
	}

	require.Len(t, fake.queries, 1)
	assert.Contains(t, fake.queries[0], `insert into "public"."users"`)

	c.mu.Lock()
	c.running = true
	c.mu.Unlock()

	st := c.Status()
	assert.Equal(t, "critical", st.State)
	assert.False(t, st.Paused)
	assert.Equal(t, int64(1), st.EventsApplied)
	assert.Equal(t, pglogrepl.LSN(0x42).String(), st.AppliedLSN)
}

func TestStreamLoopAndRunStopOnLostSlot(t *testing.T) {
	c, err := NewConsumer(ConsumerConfig{
		SourceDSN: "postgres://src", TargetDSN: "postgres://dst",
		MaskingConfig: &models.MaskingConfig{Version: "1", SaltEnv: "SALT"}, MaskingSalt: "s",
	}, nil)
	require.NoError(t, err)

	c.tracker.RecordSample(SlotLagSnapshot{SlotName: "dblab_cdc_slot", SlotLost: true})

	require.ErrorIs(t, c.streamLoop(context.Background()), ErrSlotLostResyncRequired)
	assert.Equal(t, "critical", c.Status().State)

	require.ErrorIs(t, c.Run(context.Background()), ErrSlotLostResyncRequired)
	assert.False(t, c.Status().Running)
	assert.Contains(t, c.Status().LastError, "explicit resync")
}

func TestReconcileTargetOnResumeIsAdditiveOnly(t *testing.T) {
	cfg := &models.MaskingConfig{
		Version: "1", SaltEnv: "SALT", NewColumnPolicy: models.NewColumnPolicyAutoObfuscate,
		Rules: []models.MaskingRule{{Table: "public.users", Column: "email", Transform: models.TransformFormatPreservingEmail, Domain: "masked.invalid"}},
	}
	source := &models.DatabaseSchema{Tables: []models.TableSchema{
		{Schema: "public", Name: "invoices", PrimaryKey: []string{"id"}, Columns: []models.ColumnSchema{
			{Name: "id", DataType: "bigint"}, {Name: "customer_email", DataType: "text"},
		}},
		{Schema: "public", Name: "users", PrimaryKey: []string{"id"}, Columns: []models.ColumnSchema{
			{Name: "id", DataType: "bigint"}, {Name: "email", DataType: "text"}, {Name: "score", DataType: "bigint"},
			{Name: "loyalty_note", DataType: "text", Nullable: true},
		}},
	}}
	target := &models.DatabaseSchema{Tables: []models.TableSchema{
		{Schema: "public", Name: "local_audit", Columns: []models.ColumnSchema{{Name: "id", DataType: "bigint"}}},
		{Schema: "public", Name: "users", PrimaryKey: []string{"id"}, Columns: []models.ColumnSchema{
			{Name: "id", DataType: "bigint"}, {Name: "email", DataType: "text"}, {Name: "score", DataType: "integer"},
			{Name: "legacy_local", DataType: "text", Nullable: true},
		}},
	}}

	c, fake := newFakeTargetConsumer(t, cfg, source)
	c.pipeline.RestoreState(PipelineStateSnapshot{
		BaselineColumns: map[string]map[string]bool{"public.users": {"id": true, "email": true, "score": true}},
	})

	_, err := c.reconcileTargetSchema(context.Background(), nil, target, source)
	require.NoError(t, err)

	require.Len(t, fake.queries, 2)
	assert.Equal(t,
		`create table if not exists "public"."invoices" ("id" bigint not null, "customer_email" text not null, primary key ("id"))`,
		fake.queries[0])
	assert.Equal(t, `alter table "public"."users" add column if not exists "loyalty_note" text`, fake.queries[1])

	for _, q := range fake.queries {
		assert.NotContains(t, q, "drop ")
		assert.NotContains(t, q, " type ")
	}

	st := c.Status()
	assert.Equal(t, []string{"public.users"}, st.PendingResyncTables, "a table only the target has is reported, never pending")

	alerts := strings.Join(st.Alerts, "\n")
	assert.Contains(t, alerts, "table public.local_audit exists on the target but not on the source; left unchanged (informational)")
	assert.Contains(t, alerts, "column public.users.legacy_local exists on the target but not on the source")
	assert.Contains(t, alerts, "column public.users.score has a different type on the target than on the source (bigint)")

	_, err = c.reconcileTargetSchema(context.Background(), nil, target, source)
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(strings.Join(c.Status().Alerts, "\n"), "table public.local_audit exists on the target"),
		"a reconcile that runs again reports the target-only table once")

	snap := c.pipeline.ExportState()
	assert.Contains(t, snap.DynamicRules["public.users"], "loyalty_note")
	assert.NotContains(t, snap.BaselineColumns["public.users"], "loyalty_note")

	res, err := c.pipeline.ProcessCDCEvent(CDCEvent{
		Operation: OpInsert, Table: "public.users",
		NewRow: map[string]any{"id": "5", "email": "eve@corp.io", "score": "7", "loyalty_note": "offline-note"},
	})
	require.NoError(t, err)
	assert.NotEqual(t, "offline-note", res.MaskedNewRow["loyalty_note"])
}

func TestReconcileTargetOnResumeHoldsUnreviewedColumnBeforeAnyDDL(t *testing.T) {
	cfg := &models.MaskingConfig{Version: "1", SaltEnv: "SALT", NewColumnPolicy: models.NewColumnPolicyFailClosed}
	source := &models.DatabaseSchema{Tables: []models.TableSchema{{Schema: "public", Name: "users", Columns: []models.ColumnSchema{
		{Name: "id", DataType: "bigint"}, {Name: "ssn_new", DataType: "text", Nullable: true},
	}}}}
	target := &models.DatabaseSchema{Tables: []models.TableSchema{{Schema: "public", Name: "users", Columns: []models.ColumnSchema{
		{Name: "id", DataType: "bigint"},
	}}}}

	c, fake := newFakeTargetConsumer(t, cfg, source)
	c.pipeline.RestoreState(PipelineStateSnapshot{BaselineColumns: map[string]map[string]bool{"public.users": {"id": true}}})

	_, err := c.reconcileTargetSchema(context.Background(), nil, target, source)
	require.ErrorIs(t, err, ErrSnapshotPromotionHeld)
	assert.Empty(t, fake.queries)
	assert.True(t, c.pipeline.IsHeld())
	assert.True(t, c.pipeline.ExportState().HeldColumns["public.users"]["ssn_new"])
}

func TestApplySchemaDeltaDropsOnlyWhatTheSourceHad(t *testing.T) {
	cfg := &models.MaskingConfig{Version: "1", SaltEnv: "SALT", NewColumnPolicy: models.NewColumnPolicyAutoObfuscate}
	source := &models.DatabaseSchema{Tables: []models.TableSchema{{Schema: "public", Name: "users", Columns: []models.ColumnSchema{
		{Name: "id", DataType: "bigint"}, {Name: "email", DataType: "text"}, {Name: "legacy", DataType: "text", Nullable: true},
	}}}}
	target := &models.DatabaseSchema{Tables: []models.TableSchema{
		{Schema: "public", Name: "local_audit", Columns: []models.ColumnSchema{{Name: "id", DataType: "bigint"}}},
		{Schema: "public", Name: "users", Columns: []models.ColumnSchema{
			{Name: "id", DataType: "bigint"}, {Name: "email", DataType: "text"}, {Name: "legacy", DataType: "text", Nullable: true},
			{Name: "target_only", DataType: "text", Nullable: true},
		}},
	}}
	afterDrop := &models.DatabaseSchema{Tables: []models.TableSchema{{Schema: "public", Name: "users", Columns: []models.ColumnSchema{
		{Name: "id", DataType: "bigint"}, {Name: "email", DataType: "text"},
	}}}}

	c, fake := newFakeTargetConsumer(t, cfg, source)
	ctx := context.Background()

	_, err := c.reconcileTargetSchema(ctx, nil, target, source)
	require.NoError(t, err)
	require.Empty(t, fake.queries)

	require.NoError(t, c.applySchemaDelta(ctx, nil, afterDrop))
	assert.Equal(t, []string{`alter table "public"."users" drop column if exists "legacy"`}, fake.queries)

	require.NoError(t, c.applySchemaDelta(ctx, nil, afterDrop))
	assert.Len(t, fake.queries, 1)
}

func TestIsPermanentErrorClassifiesSQLStatesAndConfigErrors(t *testing.T) {
	applyErr := func(code string) error {
		return fmt.Errorf("apply masked insert on public.users: %w", &pgconn.PgError{Code: code})
	}
	replErr := fmt.Errorf("postgres replication error: %w", pgconn.ErrorResponseToPgError(&pgproto3.ErrorResponse{Code: "42704"}))

	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"unique violation from the target apply path", applyErr("23505"), true},
		{"invalid text representation", applyErr("22P02"), true},
		{"undefined table", applyErr("42P01"), true},
		{"insufficient privilege", applyErr("42501"), true},
		{"authentication failure", applyErr("28P01"), true},
		{"database does not exist", applyErr("3D000"), true},
		{"feature not supported", applyErr("0A000"), true},
		{"wal_level below logical or invalidated slot", applyErr("55000"), true},
		{"publication missing in the replication stream", replErr, true},
		{"replication slot in use", applyErr("55006"), false},
		{"lock not available", applyErr("55P03"), false},
		{"connection failure", applyErr("08006"), false},
		{"admin shutdown", applyErr("57P01"), false},
		{"serialization failure", applyErr("40001"), false},
		{"disk full", applyErr("53100"), false},
		{"missing slot without create_slot", fmt.Errorf("slot %q: %w", "dblab_cdc_slot", ErrSlotMissing), true},
		{"unparsable start_lsn", fmt.Errorf("%w: parse start_lsn %q", ErrInvalidConfig, "zz"), true},
		{"unparsable dsn", fmt.Errorf("connect target DB: %w", &pgconn.ParseConfigError{ConnString: "postgres://bad"}), true},
		{"network error", errors.New("dial tcp 10.0.0.1:5432: connect: connection refused"), false},
		{"publication that would break source writes", noReplicaIdentityError("dblab_cdc_pub", []string{"public.t"}), true},
		{"target follows another slot", startError(ErrTargetFollowsAnotherSlot, "new_slot", "old_slot"), true},
		{"slot the target has no record of", startError(ErrSlotNotRecorded, "taken_slot", ""), true},
		{"masked rows that collide", rowWriteError(&pgconn.PgError{Code: "23505"}, "apply masked insert", "public.t"), true},
		{"rename that cannot be followed", fmt.Errorf("%w: public.users", ErrRenameNotApplicable), true},
		{"target masked by another algorithm version", checkMaskingAlgorithm(0, false), true},
		{"value its masked type cannot hold", fmt.Errorf("mask public.t.id (deterministic_fk_hash): %w", masking.ErrValueOutOfRange), true},
		{"copy refused by row-level security", sourceReadError(&pgconn.PgError{Code: "42501",
			Message: `query would be affected by row-level security policy for table "t"`}, "public.t"), true},
		{"table gone before the copy locked it", sourceReadError(&pgconn.PgError{Code: "42P01"}, "public.t"), false},
		{"column gone before the copy read it", sourceReadError(&pgconn.PgError{Code: "42703"}, "public.t"), false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, isPermanentError(tc.err))
		})
	}
}

func waitSupervisorDone(t *testing.T, r *Runner) {
	t.Helper()

	r.mu.Lock()
	done := r.done
	r.mu.Unlock()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("supervisor did not stop")
	}
}

func TestRunnerFailsOnPermanentErrorAndStartsAgain(t *testing.T) {
	cfg := ConsumerConfig{
		SourceDSN: "postgres://src", TargetDSN: "postgres://dst",
		MaskingConfig: &models.MaskingConfig{Version: "1", SaltEnv: "SALT"}, MaskingSalt: "s",
	}

	cases := []struct {
		name      string
		prepare   error
		run       error
		wantError string
	}{
		{"missing slot without create_slot in prepare", fmt.Errorf("slot %q: %w", "dblab_cdc_slot", ErrSlotMissing), nil, "create_slot is false"},
		{"row the target rejects in run", nil, fmt.Errorf("apply masked insert: %w", &pgconn.PgError{Code: "23505", Message: "duplicate key"}), "duplicate key"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var attempts atomic.Int32

			teardownCh := make(chan TeardownOptions, 1)
			runner := NewRunner(nil)
			runner.reconnectInitial = time.Millisecond
			runner.workerFactory = func(_ ConsumerConfig, _ *StatusTracker) (Worker, error) {
				return &stubWorker{
					state:      "streaming",
					teardownCh: teardownCh,
					prepareFn: func(context.Context) error {
						attempts.Add(1)

						return tc.prepare
					},
					runFn: func(context.Context) error { return tc.run },
				}, nil
			}

			_, err := runner.Start(cfg)
			require.NoError(t, err)
			waitSupervisorDone(t, runner)

			st := runner.Status()
			assert.Equal(t, "failed", st.State)
			assert.False(t, st.Running)
			assert.Contains(t, st.LastError, tc.wantError)
			assert.Equal(t, int32(1), attempts.Load())
			assert.Empty(t, teardownCh, "a failed run leaves the replication slot in place")

			runner.workerFactory = func(_ ConsumerConfig, _ *StatusTracker) (Worker, error) {
				return &stubWorker{state: "streaming"}, nil
			}

			_, err = runner.Start(cfg)
			require.NoError(t, err)
			assert.Equal(t, "streaming", runner.Status().State)
			assert.Empty(t, runner.Status().LastError)

			_, err = runner.Stop(context.Background(), TeardownOptions{})
			require.NoError(t, err)
		})
	}
}

func TestRunnerFailsAfterAttemptsWithoutProgress(t *testing.T) {
	var attempts atomic.Int32

	runner := NewRunner(nil)
	runner.reconnectInitial = time.Millisecond
	runner.reconnectMax = time.Millisecond
	runner.maxStalledAttempts = 3
	runner.workerFactory = func(_ ConsumerConfig, _ *StatusTracker) (Worker, error) {
		w := &stubWorker{state: "streaming"}
		w.setAppliedLSN(0x100)
		w.runFn = func(context.Context) error {
			attempts.Add(1)

			return errors.New("receive replication message: unexpected EOF")
		}

		return w, nil
	}

	_, err := runner.Start(ConsumerConfig{
		SourceDSN: "postgres://src", TargetDSN: "postgres://dst",
		MaskingConfig: &models.MaskingConfig{Version: "1", SaltEnv: "SALT"}, MaskingSalt: "s",
	})
	require.NoError(t, err)
	waitSupervisorDone(t, runner)

	st := runner.Status()
	assert.Equal(t, "failed", st.State)
	assert.Contains(t, st.LastError, "3 consecutive attempts applied nothing")
	assert.Contains(t, st.LastError, "unexpected EOF")
	assert.Equal(t, int32(3), attempts.Load())
}

func TestRunnerKeepsRetryingWhileAttemptsApplyChanges(t *testing.T) {
	var (
		attempts   atomic.Int32
		checkpoint atomic.Uint64
	)

	checkpoint.Store(0x100)

	runner := NewRunner(nil)
	runner.reconnectInitial = time.Millisecond
	runner.reconnectMax = time.Millisecond
	runner.maxStalledAttempts = 2
	runner.workerFactory = func(_ ConsumerConfig, _ *StatusTracker) (Worker, error) {
		w := &stubWorker{state: "streaming"}
		w.prepareFn = func(context.Context) error {
			w.setAppliedLSN(pglogrepl.LSN(checkpoint.Load()))

			return nil
		}
		w.runFn = func(context.Context) error {
			if attempts.Add(1) == 6 {
				return ErrSnapshotPromotionHeld
			}

			w.setAppliedLSN(pglogrepl.LSN(checkpoint.Add(0x10)))

			return errors.New("receive replication message: connection reset by peer")
		}

		return w, nil
	}

	_, err := runner.Start(ConsumerConfig{
		SourceDSN: "postgres://src", TargetDSN: "postgres://dst",
		MaskingConfig: &models.MaskingConfig{Version: "1", SaltEnv: "SALT"}, MaskingSalt: "s",
	})
	require.NoError(t, err)
	waitSupervisorDone(t, runner)

	assert.Equal(t, int32(6), attempts.Load())
	assert.NotEqual(t, "failed", runner.Status().State)
}

func TestIntrospectUniqueQueryReadsKeyColumnsOnly(t *testing.T) {
	assert.Contains(t, introspectUniqueQuery,
		`on k.ord <= coalesce((pg_catalog.to_jsonb(idx) ->> 'indnkeyatts')::int, idx.indnatts)`)
	assert.Contains(t, introspectUniqueQuery, "idx.indpred is null")
	assert.Contains(t, introspectUniqueQuery, "idx.indexprs is null")
	assert.Contains(t, introspectUniqueQuery, "and idx.indisvalid")
	assert.Contains(t, introspectUniqueQuery, "where dc.conindid = idx.indexrelid and dc.condeferrable")
}

func TestBuildTableMetaKeyNeedsNotNullUniqueColumns(t *testing.T) {
	cols := []models.ColumnSchema{
		{Name: "id", DataType: "bigint"}, {Name: "code", DataType: "text", Nullable: true}, {Name: "serial", DataType: "text"},
	}

	cases := []struct {
		name       string
		tbl        models.TableSchema
		wantKey    []string
		wantUnique []string
	}{
		{"primary key wins", models.TableSchema{Name: "t", PrimaryKey: []string{"id"}, Columns: cols,
			UniqueConstraints: []models.UniqueConstraint{{Name: "a_serial", Columns: []string{"serial"}}}}, []string{"id"}, []string{"id"}},
		{"nullable unique index is skipped for the key", models.TableSchema{Name: "t", Columns: cols,
			UniqueConstraints: []models.UniqueConstraint{{Name: "a_code", Columns: []string{"code"}}, {Name: "b_serial", Columns: []string{"serial"}}}},
			[]string{"serial"}, []string{"code"}},
		{"only a nullable unique index leaves no key", models.TableSchema{Name: "t", Columns: cols,
			UniqueConstraints: []models.UniqueConstraint{{Name: "a_code", Columns: []string{"code"}}}}, nil, []string{"code"}},
		{"multi-column key with one nullable column is not a key", models.TableSchema{Name: "t", Columns: cols,
			UniqueConstraints: []models.UniqueConstraint{{Name: "a_pair", Columns: []string{"serial", "code"}}}}, nil, []string{"serial", "code"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			meta := buildTableMeta(tc.tbl)
			assert.Equal(t, tc.wantKey, meta.KeyCols)
			assert.Equal(t, tc.wantUnique, meta.UniqueCols)
		})
	}
}

func TestResolveRowIdentityUsesTheKeyTheSourceSends(t *testing.T) {
	withPK := tableMeta{KeyCols: []string{"id"}, NonComparableCols: map[string]bool{"prefs": true}}
	noKey := tableMeta{NonComparableCols: map[string]bool{"prefs": true}}

	cases := []struct {
		name          string
		ident         uint8
		flagged       []string
		meta          tableMeta
		wantCols      []string
		wantSingleRow bool
	}{
		{"default sends the primary key", 'd', []string{"id"}, withPK, []string{"id"}, false},
		{"using index sends the index columns, not the primary key", 'i', []string{"serial"}, withPK, []string{"serial"}, false},
		{"full with a usable key matches the key", 'f', []string{"id", "code", "prefs"}, withPK, []string{"id"}, false},
		{"full without a usable key matches the whole row", 'f', []string{"code", "prefs"}, noKey, []string{"code", "prefs"}, true},
		{"nothing sends no key", 'n', nil, withPK, []string{}, false},
		{"default without a primary key sends no key", 'd', nil, noKey, []string{}, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cols, singleRow := resolveRowIdentity(tc.ident, tc.flagged, tc.meta)
			assert.ElementsMatch(t, tc.wantCols, cols)
			assert.Equal(t, tc.wantSingleRow, singleRow)
		})
	}
}

func TestResolveWhereColumnsRefusesRowsItCannotIdentify(t *testing.T) {
	cases := []struct {
		name      string
		identity  []string
		row       map[string]any
		singleRow bool
		want      []string
		wantErr   bool
	}{
		{"exact key present", []string{"serial"}, map[string]any{"serial": "S1", "label": nil}, false, []string{"serial"}, false},
		{"no identity", nil, map[string]any{"id": "1"}, false, nil, true},
		{"exact key missing from the row", []string{"id", "serial"}, map[string]any{"id": "1"}, false, nil, true},
		{"exact key nullified by masking", []string{"id"}, map[string]any{"id": nil}, false, nil, true},
		{"whole-row match keeps nulls", []string{"code", "label"}, map[string]any{"code": nil, "label": "a"}, true, []string{"code", "label"}, false},
		{"whole-row match without any column", []string{"code"}, map[string]any{"label": "a"}, true, nil, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cols, err := resolveWhereColumns(tc.identity, tc.row, tc.singleRow)
			if tc.wantErr {
				require.ErrorIs(t, err, ErrNoRowIdentity)
				assert.True(t, isPermanentError(err))

				return
			}

			require.NoError(t, err)
			assert.Equal(t, tc.want, cols)
		})
	}
}

func encodeRelation(relID uint32, table string, ident byte, cols []string, keys map[string]bool) []byte {
	b := binary.BigEndian.AppendUint32([]byte{'R'}, relID)
	b = append(b, "public"...)
	b = append(b, 0)
	b = append(b, table...)
	b = append(b, 0, ident)
	b = binary.BigEndian.AppendUint16(b, uint16(len(cols)))

	for _, c := range cols {
		flags := byte(0)
		if keys[c] {
			flags = 1
		}

		b = append(b, flags)
		b = append(b, c...)
		b = append(b, 0)
		b = binary.BigEndian.AppendUint32(b, 25)
		b = binary.BigEndian.AppendUint32(b, 0xffffffff)
	}

	return b
}

func encodeNullableTuple(vals []*string) []byte {
	b := binary.BigEndian.AppendUint16(nil, uint16(len(vals)))

	for _, v := range vals {
		if v == nil {
			b = append(b, 'n')

			continue
		}

		b = append(b, 't')
		b = binary.BigEndian.AppendUint32(b, uint32(len(*v)))
		b = append(b, *v...)
	}

	return b
}

func strPtr(s string) *string { return &s }

func TestApplyUpdateAndDeleteMatchTheReplicaIdentity(t *testing.T) {
	schema := &models.DatabaseSchema{Tables: []models.TableSchema{
		{Schema: "public", Name: "devices", PrimaryKey: []string{"id"},
			UniqueConstraints: []models.UniqueConstraint{{Name: "devices_serial_key", Columns: []string{"serial"}}},
			Columns:           []models.ColumnSchema{{Name: "id", DataType: "bigint"}, {Name: "serial", DataType: "text"}, {Name: "label", DataType: "text"}}},
		{Schema: "public", Name: "tags",
			UniqueConstraints: []models.UniqueConstraint{{Name: "tags_code_key", Columns: []string{"code"}}},
			Columns:           []models.ColumnSchema{{Name: "code", DataType: "text", Nullable: true}, {Name: "label", DataType: "text"}}},
	}}
	deviceCols := []string{"id", "serial", "label"}

	cases := []struct {
		name     string
		relation []byte
		change   []byte
		want     string
		wantArgs []any
	}{
		{
			"using index update without key change finds the row by the new key",
			encodeRelation(1, "devices", 'i', deviceCols, map[string]bool{"serial": true}),
			append(binary.BigEndian.AppendUint32([]byte{'U'}, 1),
				append([]byte{'N'}, encodeNullableTuple([]*string{strPtr("1"), strPtr("S1"), strPtr("new")})...)...),
			`update "public"."devices" set "id" = $1, "label" = $2, "serial" = $3 where "serial" = $4`,
			[]any{"1", "new", "S1", "S1"},
		},
		{
			"using index update of the key finds the row by the old key",
			encodeRelation(1, "devices", 'i', deviceCols, map[string]bool{"serial": true}),
			append(append(binary.BigEndian.AppendUint32([]byte{'U'}, 1),
				append([]byte{'K'}, encodeNullableTuple([]*string{nil, strPtr("S1"), nil})...)...),
				append([]byte{'N'}, encodeNullableTuple([]*string{strPtr("1"), strPtr("S2"), strPtr("new")})...)...),
			`update "public"."devices" set "id" = $1, "label" = $2, "serial" = $3 where "serial" = $4`,
			[]any{"1", "new", "S2", "S1"},
		},
		{
			"using index delete matches the index columns, not the primary key",
			encodeRelation(1, "devices", 'i', deviceCols, map[string]bool{"serial": true}),
			append(binary.BigEndian.AppendUint32([]byte{'D'}, 1),
				append([]byte{'K'}, encodeNullableTuple([]*string{nil, strPtr("S2"), nil})...)...),
			`delete from "public"."devices" where "serial" = $1`,
			[]any{"S2"},
		},
		{
			"default delete matches the primary key",
			encodeRelation(1, "devices", 'd', deviceCols, map[string]bool{"id": true}),
			append(binary.BigEndian.AppendUint32([]byte{'D'}, 1),
				append([]byte{'K'}, encodeNullableTuple([]*string{strPtr("7"), nil, nil})...)...),
			`delete from "public"."devices" where "id" = $1`,
			[]any{"7"},
		},
		{
			"full delete without a not-null key matches one whole row",
			encodeRelation(2, "tags", 'f', []string{"code", "label"}, map[string]bool{"code": true, "label": true}),
			append(binary.BigEndian.AppendUint32([]byte{'D'}, 2),
				append([]byte{'O'}, encodeNullableTuple([]*string{nil, strPtr("a")})...)...),
			`with dblab_match as (select tableoid, ctid from "public"."tags" where "code" is null and "label" = $1 and ` +
				`pg_catalog.record_image_eq(row("code", "label"), row(null::text, $2::text)) limit 1) delete from "public"."tags" ` +
				`as dblab_row using dblab_match where dblab_row.tableoid = dblab_match.tableoid and dblab_row.ctid = dblab_match.ctid`,
			[]any{"a", "a"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, fake := newFakeTargetConsumer(t, &models.MaskingConfig{Version: "1", SaltEnv: "SALT"}, schema)
			ctx := context.Background()
			fake.answer = func(string, []any) [][]any { return [][]any{{"code", "text", ""}, {"label", "text", ""}} }

			_, err := c.handleWALData(ctx, nil, pglogrepl.XLogData{WALData: tc.relation})
			require.NoError(t, err)
			_, err = c.handleWALData(ctx, nil, pglogrepl.XLogData{WALStart: 0x10, WALData: tc.change})
			require.NoError(t, err)

			require.Len(t, fake.queries, 1)
			assert.Equal(t, tc.want, fake.queries[0])
			assert.Equal(t, tc.wantArgs, fake.args[0])
		})
	}
}

func TestApplyFailsOnUnusableIdentityAndCountsMissingRows(t *testing.T) {
	schema := &models.DatabaseSchema{Tables: []models.TableSchema{{Schema: "public", Name: "devices", PrimaryKey: []string{"id"},
		Columns: []models.ColumnSchema{{Name: "id", DataType: "bigint"}, {Name: "label", DataType: "text"}}}}}
	ctx := context.Background()
	update := append(binary.BigEndian.AppendUint32([]byte{'U'}, 1),
		append([]byte{'N'}, encodeNullableTuple([]*string{strPtr("1"), strPtr("new")})...)...)

	t.Run("replica identity nothing fails the apply", func(t *testing.T) {
		c, fake := newFakeTargetConsumer(t, &models.MaskingConfig{Version: "1", SaltEnv: "SALT"}, schema)
		_, err := c.handleWALData(ctx, nil, pglogrepl.XLogData{WALData: encodeRelation(1, "devices", 'n', []string{"id", "label"}, nil)})
		require.NoError(t, err)

		_, err = c.handleWALData(ctx, nil, pglogrepl.XLogData{WALData: update})
		require.ErrorIs(t, err, ErrNoRowIdentity)
		assert.True(t, isPermanentError(err))
		assert.Empty(t, fake.queries)
	})

	t.Run("an update and a delete that find no row are skipped and counted in their transaction", func(t *testing.T) {
		c, fake := newFakeTargetConsumer(t, &models.MaskingConfig{Version: "1", SaltEnv: "SALT"}, schema)
		fake.noRows = true

		del := append(binary.BigEndian.AppendUint32([]byte{'D'}, 1),
			append([]byte{'K'}, encodeNullableTuple([]*string{strPtr("2"), nil})...)...)
		commitWire := make([]byte, 1+1+8+8+8)
		commitWire[0] = 'C'
		binary.BigEndian.PutUint64(commitWire[10:18], 0x42)

		for _, wal := range [][]byte{
			encodeRelation(1, "devices", 'd', []string{"id", "label"}, map[string]bool{"id": true}),
			append([]byte{'B'}, make([]byte, 20)...),
			update,
			del,
		} {
			_, err := c.handleWALData(ctx, nil, pglogrepl.XLogData{WALData: wal})
			require.NoError(t, err)
		}

		divergenceWrites := 0
		for i, q := range fake.queries {
			if strings.Contains(q, "_dblab_cdc.divergence") {
				divergenceWrites++
				assert.Equal(t, []any{"public.devices", int64(1), int64(0)}, fake.args[i])
			}
		}

		assert.Equal(t, 2, divergenceWrites, "the update and the delete are each counted in the change's transaction")
		assert.Zero(t, c.Status().RowsNotFound, "a count joins the view only once its transaction commits")

		_, err := c.handleWALData(ctx, nil, pglogrepl.XLogData{WALData: commitWire})
		require.NoError(t, err)

		st := c.Status()
		assert.Equal(t, int64(2), st.RowsNotFound)
		assert.Equal(t, []string{"public.devices"}, st.PendingResyncTables)
		assert.Contains(t, strings.Join(st.Alerts, "\n"), "2 update or delete change(s) on public.devices matched no row on the target")
		assert.Zero(t, st.EventsApplied)
	})

	t.Run("divergence restored from the target is reported by a new worker after a reconnect", func(t *testing.T) {
		c, _ := newFakeTargetConsumer(t, &models.MaskingConfig{Version: "1", SaltEnv: "SALT"}, schema)
		c.divergence = map[string]tableDivergence{"public.devices": {RowsNotFound: 3}}
		c.tracker.ConfigureGuard(SlotGuardConfig{})

		st := c.Status()
		assert.Equal(t, int64(3), st.RowsNotFound)
		assert.Equal(t, []string{"public.devices"}, st.PendingResyncTables)
		assert.Len(t, st.Alerts, 1)
	})
}

func TestCommitCopyStateRunsInTheCopyTransaction(t *testing.T) {
	c, fake := newFakeTargetConsumer(t, &models.MaskingConfig{Version: "1", SaltEnv: "SALT"}, &models.DatabaseSchema{})
	c.pipeline.RestoreState(PipelineStateSnapshot{RecreatedTables: []string{"public.devices", "public.orders"}})

	require.NoError(t, c.commitCopyState(context.Background(), fake, 0x42, copyPlan{names: []string{"public.devices"}}))
	assert.Equal(t, []string{"public.orders"}, c.pipeline.ExportState().RecreatedTables, "a copied table is no longer recreated")

	require.Len(t, fake.queries, 4)
	assert.Contains(t, fake.queries[0], "insert into _dblab_cdc.checkpoint")
	assert.Equal(t, `delete from _dblab_cdc.copy_pending where slot_name = $1`, fake.queries[1])
	assert.Equal(t, `delete from _dblab_cdc.divergence where table_name = any($1)`, fake.queries[2])
	assert.Equal(t, []any{[]string{"public.devices"}}, fake.args[2])
	assert.Contains(t, fake.queries[3], "insert into _dblab_cdc.masking_state")
}

func TestACopyRecordsTheMaskingAlgorithmItRewroteTheTargetWith(t *testing.T) {
	c, fake := newFakeTargetConsumer(t, &models.MaskingConfig{Version: "1", SaltEnv: "SALT"}, &models.DatabaseSchema{})
	assert.Equal(t, masking.AlgorithmVersion, c.pipeline.ExportState().MaskingAlgorithm, "a target without a state")

	c.pipeline.RestoreState(PipelineStateSnapshot{})
	assert.Zero(t, c.pipeline.ExportState().MaskingAlgorithm, "a state that records no version keeps none")

	require.NoError(t, c.commitCopyState(context.Background(), fake, 0x42, copyPlan{}))
	assert.Equal(t, masking.AlgorithmVersion, c.pipeline.ExportState().MaskingAlgorithm)

	saved := fake.args[len(fake.args)-1]
	require.Len(t, saved, 1)
	assert.Contains(t, saved[0], fmt.Sprintf(`"masking_algorithm":%d`, masking.AlgorithmVersion))
}

func TestStartRefusesATargetOfAnotherMaskingAlgorithm(t *testing.T) {
	current := masking.AlgorithmVersion
	resume := startInputs{hasCheckpoint: true, slotExists: true, createSlot: true, runInitialCopy: true}
	resync := startInputs{hasCheckpoint: true, slotExists: true, createSlot: true, runInitialCopy: true, forceResync: true}
	resyncNoSlot := startInputs{hasCheckpoint: true, createSlot: true, runInitialCopy: true, forceResync: true}
	retry := startInputs{slotExists: true, createSlot: true, copyPending: true}
	firstCopy := startInputs{createSlot: true, runInitialCopy: true}
	resyncNoCopy := startInputs{hasCheckpoint: true, slotExists: true, createSlot: true, forceResync: true}
	resyncAsIs := startInputs{slotExists: true, forceResync: true}
	namedLSN := startInputs{hasCheckpoint: true, slotExists: true, runInitialCopy: true, forceResync: true, explicitStartLSN: true}

	cases := []struct {
		name            string
		stored          int
		in              startInputs
		pendingTruncate bool
		wantAction      startAction
		wantErr         bool
	}{
		{"a resume of a target of this version", current, resume, false, startActionResume, false},
		{"a resume of a target that records no version", 0, resume, false, startActionResume, true},
		{"a resume of a target of a later version", current + 1, resume, false, startActionResume, true},
		{"force_resync recreating the slot for a copy", 0, resync, false, startActionRecreateCopy, false},
		{"force_resync creating a slot for a copy", 0, resyncNoSlot, false, startActionCreateAndCopy, false},
		{"the retry of a copy a force_resync started", 0, retry, true, startActionRecreateCopy, false},
		{"the retry of a copy that does not truncate first", 0, retry, false, startActionRecreateCopy, true},
		{"a first copy that does not truncate first", 0, firstCopy, false, startActionCreateAndCopy, true},
		{"force_resync without a copy", 0, resyncNoCopy, false, startActionRecreateNoCopy, true},
		{"force_resync on the slot as it is", 0, resyncAsIs, false, startActionUseExistingRaw, true},
		{"a named start_lsn", 0, namedLSN, false, startActionExplicitLSN, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := newFakeTargetConsumer(t, &models.MaskingConfig{Version: "1", SaltEnv: "SALT"}, &models.DatabaseSchema{})
			c.pipeline.RestoreState(PipelineStateSnapshot{MaskingAlgorithm: tc.stored})

			action, err := c.decideStart(c.pipeline, slotRecord{inputs: tc.in, pendingTruncate: tc.pendingTruncate})

			assert.Equal(t, tc.wantAction, action)
			assert.False(t, c.slotUnrecorded)

			if !tc.wantErr {
				require.NoError(t, err)

				return
			}

			require.ErrorIs(t, err, ErrMaskingAlgorithmChanged)
			assert.True(t, isPermanentError(err))
			assert.Contains(t, err.Error(), "force_resync and run_initial_copy")
		})
	}
}

func TestMarkCopyStartWritesThePendingMarkForCopiesOnly(t *testing.T) {
	cases := []struct {
		name         string
		action       startAction
		forceResync  bool
		pendingTrunc bool
		wantMark     bool
		wantTruncate bool
	}{
		{"create and copy", startActionCreateAndCopy, false, false, true, false},
		{"force resync recreates and copies", startActionRecreateCopy, true, false, true, true},
		{"a pending truncating copy stays truncating", startActionRecreateCopy, false, true, true, true},
		{"resume writes nothing", startActionResume, false, false, false, false},
		{"slot without copy writes nothing", startActionCreateNoCopy, true, false, false, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, fake := newFakeTargetConsumer(t, &models.MaskingConfig{Version: "1", SaltEnv: "SALT"}, &models.DatabaseSchema{})
			c.cfg.ForceResync = tc.forceResync

			require.NoError(t, c.markCopyStart(context.Background(), fake, tc.action, tc.pendingTrunc))

			if !tc.wantMark {
				assert.Empty(t, fake.queries)

				return
			}

			require.Len(t, fake.queries, 1)
			assert.Contains(t, fake.queries[0], "insert into _dblab_cdc.copy_pending")
			assert.Equal(t, []any{c.cfg.SlotName, tc.wantTruncate}, fake.args[0])
			assert.Equal(t, tc.wantTruncate, c.truncateBeforeCopy)
		})
	}
}

func TestRunInitialCopyRefusesToCopyWithoutASnapshot(t *testing.T) {
	c, err := NewConsumer(ConsumerConfig{
		SourceDSN: "postgres://src", TargetDSN: "postgres://dst",
		MaskingConfig: &models.MaskingConfig{Version: "1", SaltEnv: "SALT"}, MaskingSalt: "s",
	}, nil)
	require.NoError(t, err)

	require.ErrorContains(t, c.runInitialCopy(context.Background(), "", 0), "exported snapshot")
	require.ErrorContains(t, c.runInitialCopy(context.Background(), "00000003-00000002-1", 0), "exported snapshot")
}

func TestCopyPlanFromSnapshotMasksWhatAppearedAfterPrepare(t *testing.T) {
	prepared := &models.DatabaseSchema{Tables: []models.TableSchema{{Schema: "public", Name: "users", PrimaryKey: []string{"id"},
		Columns: []models.ColumnSchema{{Name: "id", DataType: "bigint"}, {Name: "email", DataType: "text"}}}}}
	snapshot := &models.DatabaseSchema{Tables: []models.TableSchema{
		{Schema: "public", Name: "invoices", PrimaryKey: []string{"id"},
			Columns: []models.ColumnSchema{{Name: "id", DataType: "bigint"}, {Name: "customer_email", DataType: "text"}}},
		{Schema: "public", Name: "users", PrimaryKey: []string{"id"}, Columns: []models.ColumnSchema{
			{Name: "id", DataType: "bigint"}, {Name: "email", DataType: "text"}, {Name: "loyalty_note", DataType: "text", Nullable: true}}},
	}}
	ctx := context.Background()

	t.Run("auto_obfuscate gives new tables and columns rules before their rows are copied", func(t *testing.T) {
		cfg := &models.MaskingConfig{Version: "1", SaltEnv: "SALT", NewColumnPolicy: models.NewColumnPolicyAutoObfuscate}
		c, fake := newFakeTargetConsumer(t, cfg, prepared)

		plan, err := c.copyPlanFromSnapshot(ctx, nil, snapshot, prepared)
		require.NoError(t, err)

		names := make([]string, 0, len(plan.tables))
		for _, tbl := range plan.tables {
			names = append(names, tbl.QualifiedName())
		}

		assert.ElementsMatch(t, []string{"public.invoices", "public.users"}, names)
		assert.ElementsMatch(t, []string{"public.invoices", "public.users"}, plan.names)
		assert.Equal(t, []string{
			`create table if not exists "public"."invoices" ("id" bigint not null, "customer_email" text not null, primary key ("id"))`,
			`alter table "public"."users" add column if not exists "loyalty_note" text`,
		}, fake.queries)

		res, err := c.pipeline.ProcessInitialRow("public.invoices", map[string]any{"id": "1", "customer_email": "bill@corp.io"})
		require.NoError(t, err)
		assert.NotEqual(t, "bill@corp.io", res.MaskedNewRow["customer_email"])

		res, err = c.pipeline.ProcessInitialRow("public.users", map[string]any{"id": "1", "email": "a@corp.io", "loyalty_note": "vip"})
		require.NoError(t, err)
		assert.NotEqual(t, "vip", res.MaskedNewRow["loyalty_note"])
	})

	t.Run("fail_closed holds the copy before any DDL or row", func(t *testing.T) {
		cfg := &models.MaskingConfig{Version: "1", SaltEnv: "SALT", NewColumnPolicy: models.NewColumnPolicyFailClosed}
		c, fake := newFakeTargetConsumer(t, cfg, prepared)

		_, err := c.copyPlanFromSnapshot(ctx, nil, snapshot, prepared)
		require.ErrorIs(t, err, ErrSnapshotPromotionHeld)
		assert.Empty(t, fake.queries)
		assert.True(t, c.pipeline.IsHeld())
	})

	t.Run("a target that lacks a source table and column gets them before the copy truncates", func(t *testing.T) {
		cfg := &models.MaskingConfig{Version: "1", SaltEnv: "SALT", NewColumnPolicy: models.NewColumnPolicyAutoObfuscate}
		c, fake := newFakeTargetConsumer(t, cfg, snapshot)
		target := &models.DatabaseSchema{Tables: []models.TableSchema{{Schema: "public", Name: "users", PrimaryKey: []string{"id"},
			Columns: []models.ColumnSchema{{Name: "id", DataType: "bigint"}, {Name: "email", DataType: "text"}}}}}

		plan, err := c.copyPlanFromSnapshot(ctx, nil, snapshot, target)
		require.NoError(t, err)

		assert.Equal(t, []string{
			`create table if not exists "public"."invoices" ("id" bigint not null, "customer_email" text not null, primary key ("id"))`,
			`alter table "public"."users" add column if not exists "loyalty_note" text`,
		}, fake.queries)
		assert.ElementsMatch(t, []string{"public.invoices", "public.users"}, plan.names)
	})

	t.Run("a table the target still lacks is neither truncated nor copied", func(t *testing.T) {
		cfg := &models.MaskingConfig{Version: "1", SaltEnv: "SALT", NewColumnPolicy: models.NewColumnPolicyAutoObfuscate,
			Rules: []models.MaskingRule{{Table: "public.invoices", Transform: models.TransformExcludeTable}}}
		c, _ := newFakeTargetConsumer(t, cfg, snapshot)

		plan, err := c.copyPlanFromSnapshot(ctx, nil, snapshot, prepared)
		require.NoError(t, err)
		assert.Equal(t, []string{"public.users"}, plan.names)
	})
}

func TestPipelineForgetsDroppedColumnsAndTables(t *testing.T) {
	users := func(cols ...string) models.TableSchema {
		tbl := models.TableSchema{Schema: "public", Name: "users"}
		for _, c := range cols {
			tbl.Columns = append(tbl.Columns, models.ColumnSchema{Name: c, DataType: "text", Nullable: true})
		}

		return tbl
	}
	orders := models.TableSchema{Schema: "public", Name: "orders", Columns: []models.ColumnSchema{{Name: "id", DataType: "bigint"}}}
	failClosed := &models.MaskingConfig{Version: "1", SaltEnv: "SALT", NewColumnPolicy: models.NewColumnPolicyFailClosed}
	autoObf := &models.MaskingConfig{Version: "1", SaltEnv: "SALT", NewColumnPolicy: models.NewColumnPolicyAutoObfuscate}

	newPipe := func(t *testing.T, cfg *models.MaskingConfig, tables ...models.TableSchema) *Pipeline {
		eng, err := masking.NewEngine(cfg, "forget-salt")
		require.NoError(t, err)
		pipe, err := NewPipeline(cfg, eng, &models.DatabaseSchema{Tables: tables}, nil, DDLCaptureModeEventTrigger)
		require.NoError(t, err)

		return pipe
	}

	t.Run("a column dropped and added again in the stream is a new column under fail_closed", func(t *testing.T) {
		pipe := newPipe(t, failClosed, users("id", "token"), orders)

		_, drifts, err := pipe.HandleSchemaSnapshot(&models.DatabaseSchema{Tables: []models.TableSchema{users("id"), orders}})
		require.NoError(t, err)
		require.Empty(t, drifts)
		assert.NotContains(t, pipe.ExportState().BaselineColumns["public.users"], "token")

		_, drifts, err = pipe.HandleSchemaSnapshot(&models.DatabaseSchema{Tables: []models.TableSchema{users("id", "token"), orders}})
		require.NoError(t, err)
		require.Len(t, drifts, 1)
		assert.True(t, drifts[0].HoldSnapshotPromotion)
		assert.True(t, pipe.IsHeld())
	})

	t.Run("a table dropped and created again in the stream is a new table", func(t *testing.T) {
		pipe := newPipe(t, failClosed, users("id"), orders)

		_, _, err := pipe.HandleSchemaSnapshot(&models.DatabaseSchema{Tables: []models.TableSchema{users("id")}})
		require.NoError(t, err)
		assert.NotContains(t, pipe.ExportState().BaselineColumns, "public.orders")

		_, err = pipe.ProcessCDCEvent(CDCEvent{Operation: OpInsert, Table: "public.orders", NewRow: map[string]any{"id": "1"}})
		require.ErrorIs(t, err, ErrSnapshotPromotionHeld)
	})

	t.Run("a dropped column loses its dynamic rule", func(t *testing.T) {
		pipe := newPipe(t, autoObf, users("id"))

		_, _, err := pipe.HandleSchemaSnapshot(&models.DatabaseSchema{Tables: []models.TableSchema{users("id", "note")}})
		require.NoError(t, err)
		require.Contains(t, pipe.ExportState().DynamicRules["public.users"], "note")

		_, _, err = pipe.HandleSchemaSnapshot(&models.DatabaseSchema{Tables: []models.TableSchema{users("id")}})
		require.NoError(t, err)
		assert.NotContains(t, pipe.ExportState().DynamicRules["public.users"], "note")
	})

	t.Run("dropping a partition keeps the root's baseline", func(t *testing.T) {
		root := models.TableSchema{Schema: "public", Name: "events", IsPartitioned: true, Columns: []models.ColumnSchema{{Name: "id", DataType: "bigint"}}}
		leaf := models.TableSchema{Schema: "public", Name: "events_p1", IsPartition: true, ParentTable: "public.events",
			Columns: []models.ColumnSchema{{Name: "id", DataType: "bigint"}}}
		pipe := newPipe(t, failClosed, root, leaf)

		_, _, err := pipe.HandleSchemaSnapshot(&models.DatabaseSchema{Tables: []models.TableSchema{root}})
		require.NoError(t, err)
		assert.Contains(t, pipe.ExportState().BaselineColumns["public.events"], "id")
	})

	t.Run("on resume what the live source lacks is forgotten and a hold on it released", func(t *testing.T) {
		pipe := newPipe(t, failClosed, users("id"))
		released := restoreState(t, pipe, PipelineStateSnapshot{
			BaselineColumns: map[string]map[string]bool{"public.users": {"id": true, "token": true}, "public.legacy": {"id": true}},
			DynamicRules:    map[string]map[string]models.MaskingRule{"public.users": {"note": {Transform: models.TransformRedact}}},
			HeldPromotion:   true,
			HeldColumns:     map[string]map[string]bool{"public.users": {"ssn": true}},
		}, true, &models.DatabaseSchema{Tables: []models.TableSchema{users("id")}})

		assert.True(t, released, "the only held column was dropped while CDC was down")
		assert.False(t, pipe.IsHeld())

		snap := pipe.ExportState()
		assert.Equal(t, map[string]map[string]bool{"public.users": {"id": true}}, snap.BaselineColumns)
		assert.Empty(t, snap.DynamicRules["public.users"])

		_, err := pipe.ProcessCDCEvent(CDCEvent{Operation: OpInsert, Table: "public.users", NewRow: map[string]any{"id": "1", "token": "raw"}})
		require.ErrorIs(t, err, ErrSnapshotPromotionHeld)
	})
}

func TestRestoreTargetStateRestoresWheneverTheTargetHasOne(t *testing.T) {
	cfg := &models.MaskingConfig{Version: "1", SaltEnv: "SALT", NewColumnPolicy: models.NewColumnPolicyAutoObfuscate}
	live := &models.DatabaseSchema{Tables: []models.TableSchema{{Schema: "public", Name: "users", Columns: []models.ColumnSchema{
		{Name: "id", DataType: "bigint"}, {Name: "loyalty_note", DataType: "text"},
	}}}}
	saved := PipelineStateSnapshot{
		BaselineColumns: map[string]map[string]bool{"public.users": {"id": true}},
		DynamicRules:    map[string]map[string]models.MaskingRule{"public.users": {"loyalty_note": {Transform: models.TransformRedact}}},
	}

	for _, hasSaved := range []bool{true, false} {
		eng, err := masking.NewEngine(cfg, "restore-salt")
		require.NoError(t, err)
		pipe, err := NewPipeline(cfg, eng, live, nil, DDLCaptureModeEventTrigger)
		require.NoError(t, err)

		assert.False(t, restoreState(t, pipe, saved, hasSaved, live))

		_, hasRule := pipe.ExportState().DynamicRules["public.users"]["loyalty_note"]
		assert.Equal(t, hasSaved, hasRule)
	}
}

func TestResolveStartPointLeavesTheSlotAloneWhileHeld(t *testing.T) {
	cfg := &models.MaskingConfig{Version: "1", SaltEnv: "SALT", NewColumnPolicy: models.NewColumnPolicyFailClosed}
	c, _ := newFakeTargetConsumer(t, cfg, &models.DatabaseSchema{})
	c.cfg.ForceResync = true
	c.pipeline.RestoreState(PipelineStateSnapshot{HeldPromotion: true, HoldReasons: []string{"held"}})

	// no connection is open: anything past the hold check would fail on a nil connection.
	_, _, created, runCopy, err := c.resolveStartPoint(context.Background())
	require.ErrorIs(t, err, ErrSnapshotPromotionHeld)
	assert.False(t, created)
	assert.False(t, runCopy)
	assert.NoError(t, c.checkStartRefusal(context.Background(), c.pipeline), "a held start is not refused")
}

func TestHeldPipelineShowsHeldEvenWhenItsSlotIsMissing(t *testing.T) {
	c, _ := newFakeTargetConsumer(t, &models.MaskingConfig{Version: "1", SaltEnv: "SALT"}, &models.DatabaseSchema{})
	c.setPhase(cdcStateHeld)
	c.tracker.RecordSample(SlotLagSnapshot{SlotName: "dblab_cdc_slot", SlotLost: true})

	st := c.Status()
	assert.Equal(t, "held", st.State)
	assert.True(t, st.HeldPromotion)
}

func TestStreamLoopKeepsConsumingWhileSlotLagIsCritical(t *testing.T) {
	c, err := NewConsumer(ConsumerConfig{
		SourceDSN: "postgres://src", TargetDSN: "postgres://dst",
		MaskingConfig: &models.MaskingConfig{Version: "1", SaltEnv: "SALT"}, MaskingSalt: "s",
	}, nil)
	require.NoError(t, err)

	c.tracker.RecordSample(SlotLagSnapshot{SlotName: "dblab_cdc_slot", RestartLSN: "0/1", LagBytes: 990, MaxSlotWALKeepBytes: 1000})
	c.schemaRefreshCh <- struct{}{}

	// past the lag check the loop refreshes the source schema, which fails here without a connection.
	err = c.streamLoop(context.Background())
	require.ErrorContains(t, err, "refresh source schema")
	assert.NotErrorIs(t, err, ErrSlotLostResyncRequired)
}

func TestStreamTruncateNeverCascades(t *testing.T) {
	schema := &models.DatabaseSchema{Tables: []models.TableSchema{{Schema: "public", Name: "devices", PrimaryKey: []string{"id"},
		Columns: []models.ColumnSchema{{Name: "id", DataType: "bigint"}}}}}
	c, fake := newFakeTargetConsumer(t, &models.MaskingConfig{Version: "1", SaltEnv: "SALT"}, schema)
	ctx := context.Background()

	_, err := c.handleWALData(ctx, nil, pglogrepl.XLogData{WALData: encodeRelation(1, "devices", 'd', []string{"id"}, map[string]bool{"id": true})})
	require.NoError(t, err)

	truncate := binary.BigEndian.AppendUint32([]byte{'T'}, 1)
	truncate = append(truncate, truncateOptCascade|truncateOptRestart)
	truncate = binary.BigEndian.AppendUint32(truncate, 1)

	_, err = c.handleWALData(ctx, nil, pglogrepl.XLogData{WALData: truncate})
	require.NoError(t, err)
	assert.Equal(t, []string{`truncate table only "public"."devices" restart identity`}, fake.queries)
}

func TestSupervisorCountsALongHealthyRunAsProgress(t *testing.T) {
	var attempts atomic.Int32

	runner := NewRunner(nil)
	runner.reconnectInitial = time.Millisecond
	runner.reconnectMax = time.Millisecond
	runner.maxStalledAttempts = 2
	runner.workerFactory = func(_ ConsumerConfig, _ *StatusTracker) (Worker, error) {
		return &stubWorker{state: "streaming", runFn: func(context.Context) error {
			if attempts.Add(1) == 5 {
				return ErrSnapshotPromotionHeld
			}

			// a quiet source: streamed far longer than the healthy-run threshold, applied nothing.
			time.Sleep(30 * time.Millisecond)

			return errors.New("receive replication message: connection reset by peer")
		}}, nil
	}

	_, err := runner.Start(ConsumerConfig{
		SourceDSN: "postgres://src", TargetDSN: "postgres://dst",
		MaskingConfig: &models.MaskingConfig{Version: "1", SaltEnv: "SALT"}, MaskingSalt: "s",
	})
	require.NoError(t, err)
	waitSupervisorDone(t, runner)

	assert.Equal(t, int32(5), attempts.Load())
	assert.NotEqual(t, "failed", runner.Status().State)
}

func TestRunnerStopEndsAFailedRun(t *testing.T) {
	runner := NewRunner(nil)
	runner.reconnectInitial = time.Millisecond
	runner.workerFactory = func(_ ConsumerConfig, _ *StatusTracker) (Worker, error) {
		return &stubWorker{state: "streaming", prepareFn: func(context.Context) error { return ErrSlotMissing }}, nil
	}

	_, err := runner.Start(ConsumerConfig{
		SourceDSN: "postgres://src", TargetDSN: "postgres://dst",
		MaskingConfig: &models.MaskingConfig{Version: "1", SaltEnv: "SALT"}, MaskingSalt: "s",
	})
	require.NoError(t, err)
	waitSupervisorDone(t, runner)
	require.Equal(t, "failed", runner.Status().State)

	st, err := runner.Stop(context.Background(), TeardownOptions{})
	require.NoError(t, err)
	assert.Equal(t, "stopped", st.State)
	assert.False(t, st.Running)
	assert.Equal(t, "stopped", runner.Status().State)
}

func TestRunnerReportsStartingWhileAWorkerHasNoStateYet(t *testing.T) {
	prepareEntered := make(chan struct{})
	prepareResult := make(chan error)

	runner := NewRunner(nil)
	runner.reconnectInitial = time.Millisecond
	runner.reconnectMax = time.Millisecond
	runner.workerFactory = func(_ ConsumerConfig, _ *StatusTracker) (Worker, error) {
		return &stubWorker{state: "stopped", prepareFn: func(ctx context.Context) error {
			prepareEntered <- struct{}{}

			select {
			case err := <-prepareResult:
				return err
			case <-ctx.Done():
				return ctx.Err()
			}
		}}, nil
	}

	st, err := runner.Start(ConsumerConfig{
		SourceDSN: "postgres://src", TargetDSN: "postgres://dst",
		MaskingConfig: &models.MaskingConfig{Version: "1", SaltEnv: "SALT"}, MaskingSalt: "s",
	})
	require.NoError(t, err)
	assert.Equal(t, "starting", st.State)
	assert.Equal(t, "starting", runner.Status().State)

	<-prepareEntered
	assert.Equal(t, "starting", runner.Status().State, "the first attempt prepares")

	prepareResult <- errors.New("connect source control DB: connection refused")
	<-prepareEntered
	assert.Equal(t, "starting", runner.Status().State, "the retry prepares")

	st, err = runner.Stop(context.Background(), TeardownOptions{})
	require.NoError(t, err)
	assert.Equal(t, "stopped", st.State)
	assert.Equal(t, "stopped", runner.Status().State)
}

func TestConsumerStatusBeforeItStreams(t *testing.T) {
	cases := []struct {
		name, phase, lastError, want string
		earlierHold                  bool
	}{
		{name: "never prepared", phase: "stopped", want: "stopped"},
		{name: "prepare failed before the error is recorded", phase: "error", want: "error"},
		{name: "error recorded", phase: "error", lastError: "connection refused", want: "error"},
		{name: "loading the masking state", phase: "initial_copy", want: "starting"},
		{name: "never prepared after a held start", phase: "stopped", earlierHold: true, want: "stopped"},
		{name: "loading the masking state after a held start", phase: "initial_copy", earlierHold: true, want: "starting"},
		{name: "error after a held start", phase: "error", lastError: "connection refused", earlierHold: true, want: "error"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, err := NewConsumer(ConsumerConfig{
				SourceDSN: "postgres://src", TargetDSN: "postgres://dst",
				MaskingConfig: &models.MaskingConfig{Version: "1", SaltEnv: "SALT"}, MaskingSalt: "s",
			}, nil)
			require.NoError(t, err)

			if tc.earlierHold {
				c.tracker.AttachPipeline(heldPipeline(t, c, "held by an earlier start"))
			}

			c.phase, c.lastError = tc.phase, tc.lastError

			st := c.Status()
			assert.Equal(t, tc.want, st.State)
			assert.Equal(t, tc.earlierHold, st.HeldPromotion)
		})
	}
}

// heldPipeline returns a pipeline of c restored from a masking state held for reason.
func heldPipeline(t *testing.T, c *Consumer, reason string) *Pipeline {
	t.Helper()

	pipe, err := NewPipeline(c.cfg.MaskingConfig, c.engine, &models.DatabaseSchema{}, c.guard, DDLCaptureModeEventTrigger)
	require.NoError(t, err)

	pipe.RestoreState(PipelineStateSnapshot{HeldPromotion: true, HoldReasons: []string{reason}})

	return pipe
}

// preparingConsumer is a Consumer whose Prepare stops where the real one loads the masking state of
// the target until release is closed, and then attaches own.
type preparingConsumer struct {
	*Consumer
	own              *Pipeline
	entered, release chan struct{}
}

func (w *preparingConsumer) Prepare(ctx context.Context) error {
	w.setPhase(cdcStateInitialCopy)
	close(w.entered)

	select {
	case <-w.release:
	case <-ctx.Done():
		return ctx.Err()
	}

	w.attachPipeline(w.own)

	return nil
}

func TestRunnerReportsStartingUntilTheConsumerLoadsItsOwnHold(t *testing.T) {
	cfg := ConsumerConfig{SourceDSN: "postgres://src", TargetDSN: "postgres://dst", MaskingSalt: "s",
		MaskingConfig: &models.MaskingConfig{Version: "1", SaltEnv: "SALT", NewColumnPolicy: models.NewColumnPolicyFailClosed}}
	tracker := NewStatusTracker(SlotGuardConfig{}, DDLCaptureModeEventTrigger)

	earlier, err := NewConsumer(cfg, tracker)
	require.NoError(t, err)
	earlier.attachPipeline(heldPipeline(t, earlier, "public.profiles.bio is held"))

	worker := &preparingConsumer{entered: make(chan struct{}), release: make(chan struct{})}
	runner := NewRunner(tracker)
	runner.workerFactory = func(cfg ConsumerConfig, tr *StatusTracker) (Worker, error) {
		c, err := NewConsumer(cfg, tr)
		if err != nil {
			return nil, err
		}

		worker.Consumer, worker.own = c, heldPipeline(t, c, "public.users.ssn_unmapped is held")

		return worker, nil
	}

	t.Cleanup(func() { _, _ = runner.Stop(context.Background(), TeardownOptions{}) })

	st, err := runner.Start(cfg)
	require.NoError(t, err)
	assert.Equal(t, cdcStateStarting, st.State)

	<-worker.entered

	st = runner.Status()
	assert.Equal(t, cdcStateStarting, st.State, "the hold of the earlier start is not the state of this one")
	assert.True(t, st.HeldPromotion, "the hold of the earlier start keeps gating promotion")
	assert.Equal(t, []string{"public.profiles.bio is held"}, st.HoldReasons)
	assert.True(t, runner.HoldLoaded())

	close(worker.release)
	waitSupervisorDone(t, runner)

	st = runner.Status()
	assert.Equal(t, cdcStateHeld, st.State)
	assert.True(t, st.HeldPromotion)
	assert.Equal(t, []string{"public.users.ssn_unmapped is held"}, st.HoldReasons)
}

func TestRunnerApproveColumnWaitsOnlyForASupervisedConsumer(t *testing.T) {
	cfg := ConsumerConfig{SourceDSN: "postgres://src", TargetDSN: "postgres://dst", MaskingSalt: "s",
		MaskingConfig: &models.MaskingConfig{Version: "1", SaltEnv: "SALT"}}
	worker := &preparingConsumer{entered: make(chan struct{}), release: make(chan struct{})}
	runner := NewRunner(nil)
	runner.workerFactory = func(cfg ConsumerConfig, tr *StatusTracker) (Worker, error) {
		c, err := NewConsumer(cfg, tr)
		if err != nil {
			return nil, err
		}

		worker.Consumer = c

		return worker, nil
	}

	_, err := runner.Start(cfg)
	require.NoError(t, err)
	<-worker.entered

	_, err = runner.ApproveColumn(context.Background(), "public.users", "ssn_unmapped")
	require.ErrorIs(t, err, ErrConsumerNotPrepared, "a start that is preparing loads the masking state shortly")

	_, err = runner.Stop(context.Background(), TeardownOptions{})
	require.NoError(t, err)

	_, err = runner.ApproveColumn(context.Background(), "public.users", "ssn_unmapped")
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrConsumerNotPrepared, "a stopped start never loads it")
}

func TestCatalogPollerChecksReplicaIdentityInEveryMode(t *testing.T) {
	for _, mode := range []string{DDLCaptureModeEventTrigger, DDLCaptureModeCatalogDiff} {
		t.Run(mode, func(t *testing.T) {
			c, err := NewConsumer(ConsumerConfig{SourceDSN: "postgres://src", TargetDSN: "postgres://dst", DDLCaptureMode: mode,
				CatalogPollInterval: time.Millisecond, MaskingConfig: &models.MaskingConfig{Version: "1", SaltEnv: "SALT"},
				MaskingSalt: "s"}, nil)
			require.NoError(t, err)

			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})

			go func() {
				defer close(done)
				c.runCatalogPoller(ctx)
			}()

			// without a source connection the check reports that it could not read the publication.
			checked := func() bool {
				return strings.Contains(strings.Join(c.Status().Alerts, "\n"), "check the replica identity")
			}

			require.Eventually(t, checked, 5*time.Second, time.Millisecond, "alerts: %q", c.Status().Alerts)
			cancel()
			<-done

			assert.Equal(t, mode == DDLCaptureModeCatalogDiff, len(c.schemaRefreshCh) == 1, "schema refresh requested")
		})
	}
}

func TestRunnerStartCancelsTheContextOfAHeldRun(t *testing.T) {
	runs := make(chan context.Context, 2)
	runner := NewRunner(nil)
	runner.workerFactory = func(_ ConsumerConfig, _ *StatusTracker) (Worker, error) {
		return &stubWorker{state: cdcStateHeld, runFn: func(ctx context.Context) error {
			runs <- ctx

			return ErrSnapshotPromotionHeld
		}}, nil
	}

	cfg := ConsumerConfig{SourceDSN: "postgres://src", TargetDSN: "postgres://dst",
		MaskingConfig: &models.MaskingConfig{Version: "1", SaltEnv: "SALT"}, MaskingSalt: "s"}

	_, err := runner.Start(cfg)
	require.NoError(t, err)
	waitSupervisorDone(t, runner)

	held := <-runs
	require.NoError(t, held.Err(), "a held run keeps its context until the next start")

	_, err = runner.Start(cfg)
	require.NoError(t, err)
	waitSupervisorDone(t, runner)
	require.ErrorIs(t, held.Err(), context.Canceled)

	_, err = runner.Stop(context.Background(), TeardownOptions{})
	require.NoError(t, err)
	require.ErrorIs(t, (<-runs).Err(), context.Canceled)
}

func TestMadeProgressCountsACompletedCopy(t *testing.T) {
	cases := []struct {
		name   string
		worker *stubWorker
		want   bool
	}{
		{"nothing applied", &stubWorker{appliedLSN: 0x100}, false},
		{"stream moved past the start", &stubWorker{appliedLSN: 0x110}, true},
		{"copy committed at the start position", &stubWorker{appliedLSN: 0x100, copyDone: true}, true},
		{"copy committed without a position", &stubWorker{copyDone: true}, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, madeProgress(tc.worker, 0x100))
		})
	}
}

func TestRunnerRepeatsForceResyncUntilAStartRecordsIt(t *testing.T) {
	var (
		attempts     atomic.Int32
		callerHook   atomic.Int32
		mu           sync.Mutex
		forceResyncs []bool
	)

	runner := NewRunner(nil)
	runner.reconnectInitial = time.Millisecond
	runner.reconnectMax = time.Millisecond
	runner.maxStalledAttempts = 10
	runner.workerFactory = func(cfg ConsumerConfig, _ *StatusTracker) (Worker, error) {
		mu.Lock()
		forceResyncs = append(forceResyncs, cfg.ForceResync)
		mu.Unlock()

		w := &stubWorker{state: "streaming"}
		w.prepareFn = func(context.Context) error {
			if attempts.Add(1) == 2 {
				cfg.OnResyncRecorded()
			}

			return nil
		}
		w.runFn = func(context.Context) error {
			if attempts.Load() >= 3 {
				return ErrSnapshotPromotionHeld
			}

			return errors.New("receive replication message: connection reset by peer")
		}

		return w, nil
	}

	_, err := runner.Start(ConsumerConfig{
		SourceDSN: "postgres://src", TargetDSN: "postgres://dst", ForceResync: true,
		MaskingConfig: &models.MaskingConfig{Version: "1", SaltEnv: "SALT"}, MaskingSalt: "s",
		OnResyncRecorded: func() { callerHook.Add(1) },
	})
	require.NoError(t, err)
	waitSupervisorDone(t, runner)

	mu.Lock()
	defer mu.Unlock()

	assert.Equal(t, []bool{true, true, false}, forceResyncs, "a retry before the resync is recorded performs it again")
	assert.Equal(t, int32(1), callerHook.Load())
}

func TestMergeLegacyPipelineStatesNeverKeepsAMaskedColumnInBaseline(t *testing.T) {
	merged := mergeLegacyPipelineStates([]PipelineStateSnapshot{
		{BaselineColumns: map[string]map[string]bool{"public.users": {"id": true, "token": true, "ssn": true}},
			DynamicRules: map[string]map[string]models.MaskingRule{"public.users": {"token": {Transform: models.TransformRedact}}}},
		{BaselineColumns: map[string]map[string]bool{"public.users": {"id": true, "token": true, "ssn": true}},
			HeldPromotion: true, HeldColumns: map[string]map[string]bool{"public.users": {"ssn": true}}},
	})

	assert.Equal(t, map[string]map[string]bool{"public.users": {"id": true}}, merged.BaselineColumns,
		"a column every slot has in baseline stays out of it when a slot obfuscates or holds it")
	assert.Contains(t, merged.DynamicRules["public.users"], "token")
	assert.True(t, merged.HeldColumns["public.users"]["ssn"])
}

func TestCopyCommittedClearsTheDivergenceOfTheCopiedTables(t *testing.T) {
	c, _ := newFakeTargetConsumer(t, &models.MaskingConfig{Version: "1", SaltEnv: "SALT"}, liveUsers(0))
	c.divergence = map[string]tableDivergence{"public.users": {RowsNotFound: 3}, "public.orders": {SkippedChanges: 1}}

	c.copyCommitted(0x42, 7, copyPlan{names: []string{"public.users"}})

	st := c.Status()
	assert.True(t, st.InitialCopyCompleted)
	assert.Equal(t, int64(7), st.InitialRowsApplied)
	assert.Equal(t, []string{"public.orders"}, st.PendingResyncTables)
	assert.Zero(t, st.RowsNotFound)
}

func TestSchemaChangesNeverReleaseAHoldWithoutHeldColumns(t *testing.T) {
	pipe := newIdentityPipeline(t, models.NewColumnPolicyFailClosed, liveUsers(0))
	pipe.RestoreState(PipelineStateSnapshot{
		BaselineColumns: map[string]map[string]bool{"public.users": {"id": true, "email": true}},
		HeldPromotion:   true, HoldReasons: []string{"held by an earlier policy decision"},
	})

	dropped := &models.DatabaseSchema{Tables: []models.TableSchema{{Schema: "public", Name: "users", PrimaryKey: []string{"id"},
		Columns: []models.ColumnSchema{{Name: "id", DataType: "bigint"}}}}}

	_, _, err := pipe.HandleSchemaSnapshot(dropped)
	require.NoError(t, err)
	assert.True(t, pipe.IsHeld())

	pipe.ReconcileWithSource(dropped)
	assert.True(t, pipe.IsHeld())
	assert.Equal(t, []string{"held by an earlier policy decision"}, pipe.Status().HoldReasons)
}

func TestBeginDiscardsTheDivergenceOfAnUnfinishedTransaction(t *testing.T) {
	c, fake := newFakeTargetConsumer(t, &models.MaskingConfig{Version: "1", SaltEnv: "SALT"}, liveUsers(0))
	fake.noRows = true
	ctx := context.Background()
	update := append(binary.BigEndian.AppendUint32([]byte{'U'}, 1),
		append([]byte{'N'}, encodeNullableTuple([]*string{strPtr("1"), strPtr("new")})...)...)
	begin := append([]byte{'B'}, make([]byte, 20)...)

	for _, wal := range [][]byte{
		encodeRelation(1, "users", 'd', []string{"id", "email"}, map[string]bool{"id": true}),
		begin, update, begin, update, commitAt(0x42),
	} {
		_, err := c.handleWALData(ctx, nil, pglogrepl.XLogData{WALData: wal})
		require.NoError(t, err)
	}

	assert.Equal(t, int64(1), c.Status().RowsNotFound, "the change replayed after a new begin is counted once")
}

func TestImportingAVanishedSnapshotIsRetried(t *testing.T) {
	gone := snapshotImportError("00000003-00000002-1", &pgconn.PgError{Code: "22023", Message: `invalid snapshot identifier: "00000003-00000002-1"`})
	require.ErrorIs(t, gone, errExportedSnapshotGone)
	assert.False(t, isPermanentError(gone), "the retry recreates the slot and exports a new snapshot")
	assert.Contains(t, gone.Error(), "invalid snapshot identifier")

	other := snapshotImportError("00000003-00000002-1", &pgconn.PgError{Code: "22P02", Message: "invalid input syntax"})
	assert.NotErrorIs(t, other, errExportedSnapshotGone)
	assert.True(t, isPermanentError(other))
}

func TestRunnerStopWithoutAConsumerCannotTearDown(t *testing.T) {
	runner := NewRunner(nil)
	runner.ReportNotStarted("not resumed")

	for _, opts := range []TeardownOptions{{DropSlot: true}, {DropPublication: true}, {UninstallDDLTrigger: true}} {
		st, err := runner.Stop(context.Background(), opts)
		require.ErrorIs(t, err, ErrNoConsumer)
		assert.Equal(t, "not resumed", st.LastError, "a refused stop changes nothing")
	}

	_, err := runner.Stop(context.Background(), TeardownOptions{})
	require.NoError(t, err)
}

func TestConfiguredRulesReplaceDynamicOnes(t *testing.T) {
	live := &models.DatabaseSchema{Tables: []models.TableSchema{
		{Schema: "public", Name: "owners", Columns: []models.ColumnSchema{{Name: "id", DataType: "bigint"}}},
		{Schema: "public", Name: "users", Columns: []models.ColumnSchema{{Name: "id", DataType: "bigint"},
			{Name: "owner_id", DataType: "bigint"}}},
	}}
	ownerKey := models.MaskingRule{Table: "public.owners", Column: "id", Transform: models.TransformDeterministicFKHash, FKGroup: "own"}
	saved := PipelineStateSnapshot{
		PerTableInheritance: true,
		BaselineColumns:     map[string]map[string]bool{"public.owners": {"id": true}, "public.users": {"id": true}},
		DynamicRules: map[string]map[string]models.MaskingRule{"public.users": {
			"owner_id": {Table: "public.users", Column: "owner_id", Transform: models.TransformSaltedHash},
		}},
	}
	start := func(t *testing.T, saved PipelineStateSnapshot, rules ...models.MaskingRule) (*Pipeline, bool) {
		t.Helper()

		cfg := &models.MaskingConfig{Version: "1", SaltEnv: "SALT", Rules: append([]models.MaskingRule{ownerKey}, rules...)}
		eng, err := masking.NewEngine(cfg, "refine-salt")
		require.NoError(t, err)
		pipe, err := NewPipeline(cfg, eng, live, nil, DDLCaptureModeEventTrigger)
		require.NoError(t, err)

		return pipe, restoreState(t, pipe, saved, true, live)
	}
	masked := func(t *testing.T, pipe *Pipeline, table, column string, value any) (any, bool) {
		t.Helper()

		res, err := pipe.ProcessCDCEvent(CDCEvent{Operation: OpInsert, Table: table, NewRow: map[string]any{column: value}})
		require.NoError(t, err)
		got, ok := res.MaskedNewRow[column]

		return got, ok
	}
	column := func(transform string) models.MaskingRule {
		return models.MaskingRule{Table: "public.users", Column: "owner_id", Transform: transform, FKGroup: "own"}
	}

	cases := []struct {
		transform string
		want      any
		dropped   bool
	}{
		{transform: models.TransformDropColumn, dropped: true},
		{transform: models.TransformNullify},
		{transform: models.TransformRedact, want: "[REDACTED]"},
		{transform: models.TransformDeterministicFKHash},
	}

	for _, tc := range cases {
		t.Run(tc.transform, func(t *testing.T) {
			pipe, changed := start(t, saved, column(tc.transform))
			got, present := masked(t, pipe, "public.users", "owner_id", "7")

			want := tc.want
			if tc.transform == models.TransformDeterministicFKHash {
				want, _ = masked(t, pipe, "public.owners", "id", "7")
			}

			assert.Equal(t, !tc.dropped, present)
			assert.Equal(t, want, got)
			assert.True(t, changed, "the state without the dynamic rule has to be saved")
			assert.Empty(t, pipe.ExportState().DynamicRules["public.users"])
			assert.NotContains(t, pipe.ExportState().BaselineColumns["public.users"], "owner_id")

			removed, _ := start(t, pipe.ExportState())
			after, _ := masked(t, removed, "public.users", "owner_id", "7")
			assert.NotEqual(t, "7", after, "without the configured rule the column is new again, not raw")
		})
	}
}

func TestATableWhoseDynamicRulesAreAllConfiguredNowStaysKnown(t *testing.T) {
	live := &models.DatabaseSchema{Tables: []models.TableSchema{
		{Schema: "public", Name: "added", Columns: []models.ColumnSchema{{Name: "remark", DataType: "text"}}},
	}}
	cfg := &models.MaskingConfig{Version: "1", SaltEnv: "SALT", NewColumnPolicy: models.NewColumnPolicyFailClosed,
		Rules: []models.MaskingRule{redactRule("public.added", "remark")}}
	eng, err := masking.NewEngine(cfg, "known-salt")
	require.NoError(t, err)
	pipe, err := NewPipeline(cfg, eng, live, nil, DDLCaptureModeEventTrigger)
	require.NoError(t, err)

	restoreState(t, pipe, PipelineStateSnapshot{PerTableInheritance: true,
		DynamicRules: map[string]map[string]models.MaskingRule{"public.added": {
			"remark": {Table: "public.added", Column: "remark", Transform: models.TransformSaltedHash}}},
	}, true, live)
	res, err := pipe.ProcessCDCEvent(CDCEvent{Operation: OpInsert, Table: "public.added",
		NewRow: map[string]any{"remark": "raw"}})

	require.NoError(t, err)
	assert.Equal(t, "[REDACTED]", res.MaskedNewRow["remark"])
}

func TestConfiguredRuleOfAPartitionWinsOverADynamicRuleOfItsRoot(t *testing.T) {
	columns := []models.ColumnSchema{{Name: "id", DataType: "bigint"}}
	live := &models.DatabaseSchema{Tables: []models.TableSchema{
		{Schema: "public", Name: "events", IsPartitioned: true, Columns: columns},
		{Schema: "public", Name: "events_1", IsPartition: true, ParentTable: "public.events", Columns: columns},
	}}
	cfg := &models.MaskingConfig{Version: "1", SaltEnv: "SALT",
		Rules: []models.MaskingRule{redactRule("public.events_1", "remark")}}
	eng, err := masking.NewEngine(cfg, "leaf-salt")
	require.NoError(t, err)
	pipe, err := NewPipeline(cfg, eng, live, nil, DDLCaptureModeEventTrigger)
	require.NoError(t, err)

	for _, table := range []string{"public.events", "public.events_1"} {
		res, err := pipe.ProcessCDCEvent(CDCEvent{Operation: OpInsert, Table: table, NewRow: map[string]any{"remark": "raw"}})
		require.NoError(t, err)
		assert.NotEqual(t, "raw", res.MaskedNewRow["remark"])
		assert.Equal(t, table == "public.events_1", res.MaskedNewRow["remark"] == "[REDACTED]", table)
	}
}

type fakeCopyTarget struct {
	sqls    []string
	payload []string
	failErr error
}

func (f *fakeCopyTarget) CopyFrom(_ context.Context, r io.Reader, sql string) (pgconn.CommandTag, error) {
	raw, err := io.ReadAll(r)
	if err != nil {
		return pgconn.CommandTag{}, err
	}

	if f.failErr != nil {
		return pgconn.CommandTag{}, f.failErr
	}

	f.sqls = append(f.sqls, sql)
	f.payload = append(f.payload, string(raw))

	return pgconn.NewCommandTag("COPY"), nil
}

type fakeRawTextRows struct {
	rows [][][]byte
	pos  int
}

func (r *fakeRawTextRows) Close()                                       {}
func (r *fakeRawTextRows) Err() error                                   { return nil }
func (r *fakeRawTextRows) CommandTag() pgconn.CommandTag                { return pgconn.NewCommandTag("SELECT") }
func (r *fakeRawTextRows) FieldDescriptions() []pgconn.FieldDescription { return nil }
func (r *fakeRawTextRows) RawValues() [][]byte                          { return r.rows[r.pos] }
func (r *fakeRawTextRows) Conn() *pgx.Conn                              { return nil }
func (r *fakeRawTextRows) TypeMap() *pgtype.Map                         { return nil }
func (r *fakeRawTextRows) Values() ([]any, error)                       { return nil, nil }
func (r *fakeRawTextRows) Scan(...any) error                            { return nil }
func (r *fakeRawTextRows) Next() bool {
	r.pos++

	return r.pos < len(r.rows)
}

func TestStreamMaskedCopyRowsBatchedAndEscaped(t *testing.T) {
	cfg := &models.MaskingConfig{
		Version: "1",
		SaltEnv: "SALT",
		Rules: []models.MaskingRule{
			{Table: "public.customers", Column: "email", Transform: models.TransformFormatPreservingEmail, Domain: "masked.invalid"},
		},
	}
	tbl := models.TableSchema{
		Schema:     "public",
		Name:       "customers",
		PrimaryKey: []string{"id"},
		Columns: []models.ColumnSchema{
			{Name: "id", DataType: "bigint"},
			{Name: "email", DataType: "text"},
			{Name: "note", DataType: "text", Nullable: true},
		},
	}

	c, _ := newFakeTargetConsumer(t, cfg, &models.DatabaseSchema{Tables: []models.TableSchema{tbl}})

	const totalRows = 2500
	rawRows := make([][][]byte, totalRows)
	for i := range totalRows {
		var note []byte
		if i%2 == 0 {
			note = []byte(fmt.Sprintf("a\tb\nc\\d_%d", i))
		}
		rawRows[i] = [][]byte{[]byte(fmt.Sprintf("%d", i+1)), []byte(fmt.Sprintf("u%d@prod.io", i+1)), note}
	}

	target := &fakeCopyTarget{}
	copied, err := c.streamMaskedCopyRows(
		context.Background(),
		&fakeRawTextRows{rows: rawRows, pos: -1},
		target,
		tbl,
		[]string{"id", "email", "note"},
		initialCopyBatchSize,
	)

	require.NoError(t, err)
	assert.Equal(t, int64(totalRows), copied)
	require.Len(t, target.sqls, 3, "2500 rows with batch size 1000 flushes in 3 COPY FROM STDIN calls")
	assert.Equal(t, `copy "public"."customers" ("email", "id", "note") from stdin`, target.sqls[0])

	lines := strings.Split(strings.TrimSuffix(target.payload[0], "\n"), "\n")
	require.Len(t, lines, 1000)
	assert.Contains(t, lines[0], "@masked.invalid\t1\ta\\tb\\nc\\\\d_0")
	assert.Contains(t, lines[1], "@masked.invalid\t2\t\\N")

	var buf bytes.Buffer
	writeCopyTextRow(&buf, []string{"b", "flag", "n"}, map[string]any{"b": []byte{0xde, 0xad}, "flag": true, "n": nil})
	assert.Equal(t, "\\\\xdead\tt\t\\N\n", buf.String())
}

func BenchmarkStreamMaskedCopyRows10k(b *testing.B) {
	cfg := &models.MaskingConfig{
		Version: "1",
		SaltEnv: "SALT",
		Rules: []models.MaskingRule{
			{Table: "public.customers", Column: "email", Transform: models.TransformFormatPreservingEmail, Domain: "masked.invalid"},
		},
	}
	tbl := models.TableSchema{
		Schema:     "public",
		Name:       "customers",
		PrimaryKey: []string{"id"},
		Columns: []models.ColumnSchema{
			{Name: "id", DataType: "bigint"},
			{Name: "email", DataType: "text"},
			{Name: "note", DataType: "text", Nullable: true},
		},
	}
	schema := &models.DatabaseSchema{Tables: []models.TableSchema{tbl}}
	c, err := NewConsumer(ConsumerConfig{
		SourceDSN: "postgres://src", TargetDSN: "postgres://dst", MaskingConfig: cfg, MaskingSalt: "bench-salt",
	}, nil)
	if err != nil {
		b.Fatal(err)
	}
	c.pipeline, err = NewPipeline(cfg, c.engine, schema, c.guard, DDLCaptureModeEventTrigger)
	if err != nil {
		b.Fatal(err)
	}

	const nRows = 10000
	rawRows := make([][][]byte, nRows)
	for i := range nRows {
		rawRows[i] = [][]byte{[]byte(fmt.Sprintf("%d", i+1)), []byte(fmt.Sprintf("user%d@prod.io", i+1)), []byte("note")}
	}

	b.ResetTimer()
	for range b.N {
		target := &fakeCopyTarget{}
		copied, copyErr := c.streamMaskedCopyRows(
			context.Background(),
			&fakeRawTextRows{rows: rawRows, pos: -1},
			target,
			tbl,
			[]string{"id", "email", "note"},
			initialCopyBatchSize,
		)
		if copyErr != nil || copied != nRows {
			b.Fatalf("unexpected copy result: %d, %v", copied, copyErr)
		}
	}
}

func TestBuildAddColumnAndCreateTableWithDefaultsChecksIndexesAndFKs(t *testing.T) {
	t.Run("ADD COLUMN preserves NOT NULL when it has a replayable DEFAULT", func(t *testing.T) {
		assert.Equal(t,
			`alter table "public"."users" add column if not exists "status" text not null default 'active'::text`,
			buildAddColumnSQLWithDefault("public", "users", models.ColumnSchema{Name: "status", DataType: "text", Nullable: false, HasDefault: true}, "'active'::text"),
		)
		assert.Equal(t,
			`alter table "public"."users" add column if not exists "note" text default 'none'::text`,
			buildAddColumnSQLWithDefault("public", "users", models.ColumnSchema{Name: "note", DataType: "text", Nullable: true, HasDefault: true}, "'none'::text"),
		)
		assert.Equal(t,
			`alter table "public"."users" add column if not exists "seq_id" bigint`,
			buildAddColumnSQLWithDefault("public", "users", models.ColumnSchema{Name: "seq_id", DataType: "bigint", Nullable: false, HasDefault: true}, ""),
		)
	})

	t.Run("CREATE TABLE preserves DEFAULT, NOT NULL, PK, CHECK and skips dropped-column checks", func(t *testing.T) {
		tbl := models.TableSchema{
			Schema:     "public",
			Name:       "orders",
			PrimaryKey: []string{"id"},
			Columns: []models.ColumnSchema{
				{Name: "id", DataType: "bigint", Nullable: false, HasDefault: true},
				{Name: "status", DataType: "text", Nullable: false, HasDefault: true},
				{Name: "amount", DataType: "numeric(10,2)", Nullable: false},
				{Name: "raw_secret", DataType: "text", Nullable: true},
			},
			CheckConstraints: []models.CheckConstraint{
				{Name: "orders_amount_pos", Expression: "CHECK ((amount > (0)::numeric))", Columns: []string{"amount"}},
				{Name: "orders_secret_len", Expression: "CHECK ((length(raw_secret) > 0))", Columns: []string{"raw_secret"}},
			},
		}
		defaults := map[string]string{
			"status": "'pending'::text",
		}
		sql := buildCreateTableSQLWithExtras(tbl, map[string]bool{"raw_secret": true}, defaults)
		assert.Contains(t, sql, `"id" bigint not null`)
		assert.NotContains(t, sql, "nextval")
		assert.Contains(t, sql, `"status" text not null default 'pending'::text`)
		assert.Contains(t, sql, `primary key ("id")`)
		assert.Contains(t, sql, `constraint "orders_amount_pos" CHECK ((amount > (0)::numeric))`)
		assert.NotContains(t, sql, "orders_secret_len")
	})

	t.Run("secondary index SQL becomes idempotent IF NOT EXISTS", func(t *testing.T) {
		assert.Equal(t,
			`CREATE INDEX IF NOT EXISTS idx_orders_status ON public.orders USING btree (status)`,
			buildSecondaryIndexSQL(SecondaryIndex{Name: "idx_orders_status", Definition: "CREATE INDEX idx_orders_status ON public.orders USING btree (status)"}),
		)
		assert.Equal(t,
			`CREATE UNIQUE INDEX IF NOT EXISTS idx_orders_code ON public.orders USING btree (code)`,
			buildSecondaryIndexSQL(SecondaryIndex{Name: "idx_orders_code", Definition: "CREATE UNIQUE INDEX idx_orders_code ON public.orders USING btree (code)", Unique: true}),
		)
	})
}

func TestCatalogDiffAndApply_NullabilityDefaultPartitionsAndFKs(t *testing.T) {
	prev := &models.DatabaseSchema{
		Tables: []models.TableSchema{
			{
				Schema: "public", Name: "users", PrimaryKey: []string{"id"},
				Columns: []models.ColumnSchema{
					{Name: "id", DataType: "bigint", Nullable: false},
					{Name: "status", DataType: "text", Nullable: true, HasDefault: true},
					{Name: "bio", DataType: "text", Nullable: false},
				},
			},
			{Schema: "public", Name: "events", IsPartitioned: true, PartitionKey: "RANGE (id)", Columns: []models.ColumnSchema{{Name: "id", DataType: "bigint"}}},
			{Schema: "public", Name: "events_p1", IsPartition: true, ImmediateParentSchema: "public", ImmediateParentTable: "events", PartitionBound: "FOR VALUES FROM (0) TO (100)", Columns: []models.ColumnSchema{{Name: "id", DataType: "bigint"}}},
			{Schema: "public", Name: "events_p2", IsPartition: false, Columns: []models.ColumnSchema{{Name: "id", DataType: "bigint"}}},
		},
	}
	prevExtras := &SchemaExtras{
		ColumnDefaults: map[string]map[string]string{
			"public.users": {"status": "'draft'::text"},
		},
	}

	curr := &models.DatabaseSchema{
		Tables: []models.TableSchema{
			{
				Schema: "public", Name: "users", PrimaryKey: []string{"id"},
				Columns: []models.ColumnSchema{
					{Name: "id", DataType: "bigint", Nullable: false},
					{Name: "status", DataType: "text", Nullable: false, HasDefault: true},
					{Name: "bio", DataType: "text", Nullable: true},
					{Name: "tier", DataType: "text", Nullable: false, HasDefault: true},
					{Name: "secret", DataType: "text", Nullable: false, HasDefault: true},
				},
			},
			{
				Schema: "public", Name: "orders", PrimaryKey: []string{"id"},
				Columns: []models.ColumnSchema{
					{Name: "id", DataType: "bigint", Nullable: false},
					{Name: "user_id", DataType: "bigint", Nullable: false},
				},
				ForeignKeys: []models.ForeignKey{{
					Name: "orders_user_id_fkey", Columns: []string{"user_id"},
					ReferencedSchema: "public", ReferencedTable: "users", ReferencedColumns: []string{"id"},
				}},
			},
			{Schema: "public", Name: "events", IsPartitioned: true, PartitionKey: "RANGE (id)", Columns: []models.ColumnSchema{{Name: "id", DataType: "bigint"}}},
			{Schema: "public", Name: "events_p1", IsPartition: false, Columns: []models.ColumnSchema{{Name: "id", DataType: "bigint"}}},
			{Schema: "public", Name: "events_p2", IsPartition: true, ImmediateParentSchema: "public", ImmediateParentTable: "events", PartitionBound: "FOR VALUES FROM (100) TO (200)", Columns: []models.ColumnSchema{{Name: "id", DataType: "bigint"}}},
		},
	}
	currExtras := &SchemaExtras{
		ColumnDefaults: map[string]map[string]string{
			"public.users": {"status": "'active'::text", "tier": "'free'::text", "secret": "'private'::text"},
		},
		SecondaryIndexes: map[string][]SecondaryIndex{
			"public.orders": {{
				Name:       "idx_orders_user_id",
				Definition: "CREATE INDEX idx_orders_user_id ON public.orders USING btree (user_id)",
				Columns:    []string{"user_id"},
			}},
		},
		ForeignKeyDefs: map[string]map[string]string{
			"public.orders": {"orders_user_id_fkey": "FOREIGN KEY (user_id) REFERENCES public.users(id) ON DELETE CASCADE"},
		},
	}

	diff := CatalogDiffFallbackWithExtras(prev, curr, prevExtras, currExtras)
	var kinds []string
	for _, ch := range diff.Changes {
		kinds = append(kinds, ch.Table+":"+ch.Kind+":"+ch.Column)
	}

	assert.Contains(t, kinds, "public.users:alter_column_nullability:status")
	assert.Contains(t, kinds, "public.users:alter_column_nullability:bio")
	assert.Contains(t, kinds, "public.users:alter_column_default:status")
	assert.Contains(t, kinds, "public.users:add_column:tier")
	assert.Contains(t, kinds, "public.events_p1:detach_partition:")
	assert.Contains(t, kinds, "public.events_p2:attach_partition:")

	cfg := &models.MaskingConfig{
		Version: "1", SaltEnv: "SALT", NewColumnPolicy: models.NewColumnPolicyAutoObfuscate,
		Rules: []models.MaskingRule{
			{Table: "public.users", Column: "id", Transform: models.TransformDeterministicFKHash, FKGroup: "users"},
			{Table: "public.users", Column: "secret", Transform: models.TransformNullify},
			{Table: "public.orders", Column: "user_id", Transform: models.TransformDeterministicFKHash, FKGroup: "users"},
		},
	}
	c, fake := newFakeTargetConsumer(t, cfg, prev)
	c.pipeline.SetKnownExtras(prevExtras)
	fake.answer = func(sql string, _ []any) [][]any {
		if strings.Contains(sql, "to_regclass") && strings.Contains(sql, "'free'") {
			return [][]any{{"free"}}
		}
		if strings.Contains(sql, "pg_catalog.pg_constraint") {
			return [][]any{{false}}
		}
		return nil
	}

	require.NoError(t, c.applySchemaDeltaWithExtras(context.Background(), nil, curr, currExtras))

	joined := strings.Join(fake.queries, "\n")
	assert.Contains(t, joined, `create table if not exists "public"."orders"`)
	assert.Contains(t, joined, `CREATE INDEX IF NOT EXISTS idx_orders_user_id ON public.orders USING btree (user_id)`)
	assert.Contains(t, joined, `alter table "public"."users" alter column "status" set not null`)
	assert.Contains(t, joined, `alter table "public"."users" alter column "bio" drop not null`)
	assert.Contains(t, joined, `alter table "public"."users" alter column "status" set default 'active'::text`)
	assert.Contains(t, joined, `alter table "public"."users" add column if not exists "tier" text not null default 'free'::text`)
	assert.Contains(t, fake.queries, `alter table "public"."users" add column if not exists "secret" text`)
	assert.Contains(t, joined, `alter table "public"."events" detach partition "public"."events_p1"`)
	assert.Contains(t, joined, `alter table "public"."events" attach partition "public"."events_p2" FOR VALUES FROM (100) TO (200)`)
	assert.Contains(t, joined, `alter table "public"."orders" add constraint "orders_user_id_fkey" FOREIGN KEY (user_id) REFERENCES public.users(id) ON DELETE CASCADE`)
}

func TestVerifySchemaOwnerRoleManagedPlatforms(t *testing.T) {
	assert.NoError(t, verifySchemaOwnerRole("_dblab_cdc", "postgres", "postgres"))
	assert.NoError(t, verifySchemaOwnerRole("_dblab_cdc", "rdsadmin", "gate_admin"))
	assert.NoError(t, verifySchemaOwnerRole("_dblab_cdc", "supabase_admin", "postgres"))
	assert.NoError(t, verifySchemaOwnerRole("_dblab_cdc", "cloudsqladmin", "dblab_user"))

	err := verifySchemaOwnerRole("_dblab_cdc", "mallory", "gate_admin")
	require.ErrorIs(t, err, ErrOwnershipVerificationFailed)
	assert.Contains(t, err.Error(), "mallory")
}

func TestApproveColumnWithOptionsAndHoldYAMLDiffs(t *testing.T) {
	cfg := &models.MaskingConfig{
		Version:         "1",
		SaltEnv:         "SALT",
		NewColumnPolicy: models.NewColumnPolicyFailClosed,
	}
	initial := &models.DatabaseSchema{
		Tables: []models.TableSchema{{
			Schema: "public", Name: "users", PrimaryKey: []string{"id"},
			Columns: []models.ColumnSchema{{Name: "id", DataType: "bigint"}},
		}},
	}
	eng, err := masking.NewEngine(cfg, "approve-salt")
	require.NoError(t, err)

	pipe, err := NewPipeline(cfg, eng, initial, nil, DDLCaptureModeEventTrigger)
	require.NoError(t, err)

	pipe.ApplyNewColumnPolicy([]NewColumnChange{
		{Table: "public.users", Column: models.ColumnSchema{Name: "ssn", DataType: "text"}},
		{Table: "public.users", Column: models.ColumnSchema{Name: "nickname", DataType: "text"}},
	})

	require.True(t, pipe.IsHeld())
	diffs := pipe.HoldYAMLDiffs()
	require.Len(t, diffs, 2)
	assert.Contains(t, strings.Join(diffs, "\n"), "column: ssn")
	assert.Contains(t, strings.Join(diffs, "\n"), "column: nickname")

	// YAML diffs survive ExportState / RestoreState.
	snap := pipe.ExportState()
	pipe2, err := NewPipeline(cfg, eng, initial, nil, DDLCaptureModeEventTrigger)
	require.NoError(t, err)
	pipe2.RestoreState(snap)
	assert.Equal(t, diffs, pipe2.HoldYAMLDiffs())

	// Silent unmasked pass-through is refused without rule or allow_unmasked=true.
	require.ErrorIs(t, pipe2.ApproveColumnWithOptions("public.users", "ssn", ApproveColumnOptions{}), ErrApprovalRuleRequired)
	assert.True(t, pipe2.IsHeld())

	// Approving with an explicit rule applies dynamic masking and removes that column's YAML diff.
	require.NoError(t, pipe2.ApproveColumnWithOptions("public.users", "ssn", ApproveColumnOptions{Rule: "ssn"}))
	assert.True(t, pipe2.IsHeld(), "nickname is still held")
	assert.Len(t, pipe2.HoldYAMLDiffs(), 1)

	// Approving the last held column with allow_unmasked=true releases the hold and clears YAML diffs.
	require.NoError(t, pipe2.ApproveColumnWithOptions("public.users", "nickname", ApproveColumnOptions{AllowUnmasked: true}))
	assert.False(t, pipe2.IsHeld())
	assert.Empty(t, pipe2.HoldYAMLDiffs())

	res, err := pipe2.ProcessCDCEvent(CDCEvent{
		Operation: OpInsert,
		Table:     "public.users",
		NewRow:    map[string]any{"id": "1", "ssn": "123-45-6789", "nickname": "ally"},
	})
	require.NoError(t, err)
	assert.NotEqual(t, "123-45-6789", res.MaskedNewRow["ssn"], "ssn must be masked by approved rule")
	assert.True(t, strings.HasPrefix(fmt.Sprint(res.MaskedNewRow["ssn"]), "000-00-"))
	assert.Equal(t, "ally", res.MaskedNewRow["nickname"], "nickname was explicitly approved allow_unmasked")
}

func TestSlotGuardMaxLagBytesEmitsAlertWithoutStopping(t *testing.T) {
	c, err := NewConsumer(ConsumerConfig{
		SourceDSN: "postgres://src", TargetDSN: "postgres://dst",
		MaskingConfig: &models.MaskingConfig{Version: "1", SaltEnv: "SALT"}, MaskingSalt: "s",
		GuardConfig: SlotGuardConfig{
			SlotName:    "dblab_lag_slot",
			WarnPct:     60,
			PausePct:    80,
			MaxLagBytes: 1000,
		},
	}, nil)
	require.NoError(t, err)

	// Below pause threshold: warning only, never paused.
	dWarn := c.tracker.RecordSample(SlotLagSnapshot{SlotName: "dblab_lag_slot", RestartLSN: "0/1", LagBytes: 700})
	assert.Equal(t, SlotActionWarn, dWarn.Action)
	exceeded, _ := c.guard.LagExceeded()
	assert.False(t, exceeded)
	assert.False(t, c.Status().Paused)

	c.mu.Lock()
	c.running = true
	c.phase = cdcStateStreaming
	c.mu.Unlock()

	// Crossing PausePct with MaxLagBytes configured emits critical lag alert, NEVER pauses or
	// stops consumption (stopping holds the slot open and fills source disk faster).
	dCrit := c.tracker.RecordSample(SlotLagSnapshot{SlotName: "dblab_lag_slot", RestartLSN: "0/1", LagBytes: 850})
	assert.Equal(t, SlotActionCritical, dCrit.Action)
	assert.True(t, dCrit.Critical)
	assert.Contains(t, dCrit.Alert, "consumption continues")

	exceeded, reason := c.guard.LagExceeded()
	assert.True(t, exceeded)
	assert.Contains(t, reason, "consumption continues")

	// streamLoop exits only on context cancellation.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	streamErr := c.streamLoop(ctx)
	assert.ErrorIs(t, streamErr, context.Canceled)

	st := c.Status()
	assert.Equal(t, "critical", st.State)
	assert.False(t, st.Paused)
	assert.Contains(t, st.PauseReason, "consumption continues")
	assert.NotEmpty(t, st.Alerts)
}

func TestCheckTargetTablesEmpty_RefusesNonEmptyFirstStart(t *testing.T) {
	tables := []models.TableSchema{
		{Schema: "public", Name: "users"},
		{Schema: "public", Name: "events"},
		{Schema: "public", Name: "fresh_table"},
	}

	t.Run("refuses pre-existing table with rows and skips newly added tables", func(t *testing.T) {
		exec := &fakeTargetExec{
			answer: func(sql string, _ []any) [][]any {
				if strings.Contains(sql, `"public"."events"`) {
					return [][]any{{true}}
				}

				return [][]any{{false}}
			},
		}

		err := checkTargetTablesEmpty(context.Background(), exec, tables, map[string]bool{"public.fresh_table": true})
		require.ErrorIs(t, err, ErrTargetNotEmpty)
		assert.Contains(t, err.Error(), "public.events")
		assert.True(t, isPermanentError(err), "non-empty target must fail permanently instead of retry-looping")

		for _, q := range exec.reads {
			assert.NotContains(t, q, `"public"."fresh_table"`, "newly created tables need no empty check")
		}
	})

	t.Run("allows empty pre-existing target tables", func(t *testing.T) {
		exec := &fakeTargetExec{
			answer: func(string, []any) [][]any { return [][]any{{false}} },
		}

		require.NoError(t, checkTargetTablesEmpty(context.Background(), exec, tables, nil))
	})
}

func TestFinalizeInitialCopy_RestoresFKsOnMultiTableRetry(t *testing.T) {
	schema := &models.DatabaseSchema{
		Tables: []models.TableSchema{
			{
				Schema:     "public",
				Name:       "users",
				PrimaryKey: []string{"id"},
				Columns:    []models.ColumnSchema{{Name: "id", DataType: "bigint"}},
			},
			{
				Schema:     "public",
				Name:       "orders",
				PrimaryKey: []string{"id"},
				Columns: []models.ColumnSchema{
					{Name: "id", DataType: "bigint"},
					{Name: "user_id", DataType: "bigint"},
				},
				ForeignKeys: []models.ForeignKey{{
					Name:              "orders_user_id_fkey",
					Columns:           []string{"user_id"},
					ReferencedSchema:  "public",
					ReferencedTable:   "users",
					ReferencedColumns: []string{"id"},
				}},
			},
		},
	}

	c, exec := newFakeTargetConsumer(t, &models.MaskingConfig{Version: "1", SaltEnv: "SALT"}, schema)
	c.indexSchemaWithExtras(schema, &SchemaExtras{
		ForeignKeyDefs: map[string]map[string]string{
			"public.orders": {"orders_user_id_fkey": `FOREIGN KEY (user_id) REFERENCES public.users(id)`},
		},
	})

	// Attempt 1: CopyFrom succeeds on table 1 (users) and fails on table 2 (orders).
	copyTarget := &fakeCopyTarget{}
	_, err := c.streamMaskedCopyRows(
		context.Background(),
		&fakeRawTextRows{rows: [][][]byte{{[]byte("1")}}, pos: -1},
		copyTarget,
		schema.Tables[0],
		[]string{"id"},
		10,
	)
	require.NoError(t, err)

	copyTarget.failErr = errors.New("simulated network error on table 2")
	_, err = c.streamMaskedCopyRows(
		context.Background(),
		&fakeRawTextRows{rows: [][][]byte{{[]byte("10"), []byte("1")}}, pos: -1},
		copyTarget,
		schema.Tables[1],
		[]string{"id", "user_id"},
		10,
	)
	require.Error(t, err, "simulated failure on table 2 CopyFrom")

	// Attempt 2 (retry): both tables already exist on target, so plan.addedTables is empty,
	// yet orders_user_id_fkey has not been created yet (constraintExists returns false).
	fkCreated := false
	exec.answer = func(sql string, _ []any) [][]any {
		if strings.Contains(sql, "pg_constraint") && strings.Contains(sql, "conname") {
			return [][]any{{fkCreated}}
		}

		return nil
	}

	plan := copyPlan{
		tables:      schema.Tables,
		members:     schema.Tables,
		names:       []string{"public.users", "public.orders"},
		addedTables: map[string]bool{}, // empty on retry!
	}

	require.NoError(t, c.finalizeInitialCopyTx(context.Background(), nil, schema, schema, 0x100, plan))

	var fkStmts []string
	for _, q := range exec.queries {
		if strings.Contains(strings.ToLower(q), "add constraint") && strings.Contains(q, "orders_user_id_fkey") {
			fkStmts = append(fkStmts, q)
			fkCreated = true
		}
	}

	require.Len(t, fkStmts, 1, "FK must be created on retry even when addedTables is empty")

	// Second call is idempotent because constraintExists now reports true.
	exec.queries = nil
	require.NoError(t, c.finalizeInitialCopyTx(context.Background(), nil, schema, schema, 0x100, plan))

	for _, q := range exec.queries {
		assert.NotContains(t, q, "orders_user_id_fkey", "idempotent finalize must skip existing FK")
	}
}

func TestSecondaryIndexes_SkipsDroppedExpressionAndPartialColumns(t *testing.T) {
	dropped := map[string]bool{"secret_email": true, "secret_flag": true}

	assert.True(t, indexUsesDroppedColumn(SecondaryIndex{
		Name:       "idx_lower_email",
		Definition: "CREATE INDEX idx_lower_email ON public.users USING btree (lower(secret_email))",
		Columns:    nil, // expression column has attnum=0 in indkey
	}, dropped))

	assert.True(t, indexUsesDroppedColumn(SecondaryIndex{
		Name:       "idx_partial_flag",
		Definition: "CREATE INDEX idx_partial_flag ON public.users USING btree (id) WHERE (secret_flag IS NOT NULL)",
		Columns:    []string{"id"},
	}, dropped))

	assert.True(t, indexUsesDroppedColumn(SecondaryIndex{
		Name:       "idx_quoted_expr",
		Definition: `CREATE INDEX idx_quoted_expr ON public.users USING btree (lower("Secret_Email"))`,
	}, dropped))

	assert.False(t, indexUsesDroppedColumn(SecondaryIndex{
		Name:       "idx_secret_email_unrelated_name",
		Definition: "CREATE INDEX idx_secret_email_unrelated_name ON public.users USING btree (id) WHERE (status = 'secret_email')",
		Columns:    []string{"id"},
	}, dropped), "index name and string literals must not trigger false positive")

	assert.Contains(t, introspectSecondaryIndexesQuery, "pg_catalog.pg_depend",
		"live catalog introspection must include pg_depend column dependencies for expression/partial indexes")
}

func TestCreateTableAndSecondaryIndexes_SkipIncompatibleMaskingConstraints(t *testing.T) {
	tbl := models.TableSchema{
		Schema:     "public",
		Name:       "accounts",
		PrimaryKey: []string{"id"},
		Columns: []models.ColumnSchema{
			{Name: "id", DataType: "bigint", Nullable: false},
			{Name: "email", DataType: "text", Nullable: false},
			{Name: "notes", DataType: "text", Nullable: false},
			{Name: "tier", DataType: "text", Nullable: false},
			{Name: "balance", DataType: "integer", Nullable: false},
			{Name: "phone", DataType: "text", Nullable: false},
			{Name: "ref", DataType: "integer", Nullable: false},
			{Name: "nickname", DataType: "text", Nullable: false},
			{Name: "runtime_secret", DataType: "text", Nullable: false},
		},
		CheckConstraints: []models.CheckConstraint{
			{Name: "accounts_email_at", Expression: "CHECK (email LIKE '%@%')", Columns: []string{"email"}},
			{Name: "accounts_notes_nonempty", Expression: "CHECK (length(notes) > 0)", Columns: []string{"notes"}},
			{Name: "accounts_tier_valid", Expression: "CHECK (tier IN ('free','pro'))", Columns: []string{"tier"}},
			{Name: "accounts_balance_pos", Expression: "CHECK (balance >= 0)", Columns: []string{"balance"}},
		},
	}

	cfg := &models.MaskingConfig{
		Version: "1",
		SaltEnv: "SALT",
		Rules: []models.MaskingRule{
			{Table: "public.accounts", Column: "email", Transform: models.TransformRedact},
			{Table: "public.accounts", Column: "notes", Transform: models.TransformNullify},
			{Table: "public.accounts", Column: "tier", Transform: models.TransformCheckPreserving},
			{Table: "public.accounts", Column: "phone", Transform: models.TransformFormatPreservingPhone},
			{Table: "public.accounts", Column: "ref", Transform: models.TransformDeterministicFKHash, FKGroup: "accounts"},
		},
	}

	schema := &models.DatabaseSchema{Tables: []models.TableSchema{tbl}}
	c, exec := newFakeTargetConsumer(t, cfg, schema)
	c.pipeline.dynamicRules["public.accounts"] = map[string]models.MaskingRule{
		"nickname":       {Table: "public.accounts", Column: "nickname", Transform: models.TransformAutoObfuscate},
		"runtime_secret": {Table: "public.accounts", Column: "runtime_secret", Transform: models.TransformDropColumn},
	}
	c.indexSchemaWithExtras(schema, &SchemaExtras{
		SecondaryIndexes: map[string][]SecondaryIndex{
			"public.accounts": {
				{
					Name:       "idx_accounts_email_uniq",
					Definition: "CREATE UNIQUE INDEX idx_accounts_email_uniq ON public.accounts USING btree (email)",
					Columns:    []string{"email"},
					Unique:     true,
				},
				{
					Name:       "idx_accounts_email_nonuniq",
					Definition: "CREATE INDEX idx_accounts_email_nonuniq ON public.accounts USING btree (email)",
					Columns:    []string{"email"},
					Unique:     false,
				},
				{
					Name:       "idx_accounts_balance_uniq",
					Definition: "CREATE UNIQUE INDEX idx_accounts_balance_uniq ON public.accounts USING btree (balance)",
					Columns:    []string{"balance"},
					Unique:     true,
				},
				{Name: "idx_accounts_phone_uniq", Definition: "CREATE UNIQUE INDEX idx_accounts_phone_uniq ON public.accounts (phone)",
					Columns: []string{"phone"}, Unique: true},
				{Name: "idx_accounts_ref_uniq", Definition: "CREATE UNIQUE INDEX idx_accounts_ref_uniq ON public.accounts (ref)",
					Columns: []string{"ref"}, Unique: true},
				{Name: "idx_accounts_nickname_uniq", Definition: "CREATE UNIQUE INDEX idx_accounts_nickname_uniq ON public.accounts (nickname)",
					Columns: []string{"nickname"}, Unique: true},
			},
		},
	})

	exec.answer = func(sql string, _ []any) [][]any {
		if strings.Contains(sql, "to_regclass") {
			return [][]any{{"free"}}
		}

		return nil
	}

	_, err := c.applyCreateTables(context.Background(), nil, []DDLChange{{Kind: ddlKindAddTable, Table: "public.accounts"}})
	require.NoError(t, err)

	joined := strings.Join(exec.queries, "\n")
	// CHECK constraints on redacted/nullified columns are skipped, while check_preserving and unmasked columns keep theirs.
	assert.NotContains(t, joined, "runtime_secret", "a runtime-approved drop removes the column from CREATE TABLE")
	assert.NotContains(t, joined, "accounts_email_at")
	assert.NotContains(t, joined, "accounts_notes_nonempty")
	assert.Contains(t, joined, "accounts_tier_valid")
	assert.Contains(t, joined, "accounts_balance_pos")
	// Nullified column omits NOT NULL so nullify doesn't fail with 23502.
	assert.Contains(t, joined, `"notes" text,`)
	// Secondary UNIQUE index on redacted column is skipped (prevents 23505), while non-unique and unmasked unique indexes remain.
	assert.NotContains(t, joined, "idx_accounts_email_uniq")
	assert.Contains(t, joined, "idx_accounts_email_nonuniq")
	assert.Contains(t, joined, "idx_accounts_balance_uniq")
	// only an integer permutation keeps a UNIQUE index; a lossy static or dynamic rule drops it.
	assert.NotContains(t, joined, "idx_accounts_phone_uniq")
	assert.Contains(t, joined, "idx_accounts_ref_uniq")
	assert.NotContains(t, joined, "idx_accounts_nickname_uniq")
}

func TestApproveColumn_RefusesUnheldAndDoesNotResumeAfterStop(t *testing.T) {
	t.Run("pipeline refuses approving a column that is not held", func(t *testing.T) {
		cfg := &models.MaskingConfig{Version: "1", SaltEnv: "SALT", NewColumnPolicy: models.NewColumnPolicyFailClosed}
		eng, err := masking.NewEngine(cfg, "salt")
		require.NoError(t, err)

		pipe, err := NewPipeline(cfg, eng, &models.DatabaseSchema{
			Tables: []models.TableSchema{{
				Schema: "public", Name: "users",
				Columns: []models.ColumnSchema{{Name: "id", DataType: "bigint"}},
			}},
		}, NewSlotGuard(SlotGuardConfig{}), DDLCaptureModeEventTrigger)
		require.NoError(t, err)

		err = pipe.ApproveColumnWithOptions("public.users", "not_held", ApproveColumnOptions{AllowUnmasked: true})
		require.ErrorIs(t, err, ErrColumnNotHeld)
	})

	t.Run("runner does not auto-resume after Stop even with resume=true", func(t *testing.T) {
		starts := 0
		r := NewRunner(NewStatusTracker(SlotGuardConfig{}, DDLCaptureModeEventTrigger))
		r.workerFactory = func(_ ConsumerConfig, _ *StatusTracker) (Worker, error) {
			starts++

			return &stubWorker{state: cdcStateStreaming}, nil
		}

		cfg := ConsumerConfig{
			SourceDSN: "postgres://src", TargetDSN: "postgres://dst",
			MaskingConfig: &models.MaskingConfig{Version: "1", SaltEnv: "SALT"}, MaskingSalt: "s",
		}
		_, err := r.Start(cfg)
		require.NoError(t, err)

		_, err = r.Stop(context.Background(), TeardownOptions{})
		require.NoError(t, err)
		assert.False(t, r.EndedOnHold())

		_, err = r.ApproveColumnWithOptions(context.Background(), "public.users", "ssn", ApproveColumnOptions{AllowUnmasked: true}, true)
		require.NoError(t, err)
		assert.Equal(t, 1, starts, "approve-column after Stop must NOT auto-resume CDC")
	})

	t.Run("runner auto-resumes when supervision ended on ErrSnapshotPromotionHeld", func(t *testing.T) {
		starts := 0
		secondStarted := make(chan struct{}, 1)
		r := NewRunner(NewStatusTracker(SlotGuardConfig{}, DDLCaptureModeEventTrigger))
		r.workerFactory = func(_ ConsumerConfig, _ *StatusTracker) (Worker, error) {
			starts++
			if starts == 1 {
				return &stubWorker{
					state: cdcStateHeld,
					runFn: func(context.Context) error { return ErrSnapshotPromotionHeld },
				}, nil
			}

			secondStarted <- struct{}{}

			return &stubWorker{state: cdcStateStreaming}, nil
		}

		cfg := ConsumerConfig{
			SourceDSN: "postgres://src", TargetDSN: "postgres://dst",
			MaskingConfig: &models.MaskingConfig{Version: "1", SaltEnv: "SALT"}, MaskingSalt: "s",
		}
		_, err := r.Start(cfg)
		require.NoError(t, err)

		require.Eventually(t, func() bool { return r.EndedOnHold() }, 2*time.Second, 5*time.Millisecond)

		_, err = r.ApproveColumnWithOptions(context.Background(), "public.users", "ssn", ApproveColumnOptions{AllowUnmasked: true}, true)
		require.NoError(t, err)

		select {
		case <-secondStarted:
		case <-time.After(2 * time.Second):
			t.Fatal("expected runner to auto-resume after approving held column")
		}

		_, _ = r.Stop(context.Background(), TeardownOptions{})
	})
}

func TestPipeline_PolicySHAMismatchFlaggedUntilRecopy(t *testing.T) {
	schema := &models.DatabaseSchema{
		Tables: []models.TableSchema{{
			Schema: "public", Name: "users",
			Columns: []models.ColumnSchema{{Name: "id", DataType: "bigint"}, {Name: "email", DataType: "text"}},
		}},
	}

	cfgV1 := &models.MaskingConfig{
		Version: "1", SaltEnv: "SALT", NewColumnPolicy: models.NewColumnPolicyFailClosed,
		Rules: []models.MaskingRule{{Table: "public.users", Column: "email", Transform: models.TransformRedact}},
	}
	engV1, err := masking.NewEngine(cfgV1, "salt")
	require.NoError(t, err)
	pipeV1, err := NewPipeline(cfgV1, engV1, schema, NewSlotGuard(SlotGuardConfig{}), DDLCaptureModeEventTrigger)
	require.NoError(t, err)

	saved := pipeV1.ExportState()

	cfgV2 := &models.MaskingConfig{
		Version: "1", SaltEnv: "SALT", NewColumnPolicy: models.NewColumnPolicyFailClosed,
		Rules: []models.MaskingRule{{Table: "public.users", Column: "email", Transform: models.TransformFormatPreservingEmail}},
	}
	engV2, err := masking.NewEngine(cfgV2, "salt")
	require.NoError(t, err)
	pipeV2, err := NewPipeline(cfgV2, engV2, schema, NewSlotGuard(SlotGuardConfig{}), DDLCaptureModeEventTrigger)
	require.NoError(t, err)

	pipeV2.RestoreState(saved)
	assert.True(t, pipeV2.PolicySHAMismatched(), "restoring target populated under different policy SHA must flag mismatch")
	assert.NotEmpty(t, pipeV2.Status().Alerts)

	pipeV2.recordCopiedAlgorithm()
	assert.False(t, pipeV2.PolicySHAMismatched(), "full copy clears policy SHA mismatch")
}
