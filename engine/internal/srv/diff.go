/*
2026 © Postgres.ai
*/

package srv

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/gorilla/mux"
	"github.com/jackc/pgx/v5"

	"gitlab.com/postgres-ai/database-lab/v3/internal/diff"
	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/api"
	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/mw"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/log"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const (
	// diffTimeout bounds a whole diff request: two inspections and the comparison.
	diffTimeout = 5 * time.Minute
	// diffStatementTimeout bounds every catalog query and exact count run against a clone.
	diffStatementTimeout = "60s"
	maxIdentifierLength  = 63
)

// cloneInspector reads what a diff needs from one clone.
type cloneInspector func(ctx context.Context, cloneID string, opts diff.InspectOptions) (*diff.Inspection, error)

type diffHandler struct {
	inspect cloneInspector
	now     func() time.Time
}

func (s *Server) registerDiffRoutes(r *mux.Router, authMW *mw.Auth) {
	h := &diffHandler{inspect: s.inspectClone, now: time.Now}

	r.HandleFunc("/diff", authMW.Authorized(h.diffClones)).Methods(http.MethodPost)
}

func (h *diffHandler) diffClones(w http.ResponseWriter, r *http.Request) {
	var req models.DiffRequest

	if err := api.ReadJSON(r, &req); err != nil {
		api.SendDecodeError(w, r, err)
		return
	}

	if msg := validateDiffRequest(req); msg != "" {
		api.SendBadRequestError(w, r, msg)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), diffTimeout)
	defer cancel()

	opts := diff.InspectOptions{Schemas: diff.InspectSchemas(req), IncludeData: req.IncludeData, Stats: diff.DefaultStatsOptions()}

	src, err := h.inspect(ctx, req.SourceCloneID, opts)
	if err != nil {
		api.SendError(w, r, err)
		return
	}

	dst, err := h.inspect(ctx, req.TargetCloneID, opts)
	if err != nil {
		api.SendError(w, r, err)
		return
	}

	resp := diff.BuildResponse(req, src, dst)
	resp.GeneratedAt = h.now().UTC()

	if err := api.WriteJSON(w, http.StatusOK, resp); err != nil {
		log.Err("failed to write diff response:", err)
	}
}

func validateDiffRequest(req models.DiffRequest) string {
	switch {
	case req.SourceCloneID == "" || req.TargetCloneID == "":
		return "sourceCloneId and targetCloneId are required"
	case req.SourceCloneID == req.TargetCloneID:
		return "sourceCloneId and targetCloneId must differ"
	}

	for _, list := range [][]string{req.Schemas, req.PostgRESTSchemas} {
		for _, name := range list {
			if name == "" || len(name) > maxIdentifierLength {
				return fmt.Sprintf("invalid schema name %q", name)
			}
		}
	}

	return ""
}

// inspectClone reads the clone in a read-only repeatable read transaction, so the schema and the
// statistics come from one consistent snapshot and nothing is written to the clone.
func (s *Server) inspectClone(ctx context.Context, cloneID string, opts diff.InspectOptions) (*diff.Inspection, error) {
	clone, err := s.Cloning.GetClone(cloneID)
	if err != nil {
		return nil, models.New(models.ErrCodeNotFound, fmt.Sprintf("clone %q not found", cloneID))
	}

	if clone.Status.Code != models.StatusOK {
		return nil, models.New(models.ErrCodeBadRequest, fmt.Sprintf("clone %q is not ready: %s", cloneID, clone.Status.Code))
	}

	conn, err := s.Cloning.ConnectToClone(ctx, cloneID)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to clone %s: %w", cloneID, err)
	}

	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()

	tx, err := conn.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, fmt.Errorf("failed to start a transaction in clone %s: %w", cloneID, err)
	}

	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()

	if _, err := tx.Exec(ctx, "set local statement_timeout = '"+diffStatementTimeout+"'"); err != nil {
		return nil, fmt.Errorf("failed to set statement_timeout in clone %s: %w", cloneID, err)
	}

	inspection, err := diff.Inspect(ctx, tx, opts)
	if err != nil {
		return nil, fmt.Errorf("failed to inspect clone %s: %w", cloneID, err)
	}

	return inspection, nil
}
