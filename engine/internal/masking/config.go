/*
2026 © Postgres.ai
*/

// Package masking implements the production-boundary deterministic masking engine,
// GitOps YAML validation, referentially-intact subsetting planner, offline dry-run,
// and PII discovery / new-column drift policy.
package masking

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

// ValidationSeverity classifies a validation diagnostic.
type ValidationSeverity string

const (
	SeverityError   ValidationSeverity = "error"
	SeverityWarning ValidationSeverity = "warning"
)

// ValidationIssue describes a single problem or warning found while validating a masking config.
type ValidationIssue struct {
	Severity ValidationSeverity `json:"severity"`
	Code     string             `json:"code"`
	Table    string             `json:"table,omitempty"`
	Column   string             `json:"column,omitempty"`
	Message  string             `json:"message"`
}

var validTransforms = map[string]bool{
	models.TransformDeterministicFKHash:   true,
	models.TransformFormatPreservingEmail: true,
	models.TransformFormatPreservingPhone: true,
	models.TransformFormatPreservingSSN:   true,
	models.TransformFormatPreservingName:  true,
	models.TransformSaltedHash:            true,
	models.TransformRedact:                true,
	models.TransformNullify:               true,
	models.TransformExcludeTable:          true,
	models.TransformUniqueGenerator:       true,
	models.TransformCheckPreserving:       true,
}

var varcharLenRe = regexp.MustCompile(`(?i)(?:varchar|character\s+varying|char|character)\s*\(\s*(\d+)\s*\)`)

// ParseConfigYAML strictly parses a declarative GitOps YAML masking configuration and applies defaults.
func ParseConfigYAML(data []byte) (*models.MaskingConfig, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, fmt.Errorf("masking config YAML is empty")
	}

	var cfg models.MaskingConfig

	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)

	if err := dec.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("parse masking config YAML: %w", err)
	}

	ApplyConfigDefaults(&cfg)

	if err := ValidateConfigStructure(&cfg); err != nil {
		return nil, err
	}

	return &cfg, nil
}

// ApplyConfigDefaults populates optional default fields on a MaskingConfig in place.
func ApplyConfigDefaults(cfg *models.MaskingConfig) {
	if cfg == nil {
		return
	}

	if strings.TrimSpace(cfg.NewColumnPolicy) == "" {
		cfg.NewColumnPolicy = models.NewColumnPolicyAutoObfuscate
	}

	if cfg.Subsetting != nil && strings.TrimSpace(cfg.Subsetting.Mode) == "" {
		cfg.Subsetting.Mode = models.SubsettingModeNone
	}
}

// MarshalConfigYAML serializes a MaskingConfig into clean YAML suitable for GitOps PRs.
func MarshalConfigYAML(cfg *models.MaskingConfig) ([]byte, error) {
	if cfg == nil {
		return nil, fmt.Errorf("masking config is nil")
	}

	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)

	if err := enc.Encode(cfg); err != nil {
		return nil, fmt.Errorf("marshal masking config YAML: %w", err)
	}

	if err := enc.Close(); err != nil {
		return nil, fmt.Errorf("close YAML encoder: %w", err)
	}

	return buf.Bytes(), nil
}

