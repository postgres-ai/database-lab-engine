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
