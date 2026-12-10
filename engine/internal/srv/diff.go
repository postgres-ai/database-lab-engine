/*
2026 © Postgres.ai
*/

package srv

import (
	"context"
	"fmt"
	"net/http"
	"strings"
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

// cloneLister returns the registered clones ordered newest first.
type cloneLister func() []*models.Clone

type diffHandler struct {
	inspect           cloneInspector
	listClones        cloneLister
	getClone          func(cloneID string) (*models.Clone, error)
	authorize         func(r *http.Request, clone *models.Clone) error
	checkRestricted   func(ctx context.Context, cloneID string) error
	resolveCheckpoint func(ctx context.Context, sourceCloneID, checkpointName string) (string, func(), error)
	now               func() time.Time
}

func (s *Server) registerDiffRoutes(r *mux.Router, authMW *mw.Auth) {
	h := &diffHandler{
		inspect:           s.inspectClone,
		listClones:        s.listClones,
		getClone:          s.getCloneByID,
		authorize:         s.authorizeCloneAccess,
		checkRestricted:   s.checkDiffCloneRestricted,
		resolveCheckpoint: s.startCheckpointDiffClone,
		now:               time.Now,
	}

	r.HandleFunc("/diff", authMW.Authorized(h.diffClones)).Methods(http.MethodPost)
}

func (s *Server) checkDiffCloneRestricted(ctx context.Context, cloneID string) error {
	if s.Cloning == nil {
		return nil
	}

	return refuseRestrictedClone(ctx, s.Cloning, cloneID)
}

func (s *Server) startCheckpointDiffClone(ctx context.Context, sourceCloneID, checkpointName string) (string, func(), error) {
	if s.Cloning == nil {
		return "", nil, models.New(models.ErrCodeBadRequest, "cloning service is unavailable")
	}

	return s.Cloning.StartCheckpointDiffClone(ctx, sourceCloneID, checkpointName)
}

func (h *diffHandler) lookupClone(cloneID string) *models.Clone {
	if h.getClone != nil {
		if clone, err := h.getClone(cloneID); err == nil && clone != nil {
			return clone
		}
	}

	if h.listClones != nil {
		for _, c := range h.listClones() {
			if c != nil && c.ID == cloneID {
				return c
			}
		}
	}

	return nil
}

func (h *diffHandler) authorizeCloneByID(r *http.Request, cloneID string) error {
	clone := h.lookupClone(cloneID)
	if clone == nil {
		return nil
	}

	authFn := h.authorize
	if authFn == nil {
		authFn = authorizeCloneAccess
	}

	return authFn(r, clone)
}

func (h *diffHandler) checkCloneRestricted(ctx context.Context, cloneID string) error {
	if h.checkRestricted == nil {
		return nil
	}

	return h.checkRestricted(ctx, cloneID)
}

func (s *Server) listClones() []*models.Clone {
	if s.Cloning == nil {
		return nil
	}

	return s.Cloning.GetClones()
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

	var cleanupTarget func()

	resolved, err := h.resolveTargets(req)
	if err != nil {
		if req.CheckpointName == "" || h.resolveCheckpoint == nil {
			api.SendError(w, r, err)
			return
		}

		sourceID := req.SourceCloneID
		if sourceID == "" && h.listClones != nil {
			if id, ok := findRunningCloneByBranch(h.listClones(), req.SourceBranch); ok {
				sourceID = id
			}
		}

		if sourceID == "" {
			api.SendError(w, r, err)
			return
		}

		if authErr := h.authorizeCloneByID(r, sourceID); authErr != nil {
			api.SendError(w, r, authErr)
			return
		}

		if restErr := h.checkCloneRestricted(ctx, sourceID); restErr != nil {
			api.SendError(w, r, restErr)
			return
		}

		tempID, cleanup, cpErr := h.resolveCheckpoint(ctx, sourceID, req.CheckpointName)
		if cpErr != nil {
			api.SendError(w, r, cpErr)
			return
		}

		cleanupTarget = cleanup
		resolved = req
		resolved.SourceCloneID = sourceID
		resolved.TargetCloneID = tempID
	}

	if cleanupTarget != nil {
		defer cleanupTarget()
	}

	if err := h.authorizeCloneByID(r, resolved.SourceCloneID); err != nil {
		api.SendError(w, r, err)
		return
	}

	if err := h.checkCloneRestricted(ctx, resolved.SourceCloneID); err != nil {
		api.SendError(w, r, err)
		return
	}

	if cleanupTarget == nil {
		if err := h.authorizeCloneByID(r, resolved.TargetCloneID); err != nil {
			api.SendError(w, r, err)
			return
		}

		if err := h.checkCloneRestricted(ctx, resolved.TargetCloneID); err != nil {
			api.SendError(w, r, err)
			return
		}
	}

	opts := diff.InspectOptions{Schemas: diff.InspectSchemas(resolved), IncludeData: resolved.IncludeData, Stats: diff.DefaultStatsOptions()}

	src, err := h.inspect(ctx, resolved.SourceCloneID, opts)
	if err != nil {
		api.SendError(w, r, err)
		return
	}

	dst, err := h.inspect(ctx, resolved.TargetCloneID, opts)
	if err != nil {
		api.SendError(w, r, err)
		return
	}

	resp := diff.BuildResponse(resolved, src, dst)
	resp.GeneratedAt = h.now().UTC()

	if err := api.WriteJSON(w, http.StatusOK, resp); err != nil {
		log.Err("failed to write diff response:", err)
	}
}

func validateDiffRequest(req models.DiffRequest) string {
	hasSource := req.SourceCloneID != "" || req.SourceBranch != ""
	hasTarget := req.TargetCloneID != "" || req.TargetBranch != "" || req.CheckpointName != ""

	switch {
	case !hasSource || !hasTarget:
		return "source (sourceCloneId or sourceBranch) and target (targetCloneId, targetBranch, or checkpointName) are required"
	case req.SourceCloneID != "" && req.SourceBranch != "":
		return "specify either sourceCloneId or sourceBranch, not both"
	case req.TargetCloneID != "" && (req.TargetBranch != "" || req.CheckpointName != ""):
		return "specify either targetCloneId or targetBranch/checkpointName, not both"
	case req.SourceCloneID != "" && req.SourceCloneID == req.TargetCloneID:
		return "sourceCloneId and targetCloneId must differ"
	case req.SourceBranch != "" && req.SourceBranch == req.TargetBranch && req.CheckpointName == "":
		return "sourceBranch and targetBranch must differ"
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

func (h *diffHandler) resolveTargets(req models.DiffRequest) (models.DiffRequest, error) {
	if req.SourceCloneID != "" && req.TargetCloneID != "" {
		return req, nil
	}

	var clones []*models.Clone
	if h.listClones != nil {
		clones = h.listClones()
	}

	if req.SourceCloneID == "" {
		id, ok := findRunningCloneByBranch(clones, req.SourceBranch)
		if !ok {
			return req, models.New(models.ErrCodeBadRequest,
				fmt.Sprintf("no running clone found for source branch %q; create a clone on this branch first", req.SourceBranch))
		}

		req.SourceCloneID = id
	}

	if req.TargetCloneID == "" {
		id, err := resolveTargetClone(clones, req.TargetBranch, req.CheckpointName)
		if err != nil {
			return req, err
		}

		req.TargetCloneID = id
	}

	if req.SourceCloneID == req.TargetCloneID {
		return req, models.New(models.ErrCodeBadRequest,
			fmt.Sprintf("source and target resolved to the same clone %q", req.SourceCloneID))
	}

	return req, nil
}

func resolveTargetClone(clones []*models.Clone, branch, checkpoint string) (string, error) {
	if checkpoint != "" {
		if id, ok := findRunningCloneByCheckpoint(clones, branch, checkpoint); ok {
			return id, nil
		}

		if branch != "" {
			return "", models.New(models.ErrCodeBadRequest,
				fmt.Sprintf("no running clone found for checkpoint %q on branch %q", checkpoint, branch))
		}

		return "", models.New(models.ErrCodeBadRequest,
			fmt.Sprintf("no running clone found for checkpoint %q", checkpoint))
	}

	if id, ok := findRunningCloneByBranch(clones, branch); ok {
		return id, nil
	}

	return "", models.New(models.ErrCodeBadRequest,
		fmt.Sprintf("no running clone found for target branch %q; create a clone on this branch first", branch))
}

func findRunningCloneByBranch(clones []*models.Clone, branch string) (string, bool) {
	for _, c := range clones {
		if c != nil && c.Status.Code == models.StatusOK && c.Branch == branch {
			return c.ID, true
		}
	}

	return "", false
}

func findRunningCloneByCheckpoint(clones []*models.Clone, branch, checkpoint string) (string, bool) {
	for _, c := range clones {
		if c == nil || c.Status.Code != models.StatusOK || c.Snapshot == nil {
			continue
		}

		if branch != "" && c.Branch != branch {
			continue
		}

		if matchesCheckpoint(c.Snapshot, checkpoint) {
			return c.ID, true
		}
	}

	return "", false
}

func matchesCheckpoint(snap *models.Snapshot, checkpoint string) bool {
	return snap.ID == checkpoint || strings.HasSuffix(snap.ID, "@"+checkpoint) || snap.Message == checkpoint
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

	if err := refuseRestrictedClone(ctx, s.Cloning, cloneID); err != nil {
		return nil, err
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
