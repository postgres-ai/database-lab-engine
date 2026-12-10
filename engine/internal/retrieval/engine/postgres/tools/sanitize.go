/*
2026 © Postgres.ai
*/

package tools

import (
	"encoding/csv"
	"io"
	"regexp"
	"strings"
)

const redactedValue = "<redacted>"

var (
	pgSQLStateRe = regexp.MustCompile(`^[A-Z0-9]{5}$`)

	// pgRedactToEOLRe matches PostgreSQL diagnostic/payload prefixes whose remainder can carry
	// row values: DETAIL:, CONTEXT:, STATEMENT:, QUERY:, HINT:, LINE N:, and pg_restore's Command was:.
	pgRedactToEOLRe = regexp.MustCompile(
		`(?i)(^|\s|:\s*)((?:DETAIL|CONTEXT|STATEMENT|QUERY|HINT|LINE\s+\d+):\s*|Command was:\s*).*$`,
	)

	// pgSeverityStartRe matches ONLY at the beginning of a line so row data containing " info:" or
	// similar text mid-line cannot prematurely terminate a multi-line redacted block.
	pgSeverityStartRe = regexp.MustCompile(
		`(?i)^\s*(?:(?:ERROR|FATAL|PANIC|WARNING|NOTICE|INFO|LOG|DEBUG\d*|` +
			`STATEMENT|HINT|QUERY|DETAIL|CONTEXT|LINE\s+\d+):|(?:pg_restore|pg_dump|psql):)`,
	)

	// pgErrorTrailingQuotedRe matches quoted literal values on PostgreSQL ERROR lines such as
	// `ERROR: invalid input syntax for type integer: "secret-pii"` (including unclosed multi-line quotes).
	pgErrorTrailingQuotedRe = regexp.MustCompile(
		`(?i)((?:invalid input syntax for [^:]+|invalid input value for [^:]+|` +
			`date/time field value out of range|malformed [^:]+ literal):\s*)"([^"]*)("?)`,
	)

	// pgErrorInlineQuotedRe matches inline quoted data values on ERROR lines such as
	// `invalid value "secret" for ...` or `value "secret" is out of range`.
	pgErrorInlineQuotedRe = regexp.MustCompile(
		`(?i)(\binvalid value\s+|\bvalue\s+)"[^"]*"(\s+for\b|\s+is out of range\b)`,
	)
)

// SanitizePGOutput strips PostgreSQL DETAIL/CONTEXT/STATEMENT/QUERY/HINT/LINE/Command-was payloads,
// continuation lines of multi-line redacted blocks, and quoted input literals on ERROR lines
// so row-level database values are never written to engine logs or persisted in retrieval alerts.
func SanitizePGOutput(output string) string {
	if output == "" {
		return ""
	}

	lines := strings.Split(output, "\n")
	inRedactedBlock := false

	for i, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}

		if inRedactedBlock {
			if !pgSeverityStartRe.MatchString(line) {
				indentLen := len(line) - len(strings.TrimLeft(line, " \t"))
				lines[i] = line[:indentLen] + redactedValue

				continue
			}

			inRedactedBlock = false
		}

		sanitized := line

		if pgRedactToEOLRe.MatchString(sanitized) {
			sanitized = pgRedactToEOLRe.ReplaceAllString(sanitized, "${1}${2}"+redactedValue)
			inRedactedBlock = true
		}

		if strings.Contains(strings.ToUpper(sanitized), "ERROR:") {
			if m := pgErrorTrailingQuotedRe.FindStringSubmatch(sanitized); len(m) == 4 && m[3] == "" {
				inRedactedBlock = true
			}

			sanitized = pgErrorTrailingQuotedRe.ReplaceAllString(sanitized, `${1}"`+redactedValue+`"`)
			sanitized = pgErrorInlineQuotedRe.ReplaceAllString(sanitized, `${1}"`+redactedValue+`"${2}`)
		}

		lines[i] = sanitized
	}

	return strings.Join(lines, "\n")
}

// summarizePGCSVLog retains only the severity and SQLSTATE of each CSV diagnostic.
// Tails can begin in the middle of a record, so never print an unrecognized field.
func summarizePGCSVLog(output string) string {
	reader := csv.NewReader(strings.NewReader(output))
	reader.FieldsPerRecord = -1

	var summary strings.Builder

	for {
		record, err := reader.Read()
		if err == io.EOF {
			break
		}

		if err != nil || len(record) < 23 || !pgSQLStateRe.MatchString(record[12]) {
			continue
		}

		switch record[11] {
		case "DEBUG", "INFO", "NOTICE", "WARNING", "ERROR", "LOG", "FATAL", "PANIC":
			summary.WriteString(record[11] + " " + record[12] + "\n")
		}
	}

	if summary.Len() == 0 {
		return "(no complete CSV diagnostics)"
	}

	return strings.TrimSpace(summary.String())
}
