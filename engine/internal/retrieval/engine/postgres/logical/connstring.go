/*
2026 © Postgres.ai
*/

package logical

import (
	"crypto/tls"
	"errors"
	"fmt"
	"net/url"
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

	const space = " \t\n\r\v\f"

	rest := connStr

	for {
		key, value, found := strings.Cut(rest, "=")
		if !found {
			return mode
		}

		value = strings.TrimLeft(value, space)
		quoted := strings.HasPrefix(value, "'")

		if quoted {
			value = value[1:]
		}

		var parsed strings.Builder

		end := 0

		for ; end < len(value); end++ {
			c := value[end]
			if (quoted && c == '\'') || (!quoted && strings.IndexByte(space, c) >= 0) {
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
