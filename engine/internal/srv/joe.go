/*
2026 © Postgres.ai
*/

package srv

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/gorilla/mux"

	"gitlab.com/postgres-ai/database-lab/v3/internal/joe"
	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/api"
	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/mw"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/client/dblabapi/types"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/log"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/util"
)

const joeSessionsFileName = "joe_sessions.json"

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

		// a clone that does not run has no user to inspect: Joe refuses to bind a session to it, and a
		// statement on it fails to connect.
		if !joe.Attachable(clone.Status) {
			return nil
		}

		return refuseRestrictedClone(ctx, cloning, clone.ID)
	})

	return svc
}

func defaultJoeSessionsPath() string {
	if metaPath, err := util.GetMetaPath(joeSessionsFileName); err == nil && metaPath != "" {
		return metaPath
	}

	return filepath.Join(defaultFallbackMetaDir, joeSessionsFileName)
}

// restoreJoeSessions loads the Joe sessions of the previous run. main restores the clones before it
// builds the server, so a session whose clone did not survive the restart is left out. The unused session
// clones are destroyed even when the sessions file cannot be saved: their records are in memory.
func (s *Server) restoreJoeSessions(path string) {
	report, err := s.joeService.RestoreSessions(path)
	if report.SetAside != "" {
		log.Warn(fmt.Sprintf("joe sessions file could not be read (%v); moved it to %s and started without sessions",
			report.ReadErr, report.SetAside))
	}

	if len(report.Untracked) > 0 {
		log.Warn(fmt.Sprintf("the set-aside joe sessions file lists session clones that are no longer tracked: %s; "+
			"remove them once no one needs them", strings.Join(report.Untracked, ", ")))
	}

	if err != nil {
		log.Err("failed to restore joe sessions:", err)
	}

	if report.Restored > 0 || report.Dropped > 0 {
		log.Msg(fmt.Sprintf("restored %d joe sessions, left out %d whose clone no longer exists", report.Restored, report.Dropped))
	}

	for _, cloneID := range report.Unused {
		log.Msg(fmt.Sprintf("removing joe session clone %s: no session uses it", cloneID))
		_ = s.destroySessionClone(cloneID)
	}
}

func (s *Server) forgetJoeClone(cloneID string) {
	if s.joeService == nil {
		return
	}

	if err := s.joeService.ForgetClone(cloneID); err != nil {
		log.Err(fmt.Sprintf("failed to save joe sessions after clone %s was removed:", cloneID), err)
	}
}

func (s *Server) flushJoeSessions() {
	if s.joeService == nil {
		return
	}

	if err := s.joeService.Flush(); err != nil {
		log.Err("failed to save joe sessions:", err)
	}
}

// requestContextWithCaller binds the user identity of r to the Joe caller. A request without an identity
// is the shared token's and keeps admin access. An identity without a usable email is refused: the
// service would take a request with no caller for the shared token's and give it every session.
func requestContextWithCaller(r *http.Request) (context.Context, error) {
	ctx := r.Context()

	identity, ok := mw.UserIdentityFromContext(ctx)
	if !ok {
		return ctx, nil
	}

	caller := callerOwnerFromEmail(identity.Email)
	if caller == "" {
		return nil, models.New(models.ErrCodeForbidden, "joe sessions belong to a user email, and the authenticated user has none")
	}

	return joe.WithCaller(ctx, caller), nil
}

// handleJoeJSON decodes the request body with read and answers with what fn returns for it.
func handleJoeJSON[Req any, Resp any](
	w http.ResponseWriter,
	r *http.Request,
	status int,
	read func(*http.Request, any) error,
	fn func(context.Context, Req) (Resp, error),
) {
	ctx, err := requestContextWithCaller(r)
	if err != nil {
		api.SendError(w, r, err)
		return
	}

	var req *Req
	if err := read(r, &req); err != nil {
		api.SendDecodeError(w, r, err)
		return
	}

	if req == nil {
		api.SendBadRequestError(w, r, errEmptyRequestBody)
		return
	}

	resp, err := fn(ctx, *req)
	if err != nil {
		sendProvisionError(w, r, err)
		return
	}

	if err := api.WriteJSON(w, status, resp); err != nil {
		api.SendError(w, r, err)
	}
}