// ValidateConfigStructure checks syntactic and structural invariants of a MaskingConfig
// independent of any target database schema.
func ValidateConfigStructure(cfg *models.MaskingConfig) error {
	if cfg == nil {
		return fmt.Errorf("masking config is nil")
	}

	if strings.TrimSpace(cfg.Version) == "" {
		return fmt.Errorf("masking config version is required")
	}

	if strings.TrimSpace(cfg.SaltEnv) == "" {
		return fmt.Errorf("masking config salt_env is required (never inline raw salts in YAML)")
	}

	policy := cfg.EffectiveNewColumnPolicy()
	if policy != models.NewColumnPolicyAutoObfuscate && policy != models.NewColumnPolicyFailClosed {
		return fmt.Errorf("invalid new_column_policy %q: must be %q or %q",
			policy, models.NewColumnPolicyAutoObfuscate, models.NewColumnPolicyFailClosed)
	}

	seen := make(map[string]bool, len(cfg.Rules))

	for i, rule := range cfg.Rules {
		if strings.TrimSpace(rule.Table) == "" {
			return fmt.Errorf("rule[%d]: table is required", i)
		}

		if !validTransforms[rule.Transform] {
			return fmt.Errorf("rule[%d] (%s.%s): unsupported transform %q",
				i, rule.Table, rule.Column, rule.Transform)
		}

		normTable := models.NormalizeTableName("", rule.Table)
		normCol := strings.ToLower(strings.TrimSpace(rule.Column))

		if rule.Transform == models.TransformExcludeTable {
			if normCol != "" {
				return fmt.Errorf("rule[%d] (%s): exclude_table must not specify a column", i, rule.Table)
			}
		} else if normCol == "" {
			return fmt.Errorf("rule[%d] (%s): column is required for transform %q", i, rule.Table, rule.Transform)
		}

		if rule.MinLength < 0 || rule.MaxLength < 0 {
			return fmt.Errorf("rule[%d] (%s.%s): min_length and max_length must be non-negative", i, rule.Table, rule.Column)
		}

		if rule.MaxLength > 0 && rule.MinLength > rule.MaxLength {
			return fmt.Errorf("rule[%d] (%s.%s): min_length (%d) exceeds max_length (%d)",
				i, rule.Table, rule.Column, rule.MinLength, rule.MaxLength)
		}

		key := normTable + ":" + normCol
		if seen[key] {
			return fmt.Errorf("rule[%d]: duplicate rule for %s", i, key)
		}

		seen[key] = true
	}

	if cfg.Subsetting != nil {
		if err := validateSubsettingStructure(cfg.Subsetting); err != nil {
			return err
		}
	}

	return nil
}

func validateSubsettingStructure(sub *models.SubsettingConfig) error {
	mode := strings.TrimSpace(sub.Mode)
	if mode == "" {
		mode = models.SubsettingModeNone
	}

	switch mode {
	case models.SubsettingModeNone:
		return nil

	case models.SubsettingModeTimeWindow:
		if sub.Days <= 0 {
			return fmt.Errorf("subsetting mode time_window requires days > 0")
		}

		if len(sub.RootTables) == 0 {
			return fmt.Errorf("subsetting mode time_window requires at least one root_tables entry")
		}

	case models.SubsettingModeTenantSample:
		if len(sub.TenantIDs) == 0 && (sub.SamplePercent <= 0 || sub.SamplePercent > 100) {
			return fmt.Errorf("subsetting mode tenant_sample requires 0 < sample_percent <= 100 or explicit tenant_ids")
		}

		if len(sub.RootTables) == 0 {
			return fmt.Errorf("subsetting mode tenant_sample requires at least one root_tables entry")
		}

	default:
		return fmt.Errorf("invalid subsetting mode %q: must be time_window, tenant_sample, or none", mode)
	}

	return nil
}

// ComputePolicySHA returns an immutable deterministic SHA-256 hex digest of the canonical
// masking policy so snapshots can be stamped with provenance.
func ComputePolicySHA(cfg *models.MaskingConfig) (string, error) {
	if cfg == nil {
		return "", fmt.Errorf("masking config is nil")
	}

	type canonicalConfig struct {
		Version         string                   `json:"version"`
		SaltEnv         string                   `json:"salt_env"`
		NewColumnPolicy string                   `json:"new_column_policy"`
		Rules           []models.MaskingRule     `json:"rules"`
		Subsetting      *models.SubsettingConfig `json:"subsetting,omitempty"`
	}

	rulesCopy := make([]models.MaskingRule, len(cfg.Rules))
	for i, r := range cfg.Rules {
		rc := r
		rc.Table = models.NormalizeTableName("", r.Table)
		rc.Column = strings.ToLower(strings.TrimSpace(r.Column))
		rulesCopy[i] = rc
	}

	sort.Slice(rulesCopy, func(i, j int) bool {
		if rulesCopy[i].Table != rulesCopy[j].Table {
			return rulesCopy[i].Table < rulesCopy[j].Table
		}

		if rulesCopy[i].Column != rulesCopy[j].Column {
			return rulesCopy[i].Column < rulesCopy[j].Column
		}

		return rulesCopy[i].Transform < rulesCopy[j].Transform
	})

	var subCopy *models.SubsettingConfig
	if cfg.Subsetting != nil {
		sc := *cfg.Subsetting
		sc.RootTables = make([]string, len(cfg.Subsetting.RootTables))
		for i, rt := range cfg.Subsetting.RootTables {
			sc.RootTables[i] = models.NormalizeTableName("", rt)
		}
		sort.Strings(sc.RootTables)

		if len(cfg.Subsetting.TenantIDs) > 0 {
			sc.TenantIDs = append([]string(nil), cfg.Subsetting.TenantIDs...)
			sort.Strings(sc.TenantIDs)
		}

		subCopy = &sc
	}

	canon := canonicalConfig{
		Version:         strings.TrimSpace(cfg.Version),
		SaltEnv:         strings.TrimSpace(cfg.SaltEnv),
		NewColumnPolicy: cfg.EffectiveNewColumnPolicy(),
		Rules:           rulesCopy,
		Subsetting:      subCopy,
	}

	encoded, err := json.Marshal(canon)
	if err != nil {
		return "", fmt.Errorf("canonicalize masking config: %w", err)
	}

	sum := sha256.Sum256(encoded)

	return hex.EncodeToString(sum[:]), nil
}

