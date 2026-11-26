/*
2026 © Postgres.ai
*/

package joe

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const (
	defaultImpersonateRole = "authenticated"
	superuserRoleName      = "postgres"
	defaultPlanOptsCap     = 4
	pgSQLStateClassLen     = 2
	pgErrQueryCanceled     = "57014"
)

var validRoleIdentifierRe = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]{0,62}$`)

// BuildExplainSQL constructs a lowercase PostgreSQL explain statement for ExplainRequest.
func BuildExplainSQL(req ExplainRequest, query string) string {
	opts := []string{"analyze"}

	if boolOrDefault(req.Buffers, true) {
		opts = append(opts, "buffers")
	}

	if req.Costs != nil {
		opts = append(opts, fmt.Sprintf("costs %t", *req.Costs))
	}

	if req.Timing != nil {
		opts = append(opts, fmt.Sprintf("timing %t", *req.Timing))
	}

	if boolOrDefault(req.Verbose, false) {
		opts = append(opts, "verbose")
	}

	if boolOrDefault(req.WAL, false) {
		opts = append(opts, "wal")
	}

	if boolOrDefault(req.Settings, false) {
		opts = append(opts, "settings")
	}

	opts = append(opts, "format json")

	return fmt.Sprintf("explain (%s) %s", strings.Join(opts, ", "), strings.TrimSpace(query))
}

// BuildPlanSQL constructs a lowercase PostgreSQL explain statement without analyze.
func BuildPlanSQL(req PlanRequest, query string) string {
	opts := make([]string, 0, defaultPlanOptsCap)

	if req.Costs != nil {
		opts = append(opts, fmt.Sprintf("costs %t", *req.Costs))
	}

	if boolOrDefault(req.Verbose, false) {
		opts = append(opts, "verbose")
	}

	if boolOrDefault(req.Settings, false) {
		opts = append(opts, "settings")
	}

	opts = append(opts, "format json")

	return fmt.Sprintf("explain (%s) %s", strings.Join(opts, ", "), strings.TrimSpace(query))
}

// ValidateRoleIdentifier validates that role is a safe PostgreSQL identifier matching
// ^[a-zA-Z_][a-zA-Z0-9_]{0,62}$. An empty string is allowed and returns "".
func ValidateRoleIdentifier(role string) (string, error) {
	trimmed := strings.TrimSpace(role)
	if trimmed == "" {
		return "", nil
	}

	if !validRoleIdentifierRe.MatchString(trimmed) {
		return "", models.New(models.ErrCodeBadRequest, fmt.Sprintf("invalid PostgreSQL role identifier %q", trimmed))
	}

	return trimmed, nil
}

// IsSuperuserRole reports whether role refers to the default PostgreSQL superuser role.
func IsSuperuserRole(role string) bool {
	return strings.EqualFold(strings.TrimSpace(role), superuserRoleName)
}

// BuildRoleStatement builds a safe `set local role <role>` SQL statement.
func BuildRoleStatement(role string) (string, error) {
	validated, err := ValidateRoleIdentifier(role)
	if err != nil {
		return "", err
	}

	if validated == "" {
		return "", nil
	}

	return fmt.Sprintf("set local role %s", validated), nil
}

// BuildExecRoleStatement builds a safe `set role <role>` SQL statement for connection-scoped exec.
func BuildExecRoleStatement(role string) (string, error) {
	validated, err := ValidateRoleIdentifier(role)
	if err != nil {
		return "", err
	}

	if validated == "" {
		return "", nil
	}

	return fmt.Sprintf("set role %s", validated), nil
}

// BuildJWTClaimsStatement builds a safe PostgreSQL `set local request.jwt.claims = '...'`
// statement for Supabase RLS impersonation testing.
func BuildJWTClaimsStatement(rawClaims json.RawMessage) (string, error) {
	trimmed := bytes.TrimSpace(rawClaims)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", nil
	}

	if !json.Valid(trimmed) {
		return "", models.New(models.ErrCodeBadRequest, "impersonate_jwt_claims must be valid JSON")
	}

	// Support both raw JSON object and JSON-encoded string containing a JSON object.
	if trimmed[0] == '"' {
		var inner string
		if err := json.Unmarshal(trimmed, &inner); err != nil {
			return "", models.New(models.ErrCodeBadRequest, "invalid impersonate_jwt_claims string")
		}

		trimmed = bytes.TrimSpace([]byte(inner))
		if len(trimmed) == 0 || !json.Valid(trimmed) {
			return "", models.New(models.ErrCodeBadRequest, "impersonate_jwt_claims string must contain valid JSON")
		}
	}

	if trimmed[0] != '{' {
		return "", models.New(models.ErrCodeBadRequest, "impersonate_jwt_claims must be a JSON object")
	}

	var compacted bytes.Buffer
	if err := json.Compact(&compacted, trimmed); err != nil {
		return "", models.New(models.ErrCodeBadRequest, fmt.Sprintf("failed to compact impersonate_jwt_claims: %v", err))
	}

	escaped := strings.ReplaceAll(compacted.String(), "'", "''")

	return fmt.Sprintf("set local request.jwt.claims = '%s'", escaped), nil
}

// BuildSetupStatements builds ordered transaction-local setup statements. When JWT claims are
// provided, `set local role <role>` (defaulting to `authenticated`) is emitted BEFORE
// `set local request.jwt.claims = '...'` so PostgreSQL RLS policies execute instead of being
// bypassed by superuser privileges.
func BuildSetupStatements(role string, jwtClaims json.RawMessage) ([]string, error) {
	claimsStmt, err := BuildJWTClaimsStatement(jwtClaims)
	if err != nil {
		return nil, err
	}

	validRole, err := ValidateRoleIdentifier(role)
	if err != nil {
		return nil, err
	}

	if claimsStmt != "" {
		if validRole == "" {
			validRole = defaultImpersonateRole
		}

		if IsSuperuserRole(validRole) {
			return nil, models.New(models.ErrCodeBadRequest, "impersonation role must not be a superuser role")
		}

		return []string{fmt.Sprintf("set local role %s", validRole), claimsStmt}, nil
	}

	if validRole != "" {
		return []string{fmt.Sprintf("set local role %s", validRole)}, nil
	}

	return nil, nil
}

// ClassifyPGError maps user-facing PostgreSQL syntax, semantic, privilege, RLS, and data errors
// (pgconn.PgError) to HTTP 400 BAD_REQUEST instead of HTTP 500 INTERNAL_ERROR.
func ClassifyPGError(err error) error {
	if err == nil {
		return nil
	}

	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return err
	}

	if !isUserPGErrorCode(pgErr.Code) {
		return err
	}

	msg := pgErr.Message
	if pgErr.Detail != "" {
		msg = fmt.Sprintf("%s: %s", msg, pgErr.Detail)
	}

	if pgErr.Code != "" {
		msg = fmt.Sprintf("%s (SQLSTATE %s)", msg, pgErr.Code)
	}

	return models.New(models.ErrCodeBadRequest, msg)
}

func isUserPGErrorCode(code string) bool {
	if len(code) < pgSQLStateClassLen {
		return false
	}

	if code == pgErrQueryCanceled {
		return true
	}

	switch code[:pgSQLStateClassLen] {
	case "0A", "22", "23", "25", "26", "27", "28", "2B", "2D", "2F",
		"34", "38", "39", "3B", "3D", "3F", "42", "44", "P0":
		return true
	default:
		return false
	}
}

func boolOrDefault(val *bool, fallback bool) bool {
	if val == nil {
		return fallback
	}

	return *val
}

func passLabel(pass, total int) string {
	if total <= 1 {
		return "single"
	}

	if pass == 1 {
		return "cold"
	}

	return "warm"
}
