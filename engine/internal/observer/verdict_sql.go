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
	HazardDeleteWithoutWhere        = "DELETE_WITHOUT_WHERE"
	HazardUpdateWithoutWhere        = "UPDATE_WITHOUT_WHERE"
	HazardAlterColumnType           = "ALTER_COLUMN_TYPE"
	HazardAddColumnDefaultNotNull   = "ADD_COLUMN_DEFAULT_NOT_NULL"
	HazardAddConstraintWithoutNotV  = "ADD_CONSTRAINT_WITHOUT_NOT_VALID"
	HazardLockTable                 = "LOCK_TABLE"
	HazardVacuumFull                = "VACUUM_FULL"
	HazardClusterTable              = "CLUSTER_TABLE"
	HazardTableRewrite              = "TABLE_REWRITE"
	HazardLockDurationExceeded      = "LOCK_DURATION_EXCEEDED"
	HazardInvalidConstraintDetected = "INVALID_CONSTRAINT"
	HazardPostCheckFailed           = "POST_CHECK_FAILED"
	HazardOpenTransaction           = "OPEN_TRANSACTION"
	HazardCloneResetFailed          = "CLONE_RESET_FAILED"
)

const (
	sqlIdentPattern = `(?:(?:"[^"]+"|[a-zA-Z_][a-zA-Z0-9_$]*)\.)?(?:"[^"]+"|[a-zA-Z_][a-zA-Z0-9_$]*)`

	defaultSchemaName = "public"

	twoCharTokenLen      = 2
	minQuotedIdentLen    = 2
	minSubmatchOneGroup  = 2
	minSubmatchTwoGroups = 3
	durationMatchGroups  = 3
	hoursPerDay          = 24

	blockKindAtomic = "atomic"
	blockKindCase   = "case"
)

var (
	reCreateTempTable = regexp.MustCompile(
		`(?i)^\s*create\s+(?:(?:local|global)\s+)?(?:temp|temporary)\s+table\s+(?:if\s+not\s+exists\s+)?(` +
			sqlIdentPattern + `)`,
	)
	reCreateTable = regexp.MustCompile(
		`(?i)^\s*create\s+(?:unlogged\s+)?table\s+(?:if\s+not\s+exists\s+)?(` + sqlIdentPattern + `)`,
	)

	reCreateIndex           = regexp.MustCompile(`(?i)^\s*create\s+(unique\s+)?index\b`)
	reCreateIndexConcurrent = regexp.MustCompile(`(?i)^\s*create\s+(?:unique\s+)?index\s+concurrently\b`)
	reCreateIndexOnTable    = regexp.MustCompile(`(?i)\bon\s+(?:only\s+)?(` + sqlIdentPattern + `)`)

	reDropTable = regexp.MustCompile(`(?i)^\s*drop\s+table\s+(?:if\s+exists\s+)?(` + sqlIdentPattern + `)`)
	reTruncate  = regexp.MustCompile(`(?i)^\s*truncate\s+(?:table\s+)?(?:only\s+)?(` + sqlIdentPattern + `)`)

	reAlterTableHeader = regexp.MustCompile(
		`(?i)^\s*alter\s+table\s+(?:if\s+exists\s+)?(?:only\s+)?(` + sqlIdentPattern + `)\s+(.+)$`,
	)
	reDropColumn = regexp.MustCompile(
		`(?i)^drop\s+(column\s+)?(?:if\s+exists\s+)?("[^"]+"|[a-zA-Z_][a-zA-Z0-9_$]*)`,
	)
	reAlterColumnType = regexp.MustCompile(
		`(?i)^alter\s+(?:column\s+)?("[^"]+"|[a-zA-Z_][a-zA-Z0-9_$]*)\s+(?:set\s+data\s+)?type\s+`,
	)
	reAddColumnPrefix = regexp.MustCompile(
		`(?i)^add\s+(column\s+)?(?:if\s+not\s+exists\s+)?("[^"]+"|[a-zA-Z_][a-zA-Z0-9_$]*)\b`,
	)
	reDefaultKeyword = regexp.MustCompile(`(?i)\bdefault\b`)
	reNotNullKeyword = regexp.MustCompile(`(?i)\bnot\s+null\b`)
	reAddConstraint  = regexp.MustCompile(
		`(?i)^add\s+(?:constraint\s+(?:"[^"]+"|[a-zA-Z_][a-zA-Z0-9_$]*)\b|(?:check|foreign\s+key)\b)`,
	)
	reNotValidKeyword = regexp.MustCompile(`(?i)\bnot\s+valid\b`)
	reUsingIndex      = regexp.MustCompile(`(?i)\busing\s+index\b`)

	reLockTable     = regexp.MustCompile(`(?i)^\s*lock\s+(?:table\s+)?(?:only\s+)?(` + sqlIdentPattern + `)`)
	reVacuumFull    = regexp.MustCompile(`(?i)^\s*vacuum\s+full\b`)
	reVacuumFullOpt = regexp.MustCompile(`(?i)^\s*vacuum\s*\([^)]*\bfull\b[^)]*\)`)
	reVacuumTarget  = regexp.MustCompile(
		`(?i)^\s*vacuum\s+(?:\([^)]*\)\s*|full\s+(?:freeze\s+|verbose\s+|analyze\s+)*)(` + sqlIdentPattern + `)`,
	)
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

	for _, s := range req.Statements {
		statements = append(statements, SplitSQLStatements(s)...)
	}

	if strings.TrimSpace(req.SQL) != "" {
		statements = append(statements, SplitSQLStatements(req.SQL)...)
	}

	return statements
}

