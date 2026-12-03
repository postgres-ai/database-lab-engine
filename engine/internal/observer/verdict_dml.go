/*
2026 © Postgres.ai
*/

package observer

import (
	"fmt"
	"regexp"
	"strings"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const (
	dmlDelete = "delete"
	dmlUpdate = "update"
	sqlWith   = "with"
	sqlWhere  = "where"
)

var (
	reDeleteTarget = regexp.MustCompile(`(?i)^delete\s+from\s+(?:only\s+)?(` + sqlIdentPattern + `)`)
	reUpdateTarget = regexp.MustCompile(`(?i)^update\s+(?:only\s+)?(` + sqlIdentPattern + `)`)
)

// queryCommandKeywords are the words that can begin the primary statement after a WITH clause.
var queryCommandKeywords = map[string]struct{}{
	"select": {},
	"insert": {},
	"update": {},
	"delete": {},
	"merge":  {},
	"values": {},
	"table":  {},
}

// sqlToken is a word or a parenthesis of a statement, with the parenthesis depth it sits at.
// Literals and quoted identifiers become tokens with an empty word, so they can never read as keywords.
type sqlToken struct {
	word  string
	paren byte
	depth int
	pos   int
}

// unboundedDML is a DELETE or UPDATE with no WHERE clause of its own.
type unboundedDML struct {
	command  string
	relation string
}

// checkUnboundedDML reports DELETE and UPDATE statements without a WHERE clause. DELETE takes the
// data-loss severity. UPDATE stays a warning: a backfill of a new column legitimately updates every row.
// Targets created earlier in the same migration, or temporary, hold no existing data and are skipped.
func checkUnboundedDML(
	stmt string,
	idx int,
	dataLossSeverity string,
	tempTables map[string]struct{},
	createdTables map[string]struct{},
) []models.MigrationHazard {
	var hazards []models.MigrationHazard

	for _, dml := range findUnboundedDML(stmt) {
		if isTempRelation(dml.relation, tempTables) || isCreatedInMigration(dml.relation, createdTables) {
			continue
		}

		rel := cleanRelationName(dml.relation)

		target := rel
		if target == "" {
			target = "the target table"
		}

		hazard := models.MigrationHazard{
			Code:           HazardDeleteWithoutWhere,
			Severity:       dataLossSeverity,
			StatementIndex: idx,
			Relation:       rel,
			Message:        fmt.Sprintf("DELETE without WHERE on %s removes every row.", target),
			Suggestion:     "Add a WHERE clause; if every row has to go, delete in batches.",
		}

		if dml.command == dmlUpdate {
			hazard.Code = HazardUpdateWithoutWhere
			hazard.Severity = models.HazardSeverityWarning
			hazard.Message = fmt.Sprintf("UPDATE without WHERE on %s overwrites every row and locks all of them until commit.", target)
			hazard.Suggestion = "Add a WHERE clause; for a backfill, update in batches."
		}

		hazards = append(hazards, hazard)
	}

	return hazards
}

// findUnboundedDML returns each DELETE and UPDATE in stmt that has no WHERE clause at its own level. It looks at the
// statement itself, the primary statement after a WITH clause, and data-modifying CTE bodies. A WHERE inside a
// subquery does not bound the outer command. stmt must already have comments stripped and string literals masked.
func findUnboundedDML(stmt string) []unboundedDML {
	tokens := tokenizeSQL(stmt)
	if len(tokens) == 0 {
		return nil
	}

	var found []unboundedDML

	for _, start := range commandStarts(tokens) {
		cmd := resolveCommand(tokens, start)
		if cmd < 0 {
			continue
		}

		word := tokens[cmd].word
		if word != dmlDelete && word != dmlUpdate {
			continue
		}

		if hasOwnWhere(tokens, cmd) {
			continue
		}

		found = append(found, unboundedDML{command: word, relation: dmlTarget(stmt[tokens[cmd].pos:], word)})
	}

	return found
}

// commandStarts lists the token positions where a command can begin: the statement start and the first token of
// every CTE body, that is a parenthesis opened right after AS or AS [NOT] MATERIALIZED.
func commandStarts(tokens []sqlToken) []int {
	starts := []int{0}

	for i := 1; i+1 < len(tokens); i++ {
		if tokens[i].paren != '(' {
			continue
		}

		prev := tokens[i-1].word
		if prev == "as" || prev == "materialized" {
			starts = append(starts, i+1)
		}
	}

	return starts
}

// resolveCommand returns the token of the command that begins at start. For a WITH clause that is the primary
// statement after the CTE list, found as the first query keyword at the same depth. It returns -1 if there is none.
func resolveCommand(tokens []sqlToken, start int) int {
	if tokens[start].word != sqlWith {
		return start
	}

	depth := tokens[start].depth

	for j := start + 1; j < len(tokens); j++ {
		if tokens[j].depth < depth {
			return -1
		}

		if tokens[j].depth != depth {
			continue
		}

		if _, ok := queryCommandKeywords[tokens[j].word]; ok {
			return j
		}
	}

	return -1
}

// hasOwnWhere reports whether the command at cmd has a WHERE at its own depth before it ends, either at the end of
// the statement or at the parenthesis that closes its CTE body.
func hasOwnWhere(tokens []sqlToken, cmd int) bool {
	depth := tokens[cmd].depth

	for j := cmd + 1; j < len(tokens); j++ {
		if tokens[j].depth < depth {
			return false
		}

		if tokens[j].depth == depth && tokens[j].word == sqlWhere {
			return true
		}
	}

	return false
}

func dmlTarget(command, word string) string {
	re := reUpdateTarget
	if word == dmlDelete {
		re = reDeleteTarget
	}

	if m := re.FindStringSubmatch(command); len(m) >= minSubmatchOneGroup {
		return m[1]
	}

	return ""
}

// tokenizeSQL splits a statement into words and parentheses. Single-quoted literals, double-quoted identifiers
// and dollar-quoted bodies each become one token with an empty word; other characters are dropped. A parenthesis
// token carries the depth outside it, the tokens it encloses carry that depth plus one.
func tokenizeSQL(stmt string) []sqlToken {
	var (
		tokens []sqlToken
		depth  int
		i      int
	)

	for i < len(stmt) {
		ch := stmt[i]

		switch {
		case ch == '\'':
			tokens = append(tokens, sqlToken{depth: depth, pos: i})
			i = scanSingleQuotedString(stmt, i, false)

		case ch == '"':
			tokens = append(tokens, sqlToken{depth: depth, pos: i})
			i = scanDoubleQuotedIdent(stmt, i)

		case ch == '$':
			next, ok := scanDollarQuotedString(stmt, i)
			if !ok {
				i++

				continue
			}

			tokens = append(tokens, sqlToken{depth: depth, pos: i})
			i = next

		case isIdentStart(ch):
			next := scanWord(stmt, i)
			tokens = append(tokens, sqlToken{word: strings.ToLower(stmt[i:next]), depth: depth, pos: i})
			i = next

		case ch == '(':
			tokens = append(tokens, sqlToken{paren: ch, depth: depth, pos: i})
			depth++
			i++

		case ch == ')':
			if depth > 0 {
				depth--
			}

			tokens = append(tokens, sqlToken{paren: ch, depth: depth, pos: i})
			i++

		default:
			i++
		}
	}

	return tokens
}