// ValidateConfigAgainstSchema verifies every masking rule against table columns, NOT NULL,
// UNIQUE constraints, CHECK constraints, FK relationships, and functional indexes.
func ValidateConfigAgainstSchema(cfg *models.MaskingConfig, schema *models.DatabaseSchema) []ValidationIssue {
	var issues []ValidationIssue

	if err := ValidateConfigStructure(cfg); err != nil {
		issues = append(issues, ValidationIssue{
			Severity: SeverityError,
			Code:     "INVALID_CONFIG_STRUCTURE",
			Message:  err.Error(),
		})
		return issues
	}

	if schema == nil || len(schema.Tables) == 0 {
		issues = append(issues, ValidationIssue{
			Severity: SeverityError,
			Code:     "EMPTY_SCHEMA",
			Message:  "target database schema has no tables",
		})
		return issues
	}

	tableMap := make(map[string]models.TableSchema, len(schema.Tables))
	colMap := make(map[string]map[string]models.ColumnSchema, len(schema.Tables))

	for _, tbl := range schema.Tables {
		qn := tbl.QualifiedName()
		tableMap[qn] = tbl

		cols := make(map[string]models.ColumnSchema, len(tbl.Columns))
		for _, c := range tbl.Columns {
			cols[strings.ToLower(c.Name)] = c
		}

		colMap[qn] = cols
	}

	excludedTables := make(map[string]bool)
	ruleByTableCol := make(map[string]map[string]models.MaskingRule)

	for _, rule := range cfg.Rules {
		qn := models.NormalizeTableName("", rule.Table)
		tbl, ok := tableMap[qn]
		if !ok {
			issues = append(issues, ValidationIssue{
				Severity: SeverityError,
				Code:     "UNKNOWN_TABLE",
				Table:    qn,
				Column:   rule.Column,
				Message:  fmt.Sprintf("table %q does not exist in schema", qn),
			})
			continue
		}

		if rule.Transform == models.TransformExcludeTable {
			excludedTables[qn] = true
			continue
		}

		colName := strings.ToLower(strings.TrimSpace(rule.Column))
		col, ok := colMap[qn][colName]
		if !ok {
			issues = append(issues, ValidationIssue{
				Severity: SeverityError,
				Code:     "UNKNOWN_COLUMN",
				Table:    qn,
				Column:   colName,
				Message:  fmt.Sprintf("column %q does not exist on table %q", colName, qn),
			})
			continue
		}

		if ruleByTableCol[qn] == nil {
			ruleByTableCol[qn] = make(map[string]models.MaskingRule)
		}
		ruleByTableCol[qn][colName] = rule

		// 1. NOT NULL check
		if rule.Transform == models.TransformNullify && !col.Nullable {
			issues = append(issues, ValidationIssue{
				Severity: SeverityError,
				Code:     "NOT_NULL_VIOLATION",
				Table:    qn,
				Column:   colName,
				Message:  fmt.Sprintf("transform nullify violates NOT NULL constraint on %s.%s", qn, colName),
			})
		}

		// 2. Column MaxLength compatibility
		maxLen := columnEffectiveMaxLength(col)
		if maxLen > 0 {
			minOutLen := minimumTransformOutputLength(rule)
			if minOutLen > maxLen {
				issues = append(issues, ValidationIssue{
					Severity: SeverityError,
					Code:     "MAX_LENGTH_EXCEEDED",
					Table:    qn,
					Column:   colName,
					Message:  fmt.Sprintf("transform %q produces at least %d chars, exceeding %s.%s limit %d", rule.Transform, minOutLen, qn, colName, maxLen),
				})
			}
		}

		// 3. UNIQUE constraint and PK checks
		if isColumnUnique(tbl, colName) {
			if rule.Transform == models.TransformRedact || rule.Transform == models.TransformNullify {
				issues = append(issues, ValidationIssue{
					Severity: SeverityError,
					Code:     "UNIQUE_CONSTRAINT_COLLISION",
					Table:    qn,
					Column:   colName,
					Message:  fmt.Sprintf("transform %q collapses distinct values and will violate UNIQUE/PK constraint on %s.%s; use unique_generator or deterministic_fk_hash", rule.Transform, qn, colName),
				})
			} else if rule.Transform == models.TransformCheckPreserving && len(rule.AllowedValues) > 0 {
				issues = append(issues, ValidationIssue{
					Severity: SeverityError,
					Code:     "UNIQUE_CONSTRAINT_COLLISION",
					Table:    qn,
					Column:   colName,
					Message:  fmt.Sprintf("check_preserving with fixed allowed_values may collide on UNIQUE column %s.%s", qn, colName),
				})
			} else if rule.Transform == models.TransformFormatPreservingName || rule.Transform == models.TransformFormatPreservingSSN {
				issues = append(issues, ValidationIssue{
					Severity: SeverityWarning,
					Code:     "UNIQUE_LOW_ENTROPY",
					Table:    qn,
					Column:   colName,
					Message:  fmt.Sprintf("transform %q has bounded output space on UNIQUE column %s.%s; consider unique_generator", rule.Transform, qn, colName),
				})
			}
		}

		// 4. CHECK constraints
		issues = append(issues, validateCheckConstraints(tbl, colName, rule)...)

		// 5. Functional indexes
		issues = append(issues, validateFunctionalIndexes(tbl, colName, rule)...)
	}

	// 6. Foreign key consistency across parent and child tables
	for _, tbl := range schema.Tables {
		childQN := tbl.QualifiedName()
		if excludedTables[childQN] {
			continue
		}

		for _, fk := range tbl.ForeignKeys {
			parentQN := fk.ReferencedQualifiedName()
			if excludedTables[parentQN] {
				issues = append(issues, ValidationIssue{
					Severity: SeverityError,
					Code:     "FK_PARENT_EXCLUDED",
					Table:    childQN,
					Column:   strings.Join(fk.Columns, ","),
					Message:  fmt.Sprintf("table %q references excluded parent table %q via FK %q", childQN, parentQN, fk.Name),
				})
				continue
			}

			for idx := 0; idx < len(fk.Columns) && idx < len(fk.ReferencedColumns); idx++ {
				childCol := strings.ToLower(fk.Columns[idx])
				parentCol := strings.ToLower(fk.ReferencedColumns[idx])

				childRule, childMasked := ruleByTableCol[childQN][childCol]
				parentRule, parentMasked := ruleByTableCol[parentQN][parentCol]

				if !childMasked && !parentMasked {
					continue
				}

				// Nullifying a nullable child FK is valid in PostgreSQL (NULL does not violate FK).
				if childMasked && !parentMasked && childRule.Transform == models.TransformNullify {
					if c, ok := colMap[childQN][childCol]; ok && c.Nullable {
						continue
					}
				}

				if !childMasked || !parentMasked {
					issues = append(issues, ValidationIssue{
						Severity: SeverityError,
						Code:     "FK_ASYMMETRIC_MASKING",
						Table:    childQN,
						Column:   childCol,
						Message:  fmt.Sprintf("FK %s.%s -> %s.%s masks only one side; both must use deterministic_fk_hash with the same fk_group", childQN, childCol, parentQN, parentCol),
					})
					continue
				}

				if childRule.Transform != models.TransformDeterministicFKHash || parentRule.Transform != models.TransformDeterministicFKHash {
					issues = append(issues, ValidationIssue{
						Severity: SeverityError,
						Code:     "FK_NON_DETERMINISTIC_TRANSFORM",
						Table:    childQN,
						Column:   childCol,
						Message:  fmt.Sprintf("FK %s.%s (%s) -> %s.%s (%s) must use deterministic_fk_hash on both columns to preserve referential integrity", childQN, childCol, childRule.Transform, parentQN, parentCol, parentRule.Transform),
					})
					continue
				}

				if childRule.FKGroup != parentRule.FKGroup {
					issues = append(issues, ValidationIssue{
						Severity: SeverityError,
						Code:     "FK_GROUP_MISMATCH",
						Table:    childQN,
						Column:   childCol,
						Message:  fmt.Sprintf("FK %s.%s (fk_group=%q) and %s.%s (fk_group=%q) must share the same fk_group", childQN, childCol, childRule.FKGroup, parentQN, parentCol, parentRule.FKGroup),
					})
				}

				// Check type consistency between parent and child FK columns
				childMeta := colMap[childQN][childCol]
				parentMeta := colMap[parentQN][parentCol]
				if normalizeTypeFamily(childMeta.DataType) != normalizeTypeFamily(parentMeta.DataType) {
					issues = append(issues, ValidationIssue{
						Severity: SeverityError,
						Code:     "FK_TYPE_MISMATCH",
						Table:    childQN,
						Column:   childCol,
						Message:  fmt.Sprintf("FK %s.%s (%s) and %s.%s (%s) have mismatched type families", childQN, childCol, childMeta.DataType, parentQN, parentCol, parentMeta.DataType),
					})
				}
			}
		}
	}

	return issues
}

