/*
2026 © Postgres.ai
*/

package upgrade

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const (
	// ExitCodeOK means no corruption and no major plan regression.
	ExitCodeOK = 0
	// ExitCodeRegression means amcheck found corruption or a plan regressed badly.
	ExitCodeRegression = 4

	listBTreeIndexesSQL = `select c.oid::text, n.nspname::text, t.relname::text, c.relname::text
from pg_index i
join pg_class c on c.oid = i.indexrelid
join pg_class t on t.oid = i.indrelid
join pg_namespace n on n.oid = c.relnamespace
join pg_am am on am.oid = c.relam
where am.amname = 'btree'
  and c.relkind = 'i'
  and c.relpersistence <> 't'
  and i.indisvalid
  and i.indisready
order by n.nspname, t.relname, c.relname`

	beginReadOnlySQL = "begin transaction read only"
	rollbackSQL      = "rollback"
)

// PGExecutor runs SQL against one clone. QueryStrings returns every column in text form.
type PGExecutor interface {
	Exec(ctx context.Context, sql string, args ...any) error
	QueryStrings(ctx context.Context, sql string, args ...any) ([][]string, error)
}

// RepresentativeQuery is one query replayed on both clones with bound parameters.
type RepresentativeQuery struct {
	QueryID string   `json:"queryId"`
	Query   string   `json:"query"`
	Params  []string `json:"params,omitempty"`
}

// Thresholds grade plan differences. Ratios are upgraded over baseline.
type Thresholds struct {
	MajorRatio     float64
	MinorRatio     float64
	ImprovedRatio  float64
	MinTimeDeltaMs float64
	MinBufferDelta int64
}

// DefaultThresholds are used when a Verifier carries none.
//
//nolint:mnd // documented defaults
var DefaultThresholds = Thresholds{
	MajorRatio:     2,
	MinorRatio:     1.2,
	ImprovedRatio:  0.8,
	MinTimeDeltaMs: 1,
	MinBufferDelta: 100,
}

// VerifyInput describes one verification run.
type VerifyInput struct {
	CloneID         string
	BaselineCloneID string
	Database        string
	SourceVersion   int
	TargetVersion   int
	GlibcChanged    bool
	// ParentCheck runs bt_index_parent_check, which also verifies parent/child invariants but
	// takes a share lock on each table.
	ParentCheck bool
	SkipAmcheck bool
	Queries     []RepresentativeQuery
}

// Verifier checks an upgraded clone for index corruption and plan regressions.
type Verifier struct {
	Thresholds Thresholds
	// Now is the clock; it is injectable so durations are deterministic in tests.
	Now func() time.Time
}

// Verify runs reindex (when glibc changed), amcheck and the side-by-side plan comparison.
// baseline may be nil, in which case no plans are compared.
func (v *Verifier) Verify(ctx context.Context, in VerifyInput, upgraded, baseline PGExecutor) (models.UpgradeVerificationReport, error) {
	report := models.UpgradeVerificationReport{
		CloneID:         in.CloneID,
		BaselineCloneID: in.BaselineCloneID,
		SourceVersion:   in.SourceVersion,
		TargetVersion:   in.TargetVersion,
		GlibcChanged:    in.GlibcChanged,
		PlanRegressions: []models.QueryPlanComparison{},
	}

	if upgraded == nil {
		return report, errors.New("no connection to the upgraded clone")
	}

	if !in.SkipAmcheck {
		res, err := v.Amcheck(ctx, upgraded, in)
		if err != nil {
			return report, err
		}

		report.Amcheck = &res
	}

	if baseline != nil && len(in.Queries) > 0 {
		comparisons, err := v.ComparePlans(ctx, in.Queries, baseline, upgraded)
		if err != nil {
			return report, err
		}

		report.PlanRegressions = comparisons
	}

	report.HasRegressions = hasMajorProblem(report)
	if report.HasRegressions {
		report.ExitCode = ExitCodeRegression
	}

	return report, nil
}

func hasMajorProblem(r models.UpgradeVerificationReport) bool {
	if r.Amcheck != nil && len(r.Amcheck.CorruptedIndexes) > 0 {
		return true
	}

	for _, c := range r.PlanRegressions {
		if c.RegressionSeverity == models.RegressionMajor {
			return true
		}
	}

	return false
}

