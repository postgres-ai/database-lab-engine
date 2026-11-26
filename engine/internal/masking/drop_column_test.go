/*
2026 © Postgres.ai
*/

package masking

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

func TestDropColumn_ParseTransformAndValidate(t *testing.T) {
	schema := &models.DatabaseSchema{
		Tables: []models.TableSchema{
			{
				Schema:     "public",
				Name:       "users",
				PrimaryKey: []string{"id"},
				Columns: []models.ColumnSchema{
					{Name: "id", DataType: "bigint", Nullable: false},
					{Name: "email", DataType: "text", Nullable: false},
					{Name: "raw_ssn", DataType: "varchar(11)", Nullable: false},
					{Name: "internal_notes", DataType: "text", Nullable: true},
				},
			},
			{
				Schema:     "public",
				Name:       "orders",
				PrimaryKey: []string{"tenant_id", "order_id"},
				Columns: []models.ColumnSchema{
					{Name: "tenant_id", DataType: "bigint", Nullable: false},
					{Name: "order_id", DataType: "bigint", Nullable: false},
					{Name: "user_id", DataType: "bigint", Nullable: false},
					{Name: "payment_token", DataType: "text", Nullable: false},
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
		},
	}

	t.Run("parses YAML, drops columns in TransformRow, and passes fail_closed + dry-run", func(t *testing.T) {
		yamlData := `
version: "1"
salt_env: DBLAB_MASKING_SALT
new_column_policy: fail_closed
rules:
  - table: public.users
    column: id
    transform: deterministic_fk_hash
    fk_group: uid
  - table: public.users
    column: email
    transform: format_preserving_email
  - table: public.users
    column: raw_ssn
    transform: drop_column
  - table: public.users
    column: internal_notes
    transform: drop_column
  - table: public.orders
    column: tenant_id
    transform: salted_hash
  - table: public.orders
    column: order_id
    transform: salted_hash
  - table: public.orders
    column: user_id
    transform: deterministic_fk_hash
    fk_group: uid
  - table: public.orders
    column: payment_token
    transform: drop_column
`
		cfg, err := ParseConfigYAML([]byte(yamlData))
		require.NoError(t, err)

		report, err := ValidateAndDryRun(cfg, schema, "unit-test-salt")
		require.NoError(t, err)
		assert.True(t, report.Valid, "expected valid report, got errors: %+v", report.Errors)
		assert.Empty(t, report.Errors)

		// Dry-run masked previews must omit dropped columns completely.
		var usersPreview, ordersPreview *DryRunTablePreview
		for i := range report.Previews {
			switch report.Previews[i].Table {
			case "public.users":
				usersPreview = &report.Previews[i]
			case "public.orders":
				ordersPreview = &report.Previews[i]
			}
		}

		require.NotNil(t, usersPreview)
		assert.NotContains(t, usersPreview.MaskedOutput, "raw_ssn")
		assert.NotContains(t, usersPreview.MaskedOutput, "internal_notes")
		assert.Contains(t, usersPreview.MaskedOutput, "id")
		assert.Contains(t, usersPreview.MaskedOutput, "email")

		require.NotNil(t, ordersPreview)
		assert.NotContains(t, ordersPreview.MaskedOutput, "payment_token")
		assert.Contains(t, ordersPreview.MaskedOutput, "user_id")

		// Direct Engine checks: input map is never mutated and dropped columns never appear.
		eng, err := NewEngine(cfg, "unit-test-salt")
		require.NoError(t, err)
		eng.SetSchema(schema)

		assert.True(t, eng.IsColumnDropped("public.users", "raw_ssn"))
		assert.True(t, eng.IsColumnDropped("users", "INTERNAL_NOTES"))
		assert.False(t, eng.IsColumnDropped("public.users", "email"))

		dropped := eng.DroppedColumns("public.users")
		assert.Equal(t, map[string]bool{"raw_ssn": true, "internal_notes": true}, dropped)

		activeCols := eng.FilterActiveColumns("public.users", schema.Tables[0].Columns)
		require.Len(t, activeCols, 2)
		assert.Equal(t, "id", activeCols[0].Name)
		assert.Equal(t, "email", activeCols[1].Name)

		input := map[string]any{
			"id":             int64(42),
			"email":          "alice@prod.example.com",
			"raw_ssn":        "123-45-6789",
			"internal_notes": "top-secret-note",
		}
		out, excluded, err := eng.TransformRow("public.users", input)
		require.NoError(t, err)
		assert.False(t, excluded)
		assert.NotContains(t, out, "raw_ssn")
		assert.NotContains(t, out, "internal_notes")
		assert.Contains(t, input, "raw_ssn", "TransformRow must not mutate input row")

		// HandleNewColumn treats drop_column as already configured under fail_closed.
		drift := HandleNewColumn(cfg, "public.users", models.ColumnSchema{Name: "raw_ssn", DataType: "varchar(11)"})
		assert.Equal(t, DriftActionAlreadyConfigured, drift.Action)
		assert.False(t, drift.HoldSnapshotPromotion)

		// DiscoverPII does not duplicate a rule for a column already covered by drop_column.
		disc, err := DiscoverPII(schema, cfg)
		require.NoError(t, err)

		ssnRules := 0
		for _, r := range disc.DraftConfig.Rules {
			if models.NormalizeTableName("", r.Table) == "public.users" && r.Column == "raw_ssn" {
				ssnRules++
				assert.Equal(t, models.TransformDropColumn, r.Transform)
			}
		}

		assert.Equal(t, 1, ssnRules)
	})

	t.Run("rejects drop_column without column name", func(t *testing.T) {
		cfg := &models.MaskingConfig{
			Version: "1",
			SaltEnv: "DBLAB_MASKING_SALT",
			Rules: []models.MaskingRule{
				{Table: "public.users", Transform: models.TransformDropColumn},
			},
		}
		err := ValidateConfigStructure(cfg)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "column is required")
	})

	t.Run("rejects drop_column on single PK, composite PK, child FK, and referenced parent FK", func(t *testing.T) {
		cfg := &models.MaskingConfig{
			Version: "1",
			SaltEnv: "DBLAB_MASKING_SALT",
			Rules: []models.MaskingRule{
				{Table: "public.users", Column: "id", Transform: models.TransformDropColumn},
				{Table: "public.orders", Column: "tenant_id", Transform: models.TransformDropColumn},
				{Table: "public.orders", Column: "user_id", Transform: models.TransformDropColumn},
			},
		}

		issues := ValidateConfigAgainstSchema(cfg, schema)

		codesByCol := make(map[string][]string)
		for _, iss := range issues {
			assert.Equal(t, SeverityError, iss.Severity)
			key := iss.Table + "." + iss.Column
			codesByCol[key] = append(codesByCol[key], iss.Code)
		}

		assert.Contains(t, codesByCol["public.users.id"], "DROP_PK_COLUMN")
		assert.Contains(t, codesByCol["public.users.id"], "DROP_FK_COLUMN")
		assert.Contains(t, codesByCol["public.orders.tenant_id"], "DROP_PK_COLUMN")
		assert.Contains(t, codesByCol["public.orders.user_id"], "DROP_FK_COLUMN")
	})

	t.Run("rejects drop_column referenced by CHECK, multi-column UNIQUE, and expression index as errors", func(t *testing.T) {
		depSchema := &models.DatabaseSchema{
			Tables: []models.TableSchema{
				{
					Schema:     "public",
					Name:       "customers",
					PrimaryKey: []string{"id"},
					Columns: []models.ColumnSchema{
						{Name: "id", DataType: "bigint", Nullable: false},
						{Name: "tenant_id", DataType: "bigint", Nullable: false},
						{Name: "external_code", DataType: "text", Nullable: false},
						{Name: "status", DataType: "text", Nullable: false},
						{Name: "email", DataType: "text", Nullable: false},
					},
					UniqueConstraints: []models.UniqueConstraint{
						{Name: "customers_tenant_external_code_key", Columns: []string{"tenant_id", "external_code"}},
					},
					CheckConstraints: []models.CheckConstraint{
						{Name: "customers_status_chk", Columns: []string{"status"}, Expression: "status IN ('active', 'inactive')"},
					},
					FunctionalIndexes: []models.FunctionalIndex{
						{Name: "idx_customers_lower_email", Columns: []string{"email"}, Expression: "lower(email)", Unique: false},
					},
				},
			},
		}

		cfg := &models.MaskingConfig{
			Version: "1",
			SaltEnv: "DBLAB_MASKING_SALT",
			Rules: []models.MaskingRule{
				{Table: "public.customers", Column: "external_code", Transform: models.TransformDropColumn},
				{Table: "public.customers", Column: "status", Transform: models.TransformDropColumn},
				{Table: "public.customers", Column: "email", Transform: models.TransformDropColumn},
			},
		}

		issues := ValidateConfigAgainstSchema(cfg, depSchema)
		require.Len(t, issues, 3)

		codeByCol := make(map[string]string, len(issues))
		for _, iss := range issues {
			assert.Equal(t, SeverityError, iss.Severity, "expected SeverityError for %s.%s (%s)", iss.Table, iss.Column, iss.Code)
			codeByCol[iss.Column] = iss.Code
		}

		assert.Equal(t, "DROP_UNIQUE_COLUMN", codeByCol["external_code"])
		assert.Equal(t, "DROP_CHECK_COLUMN", codeByCol["status"])
		assert.Equal(t, "DROP_INDEX_COLUMN", codeByCol["email"])
	})
}
