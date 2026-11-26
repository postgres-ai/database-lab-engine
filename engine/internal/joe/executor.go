/*
2026 © Postgres.ai
*/

package joe

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/engine/postgres/tools/db"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/client/dblabapi/types"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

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
	ExecQuery(ctx context.Context, clone *models.Clone, query string) (ExecQueryResult, error)
}

// PGXExecutor is the default QueryExecutor backed by pgx/v5.
type PGXExecutor struct {
	connector CloneConnector
}

// NewPGXExecutor builds a pgx/v5 executor. When provider implements CloneConnector (as
// *cloning.Base does), it prefers direct clone connections before falling back to clone.DB DSN.
func NewPGXExecutor(provider CloneProvider) *PGXExecutor {
	var connector CloneConnector
	if c, ok := provider.(CloneConnector); ok {
		connector = c
	}

	return &PGXExecutor{connector: connector}
}

// QueryExplain executes an explain statement inside a rolled-back transaction so any set local
// statements (such as request.jwt.claims) and DML explain analyze calls leave clone state intact.
func (e *PGXExecutor) QueryExplain(ctx context.Context, clone *models.Clone, input ExplainQueryInput) (string, error) {
	conn, err := e.connect(ctx, clone)
	if err != nil {
		return "", err
	}

	defer func() { _ = conn.Close(ctx) }()

	tx, err := conn.Begin(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to begin explain transaction: %w", err)
	}

	defer func() { _ = tx.Rollback(ctx) }()

	for _, stmt := range input.SetupStatements {
		if _, err := tx.Exec(ctx, stmt); err != nil {
			return "", fmt.Errorf("failed to execute setup statement: %w", err)
		}
	}

	rows, err := tx.Query(ctx, input.SQL)
	if err != nil {
		return "", fmt.Errorf("failed to execute explain query: %w", err)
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
		return "", fmt.Errorf("failed to read explain rows: %w", err)
	}

	return out.String(), nil
}

// ExecQuery executes a DDL/DML statement against the target clone.
func (e *PGXExecutor) ExecQuery(ctx context.Context, clone *models.Clone, query string) (ExecQueryResult, error) {
	conn, err := e.connect(ctx, clone)
	if err != nil {
		return ExecQueryResult{}, err
	}

	defer func() { _ = conn.Close(ctx) }()

	start := time.Now()

	tag, err := conn.Exec(ctx, query)
	if err != nil {
		return ExecQueryResult{}, fmt.Errorf("failed to execute statement: %w", err)
	}

	return ExecQueryResult{
		CommandTag:   tag.String(),
		RowsAffected: tag.RowsAffected(),
		Duration:     time.Since(start),
	}, nil
}

func (e *PGXExecutor) connect(ctx context.Context, clone *models.Clone) (*pgx.Conn, error) {
	if clone == nil {
		return nil, models.New(models.ErrCodeNotFound, "clone not found")
	}

	if e.connector != nil {
		conn, err := e.connector.ConnectToClone(ctx, clone.ID)
		if err == nil {
			return conn, nil
		}
	}

	dsn, err := BuildCloneDSN(clone)
	if err != nil {
		return nil, err
	}

	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to clone %q: %w", clone.ID, err)
	}

	return conn, nil
}

// BuildCloneDSN constructs a libpq/pgx connection string from clone.DB metadata.
func BuildCloneDSN(clone *models.Clone) (string, error) {
	if clone == nil {
		return "", models.New(models.ErrCodeNotFound, "clone not found")
	}

	parts := make([]string, 0, 5)

	if strings.TrimSpace(clone.DB.ConnStr) != "" {
		base := strings.TrimSpace(clone.DB.ConnStr)
		if clone.DB.Password != "" && !strings.Contains(base, "password=") {
			return fmt.Sprintf("%s password=%s", base, db.QuoteLibpqValue(clone.DB.Password)), nil
		}

		return base, nil
	}

	if clone.DB.Host != "" {
		parts = append(parts, "host="+db.QuoteLibpqValue(clone.DB.Host))
	}

	if clone.DB.Port != "" {
		parts = append(parts, "port="+clone.DB.Port)
	}

	if clone.DB.Username != "" {
		parts = append(parts, "user="+db.QuoteLibpqValue(clone.DB.Username))
	}

	if clone.DB.Password != "" {
		parts = append(parts, "password="+db.QuoteLibpqValue(clone.DB.Password))
	}

	if clone.DB.DBName != "" {
		parts = append(parts, "dbname="+db.QuoteLibpqValue(clone.DB.DBName))
	}

	if len(parts) == 0 {
		return "", models.New(models.ErrCodeBadRequest, fmt.Sprintf("clone %q has no connection parameters", clone.ID))
	}

	return strings.Join(parts, " "), nil
}
