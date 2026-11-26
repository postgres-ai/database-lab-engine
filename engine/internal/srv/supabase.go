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
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"

	"github.com/gorilla/mux"

	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/api"
	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/mw"
	"gitlab.com/postgres-ai/database-lab/v3/internal/supabase"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/log"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

var (
	errCloneNotFound      = errors.New("clone not found")
	errCloningUnavailable = errors.New("cloning service is not initialized")
)

type cloneGetter func(id string) (*models.Clone, error)

type supabaseController struct {
	orchestrator  *supabase.Orchestrator
	mailpitClient *supabase.MailpitClient
	getClone      cloneGetter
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

	var opts []supabase.OrchestratorOption
	if s.Config != nil && s.Config.Port > 0 {
		opts = append(opts, supabase.WithEnginePort(int(s.Config.Port)))
	}

	ctrl = &supabaseController{
		orchestrator:  supabase.NewOrchestrator(supabase.NewDockerRuntime(s.docker), opts...),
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

// setSupabaseCloneGetter overrides clone lookup for tests that simulate s.Cloning.GetClone.
func (s *Server) setSupabaseCloneGetter(fn cloneGetter) {
	ctrl := s.supabaseCtrl()

	supabaseControllersMu.Lock()
	ctrl.getClone = fn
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
	r.HandleFunc(
		"/supabase/branch/{id}/storage/{bucket}/{key:.*}",
		authMW.Authorized(s.proxySupabaseStorage),
	).Methods(http.MethodGet, http.MethodHead, http.MethodPut, http.MethodPost, http.MethodDelete)
}

func parseSupabaseBranchID(r *http.Request) (string, bool) {
	id := strings.TrimSpace(mux.Vars(r)["id"])
	if id == "" || !branchNameRegexp.MatchString(id) {
		return "", false
	}

	return id, true
}

func (s *Server) resolveClone(branchID string) (*models.Clone, error) {
	ctrl := s.supabaseCtrl()

	supabaseControllersMu.RLock()
	getClone := ctrl.getClone
	supabaseControllersMu.RUnlock()

	if getClone == nil {
		if s.Cloning == nil {
			return nil, errCloningUnavailable
		}

		getClone = s.Cloning.GetClone
	}

	clone, err := getClone(branchID)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errCloneNotFound, err)
	}

	return clone, nil
}

func (s *Server) resolveBranchHeadSnapshotID(branchID string) string {
	if s.pm == nil {
		return ""
	}

	fsm, err := s.getFSManagerForBranch(branchID)
	if err != nil || fsm == nil {
		return ""
	}

	branches, err := fsm.ListBranches()
	if err != nil {
		return ""
	}

	return strings.TrimSpace(branches[branchID])
}

func (s *Server) resolveCloneDSN(branchID string) (string, error) {
	clone, err := s.resolveClone(branchID)
	if err != nil {
		return "", err
	}

	return buildCloneDSN(clone)
}