func columnEffectiveMaxLength(col models.ColumnSchema) int {
	if col.MaxLength > 0 {
		return col.MaxLength
	}

	m := varcharLenRe.FindStringSubmatch(col.DataType)
	if len(m) == 2 {
		if n, err := strconv.Atoi(m[1]); err == nil && n > 0 {
			return n
		}
	}

	return 0
}

func minimumTransformOutputLength(rule models.MaskingRule) int {
	switch rule.Transform {
	case models.TransformFormatPreservingEmail:
		domain := rule.Domain
		if domain == "" {
			domain = defaultMaskEmailDomain
		}
		return len("user_") + 12 + 1 + len(domain)
	case models.TransformFormatPreservingPhone:
		return len("+1-555-000-0000")
	case models.TransformFormatPreservingSSN:
		return len("000-00-0000")
	case models.TransformRedact:
		rep := "[REDACTED]"
		if rule.Params != nil && rule.Params["replacement"] != "" {
			rep = rule.Params["replacement"]
		}
		if rule.MaxLength > 0 && rule.MaxLength < len(rep) {
			return rule.MaxLength
		}
		return len(rep)
	case models.TransformSaltedHash:
		if rule.MaxLength > 0 {
			return rule.MaxLength
		}
		return 64
	case models.TransformDeterministicFKHash:
		if rule.MaxLength > 0 {
			return rule.MaxLength
		}
		return 0
	case models.TransformUniqueGenerator:
		if rule.MaxLength > 0 {
			return rule.MaxLength
		}
		return len(rule.Prefix) + 17
	case models.TransformCheckPreserving:
		if rule.MinLength > 0 {
			return rule.MinLength
		}
		return 0
	default:
		return 0
	}
}