// createJoeSession refuses a field it does not know: a misspelled clone_id would make the engine create
// a clone for the session.
func (s *Server) createJoeSession(w http.ResponseWriter, r *http.Request) {
	create := func(ctx context.Context, req joe.CreateSessionRequest) (*joe.Session, error) {
		if strings.TrimSpace(req.CloneID) == "" {
			return s.createJoeSessionOnNewClone(ctx, w, r, req)
		}

		return s.joeSvc().CreateSession(ctx, req)
	}

	handleJoeJSON(w, r, http.StatusCreated, api.ReadStrictJSON, create)
}

func (s *Server) listJoeSessions(w http.ResponseWriter, r *http.Request) {
	ctx, err := requestContextWithCaller(r)
	if err != nil {
		api.SendError(w, r, err)
		return
	}

	sessions := s.joeSvc().ListSessions(ctx, r.URL.Query().Get("user"))

	if err := api.WriteJSON(w, http.StatusOK, sessions); err != nil {
		api.SendError(w, r, err)
	}
}

func (s *Server) getJoeSession(w http.ResponseWriter, r *http.Request) {
	ctx, err := requestContextWithCaller(r)
	if err != nil {
		api.SendError(w, r, err)
		return
	}

	sess, err := s.joeSvc().GetSession(ctx, mux.Vars(r)["id"])
	if err != nil {
		api.SendError(w, r, err)
		return
	}

	if err := api.WriteJSON(w, http.StatusOK, sess); err != nil {
		api.SendError(w, r, err)
	}
}

// updateJoeSession refuses a field it does not know: a misspelled clone_id next to branch would make the
// engine create a clone for the session.
func (s *Server) updateJoeSession(w http.ResponseWriter, r *http.Request) {
	id := mux.Vars(r)["id"]

	update := func(ctx context.Context, req joe.UpdateSessionRequest) (*joe.Session, error) {
		if req.Branch != nil && req.CloneID == nil {
			return s.switchJoeSessionBranch(ctx, w, r, id, req)
		}

		return s.joeSvc().UpdateSession(ctx, id, req)
	}

	handleJoeJSON(w, r, http.StatusOK, api.ReadStrictJSON, update)
}

func (s *Server) deleteJoeSession(w http.ResponseWriter, r *http.Request) {
	ctx, err := requestContextWithCaller(r)
	if err != nil {
		api.SendError(w, r, err)
		return
	}

	if err := s.joeSvc().DeleteSession(ctx, mux.Vars(r)["id"]); err != nil {
		api.SendError(w, r, err)
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) joeExplain(w http.ResponseWriter, r *http.Request) {
	handleJoeJSON(w, r, http.StatusOK, api.ReadJSON, s.joeSvc().Explain)
}

func (s *Server) joePlan(w http.ResponseWriter, r *http.Request) {
	handleJoeJSON(w, r, http.StatusOK, api.ReadJSON, s.joeSvc().Plan)
}

func (s *Server) joeExec(w http.ResponseWriter, r *http.Request) {
	handleJoeJSON(w, r, http.StatusOK, api.ReadJSON, s.joeSvc().Exec)
}

func (s *Server) joeReset(w http.ResponseWriter, r *http.Request) {
	ctx, err := requestContextWithCaller(r)
	if err != nil {
		api.SendError(w, r, err)
		return
	}

	var req *joe.ResetRequest
	if err := api.ReadJSON(r, &req); err != nil {
		api.SendDecodeError(w, r, err)
		return
	}

	if req == nil {
		api.SendBadRequestError(w, r, errEmptyRequestBody)
		return
	}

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
	ctx, err := requestContextWithCaller(r)
	if err != nil {
		api.SendError(w, r, err)
		return
	}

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

	resp, err := s.joeSvc().History(ctx, filter)
	if err != nil {
		api.SendError(w, r, err)
		return
	}

	if err := api.WriteJSON(w, http.StatusOK, resp); err != nil {
		api.SendError(w, r, err)
	}
}