func buildCloneDSN(clone *models.Clone) (string, error) {
	if clone == nil {
		return "", fmt.Errorf("%w: nil clone", errCloneNotFound)
	}

	host := strings.TrimSpace(clone.DB.Host)
	port := strings.TrimSpace(clone.DB.Port)

	if host != "" && port != "" {
		dbName := strings.TrimSpace(clone.DB.DBName)
		if dbName == "" {
			dbName = "postgres"
		}

		u := &url.URL{
			Scheme:   "postgres",
			Host:     net.JoinHostPort(host, port),
			Path:     "/" + dbName,
			RawQuery: "sslmode=disable",
		}

		if user := strings.TrimSpace(clone.DB.Username); user != "" {
			if clone.DB.Password != "" {
				u.User = url.UserPassword(user, clone.DB.Password)
			} else {
				u.User = url.User(user)
			}
		}

		return u.String(), nil
	}

	if connStr := strings.TrimSpace(clone.DB.ConnStr); connStr != "" {
		return connStr, nil
	}

	return "", fmt.Errorf("clone %q has no database connection parameters", clone.ID)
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

	if strings.TrimSpace(req.KongBaseURL) != "" {
		api.SendBadRequestError(w, r, "client-supplied kongBaseUrl is not allowed")

		return
	}

	if strings.TrimSpace(req.DBConnStr) != "" {
		api.SendBadRequestError(w, r, "client-supplied dbConnStr is not allowed")

		return
	}

	if strings.TrimSpace(req.SharedNetwork) != "" {
		api.SendBadRequestError(w, r, "client-supplied sharedNetwork is not allowed")

		return
	}

	if req.StorageProxy != nil {
		if strings.TrimSpace(req.StorageProxy.OverlayDir) != "" {
			api.SendBadRequestError(w, r, "client-supplied storage overlayDir is not allowed")

			return
		}

		if strings.TrimSpace(req.StorageProxy.UpstreamURL) != "" {
			api.SendBadRequestError(w, r, "client-supplied storage upstreamUrl is not allowed")

			return
		}

		if strings.TrimSpace(req.StorageProxy.UpstreamAuthHeader) != "" {
			api.SendBadRequestError(w, r, "client-supplied storage upstreamAuthHeader is not allowed")

			return
		}

		if req.StorageProxy.MaxObjectBytes != 0 {
			api.SendBadRequestError(w, r, "client-supplied storage maxObjectBytes is not allowed")

			return
		}
	}

	piiIsolated, err := req.IsPIIIsolated()
	if err != nil {
		api.SendBadRequestError(w, r, err.Error())

		return
	}

	// Resolve clone DSN, container name, and provenance snapshot exclusively from server-owned state;
	// never trust client-supplied req.SnapshotID for governance checks.
	snapshotID := ""
	cloneContainerName := ""
	req.SnapshotID = ""

	clone, err := s.resolveClone(branchID)
	if err != nil {
		if errors.Is(err, errCloneNotFound) {
			api.SendNotFoundError(w, r)

			return
		}

		if !errors.Is(err, errCloningUnavailable) {
			log.Err("failed to resolve clone for supabase stack:", err)
			api.SendError(w, r, errors.New("failed to resolve branch clone database"))

			return
		}

		snapshotID = s.resolveBranchHeadSnapshotID(branchID)
	} else {
		if clone != nil {
			cloneContainerName = strings.TrimSpace(clone.ID)

			if clone.Snapshot != nil {
				snapshotID = strings.TrimSpace(clone.Snapshot.ID)
			}
		}

		dsn, dsnErr := buildCloneDSN(clone)
		if dsnErr != nil {
			log.Err("failed to resolve clone dsn for supabase stack:", dsnErr)
			api.SendError(w, r, errors.New("failed to resolve branch clone database"))

			return
		}

		if dsn != "" {
			req.DBConnStr = dsn
		}
	}

	if decision := s.getGovernance().evaluatePreviewIsolation(branchID, snapshotID, piiIsolated); !decision.Allowed {
		if err := api.WriteJSON(w, http.StatusForbidden, decision); err != nil {
			api.SendError(w, r, err)
		}

		return
	}

	status, err := s.supabaseCtrl().orchestrator.UpWithOptions(
		r.Context(),
		branchID,
		req,
		supabase.StartOptions{CloneContainerName: cloneContainerName},
	)
	if err != nil {
		if errors.Is(err, supabase.ErrMaxActiveStacksReached) {
			_ = api.WriteJSON(w, http.StatusTooManyRequests, models.New(models.ErrCodeBadRequest, err.Error()))

			return
		}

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

	q := r.URL.Query()
	if q.Get("mailpitUrl") != "" || q.Get("mailpit_url") != "" {
		api.SendBadRequestError(w, r, "client-supplied mailpitUrl is not allowed")

		return
	}

	ctrl := s.supabaseCtrl()

	mailpitURL := ctrl.orchestrator.MailpitURLForBranch(branchID)
	if mailpitURL == "" {
		api.SendNotFoundError(w, r)

		return
	}

	latestOnly := strings.EqualFold(q.Get("latest"), "true") || q.Get("latest") == "1"

	limit := 0

	if rawLimit := strings.TrimSpace(q.Get("limit")); rawLimit != "" {
		parsed, err := strconv.Atoi(rawLimit)
		if err != nil || parsed <= 0 {
			api.SendBadRequestError(w, r, "limit must be a positive integer")

			return
		}

		limit = parsed
	}

	messages, err := ctrl.mailpitClient.GetInboxContext(r.Context(), mailpitURL, limit, latestOnly)
	if err != nil {
		log.Err("failed to fetch supabase mailpit inbox:", err)
		api.SendError(w, r, errors.New("failed to fetch branch mailpit inbox"))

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

	if strings.TrimSpace(req.DBConnStr) != "" {
		api.SendBadRequestError(w, r, "client-supplied dbConnStr is not allowed")

		return
	}

	var resolvedDSN string

	if !req.DryRun {
		dsn, err := s.resolveCloneDSN(branchID)
		if err != nil {
			if errors.Is(err, errCloneNotFound) {
				api.SendNotFoundError(w, r)

				return
			}

			log.Err("failed to resolve clone dsn for supabase sinks:", err)
			api.SendError(w, r, errors.New("failed to resolve branch clone database"))

			return
		}

		resolvedDSN = dsn
	}

	resp, err := s.supabaseCtrl().orchestrator.ApplySinksWithDSN(r.Context(), branchID, resolvedDSN, req)
	if err != nil {
		log.Err("failed to apply supabase safe sinks:", err)
		api.SendError(w, r, errors.New("failed to apply safe side-effect sinks"))

		return
	}

	if err := api.WriteJSON(w, http.StatusOK, resp); err != nil {
		api.SendError(w, r, err)
	}
}

func (s *Server) proxySupabaseStorage(w http.ResponseWriter, r *http.Request) {
	branchID, ok := parseSupabaseBranchID(r)
	if !ok {
		api.SendBadRequestError(w, r, "invalid branch id")

		return
	}

	if hasSuspiciousStoragePath(r.URL.RawPath) || hasSuspiciousStoragePath(r.RequestURI) {
		api.SendBadRequestError(w, r, "invalid storage object path")

		return
	}

	vars := mux.Vars(r)
	bucket := vars["bucket"]
	key := vars["key"]

	if hasSuspiciousStoragePath(bucket) || hasSuspiciousStoragePath(key) {
		api.SendBadRequestError(w, r, "invalid storage object path")

		return
	}

	proxy, exists := s.supabaseCtrl().orchestrator.StorageProxyForBranch(branchID)
	if !exists {
		api.SendNotFoundError(w, r)

		return
	}

	proxyReq := r.Clone(r.Context())
	proxyReq.URL.Path = "/" + bucket + "/" + key
	proxyReq.URL.RawPath = ""

	proxy.ServeHTTP(w, proxyReq)
}

func hasSuspiciousStoragePath(raw string) bool {
	if raw == "" {
		return false
	}

	lower := strings.ToLower(raw)

	return strings.Contains(lower, "..") ||
		strings.Contains(lower, "%2e%2e") ||
		strings.Contains(lower, "%2e.") ||
		strings.Contains(lower, ".%2e") ||
		strings.Contains(lower, "%5c") ||
		strings.ContainsRune(raw, '\\') ||
		strings.ContainsRune(raw, '\x00') ||
		strings.Contains(lower, "%00")
}
