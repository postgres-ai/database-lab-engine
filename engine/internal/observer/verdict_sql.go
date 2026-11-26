/*
2026 © Postgres.ai
*/

package observer

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

// Static and runtime hazard codes.
const (
	HazardNonConcurrentIndex        = "NON_CONCURRENT_INDEX"
	HazardDropTable                 = "DROP_TABLE"
	HazardDropColumn                = "DROP_COLUMN"
	HazardTruncateTable             = "TRUNCATE_TABLE"
	HazardAlterColumnType           = "ALTER_COLUMN_TYPE"
	HazardAddColumnDefaultNotNull   = "ADD_COLUMN_DEFAULT_NOT_NULL"
	HazardAddConstraintWithoutNotV  = "ADD_CONSTRAINT_WITHOUT_NOT_VALID"
	HazardLockTable                 = "LOCK_TABLE"
	HazardVacuumFull                = "VACUUM_FULL"
	HazardClusterTable              = "CLUSTER_TABLE"
	HazardTableRewrite              = "TABLE_REWRITE"
	HazardLockDurationExceeded      = "LOCK_DURATION_EXCEEDED"
	HazardInvalidConstraintDetected = "INVALID_CONSTRAINT"
)

const sqlIdentPattern = `(?:(?:"[^"]+"|[a-zA-Z_][a-zA-Z0-9_$]*)\.)?(?:"[^"]+"|[a-zA-Z_][a-zA-Z0-9_$]*)`

var (
	reCreateTempTable = regexp.MustCompile(`(?i)^\s*create\s+(?:(?:local|global)\s+)?(?:temp|temporary)\s+table\s+(?:if\s+not\s+exists\s+)?(` + sqlIdentPattern + `)`)

	reCreateIndex           = regexp.MustCompile(`(?i)^\s*create\s+(unique\s+)?index\b`)
	reCreateIndexConcurrent = regexp.MustCompile(`(?i)^\s*create\s+(?:unique\s+)?index\s+concurrently\b`)
	reCreateIndexOnTable    = regexp.MustCompile(`(?i)\bon\s+(?:only\s+)?(` + sqlIdentPattern + `)`)

	reDropTable = regexp.MustCompile(`(?i)^\s*drop\s+table\s+(?:if\s+exists\s+)?(` + sqlIdentPattern + `)`)
	reTruncate  = regexp.MustCompile(`(?i)^\s*truncate\s+(?:table\s+)?(?:only\s+)?(` + sqlIdentPattern + `)`)

	reAlterTableHeader = regexp.MustCompile(`(?i)^\s*alter\s+table\s+(?:if\s+exists\s+)?(?:only\s+)?(` + sqlIdentPattern + `)\s+(.+)$`)
	reDropColumn       = regexp.MustCompile(`(?i)^drop\s+(column\s+)?(?:if\s+exists\s+)?("[^"]+"|[a-zA-Z_][a-zA-Z0-9_$]*)`)
	reAlterColumnType  = regexp.MustCompile(`(?i)^alter\s+(?:column\s+)?("[^"]+"|[a-zA-Z_][a-zA-Z0-9_$]*)\s+(?:set\s+data\s+)?type\s+`)
	reAddColumnPrefix  = regexp.MustCompile(`(?i)^add\s+(column\s+)?(?:if\s+not\s+exists\s+)?("[^"]+"|[a-zA-Z_][a-zA-Z0-9_$]*)\b`)
	reDefaultKeyword   = regexp.MustCompile(`(?i)\bdefault\b`)
	reNotNullKeyword   = regexp.MustCompile(`(?i)\bnot\s+null\b`)
	reAddConstraint    = regexp.MustCompile(`(?i)^add\s+(?:constraint\s+(?:"[^"]+"|[a-zA-Z_][a-zA-Z0-9_$]*)\b|(?:check|foreign\s+key)\b)`)
	reNotValidKeyword  = regexp.MustCompile(`(?i)\bnot\s+valid\b`)
	reUsingIndex       = regexp.MustCompile(`(?i)\busing\s+index\b`)

	reLockTable       = regexp.MustCompile(`(?i)^\s*lock\s+(?:table\s+)?(?:only\s+)?(` + sqlIdentPattern + `)`)
	reVacuumFull      = regexp.MustCompile(`(?i)^\s*vacuum\s+full\b`)
	reVacuumFullOpt   = regexp.MustCompile(`(?i)^\s*vacuum\s*\([^)]*\bfull\b[^)]*\)`)
	reVacuumTarget    = regexp.MustCompile(`(?i)^\s*vacuum\s+(?:\([^)]*\)\s*|full\s+(?:freeze\s+|verbose\s+|analyze\s+)*)(` + sqlIdentPattern + `)`)
	reClusterStmt     = regexp.MustCompile(`(?i)^\s*cluster\b`)
	reClusterTarget   = regexp.MustCompile(`(?i)^\s*cluster\s+(?:verbose\s+)?(` + sqlIdentPattern + `)`)
	rePGDurationToken = regexp.MustCompile(`(?i)^(\d+)(us|ms|s|min|m|h|d)?$`)
)