func (v *Verifier) now() time.Time {
	if v.Now != nil {
		return v.Now()
	}

	return time.Now()
}

// Amcheck rebuilds indexes when glibc changed and then checks every valid B-tree index.
// Corruption findings are collected; only failures to run the check at all are errors.
func (v *Verifier) Amcheck(ctx context.Context, db PGExecutor, in VerifyInput) (models.AmcheckResult, error) {
	started := v.now()
	res := models.AmcheckResult{Database: in.Database, CorruptedIndexes: []models.AmcheckFinding{}}

	if in.GlibcChanged {
		if err := Reindex(ctx, db, in.Database); err != nil {
			return res, err
		}

		res.ReindexExecuted = true
	}

	if err := db.Exec(ctx, "create extension if not exists amcheck"); err != nil {
		return res, fmt.Errorf("failed to create extension amcheck: %w", err)
	}

	rows, err := db.QueryStrings(ctx, listBTreeIndexesSQL)
	if err != nil {
		return res, fmt.Errorf("failed to list btree indexes: %w", err)
	}

	check := "select bt_index_check($1::oid::regclass, true)"
	if in.ParentCheck {
		check = "select bt_index_parent_check($1::oid::regclass, true)"
	}

	const indexColumns = 4

	for _, row := range rows {
		if err := ctx.Err(); err != nil {
			return res, err
		}

		if len(row) < indexColumns {
			return res, fmt.Errorf("unexpected index row %v", row)
		}

		res.IndexesChecked++

		if err := db.Exec(ctx, check, row[0]); err != nil {
			res.CorruptedIndexes = append(res.CorruptedIndexes,
				models.AmcheckFinding{Schema: row[1], Table: row[2], Index: row[3], Error: err.Error()})
		}
	}

	res.DurationMs = v.now().Sub(started).Milliseconds()

	return res, nil
}

// Reindex rebuilds user indexes concurrently and then the system catalogs, which cannot be
// rebuilt concurrently. Both statements refuse to run inside a transaction block.
func Reindex(ctx context.Context, db PGExecutor, database string) error {
	if database == "" {
		return errors.New("database name is required for reindex")
	}

	ident := quoteIdent(database)

	if err := db.Exec(ctx, "reindex database concurrently "+ident); err != nil {
		return fmt.Errorf("failed to reindex database concurrently: %w", err)
	}

	if err := db.Exec(ctx, "reindex system "+ident); err != nil {
		return fmt.Errorf("failed to reindex system catalogs: %w", err)
	}

	return nil
}

