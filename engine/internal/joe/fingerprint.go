/*
2026 © Postgres.ai
*/

package joe

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"unicode"
)

const fingerprintHexBytes = 8

// FingerprintQuery computes a deterministic hex fingerprint for a SQL query by normalizing
// literals, positional parameters, comments, casing, and whitespace.
func FingerprintQuery(query string) string {
	normalized := NormalizeQuery(query)
	if normalized == "" {
		return ""
	}

	sum := sha256.Sum256([]byte(normalized))

	return hex.EncodeToString(sum[:fingerprintHexBytes])
}

// NormalizeQuery strips SQL comments, normalizes literals and positional parameters to '?',
// lowercases unquoted tokens, and collapses whitespace.
func NormalizeQuery(query string) string {
	var out strings.Builder

	n := len(query)
	i := 0
	prevSpace := true

	writeSpace := func() {
		if !prevSpace && out.Len() > 0 {
			out.WriteByte(' ')

			prevSpace = true
		}
	}

	writeToken := func(tok string) {
		out.WriteString(tok)

		prevSpace = false
	}

	for i < n {
		ch := query[i]

		// Collapse whitespace.
		if unicode.IsSpace(rune(ch)) {
			writeSpace()

			i++

			continue
		}

		// Line comment: -- ... \n
		if ch == '-' && i+1 < n && query[i+1] == '-' {
			i += 2
			for i < n && query[i] != '\n' {
				i++
			}

			writeSpace()

			continue
		}

		// Block comment (supports PostgreSQL nested /* ... */ comments).
		if ch == '/' && i+1 < n && query[i+1] == '*' {
			i = skipBlockComment(query, i)

			writeSpace()

			continue
		}

		// Escape string literal: E'...' or e'...'
		if (ch == 'E' || ch == 'e') && i+1 < n && query[i+1] == '\'' && (i == 0 || !isIdentPart(query[i-1])) {
			i = skipSingleQuoted(query, i+1, true)

			writeToken("?")

			continue
		}

		// Standard single-quoted string literal: '...'
		if ch == '\'' {
			i = skipSingleQuoted(query, i, false)

			writeToken("?")

			continue
		}

		// Double-quoted identifier: "..."
		if ch == '"' {
			end := skipDoubleQuoted(query, i)
			writeToken(query[i:end])
			i = end

			continue
		}

		// Positional parameter ($1, $2) or dollar-quoted string ($$...$$, $tag$...$tag$).
		if ch == '$' {
			if end, ok := skipDollarQuoted(query, i); ok {
				writeToken("?")

				i = end

				continue
			}

			if end, ok := skipPositionalParam(query, i); ok {
				writeToken("?")

				i = end

				continue
			}
		}

		// Numeric literal (only when not attached to an identifier).
		if isDigit(ch) && (i == 0 || !isIdentPart(query[i-1])) {
			i = skipNumber(query, i)

			writeToken("?")

			continue
		}

		// Unquoted identifier or keyword -> lowercase.
		if isIdentStart(ch) {
			start := i
			for i < n && isIdentPart(query[i]) {
				i++
			}

			writeToken(strings.ToLower(query[start:i]))

			continue
		}

		// Operators and punctuation.
		out.WriteByte(ch)

		prevSpace = false
		i++
	}

	normalized := strings.TrimSpace(out.String())
	normalized = strings.TrimRight(normalized, "; ")

	return strings.TrimSpace(normalized)
}

func skipBlockComment(s string, start int) int {
	n := len(s)
	depth := 1
	i := start + 2

	for i < n && depth > 0 {
		if s[i] == '/' && i+1 < n && s[i+1] == '*' {
			depth++
			i += 2

			continue
		}

		if s[i] == '*' && i+1 < n && s[i+1] == '/' {
			depth--
			i += 2

			continue
		}

		i++
	}

	return i
}

func skipSingleQuoted(s string, quoteIdx int, allowBackslash bool) int {
	n := len(s)
	i := quoteIdx + 1

	for i < n {
		if allowBackslash && s[i] == '\\' && i+1 < n {
			i += 2

			continue
		}

		if s[i] == '\'' {
			if i+1 < n && s[i+1] == '\'' {
				i += 2

				continue
			}

			return i + 1
		}

		i++
	}

	return n
}

func skipDoubleQuoted(s string, quoteIdx int) int {
	n := len(s)
	i := quoteIdx + 1

	for i < n {
		if s[i] == '"' {
			if i+1 < n && s[i+1] == '"' {
				i += 2

				continue
			}

			return i + 1
		}

		i++
	}

	return n
}

func skipDollarQuoted(s string, start int) (int, bool) {
	n := len(s)
	j := start + 1

	for j < n && s[j] != '$' {
		if !isIdentPart(s[j]) {
			return start, false
		}

		j++
	}

	if j >= n || s[j] != '$' {
		return start, false
	}

	tag := s[start : j+1]
	rest := s[j+1:]

	idx := strings.Index(rest, tag)
	if idx < 0 {
		return n, true
	}

	return j + 1 + idx + len(tag), true
}

func skipPositionalParam(s string, start int) (int, bool) {
	n := len(s)
	j := start + 1

	if j >= n || !isDigit(s[j]) {
		return start, false
	}

	for j < n && isDigit(s[j]) {
		j++
	}

	return j, true
}

func skipNumber(s string, start int) int {
	n := len(s)
	i := start

	// Hex literal: 0x...
	if s[i] == '0' && i+1 < n && (s[i+1] == 'x' || s[i+1] == 'X') {
		i += 2
		for i < n && isHexDigit(s[i]) {
			i++
		}

		return i
	}

	for i < n && isDigit(s[i]) {
		i++
	}

	if i < n && s[i] == '.' && i+1 < n && isDigit(s[i+1]) {
		i++
		for i < n && isDigit(s[i]) {
			i++
		}
	}

	if i < n && (s[i] == 'e' || s[i] == 'E') {
		expIdx := i + 1
		if expIdx < n && (s[expIdx] == '+' || s[expIdx] == '-') {
			expIdx++
		}

		if expIdx < n && isDigit(s[expIdx]) {
			i = expIdx
			for i < n && isDigit(s[i]) {
				i++
			}
		}
	}

	return i
}

func isDigit(b byte) bool {
	return b >= '0' && b <= '9'
}

func isHexDigit(b byte) bool {
	return isDigit(b) || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}

func isIdentStart(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_'
}

func isIdentPart(b byte) bool {
	return isIdentStart(b) || isDigit(b) || b == '$'
}