// SplitSQLStatements splits a SQL script into individual statements, respecting single quotes,
// PostgreSQL E'...' escape strings, double-quoted identifiers, dollar-quoted strings,
// BEGIN ATOMIC ... END function bodies, line comments, and nested block comments.
func SplitSQLStatements(sql string) []string {
	var (
		statements       []string
		buf              strings.Builder
		blockStack       []string
		beginAtomicDepth int
		prevWord         string
		n                = len(sql)
		i                = 0
	)

	flush := func() {
		raw := strings.TrimSpace(buf.String())
		buf.Reset()

		prevWord = ""

		if raw == "" {
			return
		}

		// skip comment-only fragments.
		if strings.TrimSpace(maskSQLStringsAndStripComments(raw)) == "" {
			return
		}

		statements = append(statements, raw)
	}

	for i < n {
		ch := sql[i]

		// line comment: -- ... \n
		if ch == '-' && i+1 < n && sql[i+1] == '-' {
			next := scanLineComment(sql, i)
			buf.WriteString(sql[i:next])
			i = next

			continue
		}

		// block comment (supports nested /* ... */)
		if ch == '/' && i+1 < n && sql[i+1] == '*' {
			next := scanBlockComment(sql, i)
			buf.WriteString(sql[i:next])
			i = next

			continue
		}

		// escape string literal: E'...' or e'...'
		if isEscapeStringStart(sql, i) {
			next := scanSingleQuotedString(sql, i+1, true)
			buf.WriteString(sql[i:next])

			prevWord = ""
			i = next

			continue
		}

		// standard single-quoted string literal
		if ch == '\'' {
			next := scanSingleQuotedString(sql, i, false)
			buf.WriteString(sql[i:next])

			prevWord = ""
			i = next

			continue
		}

		// double-quoted identifier
		if ch == '"' {
			next := scanDoubleQuotedIdent(sql, i)
			buf.WriteString(sql[i:next])

			prevWord = ""
			i = next

			continue
		}

		// dollar-quoted string: $$...$$ or $tag$...$tag$
		if ch == '$' {
			if next, ok := scanDollarQuotedString(sql, i); ok {
				buf.WriteString(sql[i:next])

				prevWord = ""
				i = next

				continue
			}
		}

		// identifier or keyword token: track BEGIN ATOMIC ... END nesting
		if isIdentStart(ch) {
			next := scanWord(sql, i)
			word := strings.ToLower(sql[i:next])
			buf.WriteString(sql[i:next])

			blockStack, beginAtomicDepth = updateAtomicBlockState(blockStack, beginAtomicDepth, prevWord, word)
			prevWord = word
			i = next

			continue
		}

		if ch == ';' {
			if beginAtomicDepth == 0 {
				flush()

				i++

				continue
			}

			prevWord = ""

			buf.WriteByte(ch)

			i++

			continue
		}

		if !isASCIIWhitespace(ch) {
			prevWord = ""
		}

		buf.WriteByte(ch)

		i++
	}

	flush()

	return statements
}

func updateAtomicBlockState(stack []string, atomicDepth int, prevWord, word string) ([]string, int) {
	switch {
	case prevWord == "begin" && word == blockKindAtomic:
		return append(stack, blockKindAtomic), atomicDepth + 1

	case atomicDepth > 0 && word == blockKindCase:
		return append(stack, blockKindCase), atomicDepth

	case len(stack) > 0 && word == "end":
		top := stack[len(stack)-1]
		stack = stack[:len(stack)-1]

		if top == blockKindAtomic && atomicDepth > 0 {
			atomicDepth--
		}

		return stack, atomicDepth
	}

	return stack, atomicDepth
}