func quoteIdent(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

// ComparePlans replays every query on both clones and grades the plans. Each replay runs in
// its own read-only transaction that is rolled back, so neither a data-modifying CTE nor a
// set_config call outlives it. A query that fails on one side is reported as a major
// regression, not as an error.
func (v *Verifier) ComparePlans(ctx context.Context, queries []RepresentativeQuery, baseline, upgraded PGExecutor) (
	[]models.QueryPlanComparison, error) {
	out := make([]models.QueryPlanComparison, 0, len(queries))

	for _, q := range queries {
		if err := ctx.Err(); err != nil {
			return out, err
		}

		if err := ValidateQuery(q.Query); err != nil {
			out = append(out, models.QueryPlanComparison{QueryID: q.QueryID, Query: q.Query, Params: q.Params,
				RegressionSeverity: models.RegressionMajor, Error: err.Error()})

			continue
		}

		out = append(out, v.compareOne(ctx, q, baseline, upgraded))
	}

	return out, nil
}

func (v *Verifier) compareOne(ctx context.Context, q RepresentativeQuery, baseline, upgraded PGExecutor) models.QueryPlanComparison {
	cmp := models.QueryPlanComparison{QueryID: q.QueryID, Query: q.Query, Params: q.Params}

	before, err := explain(ctx, baseline, q)
	if err != nil {
		cmp.RegressionSeverity = models.RegressionMajor
		cmp.Error = "baseline: " + err.Error()

		return cmp
	}

	after, err := explain(ctx, upgraded, q)
	if err != nil {
		cmp.RegressionSeverity = models.RegressionMajor
		cmp.Error = "upgraded: " + err.Error()

		return cmp
	}

	return ComparePlanPair(cmp, before, after, v.thresholds())
}

func (v *Verifier) thresholds() Thresholds {
	if v.Thresholds == (Thresholds{}) {
		return DefaultThresholds
	}

	return v.Thresholds
}

func explain(ctx context.Context, db PGExecutor, q RepresentativeQuery) (ExplainResult, error) {
	args := make([]any, len(q.Params))
	for i, p := range q.Params {
		args[i] = p
	}

	if err := db.Exec(ctx, beginReadOnlySQL); err != nil {
		return ExplainResult{}, fmt.Errorf("failed to open a read-only transaction: %w", err)
	}

	rows, err := db.QueryStrings(ctx, "explain (analyze, buffers, format json) "+q.Query, args...)

	if rbErr := db.Exec(ctx, rollbackSQL); rbErr != nil && err == nil {
		err = fmt.Errorf("failed to roll back: %w", rbErr)
	}

	if err != nil {
		return ExplainResult{}, err
	}

	if len(rows) == 0 || len(rows[0]) == 0 {
		return ExplainResult{}, errors.New("explain returned no rows")
	}

	return ParseExplain([]byte(rows[0][0]))
}

// PlanNode is the subset of an EXPLAIN (format json) node the comparator reads.
type PlanNode struct {
	NodeType         string     `json:"Node Type"`
	RelationName     string     `json:"Relation Name"`
	Alias            string     `json:"Alias"`
	IndexName        string     `json:"Index Name"`
	TotalCost        float64    `json:"Total Cost"`
	ActualTotalTime  float64    `json:"Actual Total Time"`
	ActualLoops      float64    `json:"Actual Loops"`
	SharedHitBlocks  int64      `json:"Shared Hit Blocks"`
	SharedReadBlocks int64      `json:"Shared Read Blocks"`
	Plans            []PlanNode `json:"Plans"`
}

// ExplainResult is one parsed EXPLAIN (analyze, buffers, format json) document.
type ExplainResult struct {
	Plan          PlanNode `json:"Plan"`
	PlanningTime  float64  `json:"Planning Time"`
	ExecutionTime float64  `json:"Execution Time"`
}

// ParseExplain parses the single-element array EXPLAIN (format json) returns.
func ParseExplain(doc []byte) (ExplainResult, error) {
	var arr []ExplainResult
	if err := json.Unmarshal(doc, &arr); err != nil {
		return ExplainResult{}, fmt.Errorf("failed to parse explain output: %w", err)
	}

	if len(arr) == 0 || arr[0].Plan.NodeType == "" {
		return ExplainResult{}, errors.New("explain output has no plan")
	}

	return arr[0], nil
}

// ComparePlanPair fills cmp from two parsed plans and grades the difference.
func ComparePlanPair(cmp models.QueryPlanComparison, before, after ExplainResult, t Thresholds) models.QueryPlanComparison {
	cmp.BaselineCost, cmp.UpgradedCost = before.Plan.TotalCost, after.Plan.TotalCost
	cmp.BaselineTimeMs, cmp.UpgradedTimeMs = before.ExecutionTime, after.ExecutionTime
	cmp.BaselineBuffers = before.Plan.SharedHitBlocks + before.Plan.SharedReadBlocks
	cmp.UpgradedBuffers = after.Plan.SharedHitBlocks + after.Plan.SharedReadBlocks

	beforeShape, afterShape := planShape(before.Plan), planShape(after.Plan)
	cmp.PlanFlipped = strings.Join(beforeShape, ">") != strings.Join(afterShape, ">")

	var notes []string

	severity := models.RegressionNone

	if flips := accessFlips(before.Plan, after.Plan); len(flips) > 0 {
		notes = append(notes, flips...)
		severity = models.RegressionMajor
	}

	timeGrade := gradeRatio(cmp.BaselineTimeMs, cmp.UpgradedTimeMs, t.MinTimeDeltaMs, t)
	bufGrade := gradeRatio(float64(cmp.BaselineBuffers), float64(cmp.UpgradedBuffers), float64(t.MinBufferDelta), t)
	improved := timeGrade == models.RegressionImproved || bufGrade == models.RegressionImproved

	// a new plan shape that is not measurably faster still deserves a look.
	if cmp.PlanFlipped && severity == models.RegressionNone && !improved {
		severity = models.RegressionMinor
	}

	if cmp.PlanFlipped && severity != models.RegressionMajor {
		notes = append(notes, fmt.Sprintf("plan shape %s -> %s", strings.Join(beforeShape, " > "), strings.Join(afterShape, " > ")))
	}

	if timeGrade != models.RegressionNone {
		notes = append(notes, fmt.Sprintf("time %.3fms -> %.3fms", cmp.BaselineTimeMs, cmp.UpgradedTimeMs))
	}

	if bufGrade != models.RegressionNone {
		notes = append(notes, fmt.Sprintf("buffers %d -> %d", cmp.BaselineBuffers, cmp.UpgradedBuffers))
	}

	cmp.RegressionSeverity = worst(severity, timeGrade, bufGrade)

	if len(notes) == 0 {
		notes = append(notes, "no change")
	}

	cmp.DiffSummary = strings.Join(notes, "; ")

	return cmp
}

// gradeRatio grades upgraded against baseline. minDelta gates every grade on an absolute
// difference, so that 0.01ms becoming 0.03ms does not count as a 3x slowdown.
func gradeRatio(baseline, upgraded, minDelta float64, t Thresholds) models.RegressionSeverity {
	if baseline <= 0 {
		return models.RegressionNone
	}

	ratio := upgraded / baseline
	slower := upgraded-baseline >= minDelta

	switch {
	case ratio >= t.MajorRatio && slower:
		return models.RegressionMajor
	case ratio >= t.MinorRatio && slower:
		return models.RegressionMinor
	case ratio <= t.ImprovedRatio && baseline-upgraded >= minDelta:
		return models.RegressionImproved
	}

	return models.RegressionNone
}

//nolint:mnd // ordering of grades
var severityRank = map[models.RegressionSeverity]int{
	models.RegressionImproved: 1, models.RegressionNone: 0, models.RegressionMinor: 2, models.RegressionMajor: 3,
}

// worst picks the most severe grade; improved only wins over none.
func worst(grades ...models.RegressionSeverity) models.RegressionSeverity {
	out := models.RegressionNone

	for _, g := range grades {
		if severityRank[g] > severityRank[out] {
			out = g
		}
	}

	return out
}

func planShape(n PlanNode) []string {
	label := n.NodeType
	if n.RelationName != "" {
		label += "(" + n.RelationName + ")"
	}

	out := []string{label}
	for _, c := range n.Plans {
		out = append(out, planShape(c)...)
	}

	return out
}

func isIndexAccess(nodeType string) bool {
	switch nodeType {
	case "Index Scan", "Index Only Scan", "Bitmap Heap Scan", "Bitmap Index Scan":
		return true
	}

	return false
}

// relationAccess maps each scanned relation (by alias, falling back to name) to its access path.
func relationAccess(n PlanNode, out map[string]PlanNode) {
	key := n.Alias
	if key == "" {
		key = n.RelationName
	}

	if key != "" {
		if prev, ok := out[key]; !ok || !isIndexAccess(prev.NodeType) {
			out[key] = n
		}
	}

	for _, c := range n.Plans {
		relationAccess(c, out)
	}
}

// accessFlips reports relations read through an index on the baseline and sequentially after the upgrade.
func accessFlips(before, after PlanNode) []string {
	b, a := map[string]PlanNode{}, map[string]PlanNode{}
	relationAccess(before, b)
	relationAccess(after, a)

	var flips []string

	for _, key := range sortedKeys(b) {
		bn, an := b[key], a[key]
		if !isIndexAccess(bn.NodeType) || an.NodeType != "Seq Scan" {
			continue
		}

		from := bn.NodeType
		if bn.IndexName != "" {
			from += " using " + bn.IndexName
		}

		flips = append(flips, fmt.Sprintf("%s: %s -> Seq Scan", key, from))
	}

	return flips
}

func sortedKeys(m map[string]PlanNode) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}

	sort.Strings(keys)

	return keys
}

