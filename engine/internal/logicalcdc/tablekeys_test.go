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
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

func devicesWithoutPrimaryKey() models.TableSchema {
	return models.TableSchema{Schema: "public", Name: "devices",
		Columns:           []models.ColumnSchema{{Name: "serial", DataType: "text"}, {Name: "label", DataType: "text", Nullable: true}},
		UniqueConstraints: []models.UniqueConstraint{{Name: "devices_serial_key", Columns: []string{"serial"}}}}
}

func TestCreatedTableGetsTheUniqueIndexTheApplyUses(t *testing.T) {
	cfg := &models.MaskingConfig{Version: "1", SaltEnv: "SALT", NewColumnPolicy: models.NewColumnPolicyAutoObfuscate}
	source := &models.DatabaseSchema{Tables: []models.TableSchema{devicesWithoutPrimaryKey()}}
	createTable := `create table if not exists "public"."devices" ("serial" text not null, "label" text)`

	cases := []struct {
		name  string
		state string
		want  []string
	}{
		{"the source name is free", "free",
			[]string{createTable, `create unique index if not exists "devices_serial_key" on "public"."devices" ("serial")`}},
		{"another relation has the source name", "taken", []string{createTable, `create unique index on "public"."devices" ("serial")`}},
		{"the table already has that index", "present", []string{createTable}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, fake := newFakeTargetConsumer(t, cfg, source)
			fake.answer = func(sql string, args []any) [][]any {
				if strings.Contains(sql, "to_regclass") {
					assert.Equal(t, []any{`"public"."devices_serial_key"`, `"public"."devices"`}, args)

					return [][]any{{tc.state}}
				}

				return nil
			}

			_, err := c.reconcileTargetSchema(context.Background(), nil, &models.DatabaseSchema{}, source)
			require.NoError(t, err)
			assert.Equal(t, tc.want, fake.queries)
		})
	}

	assert.Empty(t, tableKeyIndexes(liveUsers(1).Tables[0]), "a primary key is created with the table")
}

func TestMissingTargetTypeIsPermanentAndNamed(t *testing.T) {
	cfg := &models.MaskingConfig{Version: "1", SaltEnv: "SALT", NewColumnPolicy: models.NewColumnPolicyAutoObfuscate}
	missing := &pgconn.PgError{Code: sqlStateUndefinedObject, Message: `type "citext" does not exist`}
	devices := devicesWithoutPrimaryKey()
	devices.Columns[1].DataType = "citext"

	t.Run("create table", func(t *testing.T) {
		c, fake := newFakeTargetConsumer(t, cfg, &models.DatabaseSchema{Tables: []models.TableSchema{devices}})
		fake.fail = func(string) error { return missing }

		_, err := c.reconcileTargetSchema(context.Background(), nil, &models.DatabaseSchema{},
			&models.DatabaseSchema{Tables: []models.TableSchema{devices}})
		require.ErrorIs(t, err, ErrMissingTargetType)
		assert.True(t, isPermanentError(err))
		assert.Contains(t, err.Error(), `type "citext" does not exist`)
		assert.Contains(t, err.Error(), "public.devices")
	})

	t.Run("add column", func(t *testing.T) {
		target := devicesWithoutPrimaryKey()
		target.Columns = target.Columns[:1]
		c, fake := newFakeTargetConsumer(t, cfg, &models.DatabaseSchema{Tables: []models.TableSchema{devices}})
		fake.fail = func(sql string) error {
			if strings.HasPrefix(sql, "alter table") {
				return missing
			}

			return nil
		}

		_, err := c.reconcileTargetSchema(context.Background(), nil, &models.DatabaseSchema{Tables: []models.TableSchema{target}},
			&models.DatabaseSchema{Tables: []models.TableSchema{devices}})
		require.ErrorIs(t, err, ErrMissingTargetType)
		assert.True(t, isPermanentError(err))
		assert.Contains(t, err.Error(), "add column label")
	})
}

func TestExactKeyChangeMatchingSeveralRowsFails(t *testing.T) {
	ctx := context.Background()
	update := append(binary.BigEndian.AppendUint32([]byte{'U'}, 1),
		append([]byte{'N'}, encodeNullableTuple([]*string{strPtr("1"), strPtr("new")})...)...)
	del := append(binary.BigEndian.AppendUint32([]byte{'D'}, 1), append([]byte{'K'}, encodeNullableTuple([]*string{strPtr("1"), nil})...)...)

	for name, change := range map[string][]byte{"update": update, "delete": del} {
		t.Run(name, func(t *testing.T) {
			c, fake := newFakeTargetConsumer(t, &models.MaskingConfig{Version: "1", SaltEnv: "SALT"}, liveUsers(0))
			fake.affected = 2

			_, err := c.handleWALData(ctx, nil, pglogrepl.XLogData{WALData: encodeRelation(1, "users", 'd', []string{"id", "email"},
				map[string]bool{"id": true})})
			require.NoError(t, err)

			_, err = c.handleWALData(ctx, nil, pglogrepl.XLogData{WALData: change})
			require.ErrorIs(t, err, ErrKeyNotUnique)
			assert.True(t, isPermanentError(err))
			assert.Contains(t, err.Error(), "masked "+name+" on public.users matched 2 target rows by its key (id)")
			assert.Zero(t, c.txEventCnt)
		})
	}
}

