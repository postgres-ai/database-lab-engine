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

const (
	fingerprintHexBytes = 8
	commentDelimLen     = 2
	escapedCharLen      = 2
	hexPrefixLen        = 2
	twoCharOpLen        = 2
	threeCharOpLen      = 3
)

type tokenKind int

const (
	tokNone tokenKind = iota
	tokWord
	tokOp
	tokComma
	tokLParen
	tokRParen
	tokDot
	tokSemi
	tokLBracket
	tokRBracket
	tokOther
)

// FingerprintQuery computes a deterministic hex fingerprint for a SQL query by normalizing
// literals, positional parameters, comments, casing, operator spacing, and whitespace.
func FingerprintQuery(query string) string {
	normalized := NormalizeQuery(query)
	if normalized == "" {
		return ""
	}

	sum := sha256.Sum256([]byte(normalized))

	return hex.EncodeToString(sum[:fingerprintHexBytes])
}

// NormalizeQuery strips SQL comments, normalizes literals and positional parameters to '?',
// lowercases unquoted tokens, normalizes operator spacing, and collapses whitespace.
func NormalizeQuery(query string) string {
	var out strings.Builder

	n := len(query)
	i := 0
	prevKind := tokNone

	emit := func(kind tokenKind, tok string) {
		if needsSpaceBetween(prevKind, kind) {
			out.WriteByte(' ')
		}

		out.WriteString(tok)

		prevKind = kind
	}

	for i < n {
		ch := query[i]

		// Collapse whitespace.
		if unicode.IsSpace(rune(ch)) {
			i++

			continue
		}

		// Line comment: -- ... \n
		if ch == '-' && i+1 < n && query[i+1] == '-' {
			i += commentDelimLen
			for i < n && query[i] != '\n' {
				i++
			}

			continue
		}

		// Block comment (supports PostgreSQL nested /* ... */ comments).
		if ch == '/' && i+1 < n && query[i+1] == '*' {
			i = skipBlockComment(query, i)

			continue
		}

		// Escape string literal: E'...' or e'...'
		if (ch == 'E' || ch == 'e') && i+1 < n && query[i+1] == '\'' && (i == 0 || !isIdentPart(query[i-1])) {
			i = skipSingleQuoted(query, i+1, true)

			emit(tokWord, "?")

			continue
		}

		// Standard single-quoted string literal: '...'
		if ch == '\'' {
			i = skipSingleQuoted(query, i, false)

			emit(tokWord, "?")

			continue
		}

		// Double-quoted identifier: "..."
		if ch == '"' {
			end := skipDoubleQuoted(query, i)

			emit(tokWord, query[i:end])

			i = end

			continue
		}

		// Positional parameter ($1, $2) or dollar-quoted string ($$...$$, $tag$...$tag$).
		if ch == '$' {
			if end, ok := skipDollarQuoted(query, i); ok {
				emit(tokWord, "?")

				i = end

				continue
			}

			if end, ok := skipPositionalParam(query, i); ok {
				emit(tokWord, "?")

				i = end

				continue
			}
		}

		// Numeric literal (only when not attached to an identifier).
		if isDigit(ch) && (i == 0 || !isIdentPart(query[i-1])) {
			i = skipNumber(query, i)

			emit(tokWord, "?")

			continue
		}

		// Unquoted identifier or keyword -> lowercase.
		if isIdentStart(ch) {
			start := i

			for i < n && isIdentPart(query[i]) {
				i++
			}

			emit(tokWord, strings.ToLower(query[start:i]))

			continue
		}

		// Multi-character or single-character SQL operators.
		if opLen := matchOperatorLen(query, i); opLen > 0 {
			emit(tokOp, query[i:i+opLen])

			i += opLen

			continue
		}

		// Punctuation.
		emit(classifyPunctuation(ch), string(ch))

		i++
	}

	normalized := strings.TrimSpace(out.String())
	normalized = strings.TrimRight(normalized, "; ")

	return strings.TrimSpace(normalized)
}

func needsSpaceBetween(prev, cur tokenKind) bool {
	if prev == tokNone {
		return false
	}

	switch cur {
	case tokComma, tokRParen, tokDot, tokSemi, tokRBracket:
		return false
	}

	switch prev {
	case tokLParen, tokDot, tokLBracket:
		return false
	}

	if prev == tokWord && cur == tokLParen {
		return false
	}

	if prev == tokWord && cur == tokLBracket {
		return false
	}

	return true
}

func classifyPunctuation(ch byte) tokenKind {
	switch ch {
	case ',':
		return tokComma
	case '(':
		return tokLParen
	case ')':
		return tokRParen
	case '.':
		return tokDot
	case ';':
		return tokSemi
	case '[':
		return tokLBracket
	case ']':
		return tokRBracket
	default:
		return tokOther
	}
}

func matchOperatorLen(s string, i int) int {
	n := len(s)

	if i+threeCharOpLen <= n {
		switch s[i : i+threeCharOpLen] {
		case "->>", "#>>", "!~*":
			return threeCharOpLen
		}
	}

	if i+twoCharOpLen <= n {
		switch s[i : i+twoCharOpLen] {
		case "!=", "<>", "<=", ">=", "||", "::", "->", "#>", "@>", "<@", "?&", "?|", "&&", "<<", ">>", "~*", "!~":
			return twoCharOpLen
		}
	}

	switch s[i] {
	case '=', '<', '>', '+', '-', '*', '/', '%', '^', '~', '!', '@', '#', '&', '|':
		return 1
	default:
		return 0
	}
}

func skipBlockComment(s string, start int) int {
	n := len(s)
	depth := 1
	i := start + commentDelimLen

	for i < n && depth > 0 {
		if s[i] == '/' && i+1 < n && s[i+1] == '*' {
			depth++
			i += commentDelimLen

			continue
		}

		if s[i] == '*' && i+1 < n && s[i+1] == '/' {
			depth--
			i += commentDelimLen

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
			i += escapedCharLen

			continue
		}

		if s[i] == '\'' {
			if i+1 < n && s[i+1] == '\'' {
				i += escapedCharLen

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
				i += escapedCharLen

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
		i += hexPrefixLen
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
