/*
2026 © Postgres.ai
*/

package joe

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/engine/postgres/tools/db"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/client/dblabapi/types"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const dsnPartsCap = 5

var connStrUserTokenRe = regexp.MustCompile(`(?:\buser\s*=\s*(?:'(?:\\.|[^'])*'|\S+))`)

// CloneProvider defines the subset of DBLab cloning.Base required by embedded Joe.
type CloneProvider interface {
	GetClone(id string) (*models.Clone, error)
	ResetClone(cloneID string, resetOptions types.ResetCloneRequest) error
}

// CloneConnector is an optional interface implemented by cloning.Base for direct local clone
// connections via Unix socket or container host.
type CloneConnector interface {
	ConnectToClone(ctx context.Context, cloneID string) (*pgx.Conn, error)
}

// ExplainQueryInput captures the SQL and optional transaction setup statements for an explain pass.
type ExplainQueryInput struct {
	SQL             string
	SetupStatements []string
	Pass            int
	Role            string
	Username        string
}

// ExecQueryInput captures the SQL and optional role/username overrides for DDL/DML execution.
type ExecQueryInput struct {
	SQL      string
	Role     string
	Username string
}

// ExecQueryResult captures the result of executing a DDL/DML statement on a clone.
type ExecQueryResult struct {
	CommandTag   string
	RowsAffected int64
	Duration     time.Duration
}

// QueryExecutor executes explain and DDL/DML statements against a resolved DBLab clone.
type QueryExecutor interface {
	QueryExplain(ctx context.Context, clone *models.Clone, input ExplainQueryInput) (string, error)
	ExecQuery(ctx context.Context, clone *models.Clone, input ExecQueryInput) (ExecQueryResult, error)
}

// ConnectionPlan describes how PGXExecutor will connect to a target clone.
type ConnectionPlan struct {
	UseConnector  bool
	DSN           string
	EffectiveUser string
	FallbackRole  string
}

// PGXExecutor is the default QueryExecutor backed by pgx/v5.
type PGXExecutor struct {
	connector      CloneConnector
	allowSuperuser bool
}

// NewPGXExecutor builds a pgx/v5 executor. When provider implements CloneConnector (as
// *cloning.Base does), it can connect locally for unrestricted clones while preferring
// clone-configured non-superuser credentials when present.
func NewPGXExecutor(provider CloneProvider) *PGXExecutor {
	var connector CloneConnector
	if c, ok := provider.(CloneConnector); ok {
		connector = c
	}

	return &PGXExecutor{connector: connector}
}

// WithAllowSuperuser configures whether superuser connector fallback is permitted for
// restricted clones lacking direct connection parameters.
func (e *PGXExecutor) WithAllowSuperuser(allow bool) *PGXExecutor {
	e.allowSuperuser = allow

	return e
}

// QueryExplain executes an explain statement inside a rolled-back transaction so any set local
// statements (such as role switching and request.jwt.claims) and DML explain analyze calls leave
// clone state intact.
func (e *PGXExecutor) QueryExplain(ctx context.Context, clone *models.Clone, input ExplainQueryInput) (string, error) {
	conn, plan, err := e.connect(ctx, clone, input.Username)
	if err != nil {
		return "", err
	}

	defer func() { _ = conn.Close(ctx) }()

	tx, err := conn.Begin(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to begin explain transaction: %w", ClassifyPGError(err))
	}

	defer func() { _ = tx.Rollback(ctx) }()

	setupStmts, err := mergeFallbackRoleSetup(plan.FallbackRole, input.SetupStatements)
	if err != nil {
		return "", err
	}

	for _, stmt := range setupStmts {
		if _, err := tx.Exec(ctx, stmt); err != nil {
			return "", ClassifyPGError(fmt.Errorf("failed to execute setup statement: %w", err))
		}
	}

	rows, err := tx.Query(ctx, input.SQL)
	if err != nil {
		return "", ClassifyPGError(fmt.Errorf("failed to execute explain query: %w", err))
	}

	defer rows.Close()

	var out strings.Builder

	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			return "", fmt.Errorf("failed to scan explain output: %w", err)
		}

		if out.Len() > 0 {
			out.WriteByte('\n')
		}

		out.WriteString(line)
	}

	if err := rows.Err(); err != nil {
		return "", ClassifyPGError(fmt.Errorf("failed to read explain rows: %w", err))
	}

	return out.String(), nil
}