func TestApplyForeignKeys_DynamicMasking(t *testing.T) {
	schema := &models.DatabaseSchema{
		Tables: []models.TableSchema{
			{
				Schema: "public", Name: "users", PrimaryKey: []string{"id"},
				Columns: []models.ColumnSchema{{Name: "id", DataType: "bigint"}, {Name: "email", DataType: "text"}},
			},
			{
				Schema: "public", Name: "orders", PrimaryKey: []string{"id"},
				Columns: []models.ColumnSchema{{Name: "id", DataType: "bigint"}, {Name: "user_id", DataType: "bigint"}},
				ForeignKeys: []models.ForeignKey{{
					Name: "orders_user_id_fkey", Columns: []string{"user_id"},
					ReferencedSchema: "public", ReferencedTable: "users", ReferencedColumns: []string{"id"},
				}},
			},
		},
	}

	fkDefs := &SchemaExtras{
		ForeignKeyDefs: map[string]map[string]string{
			"public.orders": {"orders_user_id_fkey": "FOREIGN KEY (user_id) REFERENCES public.users(id)"},
		},
	}

	staticCfg := &models.MaskingConfig{
		Version: "1", SaltEnv: "SALT",
		Rules: []models.MaskingRule{
			{Table: "public.users", Column: "id", Transform: models.TransformDeterministicFKHash, FKGroup: "u"},
			{Table: "public.orders", Column: "user_id", Transform: models.TransformDeterministicFKHash, FKGroup: "u"},
		},
	}

	cases := []struct {
		name        string
		cfg         *models.MaskingConfig
		dynTable    string
		dynCol      string
		wantCreated bool
		wantWarning string
	}{
		{
			name:        "dynamic rule on child column skips fk with warning",
			cfg:         &models.MaskingConfig{Version: "1", SaltEnv: "SALT"},
			dynTable:    "public.orders",
			dynCol:      "user_id",
			wantCreated: false,
			wantWarning: "skipping foreign key orders_user_id_fkey on public.orders: dynamic masking can change reference values",
		},
		{
			name:        "dynamic rule on referenced column skips fk with warning",
			cfg:         &models.MaskingConfig{Version: "1", SaltEnv: "SALT"},
			dynTable:    "public.users",
			dynCol:      "id",
			wantCreated: false,
			wantWarning: "skipping foreign key orders_user_id_fkey on public.orders: dynamic masking can change reference values",
		},
		{
			name:        "static rules only creates fk",
			cfg:         staticCfg,
			wantCreated: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, fake := newFakeTargetConsumer(t, tc.cfg, schema)
			c.indexSchemaWithExtras(schema, fkDefs)

			if tc.dynTable != "" {
				c.pipeline.dynamicRules[tc.dynTable] = map[string]models.MaskingRule{
					tc.dynCol: {Table: tc.dynTable, Column: tc.dynCol, Transform: models.TransformAutoObfuscate},
				}
			}

			fake.answer = func(sql string, _ []any) [][]any {
				if strings.Contains(sql, "pg_constraint") {
					return [][]any{{false}}
				}

				return nil
			}

			require.NoError(t, c.applyForeignKeys(context.Background(), nil, map[string]bool{"public.orders": true}))

			joined := strings.Join(fake.queries, "\n")
			if tc.wantCreated {
				assert.Contains(t, joined, `add constraint "orders_user_id_fkey"`)
				assert.Empty(t, c.Status().Alerts)
				return
			}

			assert.NotContains(t, joined, "orders_user_id_fkey")
			assert.Contains(t, c.Status().Alerts, tc.wantWarning)
		})
	}
}