func isColumnUnique(tbl models.TableSchema, colName string) bool {
	if len(tbl.PrimaryKey) == 1 && strings.EqualFold(tbl.PrimaryKey[0], colName) {
		return true
	}

	for _, uc := range tbl.UniqueConstraints {
		if len(uc.Columns) == 1 && strings.EqualFold(uc.Columns[0], colName) {
			return true
		}
	}

	return false
}

func validateCheckConstraints(tbl models.TableSchema, colName string, rule models.MaskingRule) []ValidationIssue {
	var issues []ValidationIssue
	qn := tbl.QualifiedName()

	for _, chk := range tbl.CheckConstraints {
		if !constraintMentionsColumn(chk.Columns, chk.Expression, colName) {
			continue
		}

		exprLower := strings.ToLower(chk.Expression)

		if rule.Transform == models.TransformCheckPreserving {
			continue
		}

		// Email check (contains '@' or position('@' in ...))
		if strings.Contains(exprLower, "@") && rule.Transform != models.TransformFormatPreservingEmail && rule.Transform != models.TransformNullify {
			issues = append(issues, ValidationIssue{
				Severity: SeverityError,
				Code:     "CHECK_CONSTRAINT_INCOMPATIBLE",
				Table:    qn,
				Column:   colName,
				Message:  fmt.Sprintf("CHECK constraint %q (%s) expects email format; transform %q will violate it", chk.Name, chk.Expression, rule.Transform),
			})
			continue
		}

		// Enum / IN (...) check
		if (strings.Contains(exprLower, " in (") || strings.Contains(exprLower, "= any")) && rule.Transform != models.TransformNullify {
			issues = append(issues, ValidationIssue{
				Severity: SeverityError,
				Code:     "CHECK_CONSTRAINT_INCOMPATIBLE",
				Table:    qn,
				Column:   colName,
				Message:  fmt.Sprintf("CHECK constraint %q (%s) restricts allowed values; use check_preserving with allowed_values", chk.Name, chk.Expression),
			})
			continue
		}

		// Generic CHECK warning for non-check_preserving transforms
		issues = append(issues, ValidationIssue{
			Severity: SeverityWarning,
			Code:     "CHECK_CONSTRAINT_REVIEW",
			Table:    qn,
			Column:   colName,
			Message:  fmt.Sprintf("column %s.%s has CHECK constraint %q (%s); verify transform %q satisfies it", qn, colName, chk.Name, chk.Expression, rule.Transform),
		})
	}

	return issues
}

