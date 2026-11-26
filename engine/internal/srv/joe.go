/*
2026 © Postgres.ai
*/

package srv

import (
	"bytes"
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
		return joe.NewService(s.Cloning, nil)
	}

	return s.joeService
}

func (s *Server) createJoeSession(w http.ResponseWriter, r *http.Request) {
	var req *joe.CreateSessionRequest
	if err := api.ReadJSON(r, &req); err != nil {
		api.SendDecodeError(w, r, err)
		return
	}

	if req == nil {
		api.SendBadRequestError(w, r, errEmptyRequestBody)
		return
	}

	if strings.TrimSpace(req.User) == "" {
		if identity, ok := mw.UserIdentityFromContext(r.Context()); ok && identity.Email != "" {
			req.User = identity.Email
		}
	}

	sess, err := s.joeSvc().CreateSession(*req)
	if err != nil {
		api.SendError(w, r, err)
		return
	}

	if err := api.WriteJSON(w, http.StatusCreated, sess); err != nil {
		api.SendError(w, r, err)
	}
}

func (s *Server) listJoeSessions(w http.ResponseWriter, r *http.Request) {
	userFilter := r.URL.Query().Get("user")
	sessions := s.joeSvc().ListSessions(userFilter)

	if err := api.WriteJSON(w, http.StatusOK, sessions); err != nil {
		api.SendError(w, r, err)
	}
}

func (s *Server) getJoeSession(w http.ResponseWriter, r *http.Request) {
	id := mux.Vars(r)["id"]

	sess, err := s.joeSvc().GetSession(id)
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

	var req *joe.UpdateSessionRequest
	if err := api.ReadJSON(r, &req); err != nil {
		api.SendDecodeError(w, r, err)
		return
	}

	if req == nil {
		api.SendBadRequestError(w, r, errEmptyRequestBody)
		return
	}

	sess, err := s.joeSvc().UpdateSession(id, *req)
	if err != nil {
		api.SendError(w, r, err)
		return
	}

	if err := api.WriteJSON(w, http.StatusOK, sess); err != nil {
		api.SendError(w, r, err)
	}
}

func (s *Server) deleteJoeSession(w http.ResponseWriter, r *http.Request) {
	id := mux.Vars(r)["id"]

	if err := s.joeSvc().DeleteSession(id); err != nil {
		api.SendError(w, r, err)
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) joeExplain(w http.ResponseWriter, r *http.Request) {
	var req *joe.ExplainRequest
	if err := api.ReadJSON(r, &req); err != nil {
		api.SendDecodeError(w, r, err)
		return
	}

	if req == nil {
		api.SendBadRequestError(w, r, errEmptyRequestBody)
		return
	}

	resp, err := s.joeSvc().Explain(r.Context(), *req)
	if err != nil {
		api.SendError(w, r, err)
		return
	}

	if err := api.WriteJSON(w, http.StatusOK, resp); err != nil {
		api.SendError(w, r, err)
	}
}

func (s *Server) joePlan(w http.ResponseWriter, r *http.Request) {
	var req *joe.PlanRequest
	if err := api.ReadJSON(r, &req); err != nil {
		api.SendDecodeError(w, r, err)
		return
	}

	if req == nil {
		api.SendBadRequestError(w, r, errEmptyRequestBody)
		return
	}

	resp, err := s.joeSvc().Plan(r.Context(), *req)
	if err != nil {
		api.SendError(w, r, err)
		return
	}

	if err := api.WriteJSON(w, http.StatusOK, resp); err != nil {
		api.SendError(w, r, err)
	}
}

func (s *Server) joeExec(w http.ResponseWriter, r *http.Request) {
	var req *joe.ExecRequest
	if err := api.ReadJSON(r, &req); err != nil {
		api.SendDecodeError(w, r, err)
		return
	}

	if req == nil {
		api.SendBadRequestError(w, r, errEmptyRequestBody)
		return
	}

	resp, err := s.joeSvc().Exec(r.Context(), *req)
	if err != nil {
		api.SendError(w, r, err)
		return
	}

	if err := api.WriteJSON(w, http.StatusOK, resp); err != nil {
		api.SendError(w, r, err)
	}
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

	resp, err := s.joeSvc().Reset(*req)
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

	resp := s.joeSvc().History(filter)
	if err := api.WriteJSON(w, http.StatusOK, resp); err != nil {
		api.SendError(w, r, err)
	}
}
