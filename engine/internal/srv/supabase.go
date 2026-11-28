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
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/mux"

	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/api"
	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/mw"
	"gitlab.com/postgres-ai/database-lab/v3/internal/supabase"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/log"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

// supabaseCleanupTimeout bounds the teardown of the Supabase stack of a destroyed clone: a full
// stack is several containers, each given a graceful stop.
const supabaseCleanupTimeout = 5 * time.Minute

var (
	errCloneNotFound      = errors.New("clone not found")
	errCloningUnavailable = errors.New("cloning service is not initialized")

	// supabaseBranchIDRegexp matches clone IDs (ADR-0002, allowing dots) and branch names.
	supabaseBranchIDRegexp = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]*$`)
)

type cloneGetter func(id string) (*models.Clone, error)

type supabaseController struct {
	orchestrator  *supabase.Orchestrator
	mailpitClient *supabase.MailpitClient
	getClone      cloneGetter
}

func (s *Server) supabaseCtrl() *supabaseController {
	s.supabaseCtrlMu.RLock()
	ctrl := s.supabaseController
	s.supabaseCtrlMu.RUnlock()

	if ctrl != nil {
		return ctrl
	}

	ctrl, created := s.initSupabaseCtrl()

	// registered outside supabaseCtrlMu: registration may deliver pending restarts to the
	// callback, which comes back here for the controller.
	if created && s.Cloning != nil {
		s.Cloning.SetOnCloneRestarted(s.reapplySupabaseCloneIsolation)
	}

	return ctrl
}

// initSupabaseCtrl creates the controller unless another caller already has, and reports whether
// it did.
func (s *Server) initSupabaseCtrl() (*supabaseController, bool) {
	s.supabaseCtrlMu.Lock()
	defer s.supabaseCtrlMu.Unlock()

	if s.supabaseController != nil {
		return s.supabaseController, false
	}

	opts := []supabase.OrchestratorOption{supabase.WithStateRoot(s.supabaseStateRoot)}
	if s.Config != nil && s.Config.Port > 0 {
		opts = append(opts, supabase.WithEnginePort(int(s.Config.Port)))
	}

	ctrl := &supabaseController{
		orchestrator:  supabase.NewOrchestrator(supabase.NewDockerRuntime(s.docker), opts...),
		mailpitClient: supabase.NewMailpitClient(nil),
	}
	s.supabaseController = ctrl

	return ctrl, true
}

// supabaseCtrlForCloneEvent returns the controller a clone restart or removal has to be reported
// to, or nil when there is nothing to report it to: no controller has been built and no isolation
// state persisted by a previous engine run waits to be loaded. Only that state makes it build the
// controller, so an instance that does not use Supabase gets neither it nor its state directories.
func (s *Server) supabaseCtrlForCloneEvent() *supabaseController {
	s.supabaseCtrlMu.RLock()
	ctrl := s.supabaseController
	s.supabaseCtrlMu.RUnlock()

	if ctrl != nil || !supabase.PersistedIsolationStateExists(s.supabaseStateRoot) {
		return ctrl
	}

	return s.supabaseCtrl()
}

// setSupabaseController overrides the per-server Supabase orchestrator and Mailpit client (used in tests).
func (s *Server) setSupabaseController(orch *supabase.Orchestrator, mailpit *supabase.MailpitClient) {
	if mailpit == nil {
		mailpit = supabase.NewMailpitClient(nil)
	}

	s.supabaseCtrlMu.Lock()
	s.supabaseController = &supabaseController{
		orchestrator:  orch,
		mailpitClient: mailpit,
	}
	s.supabaseCtrlMu.Unlock()

	if s.Cloning != nil {
		s.Cloning.SetOnCloneRestarted(s.reapplySupabaseCloneIsolation)
	}
}

// setSupabaseCloneGetter overrides clone lookup for tests that simulate s.Cloning.GetClone.
func (s *Server) setSupabaseCloneGetter(fn cloneGetter) {
	ctrl := s.supabaseCtrl()

	s.supabaseCtrlMu.Lock()
	ctrl.getClone = fn
	s.supabaseCtrlMu.Unlock()
}

// clearSupabaseController removes the server's Supabase controller entry (for test cleanup).
func (s *Server) clearSupabaseController() {
	s.supabaseCtrlMu.Lock()
	s.supabaseController = nil
	s.supabaseCtrlMu.Unlock()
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
	if id == "" || strings.Contains(id, "..") || !supabaseBranchIDRegexp.MatchString(id) {
		return "", false
	}

	return id, true
}

func (s *Server) resolveClone(branchID string) (*models.Clone, error) {
	ctrl := s.supabaseCtrl()

	s.supabaseCtrlMu.RLock()
	getClone := ctrl.getClone
	s.supabaseCtrlMu.RUnlock()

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

// authorizeSupabaseClone resolves the branch clone (when cloning is available) and enforces
// clone ownership via authorizeCloneAccess. It writes the HTTP error response and returns false
// when the caller is unauthorized or clone resolution fails.
func (s *Server) authorizeSupabaseClone(
	w http.ResponseWriter,
	r *http.Request,
	branchID string,
) (*models.Clone, bool) {
	clone, err := s.resolveClone(branchID)
	if err != nil {
		if errors.Is(err, errCloningUnavailable) {
			return nil, true
		}

		if errors.Is(err, errCloneNotFound) {
			api.SendNotFoundError(w, r)

			return nil, false
		}

		log.Err("failed to resolve clone for supabase handler:", err)
		api.SendError(w, r, errors.New("failed to resolve branch clone database"))

		return nil, false
	}

	if err := s.authorizeCloneAccess(r, clone); err != nil {
		api.SendError(w, r, err)

		return nil, false
	}

	return clone, true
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

	if strings.TrimSpace(req.AppContainerImage) != "" {
		if _, hasPersonalUser := mw.UserIdentityFromContext(r.Context()); hasPersonalUser {
			_ = api.WriteJSON(w, http.StatusForbidden, models.New(
				models.ErrCodeBadRequest,
				"custom appContainerImage requires the instance verification token",
			))

			return
		}
	}

	// Resolve clone DSN, container name, and provenance snapshot exclusively from server-owned state;
	// never trust client-supplied req.SnapshotID for governance checks.
	snapshotID := ""
	cloneContainerName := ""
	req.SnapshotID = ""

	clone, ok := s.authorizeSupabaseClone(w, r, branchID)
	if !ok {
		return
	}

	if clone == nil {
		snapshotID = s.resolveBranchHeadSnapshotID(branchID)
	} else {
		cloneContainerName = strings.TrimSpace(clone.ID)

		if clone.Snapshot != nil {
			snapshotID = strings.TrimSpace(clone.Snapshot.ID)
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
		sendPolicyDenied(w, r, decision)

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

	if _, ok := s.authorizeSupabaseClone(w, r, branchID); !ok {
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

	if _, ok := s.authorizeSupabaseClone(w, r, branchID); !ok {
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

// cleanupSupabaseStackForClone tears down any running Supabase sidecar stack associated
// with a destroyed clone so stacks are never orphaned when a clone is deleted first. Isolation
// persisted by a previous engine run is known only to an orchestrator that has loaded it, so the
// controller is created on demand when such state exists. The teardown has its own time bound and
// belongs to no request: a caller that goes away must not leave it half done.
func (s *Server) cleanupSupabaseStackForClone(cloneID string) {
	if strings.TrimSpace(cloneID) == "" {
		return
	}

	ctrl := s.supabaseCtrlForCloneEvent()
	if ctrl == nil || ctrl.orchestrator == nil {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), supabaseCleanupTimeout)
	defer cancel()

	if err := ctrl.orchestrator.Down(ctx, cloneID); err != nil && !errors.Is(err, supabase.ErrStackNotFound) {
		log.Err("failed to clean up supabase stack for destroyed clone:", cloneID, err)
	}
}

// reapplySupabaseCloneIsolation re-applies PII network isolation and clears cached sinksApplied
// whenever a clone container is recreated (reset, checkpoint rewind, verify-migration, upgrade).
// When a previous engine run persisted isolation state, the controller is created on demand so
// that the state is loaded and re-applied.
func (s *Server) reapplySupabaseCloneIsolation(ctx context.Context, cloneID string) error {
	if strings.TrimSpace(cloneID) == "" {
		return nil
	}

	ctrl := s.supabaseCtrlForCloneEvent()
	if ctrl == nil || ctrl.orchestrator == nil {
		return nil
	}

	if err := ctrl.orchestrator.ReapplyCloneIsolation(ctx, cloneID); err != nil {
		return fmt.Errorf("failed to re-apply supabase PII isolation: %w", err)
	}

	return nil
}

// resetSupabaseBranchSinks clears the cached sinksApplied state for a reset clone so
// safe sinks will be re-applied on the fresh database.
func (s *Server) resetSupabaseBranchSinks(cloneID string) {
	s.supabaseCtrlMu.Lock()
	ctrl := s.supabaseController
	s.supabaseCtrlMu.Unlock()

	if ctrl == nil || ctrl.orchestrator == nil || strings.TrimSpace(cloneID) == "" {
		return
	}

	ctrl.orchestrator.ResetSinksApplied(cloneID)
}

// hasNonIsolatedSupabaseStack reports whether branchOrCloneID currently has a running Supabase
// sidecar stack that is NOT effectively PII network-isolated at the live container layer.
func (s *Server) hasNonIsolatedSupabaseStack(ctx context.Context, branchOrCloneID string) bool {
	s.supabaseCtrlMu.Lock()
	ctrl := s.supabaseController
	s.supabaseCtrlMu.Unlock()

	if ctrl == nil || ctrl.orchestrator == nil || strings.TrimSpace(branchOrCloneID) == "" {
		return false
	}

	return !ctrl.orchestrator.IsCloneEffectivelyIsolated(ctx, branchOrCloneID)
}

func (s *Server) impersonateSupabaseAuth(w http.ResponseWriter, r *http.Request) {
	branchID, ok := parseSupabaseBranchID(r)
	if !ok {
		api.SendBadRequestError(w, r, "invalid branch id")

		return
	}

	if _, ok := s.authorizeSupabaseClone(w, r, branchID); !ok {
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

	if _, ok := s.authorizeSupabaseClone(w, r, branchID); !ok {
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

	clone, ok := s.authorizeSupabaseClone(w, r, branchID)
	if !ok {
		return
	}

	var resolvedDSN string

	if !req.DryRun {
		if clone == nil {
			log.Err("failed to resolve clone dsn for supabase sinks:", errCloningUnavailable)
			api.SendError(w, r, errors.New("failed to resolve branch clone database"))

			return
		}

		dsn, err := buildCloneDSN(clone)
		if err != nil {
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

	if _, ok := s.authorizeSupabaseClone(w, r, branchID); !ok {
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