// nonColumnDropKeywords are keywords that can follow "ALTER TABLE t DROP ..." without dropping a column.
var nonColumnDropKeywords = map[string]struct{}{
	"constraint": {},
	"default":    {},
	"not":        {},
	"expression": {},
	"identity":   {},
	"inherit":    {},
	"statistics": {},
	"storage":    {},
	"replica":    {},
	"rule":       {},
	"trigger":    {},
	"policy":     {},
}

// nonColumnAddKeywords are keywords that can follow "ALTER TABLE t ADD ..." without adding a column.
var nonColumnAddKeywords = map[string]struct{}{
	"constraint": {},
	"check":      {},
	"foreign":    {},
	"primary":    {},
	"unique":     {},
	"exclude":    {},
	"like":       {},
	"generated":  {},
	"period":     {},
}

// ExtractStatements resolves the list of executable SQL statements from a VerifyMigrationRequest.
func ExtractStatements(req models.VerifyMigrationRequest) []string {
	var statements []string

	if len(req.Statements) > 0 {
		for _, s := range req.Statements {
			for _, part := range SplitSQLStatements(s) {
				statements = append(statements, part)
			}
		}
	}

	if strings.TrimSpace(req.SQL) != "" {
		statements = append(statements, SplitSQLStatements(req.SQL)...)
	}

	return statements
}

// SplitSQLStatements splits a SQL script into individual statements, respecting single quotes,
// double-quoted identifiers, dollar-quoted strings, line comments, and nested block comments.
func SplitSQLStatements(sql string) []string {
	var (
		statements []string
		buf        strings.Builder
		n          = len(sql)
		i          = 0
	)

	flush := func() {
		raw := strings.TrimSpace(buf.String())
		buf.Reset()

		if raw == "" {
			return
		}

		// Skip comment-only fragments.
		if strings.TrimSpace(maskSQLStringsAndStripComments(raw)) == "" {
			return
		}

		statements = append(statements, raw)
	}

	for i < n {
		ch := sql[i]

		// Line comment: -- ... \n
		if ch == '-' && i+1 < n && sql[i+1] == '-' {
			start := i
			i += 2

			for i < n && sql[i] != '\n' {
				i++
			}

			buf.WriteString(sql[start:i])
			continue
		}

		// Block comment (supports PostgreSQL nested /* ... */)
		if ch == '/' && i+1 < n && sql[i+1] == '*' {
			start := i
			i += 2
			depth := 1

			for i < n && depth > 0 {
				if sql[i] == '/' && i+1 < n && sql[i+1] == '*' {
					depth++
					i += 2
				} else if sql[i] == '*' && i+1 < n && sql[i+1] == '/' {
					depth--
					i += 2
				} else {
					i++
				}
			}

			buf.WriteString(sql[start:i])
			continue
		}

		// Single-quoted string literal
		if ch == '\'' {
			start := i
			i++

			for i < n {
				if sql[i] == '\'' {
					i++
					if i < n && sql[i] == '\'' {
						i++
						continue
					}

					break
				}

				i++
			}

			buf.WriteString(sql[start:i])
			continue
		}

		// Double-quoted identifier
		if ch == '"' {
			start := i
			i++

			for i < n {
				if sql[i] == '"' {
					i++
					if i < n && sql[i] == '"' {
						i++
						continue
					}

					break
				}

				i++
			}

			buf.WriteString(sql[start:i])
			continue
		}

		// Dollar-quoted string: $$...$$ or $tag$...$tag$
		if ch == '$' {
			if tag, ok := matchDollarTag(sql[i:]); ok {
				start := i
				i += len(tag)

				if endIdx := strings.Index(sql[i:], tag); endIdx >= 0 {
					i += endIdx + len(tag)
				} else {
					i = n
				}

				buf.WriteString(sql[start:i])
				continue
			}
		}

		if ch == ';' {
			flush()
			i++
			continue
		}

		buf.WriteByte(ch)
		i++
	}

	flush()

	return statements
}

