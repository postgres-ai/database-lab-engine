/*
2026 © Postgres.ai
*/

package masking

import (
	"strings"
	"testing"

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
					{Name: "email", DataType: "varchar(255)", Nullable: false, MaxLength: 255, SampleValues: []string{"alice@realcorp.com", "bob@realcorp.com"}},
					{Name: "phone", DataType: "varchar(32)", Nullable: true, MaxLength: 32, SampleValues: []string{"+1-415-555-2671"}},
					{Name: "ssn", DataType: "varchar(16)", Nullable: true, MaxLength: 16, SampleValues: []string{"123-45-6789"}},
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

func TestSubsetPlan_FKClosureTimeWindowAndTenantSample(t *testing.T) {
	schema := sampleEcommerceSchema()
	excluded := map[string]bool{"public.audit_secrets": true}

	t.Run("time_window closes both parents and children", func(t *testing.T) {
		subCfg := &models.SubsettingConfig{
			Mode:       models.SubsettingModeTimeWindow,
			Days:       30,
			RootTables: []string{"orders"},
			FKClosure:  true,
		}

		plan, err := BuildSubsetPlan(subCfg, schema, excluded)
		require.NoError(t, err)
		assert.False(t, plan.HasCycle)

		// Root: orders
		// Parent ancestor of orders: users
		// Child of orders: order_items
		// Parent ancestor of order_items: products
		assert.ElementsMatch(t,
			[]string{"public.users", "public.orders", "public.order_items", "public.products"},
			plan.IncludedTables,
		)
		assert.Contains(t, plan.ExcludedTables, "public.audit_secrets")

		// LoadOrder must place parents before children!
		pos := make(map[string]int)
		for i, tbl := range plan.LoadOrder {
			pos[tbl] = i
		}
		assert.Less(t, pos["public.users"], pos["public.orders"])
		assert.Less(t, pos["public.orders"], pos["public.order_items"])
		assert.Less(t, pos["public.products"], pos["public.order_items"])

		// Verify generated SQL queries are valid lowercase SQL with time window + FK exists predicates.
		sqlByTable := make(map[string]TableExtractQuery)
		for _, q := range plan.ExtractQueries {
			sqlByTable[q.Table] = q
		}
		assert.Contains(t, sqlByTable["public.orders"].SQL, `interval '30 days'`)
		assert.Contains(t, sqlByTable["public.order_items"].SQL, `exists (select 1 from "_dblab_subset"."public__orders"`)
		assert.Contains(t, sqlByTable["public.users"].SQL, `exists (select 1 from "_dblab_subset"."public__orders"`)
		assert.Contains(t, sqlByTable["public.products"].SQL, `exists (select 1 from "_dblab_subset"."public__order_items"`)
	})

	t.Run("tenant_sample generates deterministic hash bucket query", func(t *testing.T) {
		subCfg := &models.SubsettingConfig{
			Mode:          models.SubsettingModeTenantSample,
			SamplePercent: 10,
			RootTables:    []string{"users"},
			FKClosure:     true,
		}

		plan, err := BuildSubsetPlan(subCfg, schema, excluded)
		require.NoError(t, err)
		assert.Contains(t, plan.ExtractQueries[0].SQL, `abs(hashtext("tenant_id"::text)) % 10000 < 1000`)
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
				// NOT NULL violation
				{Table: "public.users", Column: "full_name", Transform: models.TransformNullify},
				// UNIQUE + CHECK + functional index violation
				{Table: "public.users", Column: "email", Transform: models.TransformRedact},
				// CHECK IN violation
				{Table: "public.users", Column: "status", Transform: models.TransformSaltedHash},
				// Asymmetric FK masking (orders.user_id masked without users.id)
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
