/*
2026 © Postgres.ai
*/

package masking

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const (
	typeFamilyInteger  = "integer"
	typeFamilyUUID     = "uuid"
	typeFamilyNumeric  = "numeric"
	typeFamilyBoolean  = "boolean"
	typeFamilyTemporal = "temporal"
	typeFamilyJSON     = "json"
	typeFamilyText     = "text"

	varcharSubmatchLen      = 2
	emailHexChars           = 12
	sha256HexChars          = 64
	uniqueMinSuffixLen      = 17
	maxConstraintExprMsgLen = 200
)

var varcharLenRe = regexp.MustCompile(`(?i)(?:varchar|character\s+varying|char|character)\s*\(\s*(\d+)\s*\)`)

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

	tableMap, colMap := indexSchemaMetadata(schema)
	excludedTables := make(map[string]bool)
	ruleByTableCol := make(map[string]map[string]models.MaskingRule)

	for _, rule := range cfg.Rules {
		ruleIssues := validateRuleAgainstSchema(rule, tableMap, colMap, excludedTables, ruleByTableCol)
		issues = append(issues, ruleIssues...)
	}

	fkIssues := validateForeignKeyMasking(schema, colMap, excludedTables, ruleByTableCol)
	issues = append(issues, fkIssues...)

	return issues
}

func indexSchemaMetadata(
	schema *models.DatabaseSchema,
) (map[string]models.TableSchema, map[string]map[string]models.ColumnSchema) {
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

	return tableMap, colMap
}

func validateRuleAgainstSchema(
	rule models.MaskingRule,
	tableMap map[string]models.TableSchema,
	colMap map[string]map[string]models.ColumnSchema,
	excludedTables map[string]bool,
	ruleByTableCol map[string]map[string]models.MaskingRule,
) []ValidationIssue {
	var issues []ValidationIssue

	qn := models.NormalizeTableName("", rule.Table)

	tbl, ok := tableMap[qn]
	if !ok {
		return []ValidationIssue{{
			Severity: SeverityError,
			Code:     "UNKNOWN_TABLE",
			Table:    qn,
			Column:   rule.Column,
			Message:  fmt.Sprintf("table %q does not exist in schema", qn),
		}}
	}

	if rule.Transform == models.TransformExcludeTable {
		excludedTables[qn] = true

		return nil
	}

	colName := strings.ToLower(strings.TrimSpace(rule.Column))

	col, ok := colMap[qn][colName]
	if !ok {
		return []ValidationIssue{{
			Severity: SeverityError,
			Code:     "UNKNOWN_COLUMN",
			Table:    qn,
			Column:   colName,
			Message:  fmt.Sprintf("column %q does not exist on table %q", colName, qn),
		}}
	}

	if ruleByTableCol[qn] == nil {
		ruleByTableCol[qn] = make(map[string]models.MaskingRule)
	}

	ruleByTableCol[qn][colName] = rule

	if rule.Transform == models.TransformDropColumn {
		if isPrimaryKeyColumn(tbl, colName) {
			issues = append(issues, ValidationIssue{
				Severity: SeverityError,
				Code:     "DROP_PK_COLUMN",
				Table:    qn,
				Column:   colName,
				Message: fmt.Sprintf(
					"transform drop_column cannot drop primary key column %s.%s without breaking referential integrity; "+
						"use exclude_table to omit the entire table",
					qn, colName,
				),
			})
		}

		issues = append(issues, validateDropColumnUniqueConstraints(tbl, colName)...)
		issues = append(issues, validateDropColumnCheckConstraints(tbl, colName)...)
		issues = append(issues, validateFunctionalIndexes(tbl, colName, rule)...)

		return issues
	}

	if rule.Transform == models.TransformNullify && !col.Nullable {
		issues = append(issues, ValidationIssue{
			Severity: SeverityError,
			Code:     "NOT_NULL_VIOLATION",
			Table:    qn,
			Column:   colName,
			Message:  fmt.Sprintf("transform nullify violates NOT NULL constraint on %s.%s", qn, colName),
		})
	}

	if maxLen := columnEffectiveMaxLength(col); maxLen > 0 {
		minOutLen := minimumTransformOutputLength(rule)
		if minOutLen > maxLen {
			issues = append(issues, ValidationIssue{
				Severity: SeverityError,
				Code:     "MAX_LENGTH_EXCEEDED",
				Table:    qn,
				Column:   colName,
				Message: fmt.Sprintf(
					"transform %q produces at least %d chars, exceeding %s.%s limit %d",
					rule.Transform, minOutLen, qn, colName, maxLen,
				),
			})
		}
	}

	if isColumnUnique(tbl, colName) {
		issues = append(issues, validateUniqueConstraintRule(qn, colName, rule)...)
	}

	issues = append(issues, validateCheckConstraints(tbl, colName, rule)...)
	issues = append(issues, validateFunctionalIndexes(tbl, colName, rule)...)

	return issues
}