func matchDollarTag(s string) (string, bool) {
	if len(s) < 2 || s[0] != '$' {
		return "", false
	}

	if s[1] == '$' {
		return "$$", true
	}

	if !isIdentStart(s[1]) {
		return "", false
	}

	for j := 2; j < len(s); j++ {
		if s[j] == '$' {
			return s[:j+1], true
		}

		if !isIdentPart(s[j]) {
			return "", false
		}
	}

	return "", false
}

func isIdentStart(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_'
}

func isIdentPart(b byte) bool {
	return isIdentStart(b) || (b >= '0' && b <= '9')
}

// maskSQLStringsAndStripComments removes SQL comments and replaces single-quoted string
// literal contents with empty quotes so keyword checks do not fire on comments or string data.
func maskSQLStringsAndStripComments(sql string) string {
	var (
		buf strings.Builder
		n   = len(sql)
		i   = 0
	)

	for i < n {
		ch := sql[i]

		if ch == '-' && i+1 < n && sql[i+1] == '-' {
			i += 2
			for i < n && sql[i] != '\n' {
				i++
			}

			buf.WriteByte(' ')
			continue
		}

		if ch == '/' && i+1 < n && sql[i+1] == '*' {
			i += 2
			depth := 1

			for i < n && depth > 0 {
				if sql[i] == '/' && i+1 < n && sql[i+1] == '*' {
					depth++
					i += 2
				} else if sql[i] == '*' && i+1 < n && sql[i+1] == '/' {
					depth--
					i += 2
				} else {
					i++
				}
			}

			buf.WriteByte(' ')
			continue
		}

		if ch == '\'' {
			i++
			for i < n {
				if sql[i] == '\'' {
					i++
					if i < n && sql[i] == '\'' {
						i++
						continue
					}

					break
				}

				i++
			}

			buf.WriteString("''")
			continue
		}

		if ch == '"' {
			start := i
			i++

			for i < n {
				if sql[i] == '"' {
					i++
					if i < n && sql[i] == '"' {
						i++
						continue
					}

					break
				}

				i++
			}

			buf.WriteString(sql[start:i])
			continue
		}

		if ch == '\n' || ch == '\r' || ch == '\t' {
			buf.WriteByte(' ')
		} else {
			buf.WriteByte(ch)
		}

		i++
	}

	return strings.TrimSpace(buf.String())
}

