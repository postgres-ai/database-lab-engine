/*
2026 © Postgres.ai
*/

package srv

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/gorilla/mux"

	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/api"
	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/mw"
	"gitlab.com/postgres-ai/database-lab/v3/internal/supabase"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

type supabaseController struct {
	orchestrator  *supabase.Orchestrator
	mailpitClient *supabase.MailpitClient
}

var (
	supabaseControllersMu sync.RWMutex
	supabaseControllers   = make(map[*Server]*supabaseController)
)

func (s *Server) supabaseCtrl() *supabaseController {
	supabaseControllersMu.RLock()
	ctrl, ok := supabaseControllers[s]
	supabaseControllersMu.RUnlock()
	if ok {
		return ctrl
	}

	supabaseControllersMu.Lock()
	defer supabaseControllersMu.Unlock()

	if ctrl, ok = supabaseControllers[s]; ok {
		return ctrl
	}

	ctrl = &supabaseController{
		orchestrator:  supabase.NewOrchestrator(supabase.NewDockerRuntime(s.docker)),
		mailpitClient: supabase.NewMailpitClient(nil),
	}
	supabaseControllers[s] = ctrl
	return ctrl
}

// setSupabaseController overrides the per-server Supabase orchestrator and Mailpit client (used in tests).
func (s *Server) setSupabaseController(orch *supabase.Orchestrator, mailpit *supabase.MailpitClient) {
	if mailpit == nil {
		mailpit = supabase.NewMailpitClient(nil)
	}

	supabaseControllersMu.Lock()
	supabaseControllers[s] = &supabaseController{
		orchestrator:  orch,
		mailpitClient: mailpit,
	}
	supabaseControllersMu.Unlock()
}

// clearSupabaseController removes the server's Supabase controller entry (for test cleanup).
func (s *Server) clearSupabaseController() {
	supabaseControllersMu.Lock()
	delete(supabaseControllers, s)
	supabaseControllersMu.Unlock()
}

func (s *Server) registerSupabaseRoutes(r *mux.Router, authMW *mw.Auth) {
	r.HandleFunc("/supabase/branch/{id}/stack", authMW.Authorized(s.upsertSupabaseStack)).Methods(http.MethodPost)
	r.HandleFunc("/supabase/branch/{id}/stack", authMW.Authorized(s.getSupabaseStack)).Methods(http.MethodGet)
	r.HandleFunc("/supabase/branch/{id}/stack", authMW.Authorized(s.deleteSupabaseStack)).Methods(http.MethodDelete)
	r.HandleFunc("/supabase/branch/{id}/auth-as", authMW.Authorized(s.impersonateSupabaseAuth)).Methods(http.MethodPost)
	r.HandleFunc("/supabase/branch/{id}/inbox", authMW.Authorized(s.getSupabaseInbox)).Methods(http.MethodGet)
	r.HandleFunc("/supabase/branch/{id}/sinks/apply", authMW.Authorized(s.applySupabaseSinks)).Methods(http.MethodPost)
}

func parseSupabaseBranchID(r *http.Request) (string, bool) {
	id := strings.TrimSpace(mux.Vars(r)["id"])
	if id == "" || !branchNameRegexp.MatchString(id) {
		return "", false
	}

	return id, true
}

func readOptionalJSON(r *http.Request, v any) error {
	if r.Body == nil {
		return nil
	}

	raw, err := io.ReadAll(http.MaxBytesReader(nil, r.Body, api.MaxRequestBodyBytes))
	if err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			return fmt.Errorf("%w: %w", api.ErrBodyTooLarge, maxBytesErr)
		}
		return fmt.Errorf("failed to read a request body: %w", err)
	}

	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil
	}
	if bytes.Equal(trimmed, []byte("null")) {
		return errors.New(errEmptyRequestBody)
	}

	if err := json.Unmarshal(trimmed, v); err != nil {
		return fmt.Errorf("failed to unmarshal json: %w", err)
	}

	return nil
}

func (s *Server) upsertSupabaseStack(w http.ResponseWriter, r *http.Request) {
	branchID, ok := parseSupabaseBranchID(r)
	if !ok {
		api.SendBadRequestError(w, r, "invalid branch id")
		return
	}

	var req models.SupabaseBranchRequest
	if err := readOptionalJSON(r, &req); err != nil {
		api.SendDecodeError(w, r, err)
		return
	}

	status, err := s.supabaseCtrl().orchestrator.Up(r.Context(), branchID, req)
	if err != nil {
		api.SendBadRequestError(w, r, err.Error())
		return
	}

	if err := api.WriteJSON(w, http.StatusOK, status); err != nil {
		api.SendError(w, r, err)
	}
}

