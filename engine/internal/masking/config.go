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
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

// ValidationSeverity classifies a validation diagnostic.
type ValidationSeverity string

// Supported validation severity levels.
const (
	SeverityError   ValidationSeverity = "error"
	SeverityWarning ValidationSeverity = "warning"
)

const (
	// AlgorithmVersion identifies how the transforms derive masked values from the salt. Rows masked
	// under another version do not match what this one produces for the same values, so a target
	// holding them has to be copied again before rows masked by this version are added to it.
	AlgorithmVersion = 1

	// MaxTransformStringLength caps rule min_length and max_length so transforms
	// cannot allocate unbounded memory.
	MaxTransformStringLength = 4096

	// MaxNumericTypeDigits caps the precision and scale of a numeric data type a caller supplies, as
	// PostgreSQL caps the precision, so formatting a value cannot allocate unbounded memory.
	MaxNumericTypeDigits = 1000

	yamlIndentSpaces = 2
	maxSamplePercent = 100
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
	models.TransformDropColumn:            true,
	models.TransformExcludeTable:          true,
	models.TransformUniqueGenerator:       true,
	models.TransformCheckPreserving:       true,
	models.TransformAutoObfuscate:         true,
}

// ParseConfigYAML strictly parses a declarative GitOps YAML masking configuration
// and applies defaults.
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
	enc.SetIndent(yamlIndentSpaces)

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
		if err := validateRuleStructure(i, rule, seen); err != nil {
			return err
		}
	}

	if cfg.Subsetting != nil {
		if err := validateSubsettingStructure(cfg.Subsetting); err != nil {
			return err
		}
	}

	return nil
}

func validateRuleStructure(idx int, rule models.MaskingRule, seen map[string]bool) error {
	if strings.TrimSpace(rule.Table) == "" {
		return fmt.Errorf("rule[%d]: table is required", idx)
	}

	if !validTransforms[rule.Transform] {
		return fmt.Errorf("rule[%d] (%s.%s): unsupported transform %q",
			idx, rule.Table, rule.Column, rule.Transform)
	}

	normTable := models.NormalizeTableName("", rule.Table)
	normCol := strings.ToLower(strings.TrimSpace(rule.Column))

	switch {
	case rule.Transform == models.TransformExcludeTable && normCol != "":
		return fmt.Errorf("rule[%d] (%s): exclude_table must not specify a column", idx, rule.Table)
	case rule.Transform != models.TransformExcludeTable && normCol == "":
		return fmt.Errorf("rule[%d] (%s): column is required for transform %q",
			idx, rule.Table, rule.Transform)
	}

	if rule.MinLength < 0 || rule.MaxLength < 0 {
		return fmt.Errorf("rule[%d] (%s.%s): min_length and max_length must be non-negative",
			idx, rule.Table, rule.Column)
	}

	if rule.MinLength > MaxTransformStringLength {
		return fmt.Errorf("rule[%d] (%s.%s): min_length (%d) exceeds maximum allowed length (%d)",
			idx, rule.Table, rule.Column, rule.MinLength, MaxTransformStringLength)
	}

	if rule.MaxLength > MaxTransformStringLength {
		return fmt.Errorf("rule[%d] (%s.%s): max_length (%d) exceeds maximum allowed length (%d)",
			idx, rule.Table, rule.Column, rule.MaxLength, MaxTransformStringLength)
	}

	if rule.MaxLength > 0 && rule.MinLength > rule.MaxLength {
		return fmt.Errorf("rule[%d] (%s.%s): min_length (%d) exceeds max_length (%d)",
			idx, rule.Table, rule.Column, rule.MinLength, rule.MaxLength)
	}

	if err := ValidateDataType(rule.Params["data_type"]); err != nil {
		return fmt.Errorf("rule[%d] (%s.%s): params.data_type: %w", idx, rule.Table, rule.Column, err)
	}

	key := normTable + ":" + normCol
	if seen[key] {
		return fmt.Errorf("rule[%d]: duplicate rule for %s", idx, key)
	}

	seen[key] = true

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
		if len(sub.TenantIDs) == 0 && (sub.SamplePercent <= 0 || sub.SamplePercent > maxSamplePercent) {
			return fmt.Errorf(
				"subsetting mode tenant_sample requires 0 < sample_percent <= 100 or explicit tenant_ids",
			)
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
// masking policy, AlgorithmVersion included, so snapshots can be stamped with provenance.
func ComputePolicySHA(cfg *models.MaskingConfig) (string, error) {
	if cfg == nil {
		return "", fmt.Errorf("masking config is nil")
	}

	type canonicalConfig struct {
		Algorithm       int                      `json:"algorithm"`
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
		Algorithm:       AlgorithmVersion,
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