// AnalyzeMigrationSQL performs static hazard analysis on migration statements.
func AnalyzeMigrationSQL(statements []string, req models.VerifyMigrationRequest) []models.MigrationHazard {
	hazards := make([]models.MigrationHazard, 0)
	tempTables := make(map[string]struct{})

	dataLossSeverity := models.HazardSeverityWarning
	if req.ShouldFailOnDataLoss() {
		dataLossSeverity = models.HazardSeverityError
	}

	rewriteSeverity := models.HazardSeverityWarning
	if req.ShouldFailOnRewrite() {
		rewriteSeverity = models.HazardSeverityError
	}

	nonConcurrentSeverity := models.HazardSeverityWarning
	if req.ShouldFailOnNonConcurrentIndex() {
		nonConcurrentSeverity = models.HazardSeverityError
	}

	alterTypeSeverity := models.HazardSeverityWarning
	if req.ShouldFailOnDataLoss() || req.ShouldFailOnRewrite() {
		alterTypeSeverity = models.HazardSeverityError
	}

	for idx, raw := range statements {
		stmt := maskSQLStringsAndStripComments(raw)
		if stmt == "" {
			continue
		}

		// Track temporary tables created earlier in the migration so later statements on them are ignored.
		if m := reCreateTempTable.FindStringSubmatch(stmt); len(m) > 1 {
			tempTables[normalizeRelationKey(m[1])] = struct{}{}
			continue
		}

		// 1. CREATE [UNIQUE] INDEX without CONCURRENTLY
		if reCreateIndex.MatchString(stmt) && !reCreateIndexConcurrent.MatchString(stmt) {
			rel := ""
			if m := reCreateIndexOnTable.FindStringSubmatch(stmt); len(m) > 1 {
				rel = cleanRelationName(m[1])
			}

			if !isTempRelation(rel, tempTables) {
				isUnique := strings.Contains(strings.ToLower(reCreateIndex.FindString(stmt)), "unique")
				suggestion := "Use CREATE INDEX CONCURRENTLY to avoid blocking writes on the table."
				if isUnique {
					suggestion = "Use CREATE UNIQUE INDEX CONCURRENTLY to avoid blocking writes on the table."
				}

				hazards = append(hazards, models.MigrationHazard{
					Code:           HazardNonConcurrentIndex,
					Severity:       nonConcurrentSeverity,
					StatementIndex: idx,
					Relation:       rel,
					Message:        "Index creation without CONCURRENTLY acquires ShareLock and blocks writes for the full build.",
					Suggestion:     suggestion,
				})
			}

			continue
		}

		// 2. DROP TABLE
		if m := reDropTable.FindStringSubmatch(stmt); len(m) > 1 {
			rel := cleanRelationName(m[1])
			if !isTempRelation(rel, tempTables) {
				hazards = append(hazards, models.MigrationHazard{
					Code:           HazardDropTable,
					Severity:       dataLossSeverity,
					StatementIndex: idx,
					Relation:       rel,
					Message:        fmt.Sprintf("DROP TABLE on %s permanently deletes table data and acquires AccessExclusiveLock.", rel),
					Suggestion:     "Confirm no running application code reads or writes this table and consider renaming before dropping.",
				})
			}

			continue
		}

		// 3. TRUNCATE
		if m := reTruncate.FindStringSubmatch(stmt); len(m) > 1 {
			rel := cleanRelationName(m[1])
			if !isTempRelation(rel, tempTables) {
				hazards = append(hazards, models.MigrationHazard{
					Code:           HazardTruncateTable,
					Severity:       dataLossSeverity,
					StatementIndex: idx,
					Relation:       rel,
					Message:        fmt.Sprintf("TRUNCATE on %s removes all rows and acquires AccessExclusiveLock.", rel),
					Suggestion:     "Verify data removal is intentional; consider batched DELETE if online access is required.",
				})
			}

			continue
		}

		// 4. ALTER TABLE actions (DROP COLUMN, ALTER COLUMN TYPE, ADD COLUMN DEFAULT NOT NULL, ADD CONSTRAINT)
		if m := reAlterTableHeader.FindStringSubmatch(stmt); len(m) > 2 {
			rel := cleanRelationName(m[1])
			if isTempRelation(rel, tempTables) {
				continue
			}

			actions := splitTopLevelCommas(m[2])
			for _, action := range actions {
				action = strings.TrimSpace(action)
				if action == "" {
					continue
				}

				// DROP COLUMN
				if dm := reDropColumn.FindStringSubmatch(action); len(dm) > 2 {
					hasColumnKw := strings.TrimSpace(dm[1]) != ""
					colName := cleanIdent(dm[2])
					if hasColumnKw || !isNonColumnDropKeyword(colName) {
						hazards = append(hazards, models.MigrationHazard{
							Code:           HazardDropColumn,
							Severity:       dataLossSeverity,
							StatementIndex: idx,
							Relation:       rel,
							Message:        fmt.Sprintf("Dropping column %s on %s causes irreversible data loss.", colName, rel),
							Suggestion:     "Stop reading and writing the column in application code before dropping it.",
						})
					}
				}

				// ALTER COLUMN ... TYPE
				if tm := reAlterColumnType.FindStringSubmatch(action); len(tm) > 1 {
					colName := cleanIdent(tm[1])
					hazards = append(hazards, models.MigrationHazard{
						Code:           HazardAlterColumnType,
						Severity:       alterTypeSeverity,
						StatementIndex: idx,
						Relation:       rel,
						Message:        fmt.Sprintf("Altering column %s type on %s may rewrite the table under AccessExclusiveLock or narrow existing values.", colName, rel),
						Suggestion:     "Consider adding a new column, backfilling in batches, and swapping columns.",
					})
				}

				// ADD COLUMN ... DEFAULT ... NOT NULL
				if am := reAddColumnPrefix.FindStringSubmatch(action); len(am) > 2 {
					hasColumnKw := strings.TrimSpace(am[1]) != ""
					colName := cleanIdent(am[2])
					if (hasColumnKw || !isNonColumnAddKeyword(colName)) &&
						reDefaultKeyword.MatchString(action) &&
						reNotNullKeyword.MatchString(action) {
						hazards = append(hazards, models.MigrationHazard{
							Code:           HazardAddColumnDefaultNotNull,
							Severity:       models.HazardSeverityWarning,
							StatementIndex: idx,
							Relation:       rel,
							Message:        fmt.Sprintf("Adding NOT NULL column %s with a DEFAULT on %s rewrites the table if the default is volatile (or on PostgreSQL < 11).", colName, rel),
							Suggestion:     "Verify the DEFAULT expression is non-volatile, or add the column nullable, backfill in batches, and validate a NOT NULL constraint.",
						})
					}
				}

				// ADD CONSTRAINT without NOT VALID (or USING INDEX)
				if reAddConstraint.MatchString(action) &&
					!reNotValidKeyword.MatchString(action) &&
					!reUsingIndex.MatchString(action) {
					hazards = append(hazards, models.MigrationHazard{
						Code:           HazardAddConstraintWithoutNotV,
						Severity:       models.HazardSeverityWarning,
						StatementIndex: idx,
						Relation:       rel,
						Message:        fmt.Sprintf("Adding a constraint on %s without NOT VALID scans the table while holding a heavy lock.", rel),
						Suggestion:     "Add the constraint with NOT VALID and validate it separately with ALTER TABLE ... VALIDATE CONSTRAINT.",
					})
				}
			}

			continue
		}

		// 5. LOCK TABLE
		if m := reLockTable.FindStringSubmatch(stmt); len(m) > 1 {
			rel := cleanRelationName(m[1])
			hazards = append(hazards, models.MigrationHazard{
				Code:           HazardLockTable,
				Severity:       models.HazardSeverityWarning,
				StatementIndex: idx,
				Relation:       rel,
				Message:        fmt.Sprintf("Explicit LOCK TABLE on %s blocks concurrent queries (defaults to AccessExclusiveLock).", rel),
				Suggestion:     "Avoid explicit table locks or ensure lock_timeout is short and lock mode is minimal.",
			})

			continue
		}

		// 6. VACUUM FULL
		if reVacuumFull.MatchString(stmt) || reVacuumFullOpt.MatchString(stmt) {
			rel := ""
			if m := reVacuumTarget.FindStringSubmatch(stmt); len(m) > 1 {
				rel = cleanRelationName(m[1])
			}

			hazards = append(hazards, models.MigrationHazard{
				Code:           HazardVacuumFull,
				Severity:       rewriteSeverity,
				StatementIndex: idx,
				Relation:       rel,
				Message:        "VACUUM FULL rewrites the table under AccessExclusiveLock and blocks all reads and writes.",
				Suggestion:     "Use regular VACUUM or pg_repack for online table compaction.",
			})

			continue
		}

		// 7. CLUSTER
		if reClusterStmt.MatchString(stmt) {
			rel := ""
			if m := reClusterTarget.FindStringSubmatch(stmt); len(m) > 1 {
				rel = cleanRelationName(m[1])
			}

			hazards = append(hazards, models.MigrationHazard{
				Code:           HazardClusterTable,
				Severity:       rewriteSeverity,
				StatementIndex: idx,
				Relation:       rel,
				Message:        "CLUSTER rewrites the table under AccessExclusiveLock and blocks all reads and writes.",
				Suggestion:     "Use pg_repack instead of CLUSTER on production tables.",
			})
		}
	}

	return hazards
}