func validateUniqueConstraintRule(qn, colName string, rule models.MaskingRule) []ValidationIssue {
	switch rule.Transform {
	case models.TransformRedact, models.TransformNullify:
		return []ValidationIssue{{
			Severity: SeverityError,
			Code:     "UNIQUE_CONSTRAINT_COLLISION",
			Table:    qn,
			Column:   colName,
			Message: fmt.Sprintf(
				"transform %q collapses distinct values and will violate UNIQUE/PK constraint on %s.%s; "+
					"use unique_generator or deterministic_fk_hash",
				rule.Transform, qn, colName,
			),
		}}

	case models.TransformCheckPreserving:
		if len(rule.AllowedValues) == 0 {
			return nil
		}

		return []ValidationIssue{{
			Severity: SeverityError,
			Code:     "UNIQUE_CONSTRAINT_COLLISION",
			Table:    qn,
			Column:   colName,
			Message: fmt.Sprintf(
				"check_preserving with fixed allowed_values may collide on UNIQUE column %s.%s",
				qn, colName,
			),
		}}

	case models.TransformFormatPreservingName, models.TransformFormatPreservingSSN:
		return []ValidationIssue{{
			Severity: SeverityWarning,
			Code:     "UNIQUE_LOW_ENTROPY",
			Table:    qn,
			Column:   colName,
			Message: fmt.Sprintf(
				"transform %q has bounded output space on UNIQUE column %s.%s; consider unique_generator",
				rule.Transform, qn, colName,
			),
		}}

	default:
		return nil
	}
}

func validateForeignKeyMasking(
	schema *models.DatabaseSchema,
	colMap map[string]map[string]models.ColumnSchema,
	excludedTables map[string]bool,
	ruleByTableCol map[string]map[string]models.MaskingRule,
) []ValidationIssue {
	var issues []ValidationIssue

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
					Message: fmt.Sprintf(
						"table %q references excluded parent table %q via FK %q",
						childQN, parentQN, fk.Name,
					),
				})

				continue
			}

			issues = append(issues, validateSingleFKColumns(
				childQN, parentQN, fk, colMap, ruleByTableCol,
			)...)
		}
	}

	return issues
}

func validateSingleFKColumns(
	childQN, parentQN string,
	fk models.ForeignKey,
	colMap map[string]map[string]models.ColumnSchema,
	ruleByTableCol map[string]map[string]models.MaskingRule,
) []ValidationIssue {
	var issues []ValidationIssue

	for idx := 0; idx < len(fk.Columns) && idx < len(fk.ReferencedColumns); idx++ {
		childCol := strings.ToLower(fk.Columns[idx])
		parentCol := strings.ToLower(fk.ReferencedColumns[idx])

		childRule, childMasked := ruleByTableCol[childQN][childCol]
		parentRule, parentMasked := ruleByTableCol[parentQN][parentCol]

		if !childMasked && !parentMasked {
			continue
		}

		// Dropping either side of a foreign key breaks referential integrity unless the table is excluded.
		if (childMasked && childRule.Transform == models.TransformDropColumn) ||
			(parentMasked && parentRule.Transform == models.TransformDropColumn) {
			if childMasked && childRule.Transform == models.TransformDropColumn {
				issues = append(issues, ValidationIssue{
					Severity: SeverityError,
					Code:     "DROP_FK_COLUMN",
					Table:    childQN,
					Column:   childCol,
					Message: fmt.Sprintf(
						"transform drop_column cannot drop foreign key column %s.%s (FK %q -> %s.%s) "+
							"without breaking referential integrity; use exclude_table to omit the entire table",
						childQN, childCol, fk.Name, parentQN, parentCol,
					),
				})
			}

			if parentMasked && parentRule.Transform == models.TransformDropColumn {
				issues = append(issues, ValidationIssue{
					Severity: SeverityError,
					Code:     "DROP_FK_COLUMN",
					Table:    parentQN,
					Column:   parentCol,
					Message: fmt.Sprintf(
						"transform drop_column cannot drop referenced foreign key column %s.%s "+
							"(referenced by %s.%s via FK %q) without breaking referential integrity; "+
							"use exclude_table to omit the entire table",
						parentQN, parentCol, childQN, childCol, fk.Name,
					),
				})
			}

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
				Message: fmt.Sprintf(
					"FK %s.%s -> %s.%s masks only one side; "+
						"both must use deterministic_fk_hash with the same fk_group",
					childQN, childCol, parentQN, parentCol,
				),
			})

			continue
		}

		if childRule.Transform != models.TransformDeterministicFKHash ||
			parentRule.Transform != models.TransformDeterministicFKHash {
			issues = append(issues, ValidationIssue{
				Severity: SeverityError,
				Code:     "FK_NON_DETERMINISTIC_TRANSFORM",
				Table:    childQN,
				Column:   childCol,
				Message: fmt.Sprintf(
					"FK %s.%s (%s) -> %s.%s (%s) must use deterministic_fk_hash on both columns "+
						"to preserve referential integrity",
					childQN, childCol, childRule.Transform, parentQN, parentCol, parentRule.Transform,
				),
			})

			continue
		}

		if childRule.FKGroup != parentRule.FKGroup {
			issues = append(issues, ValidationIssue{
				Severity: SeverityError,
				Code:     "FK_GROUP_MISMATCH",
				Table:    childQN,
				Column:   childCol,
				Message: fmt.Sprintf(
					"FK %s.%s (fk_group=%q) and %s.%s (fk_group=%q) must share the same fk_group",
					childQN, childCol, childRule.FKGroup, parentQN, parentCol, parentRule.FKGroup,
				),
			})
		}

		childMeta := colMap[childQN][childCol]
		parentMeta := colMap[parentQN][parentCol]

		if normalizeTypeFamily(childMeta.DataType) != normalizeTypeFamily(parentMeta.DataType) {
			issues = append(issues, ValidationIssue{
				Severity: SeverityError,
				Code:     "FK_TYPE_MISMATCH",
				Table:    childQN,
				Column:   childCol,
				Message: fmt.Sprintf(
					"FK %s.%s (%s) and %s.%s (%s) have mismatched type families",
					childQN, childCol, childMeta.DataType, parentQN, parentCol, parentMeta.DataType,
				),
			})
		}
	}

	return issues
}