var readStatementPrefixes = []string{"select", "with", "values", "table"}

// ValidateQuery accepts a single read statement. Statement separators inside literals,
// quoted identifiers and comments are ignored; at most one trailing semicolon is allowed.
// Unterminated literals or comments are rejected.
func ValidateQuery(query string) error {
	stripped, err := stripLiterals(query)
	if err != nil {
		return err
	}

	body := strings.TrimSpace(stripped)
	body = strings.TrimSuffix(body, ";")
	body = strings.TrimSpace(body)

	if body == "" {
		return errors.New("query is empty")
	}

	if strings.Contains(body, ";") {
		return errors.New("query must be a single statement")
	}

	lower := strings.ToLower(strings.TrimLeft(body, "( \t\n\r\f"))
	for _, prefix := range readStatementPrefixes {
		if strings.HasPrefix(lower, prefix) && (len(lower) == len(prefix) || !isSQLIdentCont(lower[len(prefix)])) {
			return nil
		}
	}

	return errors.New("query must be a select, with, values or table statement")
}

// stripLiterals blanks out string literals (including PostgreSQL E'...' escape strings),
// quoted identifiers, dollar-quoted bodies and comments. It returns an error if any literal
// or block comment is unterminated.
func stripLiterals(q string) (string, error) {
	var b strings.Builder

	for i := 0; i < len(q); i++ {
		c := q[i]

		switch {
		case strings.HasPrefix(q[i:], "--"):
			b.WriteByte(' ')

			i = indexToNewline(q, i)
		case strings.HasPrefix(q[i:], "/*"):
			end, ok := blockCommentEnd(q, i)
			if !ok {
				return "", errors.New("query has an unterminated block comment")
			}

			b.WriteByte(' ')

			i = end
		case (c == 'e' || c == 'E') && i+1 < len(q) && q[i+1] == '\'':
			end, ok := quotedEnd(q, i+1, '\'', true)
			if !ok {
				return "", errors.New("query has an unterminated escape string literal")
			}

			b.WriteByte(' ')

			i = end
		case c == '\'' || c == '"':
			end, ok := quotedEnd(q, i, c, false)
			if !ok {
				return "", errors.New("query has an unterminated quoted literal")
			}

			b.WriteByte(' ')

			i = end
		case c == '$':
			tag := dollarTag(q[i:])
			if tag == "" {
				b.WriteByte(c)
				continue
			}

			idx := strings.Index(q[i+len(tag):], tag)
			if idx < 0 {
				return "", errors.New("query has an unterminated dollar-quoted string")
			}

			b.WriteByte(' ')

			i = i + len(tag) + idx + len(tag) - 1
		case isSQLIdentStart(c):
			j := i + 1
			for j < len(q) && isSQLIdentCont(q[j]) {
				j++
			}

			b.WriteString(q[i:j])
			i = j - 1
		default:
			b.WriteByte(c)
		}
	}

	return b.String(), nil
}