// ParsePGTimeout parses a duration string (supporting Go syntax like "2s", "5m", "500ms"
// and PostgreSQL syntax like "5min", "1d", or plain integer milliseconds) and returns
// a safe PostgreSQL GUC value in milliseconds (e.g. "2000ms") along with its time.Duration.
func ParsePGTimeout(raw string) (string, time.Duration, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", 0, fmt.Errorf("timeout value cannot be empty")
	}

	if d, err := time.ParseDuration(trimmed); err == nil {
		if d < 0 {
			return "", 0, fmt.Errorf("timeout %q cannot be negative", raw)
		}

		if d == 0 {
			return "0", 0, nil
		}

		ms := d.Milliseconds()
		if ms == 0 {
			ms = 1
		}

		return fmt.Sprintf("%dms", ms), d, nil
	}

	m := rePGDurationToken.FindStringSubmatch(trimmed)
	if len(m) != 3 {
		return "", 0, fmt.Errorf("invalid timeout %q", raw)
	}

	val, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil || val < 0 {
		return "", 0, fmt.Errorf("invalid timeout %q", raw)
	}

	unit := strings.ToLower(m[2])
	var d time.Duration

	switch unit {
	case "", "ms":
		d = time.Duration(val) * time.Millisecond
	case "us":
		d = time.Duration(val) * time.Microsecond
	case "s":
		d = time.Duration(val) * time.Second
	case "m", "min":
		d = time.Duration(val) * time.Minute
	case "h":
		d = time.Duration(val) * time.Hour
	case "d":
		d = time.Duration(val) * 24 * time.Hour
	default:
		return "", 0, fmt.Errorf("invalid timeout unit in %q", raw)
	}

	if d == 0 {
		return "0", 0, nil
	}

	ms := d.Milliseconds()
	if ms == 0 {
		ms = 1
	}

	return fmt.Sprintf("%dms", ms), d, nil
}

