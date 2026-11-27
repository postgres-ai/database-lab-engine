/*
2026 © Postgres.ai
*/

package srv

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/gorilla/mux"

	"gitlab.com/postgres-ai/database-lab/v3/internal/joe"
	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/api"
	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/mw"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/client/dblabapi/types"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

func (s *Server) registerJoeRoutes(r *mux.Router, authMW *mw.Auth) {
	r.HandleFunc("/joe/sessions", authMW.Authorized(s.createJoeSession)).Methods(http.MethodPost)
	r.HandleFunc("/joe/sessions", authMW.Authorized(s.listJoeSessions)).Methods(http.MethodGet)
	r.HandleFunc("/joe/sessions/{id}", authMW.Authorized(s.getJoeSession)).Methods(http.MethodGet)
	r.HandleFunc("/joe/sessions/{id}", authMW.Authorized(s.updateJoeSession)).Methods(http.MethodPatch)
	r.HandleFunc("/joe/sessions/{id}", authMW.Authorized(s.deleteJoeSession)).Methods(http.MethodDelete)

	r.HandleFunc("/joe/explain", authMW.Authorized(s.joeExplain)).Methods(http.MethodPost)
	r.HandleFunc("/joe/plan", authMW.Authorized(s.joePlan)).Methods(http.MethodPost)
	r.HandleFunc("/joe/exec", authMW.Authorized(s.joeExec)).Methods(http.MethodPost)
	r.HandleFunc("/joe/reset", authMW.Authorized(s.joeReset)).Methods(http.MethodPost)
	r.HandleFunc("/joe/format", authMW.Authorized(s.joeFormat)).Methods(http.MethodPost)
	r.HandleFunc("/joe/history", authMW.Authorized(s.joeHistory)).Methods(http.MethodGet)
}

func (s *Server) joeSvc() *joe.Service {
	if s.joeService == nil {
		return newJoeService(s.Cloning, nil)
	}

	return s.joeService
}

// joeClones is what the embedded Joe service needs from the cloning service.
type joeClones interface {
	joe.CloneProvider
	cloneUserInspector
}

// newJoeService is the only constructor the server uses, so every embedded Joe service carries the
// engine's clone checks. A nil executor selects the default one.
func newJoeService(cloning joeClones, executor joe.QueryExecutor) *joe.Service {
	svc := joe.NewService(cloning, executor)
	svc.SetCloneAuthorizer(func(ctx context.Context, clone *models.Clone) error {
		if err := authorizeCloneForContext(ctx, clone); err != nil {
			return err
		}

		return refuseRestrictedClone(ctx, cloning, clone.ID)
	})

	return svc
}

func requestContextWithCaller(r *http.Request) context.Context {
	ctx := r.Context()
	if identity, ok := mw.UserIdentityFromContext(ctx); ok {
		if caller := callerOwnerFromEmail(identity.Email); caller != "" {
			return joe.WithCaller(ctx, caller)
		}
	}

	return ctx
}

func handleJoeJSON[Req any, Resp any](
	w http.ResponseWriter,
	r *http.Request,
	status int,
	fn func(context.Context, Req) (Resp, error),
) {
	var req *Req
	if err := api.ReadJSON(r, &req); err != nil {
		api.SendDecodeError(w, r, err)
		return
	}

	if req == nil {
		api.SendBadRequestError(w, r, errEmptyRequestBody)
		return
	}

	resp, err := fn(requestContextWithCaller(r), *req)
	if err != nil {
		api.SendError(w, r, err)
		return
	}

	if err := api.WriteJSON(w, status, resp); err != nil {
		api.SendError(w, r, err)
	}
}

func (s *Server) createJoeSession(w http.ResponseWriter, r *http.Request) {
	handleJoeJSON(w, r, http.StatusCreated, s.joeSvc().CreateSession)
}

func (s *Server) listJoeSessions(w http.ResponseWriter, r *http.Request) {
	userFilter := r.URL.Query().Get("user")
	sessions := s.joeSvc().ListSessions(requestContextWithCaller(r), userFilter)

	if err := api.WriteJSON(w, http.StatusOK, sessions); err != nil {
		api.SendError(w, r, err)
	}
}

func (s *Server) getJoeSession(w http.ResponseWriter, r *http.Request) {
	id := mux.Vars(r)["id"]

	sess, err := s.joeSvc().GetSession(requestContextWithCaller(r), id)
	if err != nil {
		api.SendError(w, r, err)
		return
	}

	if err := api.WriteJSON(w, http.StatusOK, sess); err != nil {
		api.SendError(w, r, err)
	}
}

func (s *Server) updateJoeSession(w http.ResponseWriter, r *http.Request) {
	id := mux.Vars(r)["id"]

	handleJoeJSON(w, r, http.StatusOK, func(ctx context.Context, req joe.UpdateSessionRequest) (*joe.Session, error) {
		return s.joeSvc().UpdateSession(ctx, id, req)
	})
}