func TestApplyForeignKeys_DeterministicFKHashUUIDAndText(t *testing.T) {
	parents := models.TableSchema{
		Schema: "public", Name: "accounts", PrimaryKey: []string{"id"},
		Columns: []models.ColumnSchema{
			{Name: "id", DataType: "bigint"},
			{Name: "ext_uuid", DataType: "uuid"},
			{Name: "ext_code", DataType: "text"},
			{Name: "short_code", DataType: "character varying(8)"},
		},
	}

	children := models.TableSchema{
		Schema: "public", Name: "invoices", PrimaryKey: []string{"id"},
		Columns: []models.ColumnSchema{
			{Name: "id", DataType: "bigint"},
			{Name: "account_uuid", DataType: "uuid"},
			{Name: "account_code", DataType: "text"},
			{Name: "account_short", DataType: "character varying(8)"},
		},
		ForeignKeys: []models.ForeignKey{
			{
				Name: "invoices_uuid_fkey", Columns: []string{"account_uuid"},
				ReferencedSchema: "public", ReferencedTable: "accounts", ReferencedColumns: []string{"ext_uuid"},
			},
			{
				Name: "invoices_code_fkey", Columns: []string{"account_code"},
				ReferencedSchema: "public", ReferencedTable: "accounts", ReferencedColumns: []string{"ext_code"},
			},
			{
				Name: "invoices_short_fkey", Columns: []string{"account_short"},
				ReferencedSchema: "public", ReferencedTable: "accounts", ReferencedColumns: []string{"short_code"},
			},
		},
	}

	cfg := &models.MaskingConfig{
		Version: "1", SaltEnv: "SALT",
		Rules: []models.MaskingRule{
			{Table: "public.accounts", Column: "ext_uuid", Transform: models.TransformDeterministicFKHash, FKGroup: "acct_uuid"},
			{Table: "public.invoices", Column: "account_uuid", Transform: models.TransformDeterministicFKHash, FKGroup: "acct_uuid"},
			{Table: "public.accounts", Column: "ext_code", Transform: models.TransformDeterministicFKHash, FKGroup: "acct_code"},
			{Table: "public.invoices", Column: "account_code", Transform: models.TransformDeterministicFKHash, FKGroup: "acct_code"},
			{Table: "public.accounts", Column: "short_code", Transform: models.TransformDeterministicFKHash, FKGroup: "acct_short"},
			{Table: "public.invoices", Column: "account_short", Transform: models.TransformDeterministicFKHash, FKGroup: "acct_short"},
		},
	}

	schema := &models.DatabaseSchema{Tables: []models.TableSchema{parents, children}}
	c, fake := newFakeTargetConsumer(t, cfg, schema)
	c.indexSchemaWithExtras(schema, &SchemaExtras{
		SecondaryIndexes: map[string][]SecondaryIndex{
			"public.accounts": {
				{Name: "accounts_ext_uuid_key", Definition: "CREATE UNIQUE INDEX accounts_ext_uuid_key ON public.accounts (ext_uuid)",
					Columns: []string{"ext_uuid"}, Unique: true},
				{Name: "accounts_ext_code_key", Definition: "CREATE UNIQUE INDEX accounts_ext_code_key ON public.accounts (ext_code)",
					Columns: []string{"ext_code"}, Unique: true},
				{Name: "accounts_short_code_key", Definition: "CREATE UNIQUE INDEX accounts_short_code_key ON public.accounts (short_code)",
					Columns: []string{"short_code"}, Unique: true},
			},
		},
		ForeignKeyDefs: map[string]map[string]string{
			"public.invoices": {
				"invoices_uuid_fkey":  "FOREIGN KEY (account_uuid) REFERENCES public.accounts(ext_uuid)",
				"invoices_code_fkey":  "FOREIGN KEY (account_code) REFERENCES public.accounts(ext_code)",
				"invoices_short_fkey": "FOREIGN KEY (account_short) REFERENCES public.accounts(short_code)",
			},
		},
	})

	fake.answer = func(sql string, _ []any) [][]any {
		if strings.Contains(sql, "to_regclass") && strings.Contains(sql, "'free'") {
			return [][]any{{"free"}}
		}

		if strings.Contains(sql, "pg_constraint") {
			return [][]any{{false}}
		}

		return nil
	}

	require.NoError(t, c.createSecondaryIndexes(context.Background(), nil, parents))
	require.NoError(t, c.applyForeignKeys(context.Background(), nil, map[string]bool{"public.invoices": true}))

	joined := strings.Join(fake.queries, "\n")
	assert.Contains(t, joined, "accounts_ext_uuid_key")
	assert.NotContains(t, joined, "accounts_ext_code_key")
	assert.NotContains(t, joined, "accounts_short_code_key")
	assert.Contains(t, joined, `add constraint "invoices_uuid_fkey"`)
	assert.NotContains(t, joined, "invoices_code_fkey")
	assert.NotContains(t, joined, "invoices_short_fkey")
	assert.Contains(t, c.Status().Alerts, "skipping foreign key invoices_short_fkey on public.invoices: referenced unique index on public.accounts was skipped")
}