func splitTopLevelCommas(s string) []string {
	var (
		parts []string
		start = 0
		depth = 0
	)

	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '(':
			depth++
		case ')':
			if depth > 0 {
				depth--
			}
		case '"':
			i++
			for i < len(s) {
				if s[i] == '"' {
					if i+1 < len(s) && s[i+1] == '"' {
						i += 2
						continue
					}

					break
				}

				i++
			}
		case ',':
			if depth == 0 {
				parts = append(parts, s[start:i])
				start = i + 1
			}
		}
	}

	parts = append(parts, s[start:])

	return parts
}

func cleanIdent(ident string) string {
	ident = strings.TrimSpace(ident)
	if len(ident) >= 2 && ident[0] == '"' && ident[len(ident)-1] == '"' {
		return strings.ReplaceAll(ident[1:len(ident)-1], `""`, `"`)
	}

	return ident
}

func cleanRelationName(rel string) string {
	parts := strings.Split(strings.TrimSpace(rel), ".")
	for i := range parts {
		parts[i] = cleanIdent(parts[i])
	}

	return strings.Join(parts, ".")
}

func normalizeRelationKey(rel string) string {
	cleaned := strings.ToLower(cleanRelationName(rel))
	if idx := strings.LastIndex(cleaned, "."); idx >= 0 {
		return cleaned[idx+1:]
	}

	return cleaned
}

func isTempRelation(rel string, tempTables map[string]struct{}) bool {
	if rel == "" {
		return false
	}

	lower := strings.ToLower(rel)
	if strings.HasPrefix(lower, "pg_temp.") || strings.HasPrefix(lower, "pg_temp_") {
		return true
	}

	_, ok := tempTables[normalizeRelationKey(rel)]
	return ok
}

func isNonColumnDropKeyword(ident string) bool {
	_, ok := nonColumnDropKeywords[strings.ToLower(ident)]
	return ok
}

func isNonColumnAddKeyword(ident string) bool {
	_, ok := nonColumnAddKeywords[strings.ToLower(ident)]
	return ok
}