func (s *Server) getSupabaseStack(w http.ResponseWriter, r *http.Request) {
	branchID, ok := parseSupabaseBranchID(r)
	if !ok {
		api.SendBadRequestError(w, r, "invalid branch id")
		return
	}

	status, err := s.supabaseCtrl().orchestrator.Status(r.Context(), branchID)
	if err != nil {
		if errors.Is(err, supabase.ErrStackNotFound) {
			api.SendNotFoundError(w, r)
			return
		}
		api.SendError(w, r, err)
		return
	}

	if err := api.WriteJSON(w, http.StatusOK, status); err != nil {
		api.SendError(w, r, err)
	}
}

func (s *Server) deleteSupabaseStack(w http.ResponseWriter, r *http.Request) {
	branchID, ok := parseSupabaseBranchID(r)
	if !ok {
		api.SendBadRequestError(w, r, "invalid branch id")
		return
	}

	if err := s.supabaseCtrl().orchestrator.Down(r.Context(), branchID); err != nil {
		if errors.Is(err, supabase.ErrStackNotFound) {
			api.SendNotFoundError(w, r)
			return
		}
		api.SendError(w, r, err)
		return
	}

	resp := map[string]any{
		"branchId": branchID,
		"state":    "stopped",
	}
	if err := api.WriteJSON(w, http.StatusOK, resp); err != nil {
		api.SendError(w, r, err)
	}
}

func (s *Server) impersonateSupabaseAuth(w http.ResponseWriter, r *http.Request) {
	branchID, ok := parseSupabaseBranchID(r)
	if !ok {
		api.SendBadRequestError(w, r, "invalid branch id")
		return
	}

	var req models.AuthImpersonateRequest
	if err := api.ReadJSON(r, &req); err != nil {
		api.SendDecodeError(w, r, err)
		return
	}

	secret := s.supabaseCtrl().orchestrator.JWTSecretForBranch(branchID)
	resp, err := supabase.Impersonate(branchID, secret, req)
	if err != nil {
		api.SendBadRequestError(w, r, err.Error())
		return
	}

	if err := api.WriteJSON(w, http.StatusOK, resp); err != nil {
		api.SendError(w, r, err)
	}
}

func (s *Server) getSupabaseInbox(w http.ResponseWriter, r *http.Request) {
	branchID, ok := parseSupabaseBranchID(r)
	if !ok {
		api.SendBadRequestError(w, r, "invalid branch id")
		return
	}

	ctrl := s.supabaseCtrl()
	mailpitURL := ctrl.orchestrator.MailpitURLForBranch(branchID)
	if mailpitURL == "" {
		api.SendNotFoundError(w, r)
		return
	}

	latestOnly := strings.EqualFold(r.URL.Query().Get("latest"), "true") || r.URL.Query().Get("latest") == "1"

	limit := 0
	if rawLimit := strings.TrimSpace(r.URL.Query().Get("limit")); rawLimit != "" {
		parsed, err := strconv.Atoi(rawLimit)
		if err != nil || parsed <= 0 {
			api.SendBadRequestError(w, r, "limit must be a positive integer")
			return
		}
		limit = parsed
	}

	messages, err := ctrl.mailpitClient.GetInboxContext(r.Context(), mailpitURL, limit, latestOnly)
	if err != nil {
		api.SendError(w, r, err)
		return
	}

	if err := api.WriteJSON(w, http.StatusOK, messages); err != nil {
		api.SendError(w, r, err)
	}
}

func (s *Server) applySupabaseSinks(w http.ResponseWriter, r *http.Request) {
	branchID, ok := parseSupabaseBranchID(r)
	if !ok {
		api.SendBadRequestError(w, r, "invalid branch id")
		return
	}

	var req models.SinkApplyRequest
	if err := readOptionalJSON(r, &req); err != nil {
		api.SendDecodeError(w, r, err)
		return
	}

	resp, err := s.supabaseCtrl().orchestrator.ApplySinks(r.Context(), branchID, req)
	if err != nil {
		api.SendBadRequestError(w, r, err.Error())
		return
	}

	if err := api.WriteJSON(w, http.StatusOK, resp); err != nil {
		api.SendError(w, r, err)
	}
}
