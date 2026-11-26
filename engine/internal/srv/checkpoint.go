/*
2026 © Postgres.ai
*/

package srv

import (
	"context"
	"net/http"

	"github.com/gorilla/mux"

	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/api"
	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/mw"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

// checkpointService is the part of the cloning service the checkpoint handlers use.
type checkpointService interface {
	CreateCheckpoint(ctx context.Context, cloneID string, req models.CheckpointCreateRequest) (*models.Checkpoint, error)
	ListCheckpoints(ctx context.Context, cloneID string) ([]models.Checkpoint, error)
	RewindCheckpoint(ctx context.Context, cloneID, name string) (*models.CheckpointRewindResponse, error)
	DeleteCheckpoint(ctx context.Context, cloneID, name string) error
}

type checkpointHandlers struct {
	svc checkpointService
	// isObserved reports whether an observation session watches the clone.
	isObserved func(cloneID string) bool
}

func (s *Server) registerCheckpointRoutes(r *mux.Router, authMW *mw.Auth) {
	h := checkpointHandlers{svc: s.Cloning, isObserved: s.isCloneObserved}
	h.register(r, authMW)
}

func (s *Server) isCloneObserved(cloneID string) bool {
	if s.Observer == nil {
		return false
	}

	_, err := s.Observer.GetObservingClone(cloneID)

	return err == nil
}

func (h checkpointHandlers) register(r *mux.Router, authMW *mw.Auth) {
	r.HandleFunc("/clone/{id}/checkpoint", authMW.Authorized(h.create)).Methods(http.MethodPost)
	r.HandleFunc("/clone/{id}/checkpoints", authMW.Authorized(h.list)).Methods(http.MethodGet)
	r.HandleFunc("/clone/{id}/checkpoint", authMW.Authorized(h.list)).Methods(http.MethodGet)
	r.HandleFunc("/clone/{id}/checkpoint/{name}/rewind", authMW.Authorized(h.rewind)).Methods(http.MethodPost)
	r.HandleFunc("/clone/{id}/checkpoint/{name}", authMW.Authorized(h.delete)).Methods(http.MethodDelete)
}

func (h checkpointHandlers) create(w http.ResponseWriter, r *http.Request) {
	cloneID := mux.Vars(r)["id"]

	var req models.CheckpointCreateRequest
	if err := api.ReadJSON(r, &req); err != nil {
		api.SendDecodeError(w, r, err)
		return
	}

	cp, err := h.svc.CreateCheckpoint(r.Context(), cloneID, req)
	if err != nil {
		api.SendError(w, r, err)
		return
	}

	if err := api.WriteJSON(w, http.StatusCreated, cp); err != nil {
		api.SendError(w, r, err)
	}
}

func (h checkpointHandlers) list(w http.ResponseWriter, r *http.Request) {
	checkpoints, err := h.svc.ListCheckpoints(r.Context(), mux.Vars(r)["id"])
	if err != nil {
		api.SendError(w, r, err)
		return
	}

	if err := api.WriteJSON(w, http.StatusOK, checkpoints); err != nil {
		api.SendError(w, r, err)
	}
}

func (h checkpointHandlers) rewind(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	cloneID, name := vars["id"], vars["name"]

	// an observation session reads the clone logs and expects a live server, both of which a rewind interrupts.
	if h.isObserved != nil && h.isObserved(cloneID) {
		api.SendBadRequestError(w, r, "clone is under observation; stop the observation session before rewinding")
		return
	}

	// a client that disconnects must not abort a rewind halfway: the clone would stay stopped.
	resp, err := h.svc.RewindCheckpoint(context.WithoutCancel(r.Context()), cloneID, name)
	if err != nil {
		api.SendError(w, r, err)
		return
	}

	if err := api.WriteJSON(w, http.StatusOK, resp); err != nil {
		api.SendError(w, r, err)
	}
}

func (h checkpointHandlers) delete(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)

	if err := h.svc.DeleteCheckpoint(r.Context(), vars["id"], vars["name"]); err != nil {
		api.SendError(w, r, err)
		return
	}

	w.WriteHeader(http.StatusNoContent)
}