func columnEffectiveMaxLength(col models.ColumnSchema) int {
	if col.MaxLength > 0 {
		return col.MaxLength
	}

	m := varcharLenRe.FindStringSubmatch(col.DataType)
	if len(m) == varcharSubmatchLen {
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

		return len("user_") + emailHexChars + 1 + len(domain)

	case models.TransformFormatPreservingPhone:
		return len("+1-555-000-0000")

	case models.TransformFormatPreservingSSN:
		return len("000-00-0000")

	case models.TransformRedact:
		rep := defaultRedactedValue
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

		return sha256HexChars

	case models.TransformDeterministicFKHash:
		if rule.MaxLength > 0 {
			return rule.MaxLength
		}

		return 0

	case models.TransformUniqueGenerator:
		if rule.MaxLength > 0 {
			return rule.MaxLength
		}

		return len(rule.Prefix) + uniqueMinSuffixLen

	case models.TransformCheckPreserving:
		if rule.MinLength > 0 {
			return rule.MinLength
		}

		return 0

	default:
		return 0
	}
}

func isPrimaryKeyColumn(tbl models.TableSchema, colName string) bool {
	for _, pk := range tbl.PrimaryKey {
		if strings.EqualFold(pk, colName) {
			return true
		}
	}

	return false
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

		if rule.Transform == models.TransformCheckPreserving {
			continue
		}

		exprLower := strings.ToLower(chk.Expression)
		chkNameMsg := truncateForMsg(chk.Name)
		chkExprMsg := truncateForMsg(chk.Expression)

		if strings.Contains(exprLower, "@") &&
			rule.Transform != models.TransformFormatPreservingEmail &&
			rule.Transform != models.TransformNullify {
			issues = append(issues, ValidationIssue{
				Severity: SeverityError,
				Code:     "CHECK_CONSTRAINT_INCOMPATIBLE",
				Table:    qn,
				Column:   colName,
				Message: fmt.Sprintf(
					"CHECK constraint %q (%s) expects email format; transform %q will violate it",
					chkNameMsg, chkExprMsg, rule.Transform,
				),
			})

			continue
		}

		if (strings.Contains(exprLower, " in (") || strings.Contains(exprLower, "= any")) &&
			rule.Transform != models.TransformNullify {
			issues = append(issues, ValidationIssue{
				Severity: SeverityError,
				Code:     "CHECK_CONSTRAINT_INCOMPATIBLE",
				Table:    qn,
				Column:   colName,
				Message: fmt.Sprintf(
					"CHECK constraint %q (%s) restricts allowed values; use check_preserving with allowed_values",
					chkNameMsg, chkExprMsg,
				),
			})

			continue
		}

		issues = append(issues, ValidationIssue{
			Severity: SeverityWarning,
			Code:     "CHECK_CONSTRAINT_REVIEW",
			Table:    qn,
			Column:   colName,
			Message: fmt.Sprintf(
				"column %s.%s has CHECK constraint %q (%s); verify transform %q satisfies it",
				qn, colName, chkNameMsg, chkExprMsg, rule.Transform,
			),
		})
	}

	return issues
}