func scanLineComment(sql string, start int) int {
	i := start + twoCharTokenLen
	n := len(sql)

	for i < n && sql[i] != '\n' {
		i++
	}

	return i
}

func scanBlockComment(sql string, start int) int {
	i := start + twoCharTokenLen
	n := len(sql)
	depth := 1

	for i < n && depth > 0 {
		switch {
		case sql[i] == '/' && i+1 < n && sql[i+1] == '*':
			depth++
			i += twoCharTokenLen

		case sql[i] == '*' && i+1 < n && sql[i+1] == '/':
			depth--
			i += twoCharTokenLen

		default:
			i++
		}
	}

	return i
}

func isEscapeStringStart(sql string, idx int) bool {
	if idx+1 >= len(sql) {
		return false
	}

	if sql[idx] != 'E' && sql[idx] != 'e' {
		return false
	}

	if sql[idx+1] != '\'' {
		return false
	}

	if idx > 0 && isIdentPart(sql[idx-1]) {
		return false
	}

	return true
}

func scanSingleQuotedString(sql string, quoteIdx int, allowBackslash bool) int {
	n := len(sql)
	i := quoteIdx + 1

	for i < n {
		if allowBackslash && sql[i] == '\\' {
			if i+1 < n {
				i += twoCharTokenLen

				continue
			}

			return n
		}

		if sql[i] == '\'' {
			i++

			if i < n && sql[i] == '\'' {
				i++

				continue
			}

			return i
		}

		i++
	}

	return i
}

func scanDoubleQuotedIdent(sql string, quoteIdx int) int {
	n := len(sql)
	i := quoteIdx + 1

	for i < n {
		if sql[i] == '"' {
			i++

			if i < n && sql[i] == '"' {
				i++

				continue
			}

			return i
		}

		i++
	}

	return i
}

func scanDollarQuotedString(sql string, start int) (int, bool) {
	tag, ok := matchDollarTag(sql[start:])
	if !ok {
		return start, false
	}

	i := start + len(tag)

	if endIdx := strings.Index(sql[i:], tag); endIdx >= 0 {
		return i + endIdx + len(tag), true
	}

	return len(sql), true
}

func scanWord(sql string, start int) int {
	i := start + 1
	n := len(sql)

	for i < n && isIdentPart(sql[i]) {
		i++
	}

	return i
}

func isASCIIWhitespace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r'
}

