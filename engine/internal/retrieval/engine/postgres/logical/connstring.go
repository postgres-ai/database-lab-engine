/*
2026 © Postgres.ai
*/

package logical

import (
	"crypto/tls"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/engine/postgres/tools/db"
)

// uriSchemePrefixes are the libpq-recognised URI scheme prefixes. A connection
// string that begins with either is parsed as a URI; anything else is treated
// as keyword/value (DSN) form.
var uriSchemePrefixes = []string{"postgresql://", "postgres://"}

// connInfoSpace holds the characters that libpq reads as white space in a connection string.
const connInfoSpace = " \t\n\r\v\f"

// sslModeUnknown is what connStringSSLMode returns for a string that libpq versions read differently.
const sslModeUnknown = "unknown"

// withDatabase returns connStr with its database name overridden by dbName while
// preserving every other libpq parameter (sslmode, connect_timeout, options, …).
// It accepts both the URI form (postgresql://…) and the keyword/value form
// (host=… dbname=…). The rest of the string is kept opaque so no option is lost.
//
// Per-database dumps and per-database pgx connections call this so they target
// the right database without rebuilding a lossy DSN from parsed fields.
//
// An empty dbName leaves the string untouched, preserving whatever database the
// connection string already targets (or libpq's default) rather than forcing a
// blank database name.
func withDatabase(connStr, dbName string) (string, error) {
	if dbName == "" {
		return connStr, nil
	}

	if isURIConnString(connStr) {
		return withDatabaseURI(connStr, dbName)
	}

	return withDatabaseKV(connStr, dbName), nil
}

// shellQuote single-quotes s for safe inclusion in a `sh -c` command line.
// Everything between single quotes is literal to the shell, so spaces and
// metacharacters (whitespace, $(), backticks, &, |, …) in a libpq connection
// string cannot break argument boundaries or be interpreted as shell syntax.
// An embedded single quote is escaped by closing the quote, adding an escaped
// quote, and reopening it (the standard POSIX idiom).
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// isURIConnString reports whether s is a libpq connection URI.
func isURIConnString(s string) bool {
	lower := strings.ToLower(strings.TrimSpace(s))

	for _, p := range uriSchemePrefixes {
		if strings.HasPrefix(lower, p) {
			return true
		}
	}

	return false
}

// connStringSSLMode returns the sslmode that libpq reads from connStr, or an empty string when connStr sets none.
// It parses connStr as libpq does, and the last setting wins. requiressl sets require when its value starts with "1"
// and prefer otherwise. In a URI, ssl=true sets require. A URI has no fragment: its query starts at the first "?"
// after the user info and the host list, a bracketed host can contain "?", and keys and values are percent-decoded.
// A keyword value is single-quoted or ends at whitespace, and a backslash escapes the next character.
// libpq 18 removes raw spaces at the ends of URI parts and older versions keep them, so a URI with raw white space
// gives sslModeUnknown.
func connStringSSLMode(connStr string) string {
	mode := ""
	store := func(key, value string) {
		switch key {
		case "sslmode":
			mode = value
		case "requiressl":
			mode = "prefer"

			if strings.HasPrefix(value, "1") {
				mode = "require"
			}
		}
	}

	if isURIConnString(connStr) && strings.ContainsAny(connStr, connInfoSpace) {
		return sslModeUnknown
	}

	if isURIConnString(connStr) {
		rest := connStr[strings.Index(connStr, "://")+len("://"):]

		if at := strings.IndexAny(rest, "@/"); at >= 0 && rest[at] == '@' {
			rest = rest[at+1:]
		}

		for {
			if strings.HasPrefix(rest, "[") {
				end := strings.IndexByte(rest, ']')
				if end < 0 {
					return ""
				}

				rest = rest[end+1:]
			}

			end := strings.IndexAny(rest, ",/?")
			if end < 0 || rest[end] != ',' {
				break
			}

			rest = rest[end+1:]
		}

		_, query, _ := strings.Cut(rest, "?")

		for _, param := range strings.Split(query, "&") {
			rawKey, rawValue, _ := strings.Cut(param, "=")
			key, keyErr := url.PathUnescape(rawKey)
			value, valueErr := url.PathUnescape(rawValue)

			if keyErr != nil || valueErr != nil {
				continue
			}

			if key == "ssl" && value == "true" {
				key, value = "sslmode", "require"
			}

			store(key, value)
		}

		return mode
	}

	forEachKeyword(connStr, store)

	return mode
}