// ExecQuery executes a DDL/DML statement against the target clone.
func (e *PGXExecutor) ExecQuery(ctx context.Context, clone *models.Clone, input ExecQueryInput) (ExecQueryResult, error) {
	conn, plan, err := e.connect(ctx, clone, input.Username)
	if err != nil {
		return ExecQueryResult{}, err
	}

	defer func() { _ = conn.Close(ctx) }()

	effectiveRole := strings.TrimSpace(input.Role)
	if effectiveRole == "" && plan.FallbackRole != "" && !IsSuperuserRole(plan.FallbackRole) {
		effectiveRole = plan.FallbackRole
	}

	if effectiveRole != "" {
		roleStmt, err := BuildExecRoleStatement(effectiveRole)
		if err != nil {
			return ExecQueryResult{}, err
		}

		if _, err := conn.Exec(ctx, roleStmt); err != nil {
			return ExecQueryResult{}, ClassifyPGError(fmt.Errorf("failed to switch execution role: %w", err))
		}
	}

	start := time.Now()

	tag, err := conn.Exec(ctx, input.SQL)
	if err != nil {
		return ExecQueryResult{}, ClassifyPGError(fmt.Errorf("failed to execute statement: %w", err))
	}

	return ExecQueryResult{
		CommandTag:   tag.String(),
		RowsAffected: tag.RowsAffected(),
		Duration:     time.Since(start),
	}, nil
}

func (e *PGXExecutor) connect(ctx context.Context, clone *models.Clone, requestedUser string) (*pgx.Conn, ConnectionPlan, error) {
	plan, err := PlanCloneConnection(clone, requestedUser, e.connector != nil, e.allowSuperuser)
	if err != nil {
		return nil, ConnectionPlan{}, err
	}

	if plan.UseConnector {
		conn, err := e.connector.ConnectToClone(ctx, clone.ID)
		if err == nil {
			return conn, plan, nil
		}

		if plan.DSN == "" {
			return nil, ConnectionPlan{}, fmt.Errorf("failed to connect to clone %q: %w", clone.ID, err)
		}
	}

	conn, err := pgx.Connect(ctx, plan.DSN)
	if err != nil {
		return nil, ConnectionPlan{}, fmt.Errorf("failed to connect to clone %q: %w", clone.ID, err)
	}

	return conn, plan, nil
}

// PlanCloneConnection resolves how to connect to a clone while enforcing non-superuser
// restrictions: restricted clones prefer their own configured credentials and refuse superuser
// connector fallback unless explicitly permitted.
func PlanCloneConnection(clone *models.Clone, requestedUser string, hasConnector, allowSuperuser bool) (ConnectionPlan, error) {
	if clone == nil {
		return ConnectionPlan{}, models.New(models.ErrCodeNotFound, "clone not found")
	}

	validReqUser, err := ValidateRoleIdentifier(requestedUser)
	if err != nil {
		return ConnectionPlan{}, err
	}

	if validReqUser != "" && IsSuperuserRole(validReqUser) && !allowSuperuser {
		return ConnectionPlan{}, models.New(models.ErrCodeUnauthorized, "superuser execution is not permitted")
	}

	cloneUser := strings.TrimSpace(clone.DB.Username)
	isRestrictedClone := cloneUser != "" && !IsSuperuserRole(cloneUser)

	targetUser := cloneUser
	if validReqUser != "" {
		targetUser = validReqUser
	}

	dsn, dsnErr := BuildCloneDSNForUser(clone, validReqUser)

	if isRestrictedClone || validReqUser != "" {
		if dsnErr == nil {
			return ConnectionPlan{
				UseConnector:  false,
				DSN:           dsn,
				EffectiveUser: targetUser,
			}, nil
		}

		if !hasConnector {
			return ConnectionPlan{}, dsnErr
		}

		if !allowSuperuser {
			return ConnectionPlan{}, models.New(
				models.ErrCodeUnauthorized,
				fmt.Sprintf("refusing superuser connection to restricted clone %q without explicit permission", clone.ID),
			)
		}

		return ConnectionPlan{
			UseConnector:  true,
			EffectiveUser: targetUser,
			FallbackRole:  targetUser,
		}, nil
	}

	if hasConnector {
		return ConnectionPlan{
			UseConnector:  true,
			DSN:           dsn,
			EffectiveUser: cloneUser,
		}, nil
	}

	if dsnErr != nil {
		return ConnectionPlan{}, dsnErr
	}

	return ConnectionPlan{
		UseConnector:  false,
		DSN:           dsn,
		EffectiveUser: cloneUser,
	}, nil
}

