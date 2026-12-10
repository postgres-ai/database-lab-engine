/*
2026 © Postgres.ai
*/

package logicalcdc

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Password references name environment variables of the engine whose values are sent to the host
// the start request names, so each side may reference only its own variables: DBLAB_CDC_SOURCE_*
// for the source and DBLAB_CDC_TARGET_* for the target. Anything else, such as PGPASSWORD, the
// masking salt or the other side's password, could otherwise be sent to a host of the caller's choosing.
var (
	sourcePasswordEnvRegexp = regexp.MustCompile(`^DBLAB_CDC_SOURCE_[A-Z0-9_]+$`)
	targetPasswordEnvRegexp = regexp.MustCompile(`^DBLAB_CDC_TARGET_[A-Z0-9_]+$`)
)

func passwordEnvRegexpFor(side string) *regexp.Regexp {
	if side == connSideTarget {
		return targetPasswordEnvRegexp
	}

	return sourcePasswordEnvRegexp
}

// validatePasswordEnvNames rejects a password reference outside its side's allowlist. The masking
// config's salt_env is not restricted: the salt is used locally and never sent anywhere.
func validatePasswordEnvNames(c ConsumerConfig) error {
	refs := []struct{ side, field, name string }{
		{connSideSource, "source_password_env", c.SourcePasswordEnv},
		{connSideTarget, "target_password_env", c.TargetPasswordEnv},
		{connSideSource, "source_sslpassword_env", c.SourceSSLPasswordEnv},
		{connSideTarget, "target_sslpassword_env", c.TargetSSLPasswordEnv},
	}

	for _, ref := range refs {
		allowed := passwordEnvRegexpFor(ref.side)
		if ref.name != "" && !allowed.MatchString(ref.name) {
			return fmt.Errorf("invalid %s name %q: must match %s", ref.field, ref.name, allowed.String())
		}
	}

	return nil
}

const (
	connSideSource = "source"
	connSideTarget = "target"

	// connSpaces is the whitespace of pgx's keyword/value parser (asciiSpace in pgconn).
	connSpaces = " \t\n\r\v\f"
)

// connSecrets reports which secrets a connection string carries: a password (URI userinfo, or any
// key that equals "password" ignoring case, in the URI query or as a keyword) and an sslpassword.
// A string it cannot read is taken to carry both, so a secret never passes for absent.
type connSecrets struct {
	password    bool
	sslPassword bool
}

func (s connSecrets) any() bool {
	return s.password || s.sslPassword
}

func (s connSecrets) union(o connSecrets) connSecrets {
	return connSecrets{password: s.password || o.password, sslPassword: s.sslPassword || o.sslPassword}
}

// ConnStringCarriesSecret reports whether a connection string embeds a password or an sslpassword,
// or cannot be read well enough to tell; such a string must never be written to disk.
func ConnStringCarriesSecret(connStr string) bool {
	return readConnSecrets(connStr).any()
}

// readConnSecrets reads the string in the form pgx reads it (a URI only with an exact
// postgres:// or postgresql:// prefix). A string that looks like a URI only after trimming or
// lower-casing is read as a URI as well, so its userinfo is never missed.
func readConnSecrets(connStr string) connSecrets {
	if strings.HasPrefix(connStr, "postgres://") || strings.HasPrefix(connStr, "postgresql://") {
		return uriSecrets(connStr)
	}

	found := keywordSecrets(connStr)

	trimmed := strings.TrimSpace(connStr)
	lower := strings.ToLower(trimmed)

	if strings.HasPrefix(lower, "postgres://") || strings.HasPrefix(lower, "postgresql://") {
		found = found.union(uriSecrets(trimmed))
	}

	return found
}