func indexToNewline(q string, from int) int {
	idx := strings.IndexByte(q[from:], '\n')
	if idx < 0 {
		return len(q) - 1
	}

	return from + idx
}

// blockCommentEnd finds the closing */ for a PostgreSQL (potentially nested) block comment.
func blockCommentEnd(q string, i int) (int, bool) {
	depth := 0

	for j := i; j+1 < len(q); j++ {
		if q[j] == '/' && q[j+1] == '*' {
			depth++
			j++

			continue
		}

		if q[j] == '*' && q[j+1] == '/' {
			depth--
			j++

			if depth == 0 {
				return j, true
			}
		}
	}

	return 0, false
}

// quotedEnd returns the index of the closing quote for a literal or quoted identifier starting at i.
// When backslash is true (PostgreSQL E'...' strings), \' and \\ are handled as escape sequences
// alongside doubled quotes (”).
func quotedEnd(q string, i int, quote byte, backslash bool) (int, bool) {
	for j := i + 1; j < len(q); j++ {
		if backslash && q[j] == '\\' {
			j++
			continue
		}

		if q[j] != quote {
			continue
		}

		if j+1 < len(q) && q[j+1] == quote {
			j++
			continue
		}

		return j, true
	}

	return 0, false
}

// dollarTag returns the opening $tag$ of a dollar-quoted string, or "" for a $1 parameter.
func dollarTag(s string) string {
	for j := 1; j < len(s); j++ {
		c := s[j]

		if c == '$' {
			return s[:j+1]
		}

		if j == 1 {
			if !isSQLIdentStart(c) {
				return ""
			}

			continue
		}

		if !(isSQLIdentStart(c) || c >= '0' && c <= '9') {
			return ""
		}
	}

	return ""
}

func isSQLIdentStart(c byte) bool {
	return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= 0x80
}

func isSQLIdentCont(c byte) bool {
	return isSQLIdentStart(c) || c >= '0' && c <= '9' || c == '$'
}