// forEachKeyword calls store with each keyword and value of the keyword/value string connStr, as libpq reads them.
// A value is single-quoted or ends at whitespace, and a backslash escapes the next character.
func forEachKeyword(connStr string, store func(key, value string)) {
	rest := connStr

	for {
		key, value, found := strings.Cut(rest, "=")
		if !found {
			return
		}

		value = strings.TrimLeft(value, connInfoSpace)
		quoted := strings.HasPrefix(value, "'")

		if quoted {
			value = value[1:]
		}

		var parsed strings.Builder

		end := 0

		for ; end < len(value); end++ {
			c := value[end]
			if (quoted && c == '\'') || (!quoted && strings.IndexByte(connInfoSpace, c) >= 0) {
				break
			}

			if c == '\\' {
				end++

				if end == len(value) {
					break
				}

				c = value[end]
			}

			parsed.WriteByte(c)
		}

		store(strings.TrimSpace(key), parsed.String())

		rest = value[min(end+1, len(value)):]
	}
}

// plainURI matches a URI with an optional user and no password, one TCP host name with an optional port, a database
// name and key=value pairs, without percent-encoding, white space, brackets or a fragment.
var plainURI = regexp.MustCompile(`^postgres(ql)?://([A-Za-z0-9._~-]+@)?` + plainHostName + `(:[0-9]+)?` +
	`(/[A-Za-z0-9._~-]*)?(\?` + plainURIParam + `(&` + plainURIParam + `)*)?$`)

// plainHost matches one TCP host name, which pgx and libpq cannot read as a Unix socket.
var plainHost = regexp.MustCompile(`^` + plainHostName + `$`)

const (
	plainHostName = `[A-Za-z0-9][A-Za-z0-9._-]*`
	plainURIParam = `[a-z_]+=[A-Za-z0-9._~/:-]+`
)

// isPlainURI reports whether connStr matches plainURI, sets each query key once and has no host, hostaddr or dbname
// key. Then its raw text names the one TCP host that pgx and libpq connect to, and withDatabaseURI changes only its
// path: for another URI net/url can split the user info at the last "@" where libpq splits at the first, and it drops
// an empty fragment. A dbname key takes priority over the path that withDatabase sets.
func isPlainURI(connStr string) bool {
	if !plainURI.MatchString(connStr) {
		return false
	}

	_, query, _ := strings.Cut(connStr, "?")
	keys := map[string]bool{}

	for _, param := range strings.Split(query, "&") {
		key, _, _ := strings.Cut(param, "=")
		if keys[key] || key == "host" || key == "hostaddr" || key == "dbname" {
			return false
		}

		keys[key] = true
	}

	return true
}

// plainKeywordString matches a keyword/value string of lower-case keywords, with no white space around "=", where
// each value is not empty and is either unquoted or quoted as a whole, without a backslash, a NUL byte or a quote
// inside it.
var plainKeywordString = regexp.MustCompile(`^` + connInfoSpaceClass + `*` + plainKeywordParam +
	`(` + connInfoSpaceClass + `+` + plainKeywordParam + `)*` + connInfoSpaceClass + `*$`)

const (
	connInfoSpaceClass = `[ \t\n\r\v\f]`
	plainKeywordParam  = `[a-z_]+=([^ \t\n\r\v\f'\\\x00]+|'[^'\\\x00]*')`
)

// isPlainKeywordString reports whether connStr matches plainKeywordString and its host is one plain host name. Then
// pgx and libpq read every value in the same way, and the dbname keyword that withDatabase appends stays a separate
// keyword.
func isPlainKeywordString(connStr string) bool {
	return plainKeywordString.MatchString(connStr) && plainHost.MatchString(keywordHost(connStr))
}

// keywordHost returns the last host value of the keyword/value string connStr.
func keywordHost(connStr string) string {
	host := ""

	forEachKeyword(connStr, func(key, value string) {
		if key == "host" {
			host = value
		}
	})

	return host
}