func uriSecrets(connStr string) connSecrets {
	doubt := connSecrets{password: true, sslPassword: true}

	u, err := url.Parse(connStr)
	if err != nil {
		return doubt
	}

	query, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return doubt
	}

	var found connSecrets

	if u.User != nil {
		_, found.password = u.User.Password()
	}

	for key, values := range query {
		nonEmpty := false

		for _, v := range values {
			nonEmpty = nonEmpty || v != ""
		}

		found.password = found.password || (nonEmpty && strings.EqualFold(key, "password"))
		found.sslPassword = found.sslPassword || (nonEmpty && strings.EqualFold(key, "sslpassword"))
	}

	return found
}

// keywordSecrets reads a keyword/value string exactly as pgx's parseKeywordValueSettings does: a
// key is everything before the next '=' trimmed of connSpaces, an unquoted value ends at one of
// connSpaces, a quoted value at the closing quote, with backslash escapes in both. Keys are
// compared ignoring case. A string pgx would reject is taken to carry both secrets.
func keywordSecrets(connStr string) connSecrets {
	doubt := connSecrets{password: true, sslPassword: true}

	var found connSecrets

	for s := connStr; len(s) > 0; {
		eqIdx := strings.IndexRune(s, '=')
		if eqIdx < 0 {
			return doubt
		}

		key := strings.Trim(s[:eqIdx], connSpaces)

		value, rest, ok := readConnValue(strings.TrimLeft(s[eqIdx+1:], connSpaces))
		if !ok || key == "" {
			return doubt
		}

		found.password = found.password || (value != "" && strings.EqualFold(key, "password"))
		found.sslPassword = found.sslPassword || (value != "" && strings.EqualFold(key, "sslpassword"))
		s = rest
	}

	return found
}

// readConnValue reads the value at the start of s as pgx does and returns it with the rest of s.
func readConnValue(s string) (string, string, bool) {
	if s == "" {
		return "", "", true
	}

	if s[0] != '\'' {
		end := 0

		for ; end < len(s) && !strings.ContainsRune(connSpaces, rune(s[end])); end++ {
			if s[end] == '\\' {
				end++

				if end == len(s) {
					return "", "", false
				}
			}
		}

		if end >= len(s) {
			return unescapeConnValue(s), "", true
		}

		return unescapeConnValue(s[:end]), s[end+1:], true
	}

	s = s[1:]
	end := 0

	for ; end < len(s) && s[end] != '\''; end++ {
		if s[end] == '\\' {
			end++
		}
	}

	if end >= len(s) {
		return "", "", false
	}

	return unescapeConnValue(s[:end]), s[end+1:], true
}