func validateFunctionalIndexes(tbl models.TableSchema, colName string, rule models.MaskingRule) []ValidationIssue {
	var issues []ValidationIssue
	qn := tbl.QualifiedName()

	for _, idx := range tbl.FunctionalIndexes {
		if !constraintMentionsColumn(idx.Columns, idx.Expression, colName) {
			continue
		}

		if idx.Unique && (rule.Transform == models.TransformRedact || rule.Transform == models.TransformNullify) {
			issues = append(issues, ValidationIssue{
				Severity: SeverityError,
				Code:     "UNIQUE_FUNCTIONAL_INDEX_COLLISION",
				Table:    qn,
				Column:   colName,
				Message:  fmt.Sprintf("unique functional index %q (%s) will collide under transform %q", idx.Name, idx.Expression, rule.Transform),
			})
		} else {
			issues = append(issues, ValidationIssue{
				Severity: SeverityWarning,
				Code:     "FUNCTIONAL_INDEX_IMPACTED",
				Table:    qn,
				Column:   colName,
				Message:  fmt.Sprintf("functional index %q (%s) depends on masked column %s.%s; verify index expression stays valid", idx.Name, idx.Expression, qn, colName),
			})
		}
	}

	return issues
}

func constraintMentionsColumn(cols []string, expr, colName string) bool {
	for _, c := range cols {
		if strings.EqualFold(c, colName) {
			return true
		}
	}

	re := regexp.MustCompile(`(?i)\b` + regexp.QuoteMeta(colName) + `\b`)
	return re.MatchString(expr)
}

func normalizeTypeFamily(dt string) string {
	d := strings.ToLower(strings.TrimSpace(dt))
	switch {
	case strings.HasPrefix(d, "int"), strings.HasPrefix(d, "bigint"), strings.HasPrefix(d, "smallint"), strings.HasPrefix(d, "serial"), strings.HasPrefix(d, "bigserial"):
		return "integer"
	case strings.HasPrefix(d, "uuid"):
		return "uuid"
	case strings.HasPrefix(d, "numeric"), strings.HasPrefix(d, "decimal"), strings.HasPrefix(d, "float"), strings.HasPrefix(d, "double"), strings.HasPrefix(d, "real"):
		return "numeric"
	case strings.HasPrefix(d, "bool"):
		return "boolean"
	case strings.HasPrefix(d, "timestamp"), strings.HasPrefix(d, "date"), strings.HasPrefix(d, "time"):
		return "temporal"
	case strings.HasPrefix(d, "json"):
		return "json"
	default:
		return "text"
	}
}