// BuildCloneDSN constructs a libpq/pgx connection string from clone.DB metadata.
func BuildCloneDSN(clone *models.Clone) (string, error) {
	return BuildCloneDSNForUser(clone, "")
}

// BuildCloneDSNForUser constructs a libpq/pgx connection string from clone.DB metadata,
// optionally overriding the database username.
func BuildCloneDSNForUser(clone *models.Clone, usernameOverride string) (string, error) {
	if clone == nil {
		return "", models.New(models.ErrCodeNotFound, "clone not found")
	}

	override, err := ValidateRoleIdentifier(usernameOverride)
	if err != nil {
		return "", err
	}

	if base := strings.TrimSpace(clone.DB.ConnStr); base != "" {
		if override != "" {
			userPart := "user=" + db.QuoteLibpqValue(override)
			if connStrUserTokenRe.MatchString(base) {
				base = connStrUserTokenRe.ReplaceAllString(base, userPart)
			} else {
				base = fmt.Sprintf("%s %s", base, userPart)
			}
		}

		if clone.DB.Password != "" && !strings.Contains(base, "password=") {
			return fmt.Sprintf("%s password=%s", base, db.QuoteLibpqValue(clone.DB.Password)), nil
		}

		return base, nil
	}

	hasEndpoint := clone.DB.Host != "" || clone.DB.Port != "" || clone.DB.DBName != ""
	if !hasEndpoint {
		return "", models.New(models.ErrCodeBadRequest, fmt.Sprintf("clone %q has no connection parameters", clone.ID))
	}

	parts := make([]string, 0, dsnPartsCap)

	if clone.DB.Host != "" {
		parts = append(parts, "host="+db.QuoteLibpqValue(clone.DB.Host))
	}

	if clone.DB.Port != "" {
		parts = append(parts, "port="+clone.DB.Port)
	}

	user := clone.DB.Username
	if override != "" {
		user = override
	}

	if user != "" {
		parts = append(parts, "user="+db.QuoteLibpqValue(user))
	}

	if clone.DB.Password != "" {
		parts = append(parts, "password="+db.QuoteLibpqValue(clone.DB.Password))
	}

	if clone.DB.DBName != "" {
		parts = append(parts, "dbname="+db.QuoteLibpqValue(clone.DB.DBName))
	}

	return strings.Join(parts, " "), nil
}

func mergeFallbackRoleSetup(fallbackRole string, setupStmts []string) ([]string, error) {
	if fallbackRole == "" || IsSuperuserRole(fallbackRole) {
		return setupStmts, nil
	}

	for _, stmt := range setupStmts {
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(stmt)), "set local role ") {
			return setupStmts, nil
		}
	}

	roleStmt, err := BuildRoleStatement(fallbackRole)
	if err != nil {
		return nil, err
	}

	if roleStmt == "" {
		return setupStmts, nil
	}

	merged := make([]string, 0, len(setupStmts)+1)
	merged = append(merged, roleStmt)
	merged = append(merged, setupStmts...)

	return merged, nil
}