// takesAppendedDatabase reports whether the keyword/value string connStr can end in an empty value or in a backslash.
// Then the dbname keyword that withDatabase appends becomes part of that value, and libpq reads the text of the
// database name as keywords. A string that matches plainKeywordString closes every value, so a last value that ends
// in "=" (application_name=nightly=) does not take the database name.
func takesAppendedDatabase(connStr string) bool {
	if isURIConnString(connStr) || plainKeywordString.MatchString(connStr) {
		return false
	}

	trimmed := strings.TrimRight(connStr, connInfoSpace)

	return strings.HasSuffix(trimmed, "=") || strings.HasSuffix(trimmed, `\`)
}

// withDatabaseURI overrides the path component (the database) of a connection
// URI, leaving the query string (where sslmode and friends live) untouched.
func withDatabaseURI(connStr, dbName string) (string, error) {
	u, err := url.Parse(connStr)
	if err != nil {
		return "", fmt.Errorf("parse connection URI: %w", err)
	}

	u.Path = "/" + dbName

	return u.String(), nil
}

// withDatabaseKV appends a dbname keyword to a keyword/value DSN. libpq resolves
// duplicate keywords last-wins, so an existing dbname= earlier in the string is
// overridden. The value is libpq-escaped and single-quoted.
func withDatabaseKV(connStr, dbName string) string {
	trimmed := strings.TrimRight(connStr, " ")
	suffix := fmt.Sprintf("dbname='%s'", db.EscapeLibpqValue(dbName))

	if trimmed == "" {
		return suffix
	}

	return trimmed + " " + suffix
}

// sourcePgxConfig builds a pgx config that connects to dbName on the source.
// When connStr is non-empty the raw libpq string is parsed (so sslmode and every
// other option are preserved) with the database overridden to dbName via
// withDatabase; otherwise it parses the same connection string that pg_dump gets
// from the discrete connection fields (see discreteConnInfo).
// The password is taken from conn.Password and injected into the parsed config
// separately, so it never appears in the connection string itself.
func sourcePgxConfig(connStr string, conn Connection, dbName string) (*pgx.ConnConfig, error) {
	if connStr != "" {
		withDB, err := withDatabase(connStr, dbName)
		if err != nil {
			return nil, err
		}

		cfg, err := pgx.ParseConfig(withDB)
		if err != nil {
			return nil, fmt.Errorf("parse source connection string: %w", err)
		}

		cfg.Password = conn.Password

		return cfg, nil
	}

	if conn.rootCAs != nil {
		conn.SSLRootCert = ""
	}

	cfg, err := db.ParseConfig(discreteConnInfo(conn, dbName), conn.Password)
	if err != nil {
		return nil, fmt.Errorf("parse source DSN: %w", err)
	}

	if conn.rootCAs != nil {
		for _, tlsConfig := range append([]*tls.Config{cfg.TLSConfig}, fallbackTLSConfigs(cfg.Fallbacks)...) {
			if tlsConfig != nil {
				tlsConfig.RootCAs = conn.rootCAs
			}
		}
	}

	return cfg, nil
}

// discreteConnInfo returns the password-free connection string of the discrete connection fields for dbName.
func discreteConnInfo(conn Connection, dbName string) string {
	port := ""
	if conn.Port > 0 {
		port = strconv.Itoa(conn.Port)
	}

	return db.ConnInfo(conn.Host, port, conn.Username, dbName, conn.SSLMode, conn.SSLRootCert)
}

func fallbackTLSConfigs(fallbacks []*pgconn.FallbackConfig) []*tls.Config {
	configs := make([]*tls.Config, 0, len(fallbacks))

	for _, fallback := range fallbacks {
		configs = append(configs, fallback.TLSConfig)
	}

	return configs
}

// ValidateSourceTLS checks the sslmode and sslrootcert fields of source.connection. pg_dump (libpq) and the engine
// (pgx) must verify the source with the same CA: without sslrootcert they use different CA stores, and libpq accepts
// "system" only from version 16.
func ValidateSourceTLS(sslMode, sslRootCert string) error {
	const caHint = "set sslrootcert to a CA bundle file that exists at the same path in the engine container and " +
		"the dump container: a private CA file, or the distribution bundle such as /etc/ssl/certs/ca-certificates.crt " +
		"for a publicly trusted source"

	if sslRootCert == "system" {
		return fmt.Errorf(`sslrootcert "system" is not supported: %s`, caHint)
	}

	switch sslMode {
	case "", "disable", "allow", "prefer", "require":
		return nil

	case sslModeVerifyCA, sslModeVerifyFull:
		if sslRootCert == "" {
			return fmt.Errorf("sslmode %s requires sslrootcert: %s", sslMode, caHint)
		}

		return nil
	}

	return errors.New("invalid sslmode: use disable, allow, prefer, require, verify-ca or verify-full")
}

// ConfiguredSourceTLS returns the sslmode and sslrootcert fields of source.connection. They are empty when the source
// uses connectionString or RDS IAM, because the fields do not apply then.
func ConfiguredSourceTLS(opts DumpOptions) (sslMode, sslRootCert string) {
	if opts.Source.ConnectionString != "" || opts.Source.Type == sourceTypeRDS {
		return "", ""
	}

	return opts.Source.Connection.SSLMode, opts.Source.Connection.SSLRootCert
}
