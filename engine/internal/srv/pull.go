/*
2026 © Postgres.ai
*/

package srv

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/gorilla/mux"

	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/runners"
	"gitlab.com/postgres-ai/database-lab/v3/internal/pull"
	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/api"
	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/mw"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/log"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

// PullManifestProvider resolves a branch name to its SnapshotManifest.
type PullManifestProvider func(ctx context.Context, branch string) (models.SnapshotManifest, error)

// PullService holds dependencies for the /pull/* HTTP endpoints.
type PullService struct {
	StreamRunner     runners.StreamRunner
	Remotes          *pull.RemoteStore
	Syncer           *pull.Syncer
	LocalEnv         pull.LocalEnv
	PoolName         string
	RequireMasked    bool
	MaskedOnly       bool
	MaskingPolicySHA string
	HasBRTSubclones  bool
	ManifestProvider PullManifestProvider
}

var (
	pullServicesMu sync.RWMutex
	pullServices   = make(map[*Server]*PullService)
)

// SetPullService attaches a PullService to this Server instance.
func (s *Server) SetPullService(svc *PullService) {
	pullServicesMu.Lock()
	pullServices[s] = svc
	pullServicesMu.Unlock()
}

// ClearPullService removes any attached PullService for this Server instance.
func (s *Server) ClearPullService() {
	pullServicesMu.Lock()
	delete(pullServices, s)
	pullServicesMu.Unlock()
}

func (s *Server) getPullService() *PullService {
	pullServicesMu.RLock()
	svc, ok := pullServices[s]
	pullServicesMu.RUnlock()
	if ok && svc != nil {
		return svc
	}

	pullServicesMu.Lock()
	defer pullServicesMu.Unlock()

	if existing, exists := pullServices[s]; exists && existing != nil {
		return existing
	}

	streamRunner := runners.NewLocalStreamRunner(false)
	poolName := ""
	remotesPath := filepath.Join(".", "remotes.json")
	if s.pm != nil {
		if first := s.pm.First(); first != nil && first.Pool() != nil {
			poolName = first.Pool().Name
			if first.Pool().MountDir != "" {
				remotesPath = filepath.Join(first.Pool().MountDir, "remotes.json")
			}
		}
	}

	remotes := pull.NewRemoteStore(remotesPath)
	localEnv := pull.LocalEnv{
		Arch: runtime.GOARCH,
	}

	svc = &PullService{
		StreamRunner: streamRunner,
		Remotes:      remotes,
		Syncer:       pull.NewSyncer(remotes, streamRunner, localEnv, poolName),
		LocalEnv:     localEnv,
		PoolName:     poolName,
	}
	pullServices[s] = svc

	return svc
}

// registerPullRoutes registers all cloud-to-local incremental ZFS pull endpoints.
func (s *Server) registerPullRoutes(r *mux.Router, authMW *mw.Auth) {
	r.HandleFunc("/pull/manifest/{branch}", authMW.Authorized(s.getPullManifest)).Methods(http.MethodGet)
	r.HandleFunc("/pull/stream", authMW.Authorized(s.getPullStream)).Methods(http.MethodGet)
	r.HandleFunc("/pull/remotes", authMW.Authorized(s.addPullRemote)).Methods(http.MethodPost)
	r.HandleFunc("/pull/remotes", authMW.Authorized(s.listPullRemotes)).Methods(http.MethodGet)
	r.HandleFunc("/pull/remotes/{name}", authMW.Authorized(s.deletePullRemote)).Methods(http.MethodDelete)
	r.HandleFunc("/pull/sync", authMW.Authorized(s.syncPull)).Methods(http.MethodPost)
}

func (s *Server) getPullManifest(w http.ResponseWriter, r *http.Request) {
	branch := mux.Vars(r)["branch"]
	if !pull.IsValidBranchName(branch) {
		api.SendBadRequestError(w, r, fmt.Sprintf("invalid branch name %q", branch))
		return
	}

	svc := s.getPullService()
	manifest, err := s.resolvePullManifest(r.Context(), svc, branch)
	if err != nil {
		if errors.Is(err, errPullBranchNotFound) {
			api.SendNotFoundError(w, r)
			return
		}

		api.SendBadRequestError(w, r, err.Error())
		return
	}

	if err := api.WriteJSON(w, http.StatusOK, manifest); err != nil {
		api.SendError(w, r, err)
	}
}

