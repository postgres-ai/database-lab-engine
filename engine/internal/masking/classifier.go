/*
2026 © Postgres.ai
*/

package masking

import (
	"fmt"
	"regexp"
	"sort"
	"strings"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

// MaxBoundedSamples caps how many sample values the PII classifier inspects per column.
const MaxBoundedSamples = 20

const (
	piiNameMatchConfidence   = 0.65
	piiSampleConfidenceScale = 0.35
	piiMinSampleMatchRatio   = 0.50
	piiMinReportConfidence   = 0.30
	piiMaxConfidence         = 1.0
	colKeySplitParts         = 2
)

// PIICategory identifies a detected class of sensitive data.
type PIICategory string

// Supported PII classification categories.
const (
	PIICategoryEmail       PIICategory = "email"
	PIICategoryPhone       PIICategory = "phone"
	PIICategorySSN         PIICategory = "ssn"
	PIICategoryName        PIICategory = "name"
	PIICategoryAddress     PIICategory = "address"
	PIICategoryIPAddress   PIICategory = "ip_address"
	PIICategoryCreditCard  PIICategory = "credit_card"
	PIICategorySecretToken PIICategory = "secret_token"
	PIICategoryDOB         PIICategory = "dob"
)

// PIIFinding describes a column classified as potentially containing PII.
// Raw sample values are never included in Evidence.
type PIIFinding struct {
	Table                string      `json:"table"`
	Column               string      `json:"column"`
	Category             PIICategory `json:"category"`
	Confidence           float64     `json:"confidence"`
	Evidence             []string    `json:"evidence"`
	RecommendedTransform string      `json:"recommended_transform"`
	FKGroup              string      `json:"fk_group,omitempty"`
}

// DiscoveryResult contains PII findings and a drafted GitOps YAML config for human PR review.
type DiscoveryResult struct {
	Findings    []PIIFinding          `json:"findings"`
	DraftConfig *models.MaskingConfig `json:"draft_config"`
	DraftYAML   string                `json:"draft_yaml"`
	PRSummary   string                `json:"pr_summary"`
}

// DriftAction reports how a newly introduced column was handled under C6 drift policy.
type DriftAction string

// Supported new-column schema drift actions.
const (
	DriftActionAlreadyConfigured DriftAction = "already_configured"
	DriftActionAutoObfuscated    DriftAction = "auto_obfuscated"
	DriftActionHeldFailClosed    DriftAction = "held_fail_closed"
)

// NewColumnDriftResult describes the decision taken when an unmapped column appears on a table.
type NewColumnDriftResult struct {
	Table                 string              `json:"table"`
	Column                string              `json:"column"`
	Action                DriftAction         `json:"action"`
	HoldSnapshotPromotion bool                `json:"hold_snapshot_promotion"`
	AppliedRule           *models.MaskingRule `json:"applied_rule,omitempty"`
	Warning               string              `json:"warning,omitempty"`
	YAMLDiff              string              `json:"yaml_diff,omitempty"`
}

var (
	sampleEmailRe = regexp.MustCompile(`^[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}$`)
	samplePhoneRe = regexp.MustCompile(`^(?:\+?\d{1,3}[\s\-.]?)?\(?\d{3}\)?[\s\-.]?\d{3}[\s\-.]?\d{4}$`)
	sampleSSNRe   = regexp.MustCompile(`^\d{3}-\d{2}-\d{4}$`)
	sampleCardRe  = regexp.MustCompile(`^(?:\d[ \-]?){13,19}$`)
	sampleIPv4Re  = regexp.MustCompile(`^(?:\d{1,3}\.){3}\d{1,3}$`)
)

type piiPattern struct {
	category  PIICategory
	nameRe    *regexp.Regexp
	sampleRe  *regexp.Regexp
	transform string
}

var piiPatterns = []piiPattern{
	{
		category:  PIICategoryEmail,
		nameRe:    regexp.MustCompile(`(?i)(?:^|_)(?:e?mail|email_addr(?:ess)?)(?:$|_)`),
		sampleRe:  sampleEmailRe,
		transform: models.TransformFormatPreservingEmail,
	},
	{
		category:  PIICategorySSN,
		nameRe:    regexp.MustCompile(`(?i)(?:^|_)(?:ssn|social_security|tax_id|sin|national_id)(?:$|_)`),
		sampleRe:  sampleSSNRe,
		transform: models.TransformFormatPreservingSSN,
	},
	{
		category:  PIICategoryPhone,
		nameRe:    regexp.MustCompile(`(?i)(?:^|_)(?:phone|mobile|cell|telephone|tel_num(?:ber)?|phone_number)(?:$|_)`),
		sampleRe:  samplePhoneRe,
		transform: models.TransformFormatPreservingPhone,
	},
	{
		category:  PIICategoryCreditCard,
		nameRe:    regexp.MustCompile(`(?i)(?:^|_)(?:card_num(?:ber)?|credit_card|cc_num|iban|pan)(?:$|_)`),
		sampleRe:  sampleCardRe,
		transform: models.TransformRedact,
	},
	{
		category: PIICategorySecretToken,
		nameRe: regexp.MustCompile(
			`(?i)(?:^|_)(?:password|passwd|secret|api_key|access_token|refresh_token|private_key)(?:$|_)`,
		),
		transform: models.TransformRedact,
	},
	{
		category: PIICategoryName,
		nameRe: regexp.MustCompile(
			`(?i)(?:^|_)(?:first_name|last_name|full_name|given_name|family_name|surname|` +
				`customer_name|user_name|username)(?:$|_)`,
		),
		transform: models.TransformFormatPreservingName,
	},
	{
		category: PIICategoryAddress,
		nameRe: regexp.MustCompile(
			`(?i)(?:^|_)(?:street|address|home_address|billing_address|postal_code|zip_code)(?:$|_)`,
		),
		transform: models.TransformRedact,
	},
	{
		category:  PIICategoryIPAddress,
		nameRe:    regexp.MustCompile(`(?i)(?:^|_)(?:ip_addr(?:ess)?|client_ip|remote_ip|last_ip)(?:$|_)`),
		sampleRe:  sampleIPv4Re,
		transform: models.TransformSaltedHash,
	},
	{
		category:  PIICategoryDOB,
		nameRe:    regexp.MustCompile(`(?i)(?:^|_)(?:dob|date_of_birth|birth_date|birthday)(?:$|_)`),
		transform: models.TransformRedact,
	},
}

// DiscoverPII analyzes schema metadata and bounded column samples to classify PII columns
// and draft a GitOps YAML masking configuration PR for human review (C6).
func DiscoverPII(schema *models.DatabaseSchema, baseCfg *models.MaskingConfig) (*DiscoveryResult, error) {
	if schema == nil || len(schema.Tables) == 0 {
		return nil, fmt.Errorf("cannot run PII discovery: schema has no tables")
	}

	fkGroups := buildFKGroupMap(schema)
	draft, existingRules := initDraftConfig(baseCfg)

	var findings []PIIFinding

	fkGroupTriggered := make(map[string]bool)

	for _, tbl := range schema.Tables {
		qn := tbl.QualifiedName()

		for _, col := range tbl.Columns {
			finding, ok := classifyColumn(qn, col)
			if !ok {
				continue
			}

			colLower := strings.ToLower(col.Name)
			colKey := qn + ":" + colLower
			grp, inFK := fkGroups[colKey]

			switch {
			case inFK:
				finding.RecommendedTransform = models.TransformDeterministicFKHash
				finding.FKGroup = grp
				fkGroupTriggered[grp] = true
			case isColumnUnique(tbl, colLower) &&
				(finding.RecommendedTransform == models.TransformRedact ||
					finding.RecommendedTransform == models.TransformFormatPreservingName):
				finding.RecommendedTransform = models.TransformUniqueGenerator
			}

			findings = append(findings, finding)

			if !existingRules[colKey] {
				rule := models.MaskingRule{
					Table:     qn,
					Column:    colLower,
					Transform: finding.RecommendedTransform,
					FKGroup:   finding.FKGroup,
				}

				if colMax := columnEffectiveMaxLength(col); colMax > 0 &&
					(rule.Transform == models.TransformSaltedHash ||
						rule.Transform == models.TransformUniqueGenerator) {
					rule.MaxLength = colMax
				}

				draft.Rules = append(draft.Rules, rule)
				existingRules[colKey] = true
			}
		}
	}

	appendMissingFKGroupPeers(draft, fkGroups, fkGroupTriggered, existingRules)

	sort.Slice(findings, func(i, j int) bool {
		if findings[i].Table != findings[j].Table {
			return findings[i].Table < findings[j].Table
		}

		return findings[i].Column < findings[j].Column
	})

	yamlBytes, err := MarshalConfigYAML(draft)
	if err != nil {
		return nil, err
	}

	summary := fmt.Sprintf(
		"PII discovery found %d candidate column(s) across %d table(s); review and merge the drafted GitOps YAML.",
		len(findings), len(schema.Tables),
	)

	return &DiscoveryResult{
		Findings:    findings,
		DraftConfig: draft,
		DraftYAML:   string(yamlBytes),
		PRSummary:   summary,
	}, nil
}

func initDraftConfig(baseCfg *models.MaskingConfig) (*models.MaskingConfig, map[string]bool) {
	draft := &models.MaskingConfig{
		Version:         "1",
		SaltEnv:         "DBLAB_MASKING_SALT",
		NewColumnPolicy: models.NewColumnPolicyAutoObfuscate,
	}

	existingRules := make(map[string]bool)

	if baseCfg == nil {
		return draft, existingRules
	}

	if baseCfg.Version != "" {
		draft.Version = baseCfg.Version
	}

	if baseCfg.SaltEnv != "" {
		draft.SaltEnv = baseCfg.SaltEnv
	}

	draft.GitSHA = baseCfg.GitSHA
	draft.NewColumnPolicy = baseCfg.EffectiveNewColumnPolicy()
	draft.Subsetting = baseCfg.Subsetting

	for _, r := range baseCfg.Rules {
		draft.Rules = append(draft.Rules, r)
		key := models.NormalizeTableName("", r.Table) + ":" + strings.ToLower(strings.TrimSpace(r.Column))
		existingRules[key] = true
	}

	return draft, existingRules
}

func appendMissingFKGroupPeers(
	draft *models.MaskingConfig,
	fkGroups map[string]string,
	fkGroupTriggered map[string]bool,
	existingRules map[string]bool,
) {
	if len(fkGroupTriggered) == 0 {
		return
	}

	keys := make([]string, 0, len(fkGroups))
	for k := range fkGroups {
		keys = append(keys, k)
	}

	sort.Strings(keys)

	for _, colKey := range keys {
		grp := fkGroups[colKey]
		if !fkGroupTriggered[grp] || existingRules[colKey] {
			continue
		}

		parts := strings.SplitN(colKey, ":", colKeySplitParts)
		draft.Rules = append(draft.Rules, models.MaskingRule{
			Table:     parts[0],
			Column:    parts[1],
			Transform: models.TransformDeterministicFKHash,
			FKGroup:   grp,
		})
		existingRules[colKey] = true
	}
}

// HandleNewColumn enforces the C6 new-column schema drift policy when an unmapped column
// appears during continuous CDC or catalog inspection.
//
//   - "auto_obfuscate" (default): deterministically obfuscates values immediately, emits a
//     warning, and produces a GitOps YAML diff for human PR follow-up.
//   - "fail_closed": holds snapshot promotion until a human reviews and merges the PR diff.
func HandleNewColumn(cfg *models.MaskingConfig, table string, col models.ColumnSchema) *NewColumnDriftResult {
	qn := models.NormalizeTableName("", table)
	colName := strings.ToLower(strings.TrimSpace(col.Name))

	if cfg != nil {
		for _, r := range cfg.Rules {
			if models.NormalizeTableName("", r.Table) != qn {
				continue
			}

			if r.Transform == models.TransformExcludeTable || strings.EqualFold(r.Column, colName) {
				return &NewColumnDriftResult{
					Table:                 qn,
					Column:                colName,
					Action:                DriftActionAlreadyConfigured,
					HoldSnapshotPromotion: false,
				}
			}
		}
	}

	proposed := recommendRuleForColumn(qn, col)
	yamlDiff := formatRuleYAMLDiff(proposed)

	policy := models.NewColumnPolicyAutoObfuscate
	if cfg != nil {
		policy = cfg.EffectiveNewColumnPolicy()
	}

	if policy == models.NewColumnPolicyFailClosed {
		return &NewColumnDriftResult{
			Table:                 qn,
			Column:                colName,
			Action:                DriftActionHeldFailClosed,
			HoldSnapshotPromotion: true,
			AppliedRule:           &proposed,
			Warning: fmt.Sprintf(
				"new unmapped column %s.%s detected under fail_closed policy; "+
					"snapshot promotion held until GitOps PR approval",
				qn, colName,
			),
			YAMLDiff: yamlDiff,
		}
	}

	return &NewColumnDriftResult{
		Table:                 qn,
		Column:                colName,
		Action:                DriftActionAutoObfuscated,
		HoldSnapshotPromotion: false,
		AppliedRule:           &proposed,
		Warning: fmt.Sprintf(
			"new unmapped column %s.%s auto-obfuscated with %s; "+
				"open a GitOps PR to confirm or refine the rule",
			qn, colName, proposed.Transform,
		),
		YAMLDiff: yamlDiff,
	}
}

func classifyColumn(qualifiedTable string, col models.ColumnSchema) (PIIFinding, bool) {
	colName := strings.ToLower(strings.TrimSpace(col.Name))

	samples := col.SampleValues
	if len(samples) > MaxBoundedSamples {
		samples = samples[:MaxBoundedSamples]
	}

	var best PIIFinding

	var found bool

	for _, pat := range piiPatterns {
		nameMatch := pat.nameRe.MatchString(colName)
		sampleMatches, nonEmptySamples := countPatternSampleMatches(pat.sampleRe, samples)

		sampleRatio := 0.0
		if nonEmptySamples > 0 {
			sampleRatio = float64(sampleMatches) / float64(nonEmptySamples)
		}

		var confidence float64

		var evidence []string

		if nameMatch {
			confidence += piiNameMatchConfidence

			evidence = append(evidence, fmt.Sprintf("column_name_match:%s", pat.category))
		}

		if sampleMatches > 0 && sampleRatio >= piiMinSampleMatchRatio {
			confidence += piiSampleConfidenceScale * sampleRatio

			evidence = append(evidence, fmt.Sprintf(
				"sample_pattern_match:%s:%d/%d", pat.category, sampleMatches, nonEmptySamples,
			))
		}

		if confidence >= piiMinReportConfidence && (!found || confidence > best.Confidence) {
			if confidence > piiMaxConfidence {
				confidence = piiMaxConfidence
			}

			best = PIIFinding{
				Table:                qualifiedTable,
				Column:               colName,
				Category:             pat.category,
				Confidence:           confidence,
				Evidence:             evidence,
				RecommendedTransform: pat.transform,
			}
			found = true
		}
	}

	return best, found
}

func countPatternSampleMatches(re *regexp.Regexp, samples []string) (int, int) {
	if re == nil {
		return 0, 0
	}

	matches := 0
	nonEmpty := 0

	for _, s := range samples {
		trimmed := strings.TrimSpace(s)
		if trimmed == "" {
			continue
		}

		nonEmpty++

		if re.MatchString(trimmed) {
			matches++
		}
	}

	return matches, nonEmpty
}

func recommendRuleForColumn(qualifiedTable string, col models.ColumnSchema) models.MaskingRule {
	colName := strings.ToLower(strings.TrimSpace(col.Name))
	dt := strings.ToLower(strings.TrimSpace(col.DataType))
	isText := dt == "" || dt == "text" || strings.HasPrefix(dt, "varchar") ||
		strings.HasPrefix(dt, "character") || strings.HasPrefix(dt, "bpchar") ||
		dt == "citext" || dt == "name"
	maxLen := columnEffectiveMaxLength(col)

	if finding, ok := classifyColumn(qualifiedTable, col); ok {
		if isText || finding.RecommendedTransform == models.TransformNullify ||
			finding.RecommendedTransform == models.TransformDeterministicFKHash {
			rule := models.MaskingRule{
				Table:     qualifiedTable,
				Column:    colName,
				Transform: finding.RecommendedTransform,
			}

			if maxLen > 0 {
				if rule.Transform == models.TransformSaltedHash || rule.Transform == models.TransformRedact {
					rule.MaxLength = maxLen
				}

				if minOut := minimumTransformOutputLength(rule); minOut > 0 && maxLen < minOut {
					return models.MaskingRule{
						Table:     qualifiedTable,
						Column:    colName,
						Transform: models.TransformAutoObfuscate,
						Params:    map[string]string{"data_type": dt},
					}
				}
			}

			return rule
		}
	}

	if !isText {
		return models.MaskingRule{
			Table:     qualifiedTable,
			Column:    colName,
			Transform: models.TransformAutoObfuscate,
			Params:    map[string]string{"data_type": dt},
		}
	}

	rule := models.MaskingRule{
		Table:     qualifiedTable,
		Column:    colName,
		Transform: models.TransformSaltedHash,
	}

	if maxLen > 0 {
		rule.MaxLength = maxLen
	}

	return rule
}

func formatRuleYAMLDiff(rule models.MaskingRule) string {
	var b strings.Builder

	b.WriteString("@@ rules @@\n")
	b.WriteString(fmt.Sprintf("+  - table: %s\n", rule.Table))
	b.WriteString(fmt.Sprintf("+    column: %s\n", rule.Column))
	b.WriteString(fmt.Sprintf("+    transform: %s\n", rule.Transform))

	if rule.FKGroup != "" {
		b.WriteString(fmt.Sprintf("+    fk_group: %s\n", rule.FKGroup))
	}

	if rule.MaxLength > 0 {
		b.WriteString(fmt.Sprintf("+    max_length: %d\n", rule.MaxLength))
	}

	return b.String()
}

func buildFKGroupMap(schema *models.DatabaseSchema) map[string]string {
	groups := make(map[string]string)

	for _, tbl := range schema.Tables {
		childQN := tbl.QualifiedName()

		for _, fk := range tbl.ForeignKeys {
			parentQN := fk.ReferencedQualifiedName()

			for i := 0; i < len(fk.Columns) && i < len(fk.ReferencedColumns); i++ {
				parentKey := parentQN + ":" + strings.ToLower(fk.ReferencedColumns[i])
				childKey := childQN + ":" + strings.ToLower(fk.Columns[i])

				grp := groups[parentKey]
				if grp == "" {
					grp = groups[childKey]
				}

				if grp == "" {
					grp = "fk_" + strings.ReplaceAll(parentQN, ".", "_") + "_" +
						strings.ToLower(fk.ReferencedColumns[i])
				}

				groups[parentKey] = grp
				groups[childKey] = grp
			}
		}
	}

	return groups
}