func unescapeConnValue(v string) string {
	return strings.ReplaceAll(strings.ReplaceAll(v, `\\`, `\`), `\'`, `'`)
}

// connRefs names the environment variables that hold the passwords of one connection, the way
// salt_env names the variable that holds the masking salt.
type connRefs struct {
	passwordEnv    string
	sslPasswordEnv string
}

// sessionSettings are the startup parameters of every CDC connection. With only pg_catalog and
// pg_temp on search_path, an object a database role creates is never found by name, so it cannot
// stand in for one the engine means; every statement names other objects with their schema.
var sessionSettings = map[string]string{"search_path": "pg_catalog, pg_temp"}

// sourceSessionSettings are added on the source. The first three keep the text of a value from
// depending on how the source database or role is configured, as PostgreSQL's apply worker does.
// With row_security off a read that a row-level security policy would filter fails instead, and no
// function of a policy runs as the CDC role.
var sourceSessionSettings = map[string]string{
	"datestyle": "ISO", "intervalstyle": "postgres", "extra_float_digits": "3", "row_security": "off",
}

// pinSessionSettings sets the startup parameters of one side, replacing every spelling of them the
// connection string carries. A startup parameter outranks the database and role settings and the
// options parameter.
func pinSessionSettings(side string, params map[string]string) {
	pinned := maps.Clone(sessionSettings)

	switch side {
	case connSideSource:
		maps.Copy(pinned, sourceSessionSettings)
	case connSideTarget:
		// pgoutput already carries changes made by source triggers, including FK actions.
		pinned["session_replication_role"] = "replica"
	}

	maps.DeleteFunc(params, func(name, _ string) bool {
		_, found := pinned[strings.ToLower(name)]

		return found
	})
	maps.Copy(params, pinned)
}

// resolveConnConfig parses the connection string of one side, injects the passwords its references
// name into the parsed config, never into the string, and pins the session settings. The string is
// never part of an error: a parse error names the side and the reason class only.
func resolveConnConfig(side, connStr string, refs connRefs) (*pgx.ConnConfig, error) {
	secrets := readConnSecrets(connStr)

	if refs.passwordEnv != "" && secrets.password {
		return nil, fmt.Errorf("%w: %s_dsn embeds a password and %s_password_env is set; use one of them", ErrInvalidConfig, side, side)
	}

	if refs.sslPasswordEnv != "" && secrets.sslPassword {
		return nil, fmt.Errorf("%w: %s_dsn embeds an sslpassword and %s_sslpassword_env is set; use one of them",
			ErrInvalidConfig, side, side)
	}

	sslPassword, err := lookupSecretEnv(refs.sslPasswordEnv, side+" sslpassword")
	if err != nil {
		return nil, err
	}

	opts := pgx.ParseConfigOptions{}
	if sslPassword != "" {
		opts.GetSSLPassword = func(context.Context) string { return sslPassword }
	}

	cfg, err := pgx.ParseConfigWithOptions(connStr, opts)
	if err != nil {
		return nil, fmt.Errorf("%w: %s_dsn cannot be parsed: %s", ErrInvalidConfig, side, connStringParseReason(err))
	}

	password, err := lookupSecretEnv(refs.passwordEnv, side+" password")
	if err != nil {
		return nil, err
	}

	if password != "" {
		cfg.Password = password
	}

	pinSessionSettings(side, cfg.RuntimeParams)

	return cfg, nil
}

func lookupSecretEnv(name, what string) (string, error) {
	if name == "" {
		return "", nil
	}

	value := os.Getenv(name)
	if strings.TrimSpace(value) == "" {
		return "", fmt.Errorf("%w: environment variable %q for the %s is not set or empty", ErrInvalidConfig, name, what)
	}

	return value, nil
}

// connStringParseReason classifies a parse error without its text, which can quote the string.
func connStringParseReason(err error) string {
	var (
		urlErr *url.Error
		numErr *strconv.NumError
	)

	switch {
	case errors.As(err, &urlErr):
		return "malformed URI"
	case errors.As(err, &numErr):
		return "a numeric setting such as the port is not a number"
	default:
		return "invalid connection string syntax or setting"
	}
}

// replicationConfig returns a copy of cfg that opens a logical replication connection.
func replicationConfig(cfg *pgx.ConnConfig) *pgconn.Config {
	out := cfg.Config.Copy()
	if out.RuntimeParams == nil {
		out.RuntimeParams = make(map[string]string)
	}

	out.RuntimeParams["replication"] = "database"

	return out
}

// sqlStateClassAuthorization is the SQLSTATE class of authentication failures (28000, 28P01).
const sqlStateClassAuthorization = "28"

// connectError wraps a connection failure of one side. An authentication failure on a side whose
// password comes from a reference says where the password is read: the engine's own environment,
// which changes only when the engine process or container is restarted with the new value.
func (c *Consumer) connectError(side, what string, err error) error {
	wrapped := fmt.Errorf("connect %s: %w", what, err)

	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || !strings.HasPrefix(pgErr.Code, sqlStateClassAuthorization) {
		return wrapped
	}

	field, ref := "source_password_env", c.cfg.SourcePasswordEnv
	if side == connSideTarget {
		field, ref = "target_password_env", c.cfg.TargetPasswordEnv
	}

	if ref == "" {
		return wrapped
	}

	return fmt.Errorf("%w; the %s password is read from the engine environment variable %s (%s), which changes only "+
		"when the engine is restarted with the new value: after a password rotation, update the variable and restart "+
		"the engine container", wrapped, side, ref, field)
}