func (s *Server) getPullStream(w http.ResponseWriter, r *http.Request) {
	svc := s.getPullService()
	if svc.StreamRunner == nil {
		api.SendError(w, r, errors.New("stream runner is not configured"))
		return
	}

	q := r.URL.Query()
	branch := strings.TrimSpace(q.Get("branch"))
	targetGUID := strings.TrimSpace(q.Get("target_guid"))
	baseGUID := strings.TrimSpace(q.Get("base_guid"))
	resumeToken := strings.TrimSpace(q.Get("resume_token"))

	if branch == "" && resumeToken == "" {
		api.SendBadRequestError(w, r, "branch or resume_token query parameter is required")
		return
	}

	if branch != "" && !pull.IsValidBranchName(branch) {
		api.SendBadRequestError(w, r, fmt.Sprintf("invalid branch name %q", branch))
		return
	}

	if targetGUID != "" && !pull.IsValidGUID(targetGUID) {
		api.SendBadRequestError(w, r, fmt.Sprintf("invalid target_guid %q", targetGUID))
		return
	}

	if baseGUID != "" && !pull.IsValidGUID(baseGUID) {
		api.SendBadRequestError(w, r, fmt.Sprintf("invalid base_guid %q", baseGUID))
		return
	}

	if resumeToken != "" && !pull.IsValidResumeToken(resumeToken) {
		api.SendBadRequestError(w, r, fmt.Sprintf("invalid resume_token %q", resumeToken))
		return
	}

	clientEnv, err := pull.LocalEnvFromHeaders(r.Header)
	if err != nil {
		api.SendBadRequestError(w, r, err.Error())
		return
	}

	// Enforce server-side masked-only policy even if the client omitted X-DLE-Require-Masked.
	if svc.RequireMasked {
		clientEnv.RequireMasked = true
	}

	var (
		manifest models.SnapshotManifest
		plan     models.PullPlan
	)

	if branch != "" {
		manifest, err = s.resolvePullManifest(r.Context(), svc, branch)
		if err != nil {
			if errors.Is(err, errPullBranchNotFound) {
				api.SendNotFoundError(w, r)
				return
			}

			api.SendBadRequestError(w, r, err.Error())
			return
		}

		// Enforce all B4 compatibility, masked-only, and BRT collapse checks before streaming.
		compat := pull.CheckCompatibility(clientEnv, manifest)
		if !compat.Compatible {
			_ = api.WriteJSON(w, http.StatusConflict, compat)
			return
		}

		targetSnap := manifest.SnapshotName
		resolvedTargetGUID := manifest.GUID
		if targetGUID != "" && targetGUID != manifest.GUID {
			matched, ok := findSnapshotByGUID(manifest.AvailableSnapshots, targetGUID)
			if !ok {
				api.SendNotFoundError(w, r)
				return
			}

			targetSnap = matched.SnapshotName
			resolvedTargetGUID = matched.GUID
		}

		plan = models.PullPlan{
			Branch:         branch,
			TargetGUID:     resolvedTargetGUID,
			TargetSnapshot: targetSnap,
			Compatibility:  compat,
		}

		switch {
		case resumeToken != "":
			plan.Mode = models.PullModeResume
			plan.ResumeToken = resumeToken
		case baseGUID != "":
			baseSnap, ok := findSnapshotByGUID(manifest.AvailableSnapshots, baseGUID)
			if !ok {
				api.SendBadRequestError(w, r, fmt.Sprintf("base_guid %q not found on server", baseGUID))
				return
			}

			plan.Mode = models.PullModeIncremental
			plan.BaseGUID = baseSnap.GUID
			plan.BaseSnapshot = baseSnap.SnapshotName
		default:
			plan.Mode = models.PullModeFull
		}
	} else {
		// Resume-only stream without branch lookup still enforces server masked-only & BRT policy.
		if svc.RequireMasked && !svc.MaskedOnly {
			_ = api.WriteJSON(w, http.StatusConflict, models.CompatibilityReport{
				Compatible: false,
				Issues: []models.CompatibilityIssue{{
					Check:    "masking_provenance",
					Severity: "error",
					Message:  "unmasked stream rejected: masked-only policy is enabled",
				}},
			})
			return
		}

		if svc.HasBRTSubclones {
			_ = api.WriteJSON(w, http.StatusConflict, models.CompatibilityReport{
				Compatible: false,
				Issues: []models.CompatibilityIssue{{
					Check:    "brt_subclones",
					Severity: "error",
					Message:  "uncollapsed PG18 BRT subclones must be collapsed before zfs send",
				}},
			})
			return
		}

		plan = models.PullPlan{
			Mode:        models.PullModeResume,
			ResumeToken: resumeToken,
		}
	}

	sendArgs, err := pull.BuildSendArgs(plan)
	if err != nil {
		api.SendBadRequestError(w, r, err.Error())
		return
	}

	w.Header().Set("Content-Type", "application/octet-stream")
	pull.ApplyManifestHeaders(w.Header(), manifest, plan.Mode)
	w.WriteHeader(http.StatusOK)

	if _, err := svc.StreamRunner.RunStream(r.Context(), "zfs", sendArgs, runners.StreamOptions{
		Stdout: w,
	}); err != nil {
		log.Err("pull stream failed:", err)
	}
}