func matchDollarTag(s string) (string, bool) {
	if len(s) < twoCharTokenLen || s[0] != '$' {
		return "", false
	}

	if s[1] == '$' {
		return "$$", true
	}

	if !isIdentStart(s[1]) {
		return "", false
	}

	for j := twoCharTokenLen; j < len(s); j++ {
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
			i = scanLineComment(sql, i)

			buf.WriteByte(' ')

			continue
		}

		if ch == '/' && i+1 < n && sql[i+1] == '*' {
			i = scanBlockComment(sql, i)

			buf.WriteByte(' ')

			continue
		}

		if isEscapeStringStart(sql, i) {
			i = scanSingleQuotedString(sql, i+1, true)

			buf.WriteString("''")

			continue
		}

		if ch == '\'' {
			i = scanSingleQuotedString(sql, i, false)

			buf.WriteString("''")

			continue
		}

		if ch == '"' {
			next := scanDoubleQuotedIdent(sql, i)
			buf.WriteString(sql[i:next])
			i = next

			continue
		}

		switch ch {
		case '\n', '\r', '\t':
			buf.WriteByte(' ')
		default:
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
	createdTables := make(map[string]struct{})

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

		// track temporary tables created earlier in the migration so later statements on them are ignored.
		if m := reCreateTempTable.FindStringSubmatch(stmt); len(m) >= minSubmatchOneGroup {
			tempTables[normalizeTempTableKey(m[1])] = struct{}{}

			continue
		}

		// track permanent tables created in the same migration so index builds on them are non-blocking.
		if m := reCreateTable.FindStringSubmatch(stmt); len(m) >= minSubmatchOneGroup {
			createdTables[canonicalTableKey(m[1])] = struct{}{}

			continue
		}

		// 1. CREATE [UNIQUE] INDEX without CONCURRENTLY.
		if reCreateIndex.MatchString(stmt) && !reCreateIndexConcurrent.MatchString(stmt) {
			if h, ok := checkNonConcurrentIndex(stmt, idx, nonConcurrentSeverity, tempTables, createdTables); ok {
				hazards = append(hazards, h)
			}

			continue
		}

		// 2. DROP TABLE.
		if m := reDropTable.FindStringSubmatch(stmt); len(m) >= minSubmatchOneGroup {
			if !isTempRelation(m[1], tempTables) {
				rel := cleanRelationName(m[1])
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

		// 3. TRUNCATE.
		if m := reTruncate.FindStringSubmatch(stmt); len(m) >= minSubmatchOneGroup {
			if !isTempRelation(m[1], tempTables) {
				rel := cleanRelationName(m[1])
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

		// 4. ALTER TABLE actions.
		if m := reAlterTableHeader.FindStringSubmatch(stmt); len(m) >= minSubmatchTwoGroups {
			if !isTempRelation(m[1], tempTables) {
				rel := cleanRelationName(m[1])
				hazards = append(hazards, analyzeAlterTableActions(
					m[2], idx, rel, dataLossSeverity, alterTypeSeverity,
				)...)
			}

			continue
		}

		// 5. LOCK TABLE.
		if m := reLockTable.FindStringSubmatch(stmt); len(m) >= minSubmatchOneGroup {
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

		// 6. VACUUM FULL.
		if reVacuumFull.MatchString(stmt) || reVacuumFullOpt.MatchString(stmt) {
			rel := ""
			if m := reVacuumTarget.FindStringSubmatch(stmt); len(m) >= minSubmatchOneGroup {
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

		// 7. CLUSTER.
		if reClusterStmt.MatchString(stmt) {
			rel := ""
			if m := reClusterTarget.FindStringSubmatch(stmt); len(m) >= minSubmatchOneGroup {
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

			continue
		}

		// 8. DELETE or UPDATE without WHERE, as the statement itself or in a data-modifying CTE.
		hazards = append(hazards, checkUnboundedDML(stmt, idx, dataLossSeverity, tempTables, createdTables)...)
	}

	return hazards
}

func checkNonConcurrentIndex(
	stmt string,
	idx int,
	defaultSeverity string,
	tempTables map[string]struct{},
	createdTables map[string]struct{},
) (models.MigrationHazard, bool) {
	rawRel := ""
	if m := reCreateIndexOnTable.FindStringSubmatch(stmt); len(m) >= minSubmatchOneGroup {
		rawRel = m[1]
	}

	if isTempRelation(rawRel, tempTables) {
		return models.MigrationHazard{}, false
	}

	rel := cleanRelationName(rawRel)

	if isCreatedInMigration(rawRel, createdTables) {
		return models.MigrationHazard{
			Code:           HazardNonConcurrentIndex,
			Severity:       models.HazardSeverityInfo,
			StatementIndex: idx,
			Relation:       rel,
			Message:        "Index creation without CONCURRENTLY on table created in the same migration does not block live traffic.",
		}, true
	}

	isUnique := strings.Contains(strings.ToLower(reCreateIndex.FindString(stmt)), "unique")

	suggestion := "Use CREATE INDEX CONCURRENTLY to avoid blocking writes on the table."
	if isUnique {
		suggestion = "Use CREATE UNIQUE INDEX CONCURRENTLY to avoid blocking writes on the table."
	}

	return models.MigrationHazard{
		Code:           HazardNonConcurrentIndex,
		Severity:       defaultSeverity,
		StatementIndex: idx,
		Relation:       rel,
		Message:        "Index creation without CONCURRENTLY acquires ShareLock and blocks writes for the full build.",
		Suggestion:     suggestion,
	}, true
}

func analyzeAlterTableActions(
	actionsClause string,
	idx int,
	rel string,
	dataLossSeverity string,
	alterTypeSeverity string,
) []models.MigrationHazard {
	hazards := make([]models.MigrationHazard, 0)

	for _, action := range splitTopLevelCommas(actionsClause) {
		action = strings.TrimSpace(action)
		if action == "" {
			continue
		}

		// DROP COLUMN.
		if dm := reDropColumn.FindStringSubmatch(action); len(dm) >= minSubmatchTwoGroups {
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

		// ALTER COLUMN ... TYPE.
		if tm := reAlterColumnType.FindStringSubmatch(action); len(tm) >= minSubmatchOneGroup {
			colName := cleanIdent(tm[1])
			msg := fmt.Sprintf(
				"Altering column %s type on %s may rewrite the table under AccessExclusiveLock or narrow existing values.",
				colName, rel,
			)

			hazards = append(hazards, models.MigrationHazard{
				Code:           HazardAlterColumnType,
				Severity:       alterTypeSeverity,
				StatementIndex: idx,
				Relation:       rel,
				Message:        msg,
				Suggestion:     "Consider adding a new column, backfilling in batches, and swapping columns.",
			})
		}

		// ADD COLUMN ... DEFAULT ... NOT NULL.
		if am := reAddColumnPrefix.FindStringSubmatch(action); len(am) >= minSubmatchTwoGroups {
			hasColumnKw := strings.TrimSpace(am[1]) != ""
			colName := cleanIdent(am[2])

			if (hasColumnKw || !isNonColumnAddKeyword(colName)) &&
				reDefaultKeyword.MatchString(action) &&
				reNotNullKeyword.MatchString(action) {
				msg := fmt.Sprintf(
					"Adding NOT NULL column %s with a DEFAULT on %s rewrites the table if the default is volatile (or on PG < 11).",
					colName, rel,
				)
				suggestion := "Verify the DEFAULT expression is non-volatile, " +
					"or add the column nullable, backfill in batches, and validate a NOT NULL constraint."

				hazards = append(hazards, models.MigrationHazard{
					Code:           HazardAddColumnDefaultNotNull,
					Severity:       models.HazardSeverityWarning,
					StatementIndex: idx,
					Relation:       rel,
					Message:        msg,
					Suggestion:     suggestion,
				})
			}
		}

		// ADD CONSTRAINT without NOT VALID (or USING INDEX).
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

		return formatPGTimeout(d), d, nil
	}

	m := rePGDurationToken.FindStringSubmatch(trimmed)
	if len(m) != durationMatchGroups {
		return "", 0, fmt.Errorf("invalid timeout %q", raw)
	}

	val, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil || val < 0 {
		return "", 0, fmt.Errorf("invalid timeout %q", raw)
	}

	var d time.Duration

	switch strings.ToLower(m[2]) {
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
		d = time.Duration(val) * hoursPerDay * time.Hour
	default:
		return "", 0, fmt.Errorf("invalid timeout unit in %q", raw)
	}

	return formatPGTimeout(d), d, nil
}

func formatPGTimeout(d time.Duration) string {
	if d == 0 {
		return "0"
	}

	ms := d.Milliseconds()
	if ms == 0 {
		ms = 1
	}

	return fmt.Sprintf("%dms", ms)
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
			i = scanDoubleQuotedIdent(s, i) - 1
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
	if len(ident) >= minQuotedIdentLen && ident[0] == '"' && ident[len(ident)-1] == '"' {
		return strings.ReplaceAll(ident[1:len(ident)-1], `""`, `"`)
	}

	return ident
}

func normalizeIdentPart(ident string) string {
	ident = strings.TrimSpace(ident)
	if len(ident) >= minQuotedIdentLen && ident[0] == '"' && ident[len(ident)-1] == '"' {
		return strings.ReplaceAll(ident[1:len(ident)-1], `""`, `"`)
	}

	return strings.ToLower(ident)
}

func splitRelationParts(rel string) (string, string) {
	rel = strings.TrimSpace(rel)
	if rel == "" {
		return "", ""
	}

	inQuote := false

	for i := 0; i < len(rel); i++ {
		switch rel[i] {
		case '"':
			if inQuote && i+1 < len(rel) && rel[i+1] == '"' {
				i++

				continue
			}

			inQuote = !inQuote

		case '.':
			if !inQuote {
				return rel[:i], rel[i+1:]
			}
		}
	}

	return "", rel
}

func cleanRelationName(rel string) string {
	schema, table := splitRelationParts(rel)
	if schema == "" {
		return cleanIdent(table)
	}

	return cleanIdent(schema) + "." + cleanIdent(table)
}

func normalizeTempTableKey(rel string) string {
	_, table := splitRelationParts(rel)

	return normalizeIdentPart(table)
}

func canonicalTableKey(rel string) string {
	schema, table := splitRelationParts(rel)
	normTable := normalizeIdentPart(table)

	if schema == "" {
		return defaultSchemaName + "." + normTable
	}

	return normalizeIdentPart(schema) + "." + normTable
}

func isTempRelation(rel string, tempTables map[string]struct{}) bool {
	if strings.TrimSpace(rel) == "" {
		return false
	}

	schema, table := splitRelationParts(rel)
	normSchema := normalizeIdentPart(schema)

	if normSchema == "pg_temp" || strings.HasPrefix(normSchema, "pg_temp_") {
		return true
	}

	// a relation explicitly qualified with a non-temp schema cannot refer to a session temp table.
	if normSchema != "" {
		return false
	}

	_, ok := tempTables[normalizeIdentPart(table)]

	return ok
}

func isCreatedInMigration(rel string, createdTables map[string]struct{}) bool {
	if strings.TrimSpace(rel) == "" {
		return false
	}

	_, ok := createdTables[canonicalTableKey(rel)]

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