func (s *Server) deleteJoeSession(w http.ResponseWriter, r *http.Request) {
	id := mux.Vars(r)["id"]

	if err := s.joeSvc().DeleteSession(requestContextWithCaller(r), id); err != nil {
		api.SendError(w, r, err)
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) joeExplain(w http.ResponseWriter, r *http.Request) {
	handleJoeJSON(w, r, http.StatusOK, s.joeSvc().Explain)
}

func (s *Server) joePlan(w http.ResponseWriter, r *http.Request) {
	handleJoeJSON(w, r, http.StatusOK, s.joeSvc().Plan)
}

func (s *Server) joeExec(w http.ResponseWriter, r *http.Request) {
	handleJoeJSON(w, r, http.StatusOK, s.joeSvc().Exec)
}

func (s *Server) joeReset(w http.ResponseWriter, r *http.Request) {
	var req *joe.ResetRequest
	if err := api.ReadJSON(r, &req); err != nil {
		api.SendDecodeError(w, r, err)
		return
	}

	if req == nil {
		api.SendBadRequestError(w, r, errEmptyRequestBody)
		return
	}

	ctx := requestContextWithCaller(r)

	cloneID := strings.TrimSpace(req.CloneID)
	if cloneID == "" && strings.TrimSpace(req.SessionID) != "" {
		if sess, err := s.joeSvc().GetSession(ctx, req.SessionID); err == nil && sess != nil {
			cloneID = strings.TrimSpace(sess.CloneID)
		}
	}

	if cloneID != "" {
		var (
			clone     *models.Clone
			ownerUser string
		)

		if s.Cloning != nil {
			if existing, err := s.Cloning.GetClone(cloneID); err == nil && existing != nil {
				if authErr := s.authorizeCloneAccess(r, existing); authErr != nil {
					api.SendError(w, r, authErr)
					return
				}

				clone = existing
				ownerUser = existing.DB.OwnerUser
			}
		}

		targetSnap := s.resolveResetTargetSnapshot(clone, types.ResetCloneRequest{
			SnapshotID: strings.TrimSpace(req.SnapshotID),
			Latest:     req.Latest,
		})

		if decision := s.getGovernance().evaluateCloneReset(r, cloneID, targetSnap, ownerUser); !decision.Allowed {
			sendPolicyDenied(w, r, decision)

			return
		}

		if s.hasNonIsolatedSupabaseStack(r.Context(), cloneID) {
			if decision := s.getGovernance().evaluatePreviewIsolation(cloneID, targetSnap, false); !decision.Allowed {
				sendPolicyDenied(w, r, decision)

				return
			}
		}

		// Pin the exact snapshot ID evaluated by governance so Joe reset cannot resolve a different snapshot.
		if req.Latest && targetSnap != "" {
			req.SnapshotID = targetSnap
			req.Latest = false
		}
	}

	resp, err := s.joeSvc().Reset(ctx, *req)
	if err != nil {
		api.SendError(w, r, err)
		return
	}

	if err := api.WriteJSON(w, http.StatusOK, resp); err != nil {
		api.SendError(w, r, err)
	}
}

func (s *Server) joeFormat(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(nil, r.Body, api.MaxRequestBodyBytes))
	if err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			api.SendError(w, r, models.New(models.ErrCodePayloadTooLarge, api.ErrBodyTooLarge.Error()))
			return
		}

		api.SendBadRequestError(w, r, err.Error())

		return
	}

	planPayload, err := extractFormatPayload(body)
	if err != nil {
		api.SendError(w, r, err)
		return
	}

	resp, err := s.joeSvc().Format(planPayload)
	if err != nil {
		api.SendError(w, r, err)
		return
	}

	if err := api.WriteJSON(w, http.StatusOK, resp); err != nil {
		api.SendError(w, r, err)
	}
}

// extractFormatPayload accepts either a raw Postgres explain JSON array/object or an envelope
// object with a "plan_json" or lowercase "plan" field.
func extractFormatPayload(body []byte) ([]byte, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, models.New(models.ErrCodeBadRequest, "request body cannot be empty")
	}

	if !json.Valid(trimmed) {
		return nil, models.New(models.ErrCodeBadRequest, "invalid json payload")
	}

	if trimmed[0] == '{' {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(trimmed, &fields); err == nil {
			if raw, ok := fields["plan_json"]; ok && len(bytes.TrimSpace(raw)) > 0 {
				return raw, nil
			}

			// Check exact lowercase "plan" only when top-level Postgres "Plan" key is absent.
			if _, hasPGPlan := fields["Plan"]; !hasPGPlan {
				if raw, ok := fields["plan"]; ok && len(bytes.TrimSpace(raw)) > 0 {
					return raw, nil
				}
			}
		}
	}

	return trimmed, nil
}

func (s *Server) joeHistory(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	filter := joe.HistoryFilter{
		SessionID:   q.Get("session_id"),
		CloneID:     q.Get("clone_id"),
		Fingerprint: q.Get("fingerprint"),
		Command:     q.Get("command"),
	}

	if limitStr := strings.TrimSpace(q.Get("limit")); limitStr != "" {
		limit, err := strconv.Atoi(limitStr)
		if err != nil || limit < 1 {
			api.SendBadRequestError(w, r, "limit must be a positive integer")
			return
		}

		filter.Limit = limit
	}

	resp, err := s.joeSvc().History(requestContextWithCaller(r), filter)
	if err != nil {
		api.SendError(w, r, err)
		return
	}

	if err := api.WriteJSON(w, http.StatusOK, resp); err != nil {
		api.SendError(w, r, err)
	}
}
