/*
2026 © Postgres.ai
*/

package masking

import (
	"cmp"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

func sampleEcommerceSchema() *models.DatabaseSchema {
	return &models.DatabaseSchema{
		Tables: []models.TableSchema{
			{
				Schema:          "public",
				Name:            "users",
				PrimaryKey:      []string{"id"},
				ReplicaIdentity: "default",
				Columns: []models.ColumnSchema{
					{Name: "id", DataType: "bigint", Nullable: false},
					{
						Name:         "email",
						DataType:     "varchar(255)",
						Nullable:     false,
						MaxLength:    255,
						SampleValues: []string{"alice@realcorp.com", "bob@realcorp.com"},
					},
					{
						Name:         "phone",
						DataType:     "varchar(32)",
						Nullable:     true,
						MaxLength:    32,
						SampleValues: []string{"+1-415-555-2671"},
					},
					{
						Name:         "ssn",
						DataType:     "varchar(16)",
						Nullable:     true,
						MaxLength:    16,
						SampleValues: []string{"123-45-6789"},
					},
					{Name: "full_name", DataType: "text", Nullable: false, IsTOASTable: true},
					{Name: "status", DataType: "varchar(16)", Nullable: false, MaxLength: 16},
					{Name: "bio", DataType: "text", Nullable: true, IsTOASTable: true},
					{Name: "tenant_id", DataType: "uuid", Nullable: false},
					{Name: "created_at", DataType: "timestamptz", Nullable: false},
				},
				UniqueConstraints: []models.UniqueConstraint{
					{Name: "users_email_key", Columns: []string{"email"}},
				},
				CheckConstraints: []models.CheckConstraint{
					{Name: "users_email_chk", Expression: "position('@' in email) > 1", Columns: []string{"email"}},
					{Name: "users_status_chk", Expression: "status in ('active', 'inactive', 'pending')", Columns: []string{"status"}},
				},
				FunctionalIndexes: []models.FunctionalIndex{
					{Name: "users_lower_email_idx", Expression: "lower(email)", Columns: []string{"email"}, Unique: true},
				},
			},
			{
				Schema:          "public",
				Name:            "orders",
				PrimaryKey:      []string{"id"},
				ReplicaIdentity: "default",
				Columns: []models.ColumnSchema{
					{Name: "id", DataType: "bigint", Nullable: false},
					{Name: "user_id", DataType: "bigint", Nullable: false},
					{Name: "total_cents", DataType: "integer", Nullable: false},
					{Name: "created_at", DataType: "timestamptz", Nullable: false},
				},
				ForeignKeys: []models.ForeignKey{
					{
						Name:              "orders_user_id_fkey",
						Columns:           []string{"user_id"},
						ReferencedSchema:  "public",
						ReferencedTable:   "users",
						ReferencedColumns: []string{"id"},
					},
				},
			},
			{
				Schema:          "public",
				Name:            "products",
				PrimaryKey:      []string{"id"},
				ReplicaIdentity: "default",
				Columns: []models.ColumnSchema{
					{Name: "id", DataType: "bigint", Nullable: false},
					{Name: "sku", DataType: "varchar(64)", Nullable: false},
					{Name: "title", DataType: "text", Nullable: false},
				},
			},
			{
				Schema:          "public",
				Name:            "order_items",
				PrimaryKey:      []string{"id"},
				ReplicaIdentity: "default",
				Columns: []models.ColumnSchema{
					{Name: "id", DataType: "bigint", Nullable: false},
					{Name: "order_id", DataType: "bigint", Nullable: false},
					{Name: "product_id", DataType: "bigint", Nullable: false},
					{Name: "qty", DataType: "integer", Nullable: false},
				},
				ForeignKeys: []models.ForeignKey{
					{
						Name:              "order_items_order_id_fkey",
						Columns:           []string{"order_id"},
						ReferencedSchema:  "public",
						ReferencedTable:   "orders",
						ReferencedColumns: []string{"id"},
					},
					{
						Name:              "order_items_product_id_fkey",
						Columns:           []string{"product_id"},
						ReferencedSchema:  "public",
						ReferencedTable:   "products",
						ReferencedColumns: []string{"id"},
					},
				},
			},
			{
				Schema:     "public",
				Name:       "audit_secrets",
				PrimaryKey: []string{"id"},
				Columns: []models.ColumnSchema{
					{Name: "id", DataType: "bigint", Nullable: false},
					{Name: "api_key", DataType: "text", Nullable: false},
				},
			},
		},
	}
}

var stagingTableRefRe = regexp.MustCompile(`"_dblab_subset"\."([^"]+)"`)

func assertValidExtractExecutionOrder(t *testing.T, plan *SubsetPlan, schema *models.DatabaseSchema) {
	t.Helper()

	require.Equal(t, len(plan.LoadOrder), len(plan.ExtractQueries))

	// ExtractQueries MUST execute in topological LoadOrder (parents before children).
	execPos := make(map[string]int, len(plan.ExtractQueries))
	for i, q := range plan.ExtractQueries {
		assert.Equal(t, i+1, q.Order)
		assert.Equal(t, plan.LoadOrder[i], q.Table, "ExtractQueries order must match topological LoadOrder")
		assert.NotEmpty(t, q.SQL)
		execPos[q.Table] = i
	}

	// Every FK parent table must appear before its child in ExtractQueries (for acyclic schemas).
	if !plan.HasCycle {
		for _, tbl := range schema.Tables {
			childQN := tbl.QualifiedName()
			childIdx, ok := execPos[childQN]
			if !ok {
				continue
			}
			for _, fk := range tbl.ForeignKeys {
				parentQN := fk.ReferencedQualifiedName()
				if parentQN == childQN {
					continue
				}
				parentIdx, pOk := execPos[parentQN]
				if !pOk {
					continue
				}
				assert.Less(t, parentIdx, childIdx,
					"parent %s must be populated before child %s", parentQN, childQN)
			}
		}
	}

	// Every staging table referenced in query i MUST already have been populated at index < i.
	populatedStage := make(map[string]bool)
	for i, q := range plan.ExtractQueries {
		for _, dep := range q.Dependencies {
			depIdx, ok := execPos[dep]
			require.True(t, ok, "dependency %s missing from ExtractQueries", dep)
			assert.Less(t, depIdx, i, "query %s depends on %s which has not been populated yet", q.Table, dep)
		}

		for _, m := range stagingTableRefRe.FindAllStringSubmatch(q.SQL, -1) {
			stageName := m[1]
			assert.True(t, populatedStage[stageName],
				"query %d (%s) references unpopulated staging table %q in SQL: %s",
				q.Order, q.Table, stageName, q.SQL)
		}

		s, tblName := models.SplitTableName(q.Table)
		populatedStage[s+"__"+tblName] = true
	}
}

func TestMaskingParseConfigYAML(t *testing.T) {
	yamlText := `
version: "1"
salt_env: DBLAB_MASKING_SALT
git_sha: "abc123def"
rules:
  - table: public.users
    column: id
    transform: deterministic_fk_hash
    fk_group: user_pk
  - table: orders
    column: user_id
    transform: deterministic_fk_hash
    fk_group: user_pk
  - table: public.users
    column: email
    transform: format_preserving_email
  - table: public.audit_secrets
    transform: exclude_table
subsetting:
  mode: time_window
  days: 30
  root_tables:
    - orders
  fk_closure: true
`
	cfg, err := ParseConfigYAML([]byte(yamlText))
	require.NoError(t, err)
	assert.Equal(t, "1", cfg.Version)
	assert.Equal(t, "DBLAB_MASKING_SALT", cfg.SaltEnv)
	assert.Equal(t, models.NewColumnPolicyAutoObfuscate, cfg.NewColumnPolicy)
	assert.Len(t, cfg.Rules, 4)
	require.NotNil(t, cfg.Subsetting)
	assert.Equal(t, models.SubsettingModeTimeWindow, cfg.Subsetting.Mode)
	assert.Equal(t, 30, cfg.Subsetting.Days)
	assert.True(t, cfg.Subsetting.FKClosure)

	// Unknown YAML fields must be rejected strictly.
	_, err = ParseConfigYAML([]byte("version: '1'\nsalt_env: S\nunknown_key: true\nrules: []\n"))
	require.Error(t, err)
}

func TestMaskingTransforms_AllAndFKDeterminism(t *testing.T) {
	cfg := &models.MaskingConfig{
		Version: "1",
		SaltEnv: "DBLAB_TEST_SALT",
		Rules: []models.MaskingRule{
			{Table: "public.users", Column: "id", Transform: models.TransformDeterministicFKHash, FKGroup: "user_id"},
			{Table: "public.orders", Column: "user_id", Transform: models.TransformDeterministicFKHash, FKGroup: "user_id"},
			{Table: "public.users", Column: "tenant_id", Transform: models.TransformDeterministicFKHash, FKGroup: "tenant_id"},
			{Table: "public.users", Column: "email", Transform: models.TransformFormatPreservingEmail},
			{Table: "public.users", Column: "phone", Transform: models.TransformFormatPreservingPhone},
			{Table: "public.users", Column: "ssn", Transform: models.TransformFormatPreservingSSN},
			{Table: "public.users", Column: "full_name", Transform: models.TransformFormatPreservingName},
			{Table: "public.users", Column: "ip", Transform: models.TransformSaltedHash, MaxLength: 32},
			{Table: "public.users", Column: "notes", Transform: models.TransformRedact},
			{Table: "public.users", Column: "bio", Transform: models.TransformNullify},
			{Table: "public.users", Column: "handle", Transform: models.TransformUniqueGenerator, Prefix: "usr"},
			{Table: "public.users", Column: "status", Transform: models.TransformCheckPreserving, AllowedValues: []string{"active", "inactive", "pending"}},
			{Table: "public.audit_secrets", Transform: models.TransformExcludeTable},
		},
	}

	eng, err := NewEngine(cfg, "super-secret-salt-v5")
	require.NoError(t, err)

	userRow := map[string]any{
		"id":        int64(42),
		"tenant_id": "11111111-2222-3333-4444-555555555555",
		"email":     "alice@realcorp.com",
		"phone":     "+1-415-555-2671",
		"ssn":       "123-45-6789",
		"full_name": "Alice Realperson",
		"ip":        "203.0.113.9",
		"notes":     "VIP customer private note",
		"bio":       "secret bio",
		"handle":    "alice_real",
		"status":    "active",
	}

	maskedUser, excluded, err := eng.TransformRow("public.users", userRow)
	require.NoError(t, err)
	assert.False(t, excluded)

	// Input map must never be mutated.
	assert.Equal(t, "alice@realcorp.com", userRow["email"])

	// Verify every transform format and zero raw PII leakage.
	assert.NotEqual(t, int64(42), maskedUser["id"])
	assert.IsType(t, int64(0), maskedUser["id"])

	maskedTenant, ok := maskedUser["tenant_id"].(string)
	require.True(t, ok)
	assert.True(t, uuidRe.MatchString(maskedTenant))
	assert.NotEqual(t, "11111111-2222-3333-4444-555555555555", maskedTenant)

	maskedEmail := maskedUser["email"].(string)
	assert.True(t, strings.HasPrefix(maskedEmail, "user_"))
	assert.True(t, strings.HasSuffix(maskedEmail, "@example.invalid"))
	assert.NotContains(t, maskedEmail, "alice")

	maskedPhone := maskedUser["phone"].(string)
	assert.True(t, strings.HasPrefix(maskedPhone, "+1-555-"))

	maskedSSN := maskedUser["ssn"].(string)
	assert.True(t, strings.HasPrefix(maskedSSN, "000-00-"))
	assert.Len(t, maskedSSN, 11)

	maskedName := maskedUser["full_name"].(string)
	assert.Contains(t, maskedName, " ")
	assert.NotContains(t, maskedName, "Alice")

	maskedIP := maskedUser["ip"].(string)
	assert.Len(t, maskedIP, 32)
	assert.NotEqual(t, "203.0.113.9", maskedIP)

	assert.Equal(t, "[REDACTED]", maskedUser["notes"])
	assert.Nil(t, maskedUser["bio"])
	assert.True(t, strings.HasPrefix(maskedUser["handle"].(string), "usr_"))
	assert.Contains(t, []string{"active", "inactive", "pending"}, maskedUser["status"])

	// Referential integrity check: parent users.id and child orders.user_id MUST hash identically.
	orderRow := map[string]any{"id": int64(9001), "user_id": int64(42)}
	maskedOrder, excluded, err := eng.TransformRow("orders", orderRow)
	require.NoError(t, err)
	assert.False(t, excluded)
	assert.Equal(t, maskedUser["id"], maskedOrder["user_id"], "parent PK and child FK must map to identical masked value")

	// Determinism check: repeating transform produces identical output.
	maskedUser2, _, err := eng.TransformRow("public.users", userRow)
	require.NoError(t, err)
	assert.Equal(t, maskedUser, maskedUser2)

	// Excluded table check.
	maskedSecret, excluded, err := eng.TransformRow("audit_secrets", map[string]any{"id": 1, "api_key": "sk-live"})
	require.NoError(t, err)
	assert.True(t, excluded)
	assert.Nil(t, maskedSecret)
}

func TestDeterministicFKHash_CanonicalizationAndBitWidths(t *testing.T) {
	cfg := &models.MaskingConfig{
		Version: "1",
		SaltEnv: "DBLAB_TEST_SALT",
		Rules: []models.MaskingRule{
			{Table: "public.t", Column: "id_default", Transform: models.TransformDeterministicFKHash, FKGroup: "g_def"},
			{
				Table:     "public.t",
				Column:    "id_small",
				Transform: models.TransformDeterministicFKHash,
				FKGroup:   "g_small",
				Params:    map[string]string{"output_type": "smallint"},
			},
			{
				Table:     "public.t",
				Column:    "id_int",
				Transform: models.TransformDeterministicFKHash,
				FKGroup:   "g_int",
				Params:    map[string]string{"output_type": "integer"},
			},
			{
				Table:     "public.t",
				Column:    "id_big",
				Transform: models.TransformDeterministicFKHash,
				FKGroup:   "g_big",
				Params:    map[string]string{"output_type": "bigint"},
			},
			{Table: "public.s_tbl", Column: "small_col", Transform: models.TransformDeterministicFKHash, FKGroup: "g_schema_small"},
			{Table: "public.s_tbl", Column: "int_col", Transform: models.TransformDeterministicFKHash, FKGroup: "g_schema_int"},
			{Table: "public.s_tbl", Column: "big_col", Transform: models.TransformDeterministicFKHash, FKGroup: "g_schema_big"},
		},
	}

	eng, err := NewEngine(cfg, "fk-bitwidth-test-salt")
	require.NoError(t, err)

	eng.SetSchema(&models.DatabaseSchema{
		Tables: []models.TableSchema{
			{
				Schema: "public",
				Name:   "s_tbl",
				Columns: []models.ColumnSchema{
					{Name: "small_col", DataType: "smallint"},
					{Name: "int_col", DataType: "integer"},
					{Name: "big_col", DataType: "bigint"},
				},
			},
		},
	})

	t.Run("int64(42) and string 42 and json.Number and int32 produce exact same hash", func(t *testing.T) {
		rule, ok := eng.RuleFor("public.t", "id_default")
		require.True(t, ok)

		want, err := eng.TransformValue(rule, int64(42))
		require.NoError(t, err)
		require.IsType(t, int64(0), want)

		variants := []any{
			int(42),
			int16(42),
			int32(42),
			int64(42),
			uint64(42),
			float64(42),
			json.Number("42"),
			"42",
			" 42 ",
			"+42",
			[]byte("42"),
		}

		for _, v := range variants {
			got, err := eng.TransformValue(rule, v)
			require.NoError(t, err)
			assert.Equal(t, want, got, "representation %T(%v) must hash identically to int64(42)", v, v)
		}
	})

	t.Run("smallint, integer, bigint respect column bit-width bounds and match int64 vs string", func(t *testing.T) {
		cases := []struct {
			table   string
			col     string
			maxWant int64
		}{
			{"public.t", "id_small", math.MaxInt16},
			{"public.t", "id_int", math.MaxInt32},
			{"public.t", "id_big", math.MaxInt64},
			{"public.s_tbl", "small_col", math.MaxInt16},
			{"public.s_tbl", "int_col", math.MaxInt32},
			{"public.s_tbl", "big_col", math.MaxInt64},
		}

		for _, tc := range cases {
			rule, ok := eng.RuleFor(tc.table, tc.col)
			require.True(t, ok)

			for i := int64(1); i <= 500; i++ {
				vInt, err := eng.TransformValue(rule, i)
				require.NoError(t, err)
				vStr, err := eng.TransformValue(rule, fmt.Sprintf("%d", i))
				require.NoError(t, err)
				vNum, err := eng.TransformValue(rule, json.Number(fmt.Sprintf("%d", i)))
				require.NoError(t, err)

				n, ok := vInt.(int64)
				require.True(t, ok)
				assert.GreaterOrEqual(t, n, int64(1), "%s.%s must be >= 1", tc.table, tc.col)
				assert.LessOrEqual(t, n, tc.maxWant, "%s.%s must not overflow %d", tc.table, tc.col, tc.maxWant)
				assert.Equal(t, vInt, vStr, "%s.%s: int64(%d) must equal string %q", tc.table, tc.col, i, fmt.Sprintf("%d", i))
				assert.Equal(t, vInt, vNum, "%s.%s: int64(%d) must equal json.Number", tc.table, tc.col, i)
			}
		}
	})
}

func TestCheckPreserving_RangeBoundsAndZeroDivisionGuard(t *testing.T) {
	cfg := &models.MaskingConfig{
		Version: "1",
		SaltEnv: "DBLAB_TEST_SALT",
		Rules:   []models.MaskingRule{},
	}
	eng, err := NewEngine(cfg, "check-range-salt")
	require.NoError(t, err)

	// max < min must return an error, never divide by zero or panic.
	_, err = eng.TransformValue(models.MaskingRule{
		Table:     "public.t",
		Column:    "score",
		Transform: models.TransformCheckPreserving,
		Params:    map[string]string{"min": "100", "max": "50"},
	}, int64(75))
	require.Error(t, err)

	// max == min must return min cleanly without modulo.
	eqVal, err := eng.TransformValue(models.MaskingRule{
		Table:     "public.t",
		Column:    "score",
		Transform: models.TransformCheckPreserving,
		Params:    map[string]string{"min": "42", "max": "42"},
	}, int64(99))
	require.NoError(t, err)
	assert.Equal(t, int64(42), eqVal)

	// Full int64 range [MinInt64, MaxInt64] must NOT overflow uint64 span to 0 (divide-by-zero).
	fullVal, err := eng.TransformValue(models.MaskingRule{
		Table:     "public.t",
		Column:    "score",
		Transform: models.TransformCheckPreserving,
		Params: map[string]string{
			"min": fmt.Sprintf("%d", math.MinInt64),
			"max": fmt.Sprintf("%d", math.MaxInt64),
		},
	}, int64(123))
	require.NoError(t, err)
	assert.IsType(t, int64(0), fullVal)

	// Normal range [10, 20].
	normVal, err := eng.TransformValue(models.MaskingRule{
		Table:     "public.t",
		Column:    "score",
		Transform: models.TransformCheckPreserving,
		Params:    map[string]string{"min": "10", "max": "20"},
	}, int64(15))
	require.NoError(t, err)
	n, ok := normVal.(int64)
	require.True(t, ok)
	assert.GreaterOrEqual(t, n, int64(10))
	assert.LessOrEqual(t, n, int64(20))
}

func TestSubsetPlan_FKClosureTimeWindowAndTenantSample(t *testing.T) {
	schema := sampleEcommerceSchema()
	excluded := map[string]bool{"public.audit_secrets": true}

	t.Run("time_window closes both parents and children in valid topological execution order", func(t *testing.T) {
		subCfg := &models.SubsettingConfig{
			Mode:       models.SubsettingModeTimeWindow,
			Days:       30,
			RootTables: []string{"orders"},
			FKClosure:  true,
		}

		plan, err := BuildSubsetPlan(subCfg, schema, excluded)
		require.NoError(t, err)
		assert.False(t, plan.HasCycle)

		assert.ElementsMatch(t,
			[]string{"public.users", "public.orders", "public.order_items", "public.products"},
			plan.IncludedTables,
		)
		assert.Contains(t, plan.ExcludedTables, "public.audit_secrets")

		// Verify strict parent-before-child LoadOrder AND ExtractQueries execution order.
		assertValidExtractExecutionOrder(t, plan, schema)

		sqlByTable := make(map[string]TableExtractQuery)
		for _, q := range plan.ExtractQueries {
			sqlByTable[q.Table] = q
		}

		// Parent users extracted BEFORE orders using orders' time_window root predicate.
		assert.Contains(t, sqlByTable["public.users"].SQL, `from "public"."orders"`)
		assert.Contains(t, sqlByTable["public.users"].SQL, `interval '30 days'`)
		// Root orders extracted with time_window predicate.
		assert.Contains(t, sqlByTable["public.orders"].SQL, `interval '30 days'`)
		// Parent products extracted BEFORE order_items referencing already-populated orders.
		assert.Contains(t, sqlByTable["public.products"].SQL, `from "public"."order_items"`)
		assert.Contains(t, sqlByTable["public.products"].SQL, `"_dblab_subset"."public__orders"`)
		// Child order_items extracted LAST referencing BOTH already-populated orders AND products.
		assert.Contains(t, sqlByTable["public.order_items"].SQL, `"_dblab_subset"."public__orders"`)
		assert.Contains(t, sqlByTable["public.order_items"].SQL, `"_dblab_subset"."public__products"`)
	})

	t.Run("tenant_sample generates deterministic hash bucket query in valid order", func(t *testing.T) {
		subCfg := &models.SubsettingConfig{
			Mode:          models.SubsettingModeTenantSample,
			SamplePercent: 10,
			RootTables:    []string{"users"},
			FKClosure:     true,
		}

		plan, err := BuildSubsetPlan(subCfg, schema, excluded)
		require.NoError(t, err)
		assertValidExtractExecutionOrder(t, plan, schema)
		assert.Contains(t, plan.ExtractQueries[0].SQL, `abs(hashtext("tenant_id"::text)) % 10000 < 1000`)
	})
}

func TestSubsetPlan_ThreeTableCustomersOrdersProductsTopologicalOrder(t *testing.T) {
	// 3-table schema: customers <- orders -> products
	// orders has FKs to BOTH customers and products.
	threeTableSchema := &models.DatabaseSchema{
		Tables: []models.TableSchema{
			{
				Schema:     "public",
				Name:       "customers",
				PrimaryKey: []string{"id"},
				Columns: []models.ColumnSchema{
					{Name: "id", DataType: "bigint", Nullable: false},
					{Name: "tenant_id", DataType: "text", Nullable: false},
					{Name: "created_at", DataType: "timestamptz", Nullable: false},
				},
			},
			{
				Schema:     "public",
				Name:       "products",
				PrimaryKey: []string{"id"},
				Columns: []models.ColumnSchema{
					{Name: "id", DataType: "bigint", Nullable: false},
					{Name: "sku", DataType: "text", Nullable: false},
				},
			},
			{
				Schema:     "public",
				Name:       "orders",
				PrimaryKey: []string{"id"},
				Columns: []models.ColumnSchema{
					{Name: "id", DataType: "bigint", Nullable: false},
					{Name: "customer_id", DataType: "bigint", Nullable: false},
					{Name: "product_id", DataType: "bigint", Nullable: false},
					{Name: "created_at", DataType: "timestamptz", Nullable: false},
				},
				ForeignKeys: []models.ForeignKey{
					{
						Name:              "orders_customer_id_fkey",
						Columns:           []string{"customer_id"},
						ReferencedSchema:  "public",
						ReferencedTable:   "customers",
						ReferencedColumns: []string{"id"},
					},
					{
						Name:              "orders_product_id_fkey",
						Columns:           []string{"product_id"},
						ReferencedSchema:  "public",
						ReferencedTable:   "products",
						ReferencedColumns: []string{"id"},
					},
				},
			},
		},
	}

	t.Run("root=customers populates customers -> products -> orders so orders never reads empty products staging", func(t *testing.T) {
		plan, err := BuildSubsetPlan(&models.SubsettingConfig{
			Mode:       models.SubsettingModeTenantSample,
			TenantIDs:  []string{"tenant-alpha"},
			RootTables: []string{"customers"},
			FKClosure:  true,
		}, threeTableSchema, nil)
		require.NoError(t, err)
		assert.False(t, plan.HasCycle)

		// Strict parent-before-child order: customers & products BEFORE orders!
		assert.Equal(t, []string{"public.customers", "public.products", "public.orders"}, plan.LoadOrder)
		assertValidExtractExecutionOrder(t, plan, threeTableSchema)

		// Step 1: customers root predicate.
		assert.Equal(t, "public.customers", plan.ExtractQueries[0].Table)
		assert.Contains(t, plan.ExtractQueries[0].SQL, `"tenant_id"::text in ('tenant-alpha')`)

		// Step 2: products extracted via source orders joined to already-populated customers staging.
		assert.Equal(t, "public.products", plan.ExtractQueries[1].Table)
		assert.Contains(t, plan.ExtractQueries[1].SQL, `from "public"."orders"`)
		assert.Contains(t, plan.ExtractQueries[1].SQL, `"_dblab_subset"."public__customers"`)
		assert.NotContains(t, plan.ExtractQueries[1].SQL, `"_dblab_subset"."public__orders"`)

		// Step 3: orders extracted referencing BOTH already-populated customers AND products staging.
		assert.Equal(t, "public.orders", plan.ExtractQueries[2].Table)
		assert.Contains(t, plan.ExtractQueries[2].SQL, `"_dblab_subset"."public__customers"`)
		assert.Contains(t, plan.ExtractQueries[2].SQL, `"_dblab_subset"."public__products"`)
	})

	t.Run("root=orders populates parents customers & products before root child orders", func(t *testing.T) {
		plan, err := BuildSubsetPlan(&models.SubsettingConfig{
			Mode:       models.SubsettingModeTimeWindow,
			Days:       7,
			RootTables: []string{"orders"},
			FKClosure:  true,
		}, threeTableSchema, nil)
		require.NoError(t, err)
		assert.False(t, plan.HasCycle)

		assert.Equal(t, []string{"public.customers", "public.products", "public.orders"}, plan.LoadOrder)
		assertValidExtractExecutionOrder(t, plan, threeTableSchema)

		// Both parent tables are extracted FIRST via orders' time_window predicate.
		assert.Contains(t, plan.ExtractQueries[0].SQL, `from "public"."orders"`)
		assert.Contains(t, plan.ExtractQueries[0].SQL, `interval '7 days'`)
		assert.Contains(t, plan.ExtractQueries[1].SQL, `from "public"."orders"`)
		assert.Contains(t, plan.ExtractQueries[1].SQL, `interval '7 days'`)
		assert.Contains(t, plan.ExtractQueries[2].SQL, `from "public"."orders" where "created_at" >= now() - interval '7 days'`)
	})
}

func TestMaskingValidateAndDryRun_ConstraintsAndProvenance(t *testing.T) {
	schema := sampleEcommerceSchema()

	t.Run("valid config produces synthetic preview without leaking real values and stamps provenance", func(t *testing.T) {
		cfg := &models.MaskingConfig{
			Version: "1",
			SaltEnv: "DBLAB_MASKING_SALT",
			GitSHA:  "deadbeef01",
			Rules: []models.MaskingRule{
				{Table: "public.users", Column: "id", Transform: models.TransformDeterministicFKHash, FKGroup: "user_id"},
				{Table: "public.orders", Column: "user_id", Transform: models.TransformDeterministicFKHash, FKGroup: "user_id"},
				{Table: "public.users", Column: "email", Transform: models.TransformFormatPreservingEmail},
				{Table: "public.users", Column: "status", Transform: models.TransformCheckPreserving, AllowedValues: []string{"active", "inactive", "pending"}},
				{Table: "public.audit_secrets", Transform: models.TransformExcludeTable},
			},
		}

		report, err := ValidateAndDryRun(cfg, schema, "dryrun-salt")
		require.NoError(t, err)
		assert.True(t, report.Valid, "unexpected validation errors: %+v", report.Errors)
		assert.Len(t, report.Provenance.MaskingPolicySHA, 64)
		assert.Equal(t, "deadbeef01", report.Provenance.GitSHA)
		assert.Equal(t, models.NewColumnPolicyAutoObfuscate, report.Provenance.NewColumnPolicy)

		// Ensure real sample values from schema NEVER appear in previews.
		for _, p := range report.Previews {
			if p.Table == "public.users" {
				assert.NotEqual(t, "alice@realcorp.com", p.SyntheticInput["email"])
				assert.Contains(t, p.MaskedOutput["email"].(string), "@example.invalid")
			}
			if p.Table == "public.audit_secrets" {
				assert.True(t, p.Excluded)
			}
		}

		// Provenance SHA must be identical regardless of rule ordering.
		cfgReordered := *cfg
		cfgReordered.Rules = []models.MaskingRule{cfg.Rules[4], cfg.Rules[2], cfg.Rules[0], cfg.Rules[3], cfg.Rules[1]}
		sha1, err := ComputePolicySHA(cfg)
		require.NoError(t, err)
		sha2, err := ComputePolicySHA(&cfgReordered)
		require.NoError(t, err)
		assert.Equal(t, sha1, sha2)
	})

	t.Run("catches NOT NULL, UNIQUE, CHECK, and asymmetric FK errors", func(t *testing.T) {
		badCfg := &models.MaskingConfig{
			Version: "1",
			SaltEnv: "DBLAB_MASKING_SALT",
			Rules: []models.MaskingRule{
				{Table: "public.users", Column: "full_name", Transform: models.TransformNullify},
				{Table: "public.users", Column: "email", Transform: models.TransformRedact},
				{Table: "public.users", Column: "status", Transform: models.TransformSaltedHash},
				{Table: "public.orders", Column: "user_id", Transform: models.TransformDeterministicFKHash, FKGroup: "u"},
			},
		}

		report, err := ValidateAndDryRun(badCfg, schema, "dryrun-salt")
		require.NoError(t, err)
		assert.False(t, report.Valid)

		codes := make([]string, 0, len(report.Errors))
		for _, e := range report.Errors {
			codes = append(codes, e.Code)
		}
		assert.Contains(t, codes, "NOT_NULL_VIOLATION")
		assert.Contains(t, codes, "UNIQUE_CONSTRAINT_COLLISION")
		assert.Contains(t, codes, "CHECK_CONSTRAINT_INCOMPATIBLE")
		assert.Contains(t, codes, "UNIQUE_FUNCTIONAL_INDEX_COLLISION")
		assert.Contains(t, codes, "FK_ASYMMETRIC_MASKING")
	})
}

func TestClassifier_DiscoverPIIAndNewColumnDrift(t *testing.T) {
	schema := sampleEcommerceSchema()

	res, err := DiscoverPII(schema, nil)
	require.NoError(t, err)
	require.NotEmpty(t, res.Findings)
	assert.NotEmpty(t, res.DraftYAML)

	// Draft YAML must parse cleanly and NEVER expose real sample values.
	assert.NotContains(t, res.DraftYAML, "alice@realcorp.com")
	assert.NotContains(t, res.DraftYAML, "123-45-6789")
	parsed, err := ParseConfigYAML([]byte(res.DraftYAML))
	require.NoError(t, err)
	assert.NotEmpty(t, parsed.Rules)

	// Evidence must never contain raw sample values.
	for _, f := range res.Findings {
		for _, ev := range f.Evidence {
			assert.NotContains(t, ev, "alice@realcorp.com")
			assert.NotContains(t, ev, "123-45-6789")
		}
	}

	// Test C6 new-column drift policy: default auto_obfuscate vs fail_closed.
	newCol := models.ColumnSchema{Name: "recovery_email", DataType: "text", Nullable: true}

	autoCfg := &models.MaskingConfig{
		Version:         "1",
		SaltEnv:         "DBLAB_MASKING_SALT",
		NewColumnPolicy: models.NewColumnPolicyAutoObfuscate,
	}
	autoRes := HandleNewColumn(autoCfg, "public.users", newCol)
	assert.Equal(t, DriftActionAutoObfuscated, autoRes.Action)
	assert.False(t, autoRes.HoldSnapshotPromotion)
	require.NotNil(t, autoRes.AppliedRule)
	assert.Equal(t, models.TransformFormatPreservingEmail, autoRes.AppliedRule.Transform)
	assert.Contains(t, autoRes.YAMLDiff, "column: recovery_email")
	assert.NotEmpty(t, autoRes.Warning)

	failClosedCfg := &models.MaskingConfig{
		Version:         "1",
		SaltEnv:         "DBLAB_MASKING_SALT",
		NewColumnPolicy: models.NewColumnPolicyFailClosed,
	}
	failRes := HandleNewColumn(failClosedCfg, "public.users", newCol)
	assert.Equal(t, DriftActionHeldFailClosed, failRes.Action)
	assert.True(t, failRes.HoldSnapshotPromotion)
	assert.Contains(t, failRes.YAMLDiff, "column: recovery_email")
	assert.Contains(t, failRes.Warning, "fail_closed")
}

func TestSecurity_H2_TransformStringLengthCaps(t *testing.T) {
	// Huge min_length (64 GiB) must be rejected by config structure validation.
	badYAML := `
version: "1"
salt_env: DBLAB_MASKING_SALT
rules:
  - table: public.users
    column: bio
    transform: check_preserving
    min_length: 68719476736
`
	_, err := ParseConfigYAML([]byte(badYAML))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "min_length")

	// Huge max_length must also be rejected.
	err = ValidateConfigStructure(&models.MaskingConfig{
		Version: "1",
		SaltEnv: "DBLAB_MASKING_SALT",
		Rules: []models.MaskingRule{
			{Table: "public.users", Column: "bio", Transform: models.TransformCheckPreserving, MaxLength: 68719476736},
		},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "max_length")

	// Defense-in-depth: direct TransformValue call with huge MinLength clamps to MaxTransformStringLength (no OOM).
	eng, err := NewEngine(&models.MaskingConfig{
		Version: "1",
		SaltEnv: "DBLAB_MASKING_SALT",
	}, "h2-clamp-salt")
	require.NoError(t, err)

	val, err := eng.TransformValue(models.MaskingRule{
		Table:     "public.users",
		Column:    "bio",
		Transform: models.TransformCheckPreserving,
		MinLength: 68719476736,
	}, "hello")
	require.NoError(t, err)
	s, ok := val.(string)
	require.True(t, ok)
	assert.Len(t, s, MaxTransformStringLength)
}

func TestSecurity_H3_DenseCyclicFKGraphCompletesFast(t *testing.T) {
	const numTables = 14
	tables := make([]models.TableSchema, 0, numTables)

	for i := 0; i < numTables; i++ {
		cols := []models.ColumnSchema{
			{Name: "id", DataType: "bigint", Nullable: false},
			{Name: "created_at", DataType: "timestamptz", Nullable: false},
		}
		var fks []models.ForeignKey
		for j := 0; j < numTables; j++ {
			if i == j {
				continue
			}
			fkCol := fmt.Sprintf("ref_%d_id", j)
			cols = append(cols, models.ColumnSchema{Name: fkCol, DataType: "bigint", Nullable: true})
			fks = append(fks, models.ForeignKey{
				Name:              fmt.Sprintf("fk_t%d_t%d", i, j),
				Columns:           []string{fkCol},
				ReferencedSchema:  "public",
				ReferencedTable:   fmt.Sprintf("t%d", j),
				ReferencedColumns: []string{"id"},
			})
		}

		tables = append(tables, models.TableSchema{
			Schema:      "public",
			Name:        fmt.Sprintf("t%d", i),
			PrimaryKey:  []string{"id"},
			Columns:     cols,
			ForeignKeys: fks,
		})
	}

	schema := &models.DatabaseSchema{Tables: tables}
	subCfg := &models.SubsettingConfig{
		Mode:       models.SubsettingModeTimeWindow,
		Days:       7,
		RootTables: []string{"public.t0"},
		FKClosure:  true,
	}

	start := time.Now()
	plan, err := BuildSubsetPlan(subCfg, schema, nil)
	elapsed := time.Since(start)

	require.NoError(t, err)
	assert.True(t, plan.HasCycle)
	assert.Len(t, plan.ExtractQueries, numTables)
	assert.Less(t, elapsed, 50*time.Millisecond, "dense 14-table cyclic FK graph must complete in <50ms, took %v", elapsed)

	totalSQL := 0
	for _, q := range plan.ExtractQueries {
		totalSQL += len(q.SQL)
	}
	assert.LessOrEqual(t, totalSQL, MaxSubsetSQLBytes)
}

func TestSecurity_M6_TruncatesHugeCheckAndIndexExpressions(t *testing.T) {
	hugeExpr := "bio <> '" + strings.Repeat("A", 50000) + "'"
	hugeIdxExpr := "lower(bio || '" + strings.Repeat("B", 50000) + "')"

	schema := &models.DatabaseSchema{
		Tables: []models.TableSchema{
			{
				Schema: "public",
				Name:   "users",
				Columns: []models.ColumnSchema{
					{Name: "bio", DataType: "text", Nullable: true},
				},
				CheckConstraints: []models.CheckConstraint{
					{Name: "users_bio_huge_chk", Expression: hugeExpr, Columns: []string{"bio"}},
				},
				FunctionalIndexes: []models.FunctionalIndex{
					{Name: "users_bio_huge_idx", Expression: hugeIdxExpr, Columns: []string{"bio"}, Unique: false},
				},
			},
		},
	}

	cfg := &models.MaskingConfig{
		Version: "1",
		SaltEnv: "DBLAB_MASKING_SALT",
		Rules: []models.MaskingRule{
			{Table: "public.users", Column: "bio", Transform: models.TransformRedact},
		},
	}

	report, err := ValidateAndDryRun(cfg, schema, "m6-salt")
	require.NoError(t, err)
	require.Len(t, report.Warnings, 2)

	for _, w := range report.Warnings {
		assert.LessOrEqual(t, len(w.Message), 400, "warning message must be bounded, got len=%d", len(w.Message))
		assert.Contains(t, w.Message, "...")
	}
}

func TestSecurity_M7_FailClosedRejectsUncoveredColumns(t *testing.T) {
	schema := &models.DatabaseSchema{
		Tables: []models.TableSchema{
			{
				Schema:     "public",
				Name:       "users",
				PrimaryKey: []string{"id"},
				Columns: []models.ColumnSchema{
					{Name: "id", DataType: "bigint", Nullable: false},
					{Name: "email", DataType: "varchar(255)", Nullable: false},
					{Name: "ssn", DataType: "varchar(16)", Nullable: true},
				},
			},
			{
				Schema:     "public",
				Name:       "audit_secrets",
				PrimaryKey: []string{"id"},
				Columns: []models.ColumnSchema{
					{Name: "id", DataType: "bigint", Nullable: false},
					{Name: "token", DataType: "text", Nullable: false},
				},
			},
		},
	}

	// Uncovered ssn column must fail validation under fail_closed.
	uncoveredCfg := &models.MaskingConfig{
		Version:         "1",
		SaltEnv:         "DBLAB_MASKING_SALT",
		NewColumnPolicy: models.NewColumnPolicyFailClosed,
		Rules: []models.MaskingRule{
			{Table: "public.users", Column: "id", Transform: models.TransformDeterministicFKHash, FKGroup: "uid"},
			{Table: "public.users", Column: "email", Transform: models.TransformFormatPreservingEmail},
			{Table: "public.audit_secrets", Transform: models.TransformExcludeTable},
		},
	}

	report, err := ValidateAndDryRun(uncoveredCfg, schema, "m7-salt")
	require.NoError(t, err)
	assert.False(t, report.Valid, "uncovered ssn column must fail validation under fail_closed")

	foundSSN := false
	for _, iss := range report.Errors {
		if iss.Code == "UNCOVERED_COLUMN_FAIL_CLOSED" && iss.Table == "public.users" && iss.Column == "ssn" {
			foundSSN = true
		}
	}
	assert.True(t, foundSSN, "expected UNCOVERED_COLUMN_FAIL_CLOSED error for public.users.ssn, got %+v", report.Errors)

	// Once ssn is also covered (and audit_secrets is excluded), fail_closed validation passes.
	coveredCfg := &models.MaskingConfig{
		Version:         "1",
		SaltEnv:         "DBLAB_MASKING_SALT",
		NewColumnPolicy: models.NewColumnPolicyFailClosed,
		Rules: []models.MaskingRule{
			{Table: "public.users", Column: "id", Transform: models.TransformDeterministicFKHash, FKGroup: "uid"},
			{Table: "public.users", Column: "email", Transform: models.TransformFormatPreservingEmail},
			{Table: "public.users", Column: "ssn", Transform: models.TransformFormatPreservingSSN},
			{Table: "public.audit_secrets", Transform: models.TransformExcludeTable},
		},
	}

	reportOK, err := ValidateAndDryRun(coveredCfg, schema, "m7-salt")
	require.NoError(t, err)
	assert.True(t, reportOK.Valid, "expected valid report when all columns are covered or excluded: %+v", reportOK.Errors)
}

func TestSchemaQualifiedCitextIsMaskedAsText(t *testing.T) {
	eng, err := NewEngine(&models.MaskingConfig{Version: "1", SaltEnv: "SALT"}, "citext-salt")
	require.NoError(t, err)

	for _, dataType := range []string{"citext", "public.citext", `"Ext".citext`} {
		t.Run(dataType, func(t *testing.T) {
			got := eng.AutoObfuscateTypedValue("public.users", "alias", dataType, "raw-alias")
			assert.Contains(t, got, "obf_")

			rule := recommendRuleForColumn("public.users", models.ColumnSchema{Name: "alias", DataType: dataType})
			assert.Equal(t, models.TransformSaltedHash, rule.Transform)
		})
	}
}

func TestRulesAndExclusionsReachEveryTableBelow(t *testing.T) {
	rule := func(table, column, transform string) models.MaskingRule {
		return models.MaskingRule{Table: table, Column: column, Transform: transform}
	}
	cfg := &models.MaskingConfig{Version: "1", SaltEnv: "SALT", Rules: []models.MaskingRule{
		rule("public.people", "email", models.TransformRedact),
		rule("public.staff", "email", models.TransformNullify),
		rule("public.staff", "dept", models.TransformDropColumn),
		rule("public.contacts", "phone", models.TransformRedact),
		rule("public.other", "email", models.TransformRedact),
		rule("public.audit", "", models.TransformExcludeTable),
	}}
	eng, err := NewEngine(cfg, "tree-salt")
	require.NoError(t, err)

	table := func(name string, parents ...string) models.TableSchema {
		return models.TableSchema{Schema: "public", Name: name, InheritsFrom: parents}
	}
	part := models.TableSchema{Schema: "public", Name: "events_leaf", IsPartition: true, ParentTable: "public.events",
		InheritsFrom: []string{"public.events_mid"}}
	eng.SetSchema(&models.DatabaseSchema{Tables: []models.TableSchema{
		table("people"), table("contacts"), table("other"), table("logs"), table("staff", "public.people"),
		table("admins", "public.staff", "public.contacts"), table("both", "public.people", "public.other"),
		table("audit", "public.logs"), table("audit_deep", "public.audit"), table("events_mid", "public.events"), part,
	}})

	assert.Equal(t, []string{"public.staff", "public.contacts", "public.people"}, eng.Ancestors("public.admins"))
	assert.Equal(t, "public.admins", eng.ResolveRootTable("public.admins"), "an inheritance child is its own table")
	assert.Equal(t, "public.events", eng.ResolveRootTable("public.events_leaf"))
	assert.Equal(t, []string{"public.events_mid", "public.events"}, eng.Ancestors("public.events_leaf"))

	cases := []struct {
		table, column, want string
		conflicts           []string
	}{
		{table: "public.admins", column: "email", want: models.TransformNullify},
		{table: "public.admins", column: "dept", want: models.TransformDropColumn},
		{table: "public.admins", column: "phone", want: models.TransformRedact},
		{table: "public.staff", column: "email", want: models.TransformNullify},
		{table: "public.people", column: "dept"},
		{table: "public.both", column: "email", want: models.TransformRedact,
			conflicts: []string{"public.people", "public.other"}},
	}

	for _, tc := range cases {
		t.Run(tc.table+"."+tc.column, func(t *testing.T) {
			got, ok := eng.RuleFor(tc.table, tc.column)

			assert.Equal(t, tc.want != "", ok)
			assert.Equal(t, tc.want, got.Transform)
			assert.Equal(t, tc.conflicts, eng.ConflictingRuleTables(tc.table, tc.column))
		})
	}

	assert.Equal(t, map[string]bool{"dept": true}, eng.DroppedColumns("public.admins"))
	assert.True(t, eng.IsTableExcluded("public.audit_deep"))
	assert.True(t, eng.IsExcludedByAncestor("public.audit_deep"))
	assert.False(t, eng.IsExcludedByAncestor("public.audit"))
	assert.False(t, eng.IsTableExcluded("public.logs"))
	assert.Equal(t, map[string]bool{"public.audit": true, "public.audit_deep": true}, eng.ExcludedTables())
	assert.True(t, eng.HasOwnRules("public.audit"))
	assert.False(t, eng.HasOwnRules("public.admins"))
}

func TestNumericPrecisionAndScaleAreBounded(t *testing.T) {
	eng, err := NewEngine(&models.MaskingConfig{Version: "1", SaltEnv: "SALT"}, "numeric-salt")
	require.NoError(t, err)

	cases := []struct {
		dataType string
		rejected bool
	}{
		{dataType: "numeric(10,2)"},
		{dataType: "numeric(1000,1000)"},
		{dataType: "numeric(5,-2)"},
		{dataType: "numeric(1001)", rejected: true},
		{dataType: "numeric(2000000,2000000)", rejected: true},
		{dataType: "DECIMAL( 10 , 1001 )", rejected: true},
		{dataType: "numeric(1,99999999999999999999)", rejected: true},
	}

	for _, tc := range cases {
		t.Run(tc.dataType, func(t *testing.T) {
			got := eng.AutoObfuscateTypedValue("public.t", "c", tc.dataType, "1")
			assert.LessOrEqual(t, len(fmt.Sprint(got)), 2*MaxNumericTypeDigits)

			cfg := &models.MaskingConfig{Version: "1", SaltEnv: "SALT", Rules: []models.MaskingRule{{Table: "public.t",
				Column: "c", Transform: models.TransformAutoObfuscate, Params: map[string]string{"data_type": tc.dataType}}}}

			assert.Equal(t, tc.rejected, ValidateDataType(tc.dataType) != nil)
			assert.Equal(t, tc.rejected, ValidateConfigStructure(cfg) != nil)
		})
	}
}

func TestAutoObfuscatedValuesFitTheColumnType(t *testing.T) {
	cfg := &models.MaskingConfig{Version: "1", SaltEnv: "SALT"}
	eng, err := NewEngine(cfg, "type-salt")
	require.NoError(t, err)

	labels := []string{"low", "High"}
	columns := []models.ColumnSchema{
		{Name: "mood", DataType: "public.mood", TypeKind: "e", EnumLabels: labels},
		{Name: "level", DataType: "public.level", BaseType: "public.mood", TypeKind: "e", EnumLabels: labels},
		{Name: "code", DataType: "public.code", BaseType: "character varying(4)", TypeKind: "b"},
		{Name: "span", DataType: "public.span", TypeKind: "r"},
		{Name: "spans", DataType: "int4multirange", TypeKind: "m"},
		{Name: "numbers", DataType: "numeric[]"}, {Name: "stamps", DataType: "timestamp with time zone[]"},
		{Name: "period", DataType: "interval"}, {Name: "bits", DataType: "bit(3)"}, {Name: "flags", DataType: `"bit"`},
		{Name: "amount", DataType: "money"}, {Name: "doc", DataType: "xml"}, {Name: "place", DataType: "point"},
		{Name: "letter", DataType: `"char"`}, {Name: "unknown", DataType: "public.vector"},
	}
	eng.SetSchema(&models.DatabaseSchema{Tables: []models.TableSchema{{Schema: "public", Name: "t", Columns: columns}}})

	cases := []struct{ column, pattern string }{
		{"mood", `^(low|High)$`}, {"level", `^(low|High)$`}, {"code", `^[0-9a-f_o]{1,4}$`}, {"span", `^empty$`},
		{"spans", `^\{\}$`}, {"numbers", `^\{\}$`}, {"stamps", `^\{\}$`}, {"period", `^\d+ seconds$`}, {"bits", `^[01]{3}$`},
		{"flags", `^[01]$`}, {"amount", `^\d+$`}, {"doc", `^<obfuscated>[0-9a-f]+</obfuscated>$`},
		{"place", `^\(\d+,\d+\)$`}, {"letter", `^[0-9a-f]$`}, {"unknown", `^<nil>$`},
	}

	for _, tc := range cases {
		t.Run(tc.column, func(t *testing.T) {
			rule := models.MaskingRule{Table: "public.t", Column: tc.column, Transform: models.TransformAutoObfuscate}

			got, err := eng.TransformValue(rule, "raw")

			require.NoError(t, err)
			assert.Regexp(t, tc.pattern, fmt.Sprint(got))

			again, err := eng.TransformValue(rule, "raw")
			require.NoError(t, err)
			assert.Equal(t, got, again)
		})
	}
}

func TestUniqueGeneratorFollowsTheColumnType(t *testing.T) {
	eng, err := NewEngine(&models.MaskingConfig{Version: "1", SaltEnv: "SALT"}, "unique-salt")
	require.NoError(t, err)

	eng.SetSchema(&models.DatabaseSchema{Tables: []models.TableSchema{{Schema: "public", Name: "t", Columns: []models.ColumnSchema{
		{Name: "big", DataType: "bigint"}, {Name: "small", DataType: "smallint"}, {Name: "num", DataType: "numeric(6,0)"},
		{Name: "id", DataType: "uuid"}, {Name: "short", DataType: "character varying(10)"}, {Name: "free", DataType: "text"},
	}}}})

	cases := []struct{ column, pattern string }{
		{"big", `^\d{1,19}$`}, {"small", `^\d{1,5}$`}, {"num", `^\d{1,6}$`},
		{"id", `^[0-9a-f]{8}-[0-9a-f]{4}-5[0-9a-f]{3}-[0-9a-f]{4}-[0-9a-f]{12}$`},
		{"short", `^uniq_[0-9a-f]{5}$`}, {"free", `^uniq_[0-9a-f]{24}$`},
	}

	for _, tc := range cases {
		t.Run(tc.column, func(t *testing.T) {
			// values arrive as text from both the copy and the stream.
			got, err := eng.TransformValue(models.MaskingRule{Table: "public.t", Column: tc.column,
				Transform: models.TransformUniqueGenerator}, "42")

			require.NoError(t, err)
			assert.Regexp(t, tc.pattern, fmt.Sprint(got))
		})
	}
}

func TestHashScopesKeepAMaskAcrossARename(t *testing.T) {
	eng, err := NewEngine(&models.MaskingConfig{Version: "1", SaltEnv: "SALT"}, "scope-salt")
	require.NoError(t, err)

	transforms := []string{models.TransformSaltedHash, models.TransformFormatPreservingEmail, models.TransformFormatPreservingPhone,
		models.TransformFormatPreservingSSN, models.TransformFormatPreservingName, models.TransformUniqueGenerator,
		models.TransformCheckPreserving, models.TransformAutoObfuscate}

	for _, transform := range transforms {
		t.Run(transform, func(t *testing.T) {
			eng.SetHashScopes(nil)
			former, err := eng.TransformValue(models.MaskingRule{Table: "public.users", Column: "email", Transform: transform}, "v")
			require.NoError(t, err)

			eng.SetHashScopes(map[string]map[string]ColumnScope{
				"public.accounts": {"contact": {Table: "public.users", Column: "email"}}})
			renamed, err := eng.TransformValue(models.MaskingRule{Table: "public.accounts", Column: "contact", Transform: transform}, "v")

			require.NoError(t, err)
			assert.Equal(t, former, renamed)
		})
	}
}

func TestDeterministicFKHashPermutesIntegerKeys(t *testing.T) {
	fkRule := func(table string, params map[string]string) models.MaskingRule {
		return models.MaskingRule{Table: table, Column: "account_id", Transform: models.TransformDeterministicFKHash, FKGroup: "acct", Params: params}
	}

	cfg := &models.MaskingConfig{Version: "1", SaltEnv: "SALT", Rules: []models.MaskingRule{
		fkRule("public.accounts", nil), fkRule("public.orders", nil), fkRule("public.flags", nil),
		fkRule("public.legacy", map[string]string{"output_type": "smallint"}), fkRule("public.untyped", nil),
	}}

	column := func(table, dataType string) models.TableSchema {
		return models.TableSchema{Schema: "public", Name: table, Columns: []models.ColumnSchema{{Name: "account_id", DataType: dataType}}}
	}

	eng, err := NewEngine(cfg, "fk-permutation-salt")
	require.NoError(t, err)
	eng.SetSchema(&models.DatabaseSchema{Tables: []models.TableSchema{
		column("accounts", "bigint"), column("orders", "integer"), column("flags", "smallint"), column("legacy", "bigint"),
	}})

	mask := func(t *testing.T, table string, val any) any {
		t.Helper()

		rule, ok := eng.RuleFor(table, "account_id")
		require.True(t, ok)

		got, err := eng.TransformValue(rule, val)
		require.NoError(t, err)

		return got
	}

	t.Run("ids of an integer column stay distinct", func(t *testing.T) {
		seen := make(map[int64]bool, 100000)

		for id := int64(1); id <= 100000; id++ {
			got, ok := mask(t, "public.orders", strconv.FormatInt(id, 10)).(int64)
			require.True(t, ok)
			require.Positive(t, got)
			require.LessOrEqual(t, got, int64(math.MaxInt32))
			require.False(t, seen[got], "id %d collides", id)

			seen[got] = true
		}
	})

	t.Run("smallint, integer and bigint columns of a group agree", func(t *testing.T) {
		for v := int64(math.MinInt16); v <= math.MaxInt16; v++ {
			parent := mask(t, "public.accounts", strconv.FormatInt(v, 10))

			require.Equal(t, parent, mask(t, "public.orders", strconv.FormatInt(v, 10)), "integer child of %d", v)
			require.Equal(t, parent, mask(t, "public.flags", int16(v)), "smallint child of %d", v)
		}

		for _, v := range []int64{math.MinInt32, -32769, 32768, 100000, math.MaxInt32} {
			assert.Equal(t, mask(t, "public.accounts", v), mask(t, "public.orders", strconv.FormatInt(v, 10)), "integer child of %d", v)
		}
	})

	t.Run("a value its type cannot hold is an error", func(t *testing.T) {
		cases := []struct {
			table string
			val   any
		}{
			{"public.legacy", "40000"}, {"public.legacy", int64(-32769)}, {"public.orders", "3000000000"},
			{"public.accounts", "18446744073709551615"}, {"public.accounts", "-9223372036854775809"},
		}

		for _, tc := range cases {
			rule, ok := eng.RuleFor(tc.table, "account_id")
			require.True(t, ok)

			_, err := eng.TransformValue(rule, tc.val)
			require.ErrorIs(t, err, ErrValueOutOfRange, "%s %v", tc.table, tc.val)

			_, _, err = eng.TransformRow(tc.table, map[string]any{"account_id": tc.val})
			require.ErrorIs(t, err, ErrValueOutOfRange, "%s %v", tc.table, tc.val)
		}

		assert.Equal(t, mask(t, "public.accounts", "12345"), mask(t, "public.legacy", "12345"))
	})

	t.Run("an integer beyond int64 of no type is hashed", func(t *testing.T) {
		got, ok := mask(t, "public.untyped", uint64(math.MaxUint64)).(int64)
		require.True(t, ok)
		assert.Positive(t, got)
		assert.Equal(t, got, mask(t, "public.untyped", "18446744073709551615"))
	})
}

func TestUniqueGeneratorPermutesIntegers(t *testing.T) {
	eng, err := NewEngine(&models.MaskingConfig{Version: "1", SaltEnv: "SALT"}, "unique-permutation-salt")
	require.NoError(t, err)

	eng.SetSchema(&models.DatabaseSchema{Tables: []models.TableSchema{{Schema: "public", Name: "t", Columns: []models.ColumnSchema{
		{Name: "small", DataType: "smallint"}, {Name: "other", DataType: "smallint"},
	}}}})

	unique := func(t *testing.T, table, column string, val any) any {
		t.Helper()

		got, err := eng.TransformValue(models.MaskingRule{Table: table, Column: column, Transform: models.TransformUniqueGenerator}, val)
		require.NoError(t, err)

		return got
	}

	t.Run("every smallint stays distinct, in range and keeps its sign", func(t *testing.T) {
		seen := make(map[int64]bool, math.MaxUint16+1)

		for v := int64(math.MinInt16); v <= math.MaxInt16; v++ {
			got, ok := unique(t, "public.t", "small", strconv.FormatInt(v, 10)).(int64)
			require.True(t, ok)
			require.Equal(t, v < 0, got < 0, "%d -> %d", v, got)
			require.GreaterOrEqual(t, got, int64(math.MinInt16))
			require.LessOrEqual(t, got, int64(math.MaxInt16))
			require.False(t, seen[got], "%d collides", v)

			seen[got] = true
		}
	})

	t.Run("each column has its own permutation", func(t *testing.T) {
		same := 0

		for v := 1; v <= 1000; v++ {
			if unique(t, "public.t", "small", v) == unique(t, "public.t", "other", v) {
				same++
			}
		}

		assert.Less(t, same, 10)
	})

	t.Run("an integer without a column type is permuted as a bigint", func(t *testing.T) {
		rule := models.MaskingRule{Table: "public.free", Column: "n", Transform: models.TransformUniqueGenerator,
			Params: map[string]string{"format": "int64"}}

		first, err := eng.TransformValue(rule, "7")
		require.NoError(t, err)
		second, err := eng.TransformValue(rule, int64(7))
		require.NoError(t, err)

		assert.Equal(t, first, second)
		assert.NotEqual(t, int64(7), first)
	})

	t.Run("a renamed column keeps its values", func(t *testing.T) {
		former := unique(t, "public.t", "small", "42")

		eng.SetHashScopes(map[string]map[string]ColumnScope{"public.t": {"other": {Table: "public.t", Column: "small"}}})
		t.Cleanup(func() { eng.SetHashScopes(nil) })

		assert.Equal(t, former, unique(t, "public.t", "other", "42"))
	})
}

func TestAutoObfuscatePermutesIntegers(t *testing.T) {
	const salt = "auto-obfuscate-salt"

	cfg := &models.MaskingConfig{Version: "1", SaltEnv: "SALT"}
	eng, err := NewEngine(cfg, salt)
	require.NoError(t, err)

	inferred := func(t *testing.T, table, column, dataType string) models.MaskingRule {
		t.Helper()

		drift := HandleNewColumn(cfg, table, models.ColumnSchema{Name: column, DataType: dataType})
		require.NotNil(t, drift.AppliedRule)
		require.Equal(t, models.TransformAutoObfuscate, drift.AppliedRule.Transform)

		return *drift.AppliedRule
	}

	obfuscate := func(t *testing.T, eng *Engine, rule models.MaskingRule, val any) any {
		t.Helper()

		got, err := eng.TransformValue(rule, val)
		require.NoError(t, err)

		return got
	}

	t.Run("every smallint stays distinct, in range and keeps its sign", func(t *testing.T) {
		rule := inferred(t, "public.t", "small", "smallint")
		seen := make(map[int64]bool, math.MaxUint16+1)

		for v := int64(math.MinInt16); v <= math.MaxInt16; v++ {
			got, ok := obfuscate(t, eng, rule, strconv.FormatInt(v, 10)).(int64)
			require.True(t, ok)
			require.Equal(t, cmp.Compare(v, 0), cmp.Compare(got, 0), "%d -> %d", v, got)
			require.GreaterOrEqual(t, got, int64(math.MinInt16))
			require.LessOrEqual(t, got, int64(math.MaxInt16))
			require.False(t, seen[got], "%d collides", v)

			seen[got] = true
		}

		assert.Len(t, seen, math.MaxUint16+1)
	})

	t.Run("ids of an integer column stay distinct", func(t *testing.T) {
		rule := inferred(t, "public.t", "id", "integer")
		seen := make(map[int64]bool, 100000)

		for id := int64(1); id <= 100000; id++ {
			got, ok := obfuscate(t, eng, rule, strconv.FormatInt(id, 10)).(int64)
			require.True(t, ok)
			require.Positive(t, got)
			require.LessOrEqual(t, got, int64(math.MaxInt32))
			require.False(t, seen[got], "id %d collides", id)

			seen[got] = true
		}
	})

	t.Run("another engine with the same salt masks alike", func(t *testing.T) {
		other, err := NewEngine(cfg, salt)
		require.NoError(t, err)

		for _, dataType := range []string{"smallint", "integer", "bigint"} {
			rule := inferred(t, "public.t", "n", dataType)

			for _, v := range []any{"0", "1", "-1", "32767", "-32768", int64(12345), int16(-77)} {
				assert.Equal(t, obfuscate(t, eng, rule, v), obfuscate(t, other, rule, v), "%s %v", dataType, v)
			}
		}
	})

	t.Run("a renamed column keeps its values", func(t *testing.T) {
		former, renamed := inferred(t, "public.t", "code", "integer"), inferred(t, "public.accounts", "ref", "integer")

		before := make([]any, 0, 100)
		for v := 1; v <= 100; v++ {
			before = append(before, obfuscate(t, eng, former, strconv.Itoa(v)))
		}

		eng.SetHashScopes(map[string]map[string]ColumnScope{"public.accounts": {"ref": {Table: "public.t", Column: "code"}}})
		t.Cleanup(func() { eng.SetHashScopes(nil) })

		for v := 1; v <= 100; v++ {
			assert.Equal(t, before[v-1], obfuscate(t, eng, renamed, strconv.Itoa(v)), "%d", v)
		}
	})

	t.Run("an integer of no column type is permuted as its Go type", func(t *testing.T) {
		bigint, smallint := inferred(t, "public.t", "n", "bigint"), inferred(t, "public.t", "n", "smallint")

		for v := int64(-1000); v <= 1000; v++ {
			require.Equal(t, obfuscate(t, eng, bigint, strconv.FormatInt(v, 10)), eng.AutoObfuscateValue("public.t", "n", v), "%d", v)
			require.Equal(t, obfuscate(t, eng, smallint, strconv.FormatInt(v, 10)), eng.AutoObfuscateValue("public.t", "n", int16(v)), "%d", v)
		}
	})

	t.Run("unique_generator of the column has another permutation", func(t *testing.T) {
		rule := inferred(t, "public.t", "n", "integer")
		unique := models.MaskingRule{Table: "public.t", Column: "n", Transform: models.TransformUniqueGenerator}
		same := 0

		for v := 1; v <= 1000; v++ {
			if obfuscate(t, eng, rule, v) == obfuscate(t, eng, unique, v) {
				same++
			}
		}

		assert.Less(t, same, 10)
	})

	t.Run("a value the column type cannot hold is hashed into its range", func(t *testing.T) {
		got, ok := obfuscate(t, eng, inferred(t, "public.t", "small", "smallint"), "40000").(int64)
		require.True(t, ok)
		assert.Positive(t, got)
		assert.LessOrEqual(t, got, int64(math.MaxInt16))
	})

	t.Run("values of other types are masked as before", func(t *testing.T) {
		cases := []struct {
			dataType, val string
			want          any
		}{
			{"numeric(9,0)", "42", "82917674"}, {"numeric(10,2)", "12.5", "77404219.18"}, {"numeric", "7", 55.41},
			{"double precision", "1.5", 69.52}, {"boolean", "t", false},
			{"uuid", "11111111-1111-1111-1111-111111111111", "606a6bad-75dd-5bcc-bdf0-7c9cb498f6c0"},
			{"date", "2026-01-01", "2006-08-04"}, {"timestamp with time zone", "2026-01-01 10:00:00+00", "2004-08-03T20:23:12Z"},
			{"time without time zone", "10:00:00", "07:27:43"}, {"inet", "10.0.0.1", "198.51.100.167"},
			{"jsonb", `{"a":1}`, `{"obfuscated":"62f442849e1604d4ab615554"}`},
			{"bytea", `\x01`, []byte{0x30, 0x5c, 0xac, 0x78, 0x96, 0x65, 0x79, 0x0c}},
			{"interval", "1 day", "19873274 seconds"}, {"money", "$1.00", "36833"}, {"oid", "16384", "19967495"},
		}

		for _, tc := range cases {
			assert.Equal(t, tc.want, obfuscate(t, eng, inferred(t, "public.t", "c", tc.dataType), tc.val), tc.dataType)
		}

		assert.Equal(t, "obf_a797d7c544f8292aa95849be", eng.AutoObfuscateValue("public.t", "c", "42"))
	})
}