func (s *Server) addPullRemote(w http.ResponseWriter, r *http.Request) {
	var cfg models.RemoteConfig
	if err := api.ReadJSON(r, &cfg); err != nil {
		api.SendDecodeError(w, r, err)
		return
	}

	svc := s.getPullService()
	added, err := svc.Remotes.AddRemote(cfg)
	if err != nil {
		if errors.Is(err, pull.ErrRemoteExists) {
			_ = api.WriteJSON(w, http.StatusConflict, models.New(models.ErrCodeBadRequest, err.Error()))
			return
		}

		api.SendBadRequestError(w, r, err.Error())
		return
	}

	if err := api.WriteJSON(w, http.StatusCreated, added); err != nil {
		api.SendError(w, r, err)
	}
}

func (s *Server) listPullRemotes(w http.ResponseWriter, r *http.Request) {
	svc := s.getPullService()
	remotes, err := svc.Remotes.ListRemotes()
	if err != nil {
		api.SendError(w, r, err)
		return
	}

	if err := api.WriteJSON(w, http.StatusOK, remotes); err != nil {
		api.SendError(w, r, err)
	}
}

func (s *Server) deletePullRemote(w http.ResponseWriter, r *http.Request) {
	name := mux.Vars(r)["name"]
	svc := s.getPullService()

	if err := svc.Remotes.RemoveRemote(name); err != nil {
		if errors.Is(err, pull.ErrRemoteNotFound) {
			api.SendNotFoundError(w, r)
			return
		}

		api.SendBadRequestError(w, r, err.Error())
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) syncPull(w http.ResponseWriter, r *http.Request) {
	var req models.PullRequest
	if err := api.ReadJSON(r, &req); err != nil {
		api.SendDecodeError(w, r, err)
		return
	}

	svc := s.getPullService()
	if svc.Syncer == nil {
		api.SendError(w, r, errors.New("pull syncer is not configured"))
		return
	}

	if svc.RequireMasked {
		req.RequireMasked = true
	}

	result, err := svc.Syncer.Pull(r.Context(), req, nil)
	if err != nil {
		if errors.Is(err, pull.ErrRemoteNotFound) {
			api.SendNotFoundError(w, r)
			return
		}

		if result != nil && result.Plan != nil && !result.Plan.Compatibility.Compatible {
			_ = api.WriteJSON(w, http.StatusConflict, result)
			return
		}

		api.SendBadRequestError(w, r, err.Error())
		return
	}

	if err := api.WriteJSON(w, http.StatusOK, result); err != nil {
		api.SendError(w, r, err)
	}
}

var errPullBranchNotFound = errors.New("branch not found")

func (s *Server) resolvePullManifest(
	ctx context.Context,
	svc *PullService,
	branch string,
) (models.SnapshotManifest, error) {
	if svc.ManifestProvider != nil {
		return svc.ManifestProvider(ctx, branch)
	}

	if s.pm == nil || s.pm.First() == nil {
		return models.SnapshotManifest{}, errors.New("no available pools")
	}

	fsm := s.pm.First()
	branches, err := fsm.ListBranches()
	if err != nil {
		return models.SnapshotManifest{}, fmt.Errorf("failed to list branches: %w", err)
	}

	snapID, ok := branches[branch]
	if !ok || snapID == "" {
		return models.SnapshotManifest{}, fmt.Errorf("%w: %s", errPullBranchNotFound, branch)
	}

	repo, err := fsm.GetRepo()
	if err != nil {
		return models.SnapshotManifest{}, fmt.Errorf("failed to read branch repository: %w", err)
	}

	poolName := svc.PoolName
	if poolName == "" && fsm.Pool() != nil {
		poolName = fsm.Pool().Name
	}

	localSnaps, err := pull.ListLocalSnapshots(ctx, svc.StreamRunner, poolName)
	if err != nil {
		return models.SnapshotManifest{}, err
	}

	available := make([]models.SnapshotEntry, 0, len(localSnaps))
	for _, sn := range localSnaps {
		available = append(available, models.SnapshotEntry{
			GUID:         sn.GUID,
			SnapshotName: sn.Name,
			Creation:     sn.Creation,
		})
	}

	return pull.BuildManifest(
		ctx,
		svc.StreamRunner,
		snapID,
		branch,
		svc.LocalEnv,
		svc.MaskedOnly,
		svc.MaskingPolicySHA,
		svc.HasBRTSubclones,
		repo,
		available,
	)
}

func findSnapshotByGUID(entries []models.SnapshotEntry, guid string) (models.SnapshotEntry, bool) {
	for _, e := range entries {
		if e.GUID == guid {
			return e, true
		}
	}

	return models.SnapshotEntry{}, false
}