func validateDropColumnUniqueConstraints(tbl models.TableSchema, colName string) []ValidationIssue {
	var issues []ValidationIssue

	qn := tbl.QualifiedName()

	for _, uc := range tbl.UniqueConstraints {
		matched := false

		for _, c := range uc.Columns {
			if strings.EqualFold(c, colName) {
				matched = true

				break
			}
		}

		if !matched {
			continue
		}

		issues = append(issues, ValidationIssue{
			Severity: SeverityError,
			Code:     "DROP_UNIQUE_COLUMN",
			Table:    qn,
			Column:   colName,
			Message: fmt.Sprintf(
				"transform drop_column cannot drop column %s.%s referenced by UNIQUE constraint %q (%s)",
				qn, colName, truncateForMsg(uc.Name), strings.Join(uc.Columns, ", "),
			),
		})
	}

	return issues
}

func validateDropColumnCheckConstraints(tbl models.TableSchema, colName string) []ValidationIssue {
	var issues []ValidationIssue

	qn := tbl.QualifiedName()

	for _, chk := range tbl.CheckConstraints {
		if !constraintMentionsColumn(chk.Columns, chk.Expression, colName) {
			continue
		}

		issues = append(issues, ValidationIssue{
			Severity: SeverityError,
			Code:     "DROP_CHECK_COLUMN",
			Table:    qn,
			Column:   colName,
			Message: fmt.Sprintf(
				"transform drop_column cannot drop column %s.%s referenced by CHECK constraint %q (%s)",
				qn, colName, truncateForMsg(chk.Name), truncateForMsg(chk.Expression),
			),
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

		idxNameMsg := truncateForMsg(idx.Name)
		idxExprMsg := truncateForMsg(idx.Expression)

		if rule.Transform == models.TransformDropColumn {
			issues = append(issues, ValidationIssue{
				Severity: SeverityError,
				Code:     "DROP_INDEX_COLUMN",
				Table:    qn,
				Column:   colName,
				Message: fmt.Sprintf(
					"transform drop_column cannot drop column %s.%s referenced by expression/functional index %q (%s)",
					qn, colName, idxNameMsg, idxExprMsg,
				),
			})

			continue
		}

		if idx.Unique && (rule.Transform == models.TransformRedact || rule.Transform == models.TransformNullify) {
			issues = append(issues, ValidationIssue{
				Severity: SeverityError,
				Code:     "UNIQUE_FUNCTIONAL_INDEX_COLLISION",
				Table:    qn,
				Column:   colName,
				Message: fmt.Sprintf(
					"unique functional index %q (%s) will collide under transform %q",
					idxNameMsg, idxExprMsg, rule.Transform,
				),
			})

			continue
		}

		issues = append(issues, ValidationIssue{
			Severity: SeverityWarning,
			Code:     "FUNCTIONAL_INDEX_IMPACTED",
			Table:    qn,
			Column:   colName,
			Message: fmt.Sprintf(
				"functional index %q (%s) depends on masked column %s.%s; verify index expression stays valid",
				idxNameMsg, idxExprMsg, qn, colName,
			),
		})
	}

	return issues
}

func truncateForMsg(s string) string {
	if len(s) <= maxConstraintExprMsgLen {
		return s
	}

	const ellipsis = "..."

	limit := maxConstraintExprMsgLen - len(ellipsis)
	cut := 0

	for i := range s {
		if i > limit {
			break
		}

		cut = i
	}

	return s[:cut] + ellipsis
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
	case strings.HasPrefix(d, "int"),
		strings.HasPrefix(d, "bigint"),
		strings.HasPrefix(d, "smallint"),
		strings.HasPrefix(d, "serial"),
		strings.HasPrefix(d, "bigserial"),
		strings.HasPrefix(d, "smallserial"):
		return typeFamilyInteger
	case strings.HasPrefix(d, "uuid"):
		return typeFamilyUUID
	case strings.HasPrefix(d, "numeric"),
		strings.HasPrefix(d, "decimal"),
		strings.HasPrefix(d, "float"),
		strings.HasPrefix(d, "double"),
		strings.HasPrefix(d, "real"):
		return typeFamilyNumeric
	case strings.HasPrefix(d, "bool"):
		return typeFamilyBoolean
	case strings.HasPrefix(d, "timestamp"),
		strings.HasPrefix(d, "date"),
		strings.HasPrefix(d, "time"):
		return typeFamilyTemporal
	case strings.HasPrefix(d, "json"):
		return typeFamilyJSON
	default:
		return typeFamilyText
	}
}
