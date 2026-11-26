/*
2026 © Postgres.ai
*/

package masking

import (
	"fmt"
	"strings"
	"time"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const (
	dryRunFallbackSalt  = "dblab-offline-dryrun-synthetic-salt-v5"
	syntheticIntSample  = int64(1001)
	syntheticFloatValue = 42.50
)

// DryRunTablePreview holds a purely synthetic before/after preview for a single table.
// Real production row values are never read or exposed in previews.
type DryRunTablePreview struct {
	Table          string         `json:"table"`
	Excluded       bool           `json:"excluded"`
	SyntheticInput map[string]any `json:"synthetic_input,omitempty"`
	MaskedOutput   map[string]any `json:"masked_output,omitempty"`
}

// DryRunReport summarizes offline masking config validation, synthetic previews, and
// immutable snapshot provenance (C5).
type DryRunReport struct {
	Valid      bool                     `json:"valid"`
	Errors     []ValidationIssue        `json:"errors,omitempty"`
	Warnings   []ValidationIssue        `json:"warnings,omitempty"`
	Previews   []DryRunTablePreview     `json:"previews,omitempty"`
	Provenance models.MaskingProvenance `json:"provenance"`
}

// ValidateAndDryRun validates cfg against schema, computes immutable masking_policy_sha
// provenance, and runs the masking engine over purely synthetic rows so no real production
// data is ever exposed during dry-run.
func ValidateAndDryRun(
	cfg *models.MaskingConfig,
	schema *models.DatabaseSchema,
	salt string,
) (*DryRunReport, error) {
	if cfg == nil {
		return nil, fmt.Errorf("masking config is nil")
	}

	ApplyConfigDefaults(cfg)

	policySHA, err := ComputePolicySHA(cfg)
	if err != nil {
		return nil, err
	}

	report := &DryRunReport{
		Provenance: models.MaskingProvenance{
			MaskingPolicySHA: policySHA,
			GitSHA:           strings.TrimSpace(cfg.GitSHA),
			ConfigVersion:    strings.TrimSpace(cfg.Version),
			NewColumnPolicy:  cfg.EffectiveNewColumnPolicy(),
			ValidatedAt:      time.Now().UTC().Truncate(time.Second),
		},
	}

	issues := ValidateConfigAgainstSchema(cfg, schema)
	for _, iss := range issues {
		if iss.Severity == SeverityError {
			report.Errors = append(report.Errors, iss)
			continue
		}

		report.Warnings = append(report.Warnings, iss)
	}

	if cfg.EffectiveNewColumnPolicy() == models.NewColumnPolicyFailClosed && schema != nil {
		validateFailClosedCoverage(cfg, schema, report)
	}

	if shouldValidateSubsetting(cfg, schema) {
		validateSubsettingForReport(cfg, schema, report)
	}

	if err := ValidateConfigStructure(cfg); err == nil && schema != nil {
		runSyntheticPreview(cfg, schema, salt, report)
	}

	report.Valid = len(report.Errors) == 0

	return report, nil
}

func validateFailClosedCoverage(
	cfg *models.MaskingConfig,
	schema *models.DatabaseSchema,
	report *DryRunReport,
) {
	excludedTables := make(map[string]bool)
	coveredCols := make(map[string]map[string]bool)

	for _, r := range cfg.Rules {
		qn := models.NormalizeTableName("", r.Table)

		if r.Transform == models.TransformExcludeTable {
			excludedTables[qn] = true
			continue
		}

		if coveredCols[qn] == nil {
			coveredCols[qn] = make(map[string]bool)
		}

		coveredCols[qn][strings.ToLower(strings.TrimSpace(r.Column))] = true
	}

	for _, tbl := range schema.Tables {
		qn := tbl.QualifiedName()
		if excludedTables[qn] {
			continue
		}

		for _, col := range tbl.Columns {
			colLower := strings.ToLower(strings.TrimSpace(col.Name))
			if coveredCols[qn][colLower] {
				continue
			}

			report.Errors = append(report.Errors, ValidationIssue{
				Severity: SeverityError,
				Code:     "UNCOVERED_COLUMN_FAIL_CLOSED",
				Table:    qn,
				Column:   col.Name,
				Message: fmt.Sprintf(
					"column %s.%s is not covered by any masking rule or table exclusion under fail_closed policy",
					qn, col.Name,
				),
			})
		}
	}
}

func shouldValidateSubsetting(cfg *models.MaskingConfig, schema *models.DatabaseSchema) bool {
	if cfg.Subsetting == nil || schema == nil || len(schema.Tables) == 0 {
		return false
	}

	mode := strings.TrimSpace(cfg.Subsetting.Mode)

	return mode != "" && mode != models.SubsettingModeNone
}

func validateSubsettingForReport(
	cfg *models.MaskingConfig,
	schema *models.DatabaseSchema,
	report *DryRunReport,
) {
	excluded := make(map[string]bool)

	for _, r := range cfg.Rules {
		if r.Transform == models.TransformExcludeTable {
			excluded[models.NormalizeTableName("", r.Table)] = true
		}
	}

	if _, subErr := BuildSubsetPlan(cfg.Subsetting, schema, excluded); subErr != nil {
		report.Errors = append(report.Errors, ValidationIssue{
			Severity: SeverityError,
			Code:     "SUBSET_PLAN_INVALID",
			Message:  subErr.Error(),
		})
	}
}

func runSyntheticPreview(
	cfg *models.MaskingConfig,
	schema *models.DatabaseSchema,
	salt string,
	report *DryRunReport,
) {
	previewSalt := strings.TrimSpace(salt)
	if previewSalt == "" {
		previewSalt = dryRunFallbackSalt
	}

	engine, engErr := NewEngine(cfg, previewSalt)
	if engErr != nil {
		report.Errors = append(report.Errors, ValidationIssue{
			Severity: SeverityError,
			Code:     "ENGINE_INIT_FAILED",
			Message:  engErr.Error(),
		})

		return
	}

	engine.SetSchema(schema)

	for _, tbl := range schema.Tables {
		qn := tbl.QualifiedName()
		if engine.IsTableExcluded(qn) {
			report.Previews = append(report.Previews, DryRunTablePreview{
				Table:    qn,
				Excluded: true,
			})

			continue
		}

		synthRow := buildSyntheticRow(tbl)

		maskedRow, _, trErr := engine.TransformRow(qn, synthRow)
		if trErr != nil {
			report.Errors = append(report.Errors, ValidationIssue{
				Severity: SeverityError,
				Code:     "DRY_RUN_TRANSFORM_ERROR",
				Table:    qn,
				Message:  trErr.Error(),
			})

			continue
		}

		checkDryRunRowConstraints(qn, tbl, maskedRow, engine, report)

		report.Previews = append(report.Previews, DryRunTablePreview{
			Table:          qn,
			Excluded:       false,
			SyntheticInput: synthRow,
			MaskedOutput:   maskedRow,
		})
	}
}

func checkDryRunRowConstraints(
	qn string,
	tbl models.TableSchema,
	maskedRow map[string]any,
	engine *Engine,
	report *DryRunReport,
) {
	for _, col := range tbl.Columns {
		val, exists := maskedRow[col.Name]
		if !exists && engine != nil && engine.IsColumnDropped(qn, col.Name) {
			continue
		}

		if !col.Nullable && val == nil {
			report.Errors = append(report.Errors, ValidationIssue{
				Severity: SeverityError,
				Code:     "DRY_RUN_NULL_ON_NOT_NULL",
				Table:    qn,
				Column:   col.Name,
				Message:  fmt.Sprintf("dry-run produced NULL for NOT NULL column %s.%s", qn, col.Name),
			})
		}

		if maxLen := columnEffectiveMaxLength(col); maxLen > 0 {
			if s, ok := val.(string); ok && len(s) > maxLen {
				report.Errors = append(report.Errors, ValidationIssue{
					Severity: SeverityError,
					Code:     "DRY_RUN_LENGTH_EXCEEDED",
					Table:    qn,
					Column:   col.Name,
					Message: fmt.Sprintf(
						"dry-run output length %d exceeds %s.%s max_length %d",
						len(s), qn, col.Name, maxLen,
					),
				})
			}
		}
	}
}

// buildSyntheticRow constructs a purely synthetic row from column names and data types.
// It deliberately ignores ColumnSchema.SampleValues so no real production value can ever leak.
func buildSyntheticRow(tbl models.TableSchema) map[string]any {
	row := make(map[string]any, len(tbl.Columns))
	for _, col := range tbl.Columns {
		row[col.Name] = syntheticValueForColumn(col)
	}

	return row
}

func syntheticValueForColumn(col models.ColumnSchema) any {
	name := strings.ToLower(col.Name)
	family := normalizeTypeFamily(col.DataType)

	switch family {
	case typeFamilyInteger:
		return syntheticIntSample
	case typeFamilyNumeric:
		return syntheticFloatValue
	case typeFamilyBoolean:
		return true
	case typeFamilyUUID:
		return "00000000-0000-4000-8000-000000000001"
	case typeFamilyTemporal:
		return "2026-01-15T12:00:00Z"
	case typeFamilyJSON:
		return `{"synthetic":true}`
	}

	switch {
	case strings.Contains(name, "email"):
		return "synthetic.user@placeholder.test"
	case strings.Contains(name, "phone") || strings.Contains(name, "mobile") || strings.Contains(name, "tel"):
		return "+1-202-555-0199"
	case strings.Contains(name, "ssn") || strings.Contains(name, "social_security"):
		return "123-45-6789"
	case strings.Contains(name, "name"):
		return "Synthetic Person"
	case strings.Contains(name, "ip"):
		return "192.0.2.42"
	default:
		val := "synthetic_" + name
		if maxLen := columnEffectiveMaxLength(col); maxLen > 0 && len(val) > maxLen {
			val = val[:maxLen]
		}

		return val
	}
}
