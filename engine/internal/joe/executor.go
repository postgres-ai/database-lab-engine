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

const (
	dsnPartsCap = 5

	// defaultStatementTimeout bounds a single explain or exec statement on a clone.
	defaultStatementTimeout = 5 * time.Minute

	// deadlineGrace is added on top of the statement timeout for the context deadline, which also
	// stops a statement that changed its own statement_timeout.
	deadlineGrace = 10 * time.Second
)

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

	// fallbackIsCloneUser marks a FallbackRole taken from the clone's own record. Such a name was
	// created by the engine with any characters the caller chose, so it is quoted, while a role
	// named in the request has to be a plain identifier.
	fallbackIsCloneUser bool
}

// fallbackRoleStatement builds the statement that switches to the plan's fallback role, or an
// empty string when no switch is needed.
func (p ConnectionPlan) fallbackRoleStatement(command string) (string, error) {
	if p.FallbackRole == "" || IsSuperuserRole(p.FallbackRole) {
		return "", nil
	}

	if p.fallbackIsCloneUser {
		return command + " " + pgx.Identifier{p.FallbackRole}.Sanitize(), nil
	}

	role, err := ValidateRoleIdentifier(p.FallbackRole)
	if err != nil {
		return "", err
	}

	return command + " " + role, nil
}

// PGXExecutor is the default QueryExecutor backed by pgx/v5.
type PGXExecutor struct {
	connector        CloneConnector
	statementTimeout func() time.Duration
}

// NewPGXExecutor builds a pgx/v5 executor. When provider implements CloneConnector (as
// *cloning.Base does), every clone is reached through the engine's own local connection.
func NewPGXExecutor(provider CloneProvider) *PGXExecutor {
	var connector CloneConnector
	if c, ok := provider.(CloneConnector); ok && !isNilInterface(provider) {
		connector = c
	}

	return &PGXExecutor{connector: connector}
}

// WithStatementTimeout makes the executor ask limit for the statement timeout at the start of every
// call, so a reloaded configuration applies to the next statement. A non-positive value keeps the
// default of 5 minutes. The whole call is also bound by a context deadline slightly above it.
func (e *PGXExecutor) WithStatementTimeout(limit func() time.Duration) *PGXExecutor {
	e.statementTimeout = limit

	return e
}

// currentStatementTimeout returns the limit for the call that is starting.
func (e *PGXExecutor) currentStatementTimeout() time.Duration {
	if e.statementTimeout == nil {
		return defaultStatementTimeout
	}

	if timeout := e.statementTimeout(); timeout > 0 {
		return timeout
	}

	return defaultStatementTimeout
}

// statementTimeoutSQL builds the session setting that makes Postgres cancel a long statement.
func statementTimeoutSQL(timeout time.Duration) string {
	return fmt.Sprintf("set statement_timeout = %d", timeout.Milliseconds())
}

// QueryExplain executes an explain statement inside a rolled-back transaction so any set local
// statements (such as role switching and request.jwt.claims) and DML explain analyze calls leave
// clone state intact.
func (e *PGXExecutor) QueryExplain(ctx context.Context, clone *models.Clone, input ExplainQueryInput) (string, error) {
	timeout := e.currentStatementTimeout()

	ctx, cancel := context.WithTimeout(ctx, timeout+deadlineGrace)
	defer cancel()

	conn, plan, err := e.connect(ctx, clone, input.Username, timeout)
	if err != nil {
		return "", err
	}

	defer closeConn(conn)

	tx, err := conn.Begin(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to begin explain transaction: %w", ClassifyPGError(err))
	}

	defer func() { _ = tx.Rollback(ctx) }()

	setupStmts, err := mergeFallbackRoleSetup(plan, input.SetupStatements)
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
	timeout := e.currentStatementTimeout()

	ctx, cancel := context.WithTimeout(ctx, timeout+deadlineGrace)
	defer cancel()

	conn, plan, err := e.connect(ctx, clone, input.Username, timeout)
	if err != nil {
		return ExecQueryResult{}, err
	}

	defer closeConn(conn)

	roleStmt, err := execRoleStatement(plan, input.Role)
	if err != nil {
		return ExecQueryResult{}, err
	}

	if roleStmt != "" {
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

// closeConn closes conn with its own short deadline, so the connection is released even when the
// statement context has already expired.
func closeConn(conn *pgx.Conn) {
	ctx, cancel := context.WithTimeout(context.Background(), deadlineGrace)
	defer cancel()

	_ = conn.Close(ctx)
}

func (e *PGXExecutor) connect(ctx context.Context, clone *models.Clone, requestedUser string,
	timeout time.Duration) (*pgx.Conn, ConnectionPlan, error) {
	plan, err := PlanCloneConnection(clone, requestedUser, e.connector != nil)
	if err != nil {
		return nil, ConnectionPlan{}, err
	}

	conn, err := e.dial(ctx, clone.ID, plan)
	if err != nil {
		return nil, ConnectionPlan{}, fmt.Errorf("failed to connect to clone %q: %w", clone.ID, err)
	}

	if _, err := conn.Exec(ctx, statementTimeoutSQL(timeout)); err != nil {
		closeConn(conn)

		return nil, ConnectionPlan{}, fmt.Errorf("failed to set statement timeout on clone %q: %w", clone.ID, err)
	}

	return conn, plan, nil
}

func (e *PGXExecutor) dial(ctx context.Context, cloneID string, plan ConnectionPlan) (*pgx.Conn, error) {
	if plan.UseConnector {
		return e.connector.ConnectToClone(ctx, cloneID)
	}

	return pgx.Connect(ctx, plan.DSN)
}

// PlanCloneConnection resolves how to connect to a clone. With a connector the engine uses its
// own local connection for every clone and runs statements under the requested user, else the
// clone's user, so objects they create belong to that role. No switch is made for the default
// superuser or an empty user. The role is a convenience, not an access boundary: access to
// a clone is decided by the engine before a statement reaches the executor. Without a connector
// the clone's connection parameters are used.
func PlanCloneConnection(clone *models.Clone, requestedUser string, hasConnector bool) (ConnectionPlan, error) {
	if clone == nil {
		return ConnectionPlan{}, models.New(models.ErrCodeNotFound, "clone not found")
	}

	validReqUser, err := ValidateRoleIdentifier(requestedUser)
	if err != nil {
		return ConnectionPlan{}, err
	}

	targetUser := strings.TrimSpace(clone.DB.Username)
	if validReqUser != "" {
		targetUser = validReqUser
	}

	if hasConnector {
		return ConnectionPlan{
			UseConnector: true, EffectiveUser: targetUser, FallbackRole: targetUser, fallbackIsCloneUser: validReqUser == "",
		}, nil
	}

	dsn, err := BuildCloneDSNForUser(clone, validReqUser)
	if err != nil {
		return ConnectionPlan{}, err
	}

	return ConnectionPlan{DSN: dsn, EffectiveUser: targetUser}, nil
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

// execRoleStatement picks the role an exec statement runs under: the one named in the request,
// else the plan's fallback role.
func execRoleStatement(plan ConnectionPlan, requestedRole string) (string, error) {
	if strings.TrimSpace(requestedRole) != "" {
		return BuildExecRoleStatement(requestedRole)
	}

	return plan.fallbackRoleStatement("set role")
}

func mergeFallbackRoleSetup(plan ConnectionPlan, setupStmts []string) ([]string, error) {
	for _, stmt := range setupStmts {
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(stmt)), "set local role ") {
			return setupStmts, nil
		}
	}

	roleStmt, err := plan.fallbackRoleStatement("set local role")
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
