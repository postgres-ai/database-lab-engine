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
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/mux"

	"gitlab.com/postgres-ai/database-lab/v3/internal/governance"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/pool"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/runners"
	"gitlab.com/postgres-ai/database-lab/v3/internal/pull"
	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/api"
	srvCfg "gitlab.com/postgres-ai/database-lab/v3/internal/srv/config"
	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/mw"
	"gitlab.com/postgres-ai/database-lab/v3/internal/zfscmd"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/log"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/util"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/util/branching"
)

const (
	remotesFileName                = "remotes.json"
	defaultFallbackMetaDir         = "/var/lib/dblab/meta"
	defaultPullHoldCleanupInterval = time.Hour
	pushExtraDLEPropSlots          = 3
	defaultReceivedChildSuffix     = "received"
)

// PullManifestProvider resolves a branch name to its SnapshotManifest.
type PullManifestProvider func(ctx context.Context, branch string) (models.SnapshotManifest, error)

// PullService holds dependencies for the /pull/* HTTP endpoints.
type PullService struct {
	StreamRunner             runners.StreamRunner
	Remotes                  *pull.RemoteStore
	Syncer                   *pull.Syncer
	FSManager                pool.FSManager
	LocalEnv                 pull.LocalEnv
	PoolName                 string
	DockerImage              string
	RequireMasked            bool
	MaskedOnly               bool
	MaskingPolicySHA         string
	AllowedMaskingPolicySHAs []string
	HasBRTSubclones          bool
	HoldTTL                  time.Duration
	HoldCleanupInterval      time.Duration
	ManifestProvider         PullManifestProvider
}

// SetPullService attaches a PullService to this Server instance.
func (s *Server) SetPullService(svc *PullService) {
	s.pullServiceMu.Lock()
	s.pullService = svc
	s.pullServiceMu.Unlock()
}

// ClearPullService removes any attached PullService for this Server instance.
func (s *Server) ClearPullService() {
	s.pullServiceMu.Lock()
	s.pullService = nil
	s.pullServiceMu.Unlock()
}

// pullConfig returns a copy of the current server.pull config under configMu so Reload changes
// take effect immediately without restarting the engine.
func (s *Server) pullConfig() srvCfg.Pull {
	s.configMu.RLock()
	defer s.configMu.RUnlock()

	if s.Config == nil {
		return srvCfg.Pull{}
	}

	return s.Config.Pull
}

// pullRemotePolicy builds the active SSRF remote policy from live server.pull configuration.
func (s *Server) pullRemotePolicy() pull.RemotePolicy {
	cfg := s.pullConfig()

	return pull.RemotePolicy{
		AllowLoopback:       cfg.AllowLoopback,
		AllowPrivateRemotes: cfg.AllowPrivateRemotes,
	}
}

func (s *Server) getPullService() *PullService {
	s.pullServiceMu.RLock()
	svc := s.pullService
	s.pullServiceMu.RUnlock()

	if svc != nil {
		return svc
	}

	s.pullServiceMu.Lock()
	defer s.pullServiceMu.Unlock()

	if s.pullService != nil {
		return s.pullService
	}

	useSudo := s.provisioner != nil && s.provisioner.Config().UseSudo
	streamRunner := runners.NewLocalStreamRunner(useSudo)

	var (
		poolName string
		firstFSM pool.FSManager
	)

	if s.pm != nil {
		if first := s.pm.First(); first != nil && first.Pool() != nil {
			firstFSM = first
			poolName = first.Pool().Name
		}
	}

	defaultDataset := s.defaultReceiveTargetDataset(nil, poolName)
	remotes := pull.NewRemoteStore(defaultPullRemotesPath())
	remotes.PolicyFunc = s.pullRemotePolicy

	resolveEnv := func() pull.LocalEnv {
		return s.detectLocalEnv(context.Background(), streamRunner, firstFSM, poolName, "", false)
	}

	syncer := pull.NewSyncer(remotes, streamRunner, pull.LocalEnv{}, defaultDataset)
	syncer.PolicyFunc = s.pullRemotePolicy
	syncer.LocalEnvFunc = resolveEnv

	svc = &PullService{
		StreamRunner:        streamRunner,
		Remotes:             remotes,
		Syncer:              syncer,
		PoolName:            poolName,
		HoldTTL:             pull.DefaultHoldTTL,
		HoldCleanupInterval: defaultPullHoldCleanupInterval,
	}
	s.pullService = svc

	return svc
}

// defaultReceiveTargetDataset selects a child dataset target for pulls/pushes when target_dataset is omitted.
// When the engine runs snapshot retrieval jobs on baseDataset, it defaults to <pool>/received instead of the
// snapshotted pool dataset that checkReceiveIntoPool refuses.
func (s *Server) defaultReceiveTargetDataset(svc *PullService, baseDataset string) string {
	trimmed := strings.Trim(strings.TrimSpace(baseDataset), "/")
	if trimmed == "" {
		return ""
	}

	if s.Retrieval != nil && s.Retrieval.HasSnapshotJobs() {
		poolDatasets := s.enginePoolDatasets(svc)
		if slices.Contains(poolDatasets, trimmed) {
			return trimmed + "/" + defaultReceivedChildSuffix
		}
	}

	target := pull.DefaultReceiveDataset(trimmed)
	if s.Retrieval != nil && s.Retrieval.HasSnapshotJobs() && slices.Contains(s.enginePoolDatasets(svc), target) {
		return target + "/" + defaultReceivedChildSuffix
	}

	return target
}

func defaultPullRemotesPath() string {
	if metaPath, err := util.GetMetaPath(remotesFileName); err == nil && metaPath != "" {
		return metaPath
	}

	return filepath.Join(defaultFallbackMetaDir, remotesFileName)
}

func (s *Server) detectLocalEnv(
	ctx context.Context,
	runner runners.StreamRunner,
	fsm pool.FSManager,
	poolName string,
	dockerImageOverride string,
	activeOnlyFeatures bool,
) pull.LocalEnv {
	env := pull.LocalEnv{
		Arch: runtime.GOARCH,
	}

	if fsm != nil && fsm.Pool() != nil && fsm.Pool().DataDir() != "" {
		env.PGMajor, env.PGMinor = pull.DetectPGVersionFromDir(fsm.Pool().DataDir())
	}

	if configuredGlibc := strings.TrimSpace(s.pullConfig().GlibcVersion); configuredGlibc != "" {
		env.GlibcVersion = configuredGlibc
	}

	dockerImage := strings.TrimSpace(dockerImageOverride)
	if dockerImage == "" && s.provisioner != nil {
		dockerImage = s.provisioner.ContainerOptions().DockerImage
	}

	if dockerImage != "" {
		imgMajor, imgMinor, imgGlibc := pull.ParsePGAndGlibcFromImage(dockerImage)
		if env.PGMajor <= 0 && imgMajor > 0 {
			env.PGMajor = imgMajor
		}

		if env.PGMinor <= 0 && imgMinor > 0 {
			env.PGMinor = imgMinor
		}

		if env.GlibcVersion == "" && imgGlibc != "" {
			env.GlibcVersion = imgGlibc
		}
	}

	if env.GlibcVersion == "" {
		env.GlibcVersion = pull.DetectGlibcVersion(ctx, runner)
	}

	if env.CollationVersion == "" {
		env.CollationVersion = env.GlibcVersion
	}

	if poolName != "" {
		if features, err := pull.DetectZFSFeatures(ctx, runner, poolName, activeOnlyFeatures); err == nil && len(features) > 0 {
			env.ZFSFeatures = features
		}
	}

	return env
}

// registerPullRoutes registers bidirectional ZFS send/receive endpoints (cloud-to-local pull
// and local-to-cloud push) behind admin authentication (shared verification token only;
// personal tokens are rejected).
func (s *Server) registerPullRoutes(r *mux.Router, authMW *mw.Auth) {
	pullR := r.PathPrefix("/pull").Subrouter()
	pullR.Use(authMW.AdminMW)
	pullR.HandleFunc("/manifest/{branch}", s.getPullManifest).Methods(http.MethodGet)
	pullR.HandleFunc("/stream", s.getPullStream).Methods(http.MethodGet)
	pullR.HandleFunc("/remotes", s.addPullRemote).Methods(http.MethodPost)
	pullR.HandleFunc("/remotes", s.listPullRemotes).Methods(http.MethodGet)
	pullR.HandleFunc("/remotes/{name}", s.deletePullRemote).Methods(http.MethodDelete)
	pullR.HandleFunc("/sync", s.syncPull).Methods(http.MethodPost)
	pullR.HandleFunc("/push", s.pushPull).Methods(http.MethodPost)
	pullR.HandleFunc("/push-plan", s.planPullPush).Methods(http.MethodPost)
	pullR.HandleFunc("/receive", s.receivePullStream).Methods(http.MethodPost)
	pullR.HandleFunc("/abort-receive", s.abortPullReceive).Methods(http.MethodPost)
}

// runPullHoldCleanup periodically sweeps expired dle_pull_* holds and bookmarks.
func (s *Server) runPullHoldCleanup(ctx context.Context) {
	interval := defaultPullHoldCleanupInterval

	s.pullServiceMu.RLock()
	if s.pullService != nil && s.pullService.HoldCleanupInterval > 0 {
		interval = s.pullService.HoldCleanupInterval
	}
	s.pullServiceMu.RUnlock()

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.cleanupExpiredPullHolds(ctx)
		}
	}
}

func (s *Server) cleanupExpiredPullHolds(ctx context.Context) {
	s.pullServiceMu.RLock()
	svc := s.pullService
	s.pullServiceMu.RUnlock()

	if svc == nil || svc.StreamRunner == nil {
		return
	}

	dataset := svc.PoolName
	if dataset == "" && svc.Syncer != nil {
		dataset = svc.Syncer.DefaultDataset
	}

	if dataset == "" {
		return
	}

	ttl := svc.HoldTTL
	if ttl <= 0 {
		ttl = pull.DefaultHoldTTL
	}

	holdMgr := pull.NewHoldManager(svc.StreamRunner)

	report, err := holdMgr.CleanupExpired(ctx, dataset, ttl, time.Time{})
	if err != nil {
		log.Warn(fmt.Sprintf("pull hold cleanup failed for %s: %v", dataset, err))
		return
	}

	if len(report.ReleasedHolds) > 0 || len(report.DestroyedBookmarks) > 0 {
		log.Msg(fmt.Sprintf(
			"pull hold cleanup on %s: released %d holds, destroyed %d bookmarks",
			dataset,
			len(report.ReleasedHolds),
			len(report.DestroyedBookmarks),
		))
	}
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
	intermediariesRaw := strings.TrimSpace(q.Get("intermediaries"))

	if branch == "" {
		api.SendBadRequestError(w, r, "branch query parameter is required")
		return
	}

	if !pull.IsValidBranchName(branch) {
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

	skipIntermediaries := false

	if intermediariesRaw != "" {
		includeIntermediaries, parseErr := strconv.ParseBool(intermediariesRaw)
		if parseErr != nil {
			api.SendBadRequestError(w, r, fmt.Sprintf("invalid intermediaries value %q", intermediariesRaw))
			return
		}

		skipIntermediaries = !includeIntermediaries
	}

	clientEnv, err := pull.LocalEnvFromHeaders(r.Header)
	if err != nil {
		api.SendBadRequestError(w, r, err.Error())
		return
	}

	// Enforce server-side masked-only policy even if the client omitted X-DLE-Require-Masked.
	if svc.RequireMasked {
		clientEnv.RequireMasked = true

		if len(clientEnv.AllowedMaskingPolicySHAs) == 0 {
			switch {
			case len(svc.AllowedMaskingPolicySHAs) > 0:
				clientEnv.AllowedMaskingPolicySHAs = svc.AllowedMaskingPolicySHAs
			case len(svc.LocalEnv.AllowedMaskingPolicySHAs) > 0:
				clientEnv.AllowedMaskingPolicySHAs = svc.LocalEnv.AllowedMaskingPolicySHAs
			case svc.MaskingPolicySHA != "":
				clientEnv.AllowedMaskingPolicySHAs = []string{svc.MaskingPolicySHA}
			}
		}
	}

	manifest, err := s.resolvePullManifest(r.Context(), svc, branch)
	if err != nil {
		if errors.Is(err, errPullBranchNotFound) {
			api.SendNotFoundError(w, r)
			return
		}

		api.SendBadRequestError(w, r, err.Error())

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

		manifest = pull.SelectSnapshotEntry(manifest, matched)
		targetSnap = manifest.SnapshotName
		resolvedTargetGUID = manifest.GUID
	}

	// Enforce all B4 compatibility, masked-only, and BRT collapse checks against the resolved target snapshot.
	compat := pull.CheckCompatibility(clientEnv, manifest)
	if !compat.Compatible {
		_ = api.WriteJSON(w, http.StatusConflict, compat)
		return
	}

	// the policy is checked for the snapshot the stream is named after, so no other snapshot goes with it.
	if s.getGovernance().pullRequiresMasked(r) {
		skipIntermediaries = true
	}

	targetOrigin := strings.TrimSpace(manifest.OriginSnapshot)

	plan := models.PullPlan{
		Branch:             branch,
		TargetGUID:         resolvedTargetGUID,
		TargetSnapshot:     targetSnap,
		TargetOrigin:       targetOrigin,
		SkipIntermediaries: skipIntermediaries,
		Compatibility:      compat,
	}

	streamedSnapshot := targetSnap

	switch {
	case resumeToken != "":
		branchDataset, _, _ := strings.Cut(manifest.SnapshotName, "@")

		decoded, err := pull.ValidateResumeTokenForBranch(resumeToken, branchDataset, manifest)
		if err != nil {
			if errors.Is(err, pull.ErrResumeTokenUnauthorized) {
				_ = api.WriteJSON(w, http.StatusForbidden, models.New(models.ErrCodeBadRequest, err.Error()))
				return
			}

			api.SendBadRequestError(w, r, err.Error())

			return
		}

		streamedSnapshot = decoded.ToName
		plan.Mode = models.PullModeResume
		plan.ResumeToken = resumeToken

	case baseGUID != "":
		baseSnap, ok := findSnapshotByGUID(manifest.AvailableSnapshots, baseGUID)
		if !ok {
			api.SendBadRequestError(w, r, fmt.Sprintf("base_guid %q not found on server", baseGUID))
			return
		}

		if pull.SnapshotDataset(baseSnap.SnapshotName) != pull.SnapshotDataset(targetSnap) {
			if targetOrigin == "" {
				targetOrigin = pull.ReadDatasetOrigin(r.Context(), svc.StreamRunner, pull.SnapshotDataset(targetSnap))
				plan.TargetOrigin = targetOrigin
			}

			if targetOrigin == "" || baseSnap.SnapshotName != targetOrigin {
				api.SendBadRequestError(
					w,
					r,
					fmt.Sprintf(
						"base_guid %q (%s) and target snapshot (%s) belong to different ZFS datasets",
						baseGUID,
						baseSnap.SnapshotName,
						targetSnap,
					),
				)

				return
			}
		}

		plan.Mode = models.PullModeIncremental
		plan.BaseGUID = baseSnap.GUID
		plan.BaseSnapshot = baseSnap.SnapshotName

	default:
		plan.Mode = models.PullModeFull
	}

	if decision := s.getGovernance().evaluatePull(r, streamedSnapshot); !decision.Allowed {
		sendPolicyDenied(w, r, decision)

		return
	}

	sendOptions, err := pull.BuildSendOptions(plan)
	if err != nil {
		api.SendBadRequestError(w, r, err.Error())
		return
	}

	w.Header().Set("Content-Type", "application/octet-stream")
	pull.ApplyManifestHeaders(w.Header(), manifest, plan.Mode)
	w.WriteHeader(http.StatusOK)

	if _, err := zfscmd.New(svc.StreamRunner).Send(r.Context(), sendOptions, w, zfscmd.Progress{}); err != nil {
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

	if target := strings.TrimSpace(req.TargetDataset); target != "" {
		if err := s.validatePullTargetDataset(svc, target); err != nil {
			api.SendBadRequestError(w, r, err.Error())
			return
		}
	}

	receiveTarget := strings.TrimSpace(req.TargetDataset)
	if receiveTarget == "" {
		receiveTarget = s.defaultReceiveTargetDataset(svc, svc.Syncer.DefaultDataset)
		req.TargetDataset = receiveTarget
	}

	if err := s.checkForcedReceive(r.Context(), svc, receiveTarget, req.Force || svc.Syncer.ForceReceive); err != nil {
		api.SendError(w, r, err)
		return
	}

	if err := s.checkReceiveIntoPool(svc, receiveTarget); err != nil {
		api.SendError(w, r, err)
		return
	}

	result, err := svc.Syncer.Pull(r.Context(), req, nil)

	// an interrupted pull keeps the snapshots it completed, and a resume can end before the branch head.
	if !req.DryRun {
		s.refreshSnapshotsAfterReceive(svc, receiveTarget)
	}

	if err != nil {
		if errors.Is(err, pull.ErrRemoteNotFound) {
			api.SendNotFoundError(w, r)
			return
		}

		if sendPushReceiveConflict(w, err) {
			return
		}

		if errors.Is(err, pull.ErrNonFastForward) {
			_ = api.WriteJSON(w, http.StatusConflict, models.New(models.ErrCodeBadRequest, err.Error()))
			return
		}

		if result != nil && result.Plan != nil && !result.Plan.Compatibility.Compatible {
			_ = api.WriteJSON(w, http.StatusConflict, result)
			return
		}

		if errors.Is(err, pull.ErrResumeEndedBeforeHead) {
			resp := models.PullIncompleteError{Code: models.PullCodeResumeEndedBeforeHead, Message: err.Error(), Result: result}
			_ = api.WriteJSON(w, http.StatusBadGateway, resp)

			return
		}

		if errors.Is(err, pull.ErrReceiveInProgress) {
			sendReceiveInProgress(w, err)

			return
		}

		api.SendBadRequestError(w, r, err.Error())

		return
	}

	if err := api.WriteJSON(w, http.StatusOK, result); err != nil {
		api.SendError(w, r, err)
	}
}

func (s *Server) pushPull(w http.ResponseWriter, r *http.Request) {
	var req models.PushRequest
	if err := api.ReadJSON(r, &req); err != nil {
		api.SendDecodeError(w, r, err)
		return
	}

	if !pull.IsValidRemoteName(req.Remote) {
		api.SendBadRequestError(w, r, fmt.Sprintf("invalid remote name %q", req.Remote))
		return
	}

	if !pull.IsValidBranchName(req.Branch) {
		api.SendBadRequestError(w, r, fmt.Sprintf("invalid branch name %q", req.Branch))
		return
	}

	svc := s.getPullService()
	if svc.StreamRunner == nil {
		api.SendError(w, r, errors.New("stream runner is not configured"))
		return
	}

	if svc.RequireMasked {
		req.RequireMasked = true
	}

	manifest, err := s.resolvePullManifest(r.Context(), svc, req.Branch)
	if err != nil {
		if errors.Is(err, errPullBranchNotFound) {
			api.SendNotFoundError(w, r)
			return
		}

		api.SendBadRequestError(w, r, err.Error())

		return
	}

	targetSnap := manifest.SnapshotName
	if requested := strings.TrimSpace(req.Snapshot); requested != "" {
		targetSnap = requested
	}

	if resumeToken := strings.TrimSpace(req.ResumeToken); resumeToken != "" {
		branchDataset, _, _ := strings.Cut(manifest.SnapshotName, "@")

		decoded, tokenErr := pull.ValidateResumeTokenForBranch(resumeToken, branchDataset, manifest)
		if tokenErr != nil {
			if errors.Is(tokenErr, pull.ErrResumeTokenUnauthorized) {
				_ = api.WriteJSON(w, http.StatusForbidden, models.New(models.ErrCodeBadRequest, tokenErr.Error()))
				return
			}

			api.SendBadRequestError(w, r, tokenErr.Error())

			return
		}

		if strings.TrimSpace(req.Snapshot) != "" && decoded.ToName != targetSnap {
			api.SendBadRequestError(
				w,
				r,
				fmt.Sprintf("resume_token snapshot %q does not match requested snapshot %q", decoded.ToName, targetSnap),
			)

			return
		}

		targetSnap = decoded.ToName
	}

	if decision := s.getGovernance().evaluatePull(r, targetSnap); !decision.Allowed {
		sendPolicyDenied(w, r, decision)

		return
	}

	syncer := svc.Syncer
	if syncer == nil {
		syncer = pull.NewSyncer(svc.Remotes, svc.StreamRunner, svc.LocalEnv, svc.PoolName)
	}

	// only the target is checked against the policy, so the intermediate snapshots are left out.
	if s.getGovernance().pullRequiresMasked(r) {
		req.SkipIntermediaries = true
	}

	// Lift response deadlines so large multi-GB streaming pushes are not aborted by server timeouts.
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{})

	result, err := syncer.Push(r.Context(), req, manifest)
	if err != nil {
		if errors.Is(err, pull.ErrRemoteNotFound) {
			api.SendNotFoundError(w, r)
			return
		}

		var policyErr *pull.PushPolicyDeniedError
		if errors.As(err, &policyErr) {
			if len(policyErr.RawBody) > 0 {
				w.Header().Set("Content-Type", api.JSONContentType)
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write(policyErr.RawBody)

				return
			}

			_ = api.WriteJSON(w, http.StatusForbidden, models.New(models.ErrCodeBadRequest, policyErr.Error()))

			return
		}

		if errors.Is(err, pull.ErrPushIncompatible) {
			if result != nil {
				_ = api.WriteJSON(w, http.StatusConflict, result)
				return
			}

			_ = api.WriteJSON(w, http.StatusConflict, models.New(models.ErrCodeBadRequest, err.Error()))

			return
		}

		if sendPushReceiveConflict(w, err) {
			return
		}

		if errors.Is(err, pull.ErrResumeEndedBeforeHead) {
			resp := models.PushIncompleteError{Code: models.PullCodeResumeEndedBeforeHead, Message: err.Error(), Result: result}
			_ = api.WriteJSON(w, http.StatusBadGateway, resp)

			return
		}

		if errors.Is(err, pull.ErrReceiveInProgress) {
			sendReceiveInProgress(w, err)

			return
		}

		if result != nil && result.ResumeToken != "" {
			resp := models.PushReceiveError{
				Code:          string(models.ErrCodeBadRequest),
				Message:       err.Error(),
				Branch:        result.Branch,
				Dataset:       result.Dataset,
				BytesReceived: result.BytesTransferred,
				ResumeToken:   result.ResumeToken,
			}
			_ = api.WriteJSON(w, http.StatusBadGateway, resp)

			return
		}

		api.SendBadRequestError(w, r, err.Error())

		return
	}

	if err := api.WriteJSON(w, http.StatusOK, result); err != nil {
		api.SendError(w, r, err)
	}
}

func (s *Server) planPullPush(w http.ResponseWriter, r *http.Request) {
	var req models.PushPlanRequest
	if err := api.ReadJSON(r, &req); err != nil {
		api.SendDecodeError(w, r, err)
		return
	}

	svc := s.getPullService()
	s.executePushReceive(w, r, svc, req, true, false)
}

func (s *Server) receivePullStream(w http.ResponseWriter, r *http.Request) {
	// Lift the server's 60s ReadTimeout/WriteTimeout deadlines so multi-GB ZFS streams are never killed mid-transfer.
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Time{})
	_ = rc.SetWriteDeadline(time.Time{})

	svc := s.getPullService()
	q := r.URL.Query()

	dryRun := false

	if raw := strings.TrimSpace(q.Get("dry_run")); raw != "" {
		parsed, err := strconv.ParseBool(raw)
		if err != nil {
			api.SendBadRequestError(w, r, fmt.Sprintf("invalid dry_run value %q", raw))
			return
		}

		dryRun = parsed
	}

	force := false

	if raw := strings.TrimSpace(q.Get("force")); raw != "" {
		parsed, err := strconv.ParseBool(raw)
		if err != nil {
			api.SendBadRequestError(w, r, fmt.Sprintf("invalid force value %q", raw))
			return
		}

		force = parsed
	}

	contentType := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type")))
	if dryRun && strings.HasPrefix(contentType, "application/json") && r.ContentLength != 0 {
		var req models.PushPlanRequest
		if err := api.ReadJSON(r, &req); err != nil {
			api.SendDecodeError(w, r, err)
			return
		}

		if req.Branch == "" {
			req.Branch = strings.TrimSpace(q.Get("branch"))
		}

		if req.TargetDataset == "" {
			req.TargetDataset = strings.TrimSpace(q.Get("target_dataset"))
		}

		if req.ResumeToken == "" {
			req.ResumeToken = strings.TrimSpace(q.Get("resume_token"))
		}

		if force {
			req.Force = true
		}

		s.executePushReceive(w, r, svc, req, true, false)

		return
	}

	branch := strings.TrimSpace(q.Get("branch"))

	manifest, err := pull.ManifestFromHeaders(r.Header, branch)
	if err != nil {
		api.SendBadRequestError(w, r, err.Error())
		return
	}

	req := models.PushPlanRequest{
		Branch:           branch,
		TargetDataset:    strings.TrimSpace(q.Get("target_dataset")),
		SnapshotName:     manifest.SnapshotName,
		SnapshotGUID:     manifest.GUID,
		ResumeToken:      strings.TrimSpace(q.Get("resume_token")),
		Force:            force,
		Arch:             manifest.Arch,
		PGMajor:          manifest.PGMajor,
		PGMinor:          manifest.PGMinor,
		GlibcVersion:     manifest.GlibcVersion,
		CollationVersion: manifest.CollationVersion,
		ZFSFeatures:      manifest.ZFSFeatures,
		MaskedOnly:       manifest.MaskedOnly,
		MaskingPolicySHA: manifest.MaskingPolicySHA,
		HasBRTSubclones:  manifest.HasBRTSubclones,
		DataStateAt:      manifest.DataStateAt,
		DLEProperties:    manifest.DLEProperties,
	}

	s.executePushReceive(w, r, svc, req, dryRun, true)
}

func (s *Server) executePushReceive(
	w http.ResponseWriter,
	r *http.Request,
	svc *PullService,
	req models.PushPlanRequest,
	dryRun bool,
	hasStreamBody bool,
) {
	branch := strings.TrimSpace(req.Branch)
	if branch == "" {
		api.SendBadRequestError(w, r, "branch is required")
		return
	}

	if !pull.IsValidBranchName(branch) {
		api.SendBadRequestError(w, r, fmt.Sprintf("invalid branch name %q", branch))
		return
	}

	targetDataset, err := s.resolvePushTargetDataset(svc, req.TargetDataset)
	if err != nil {
		api.SendBadRequestError(w, r, err.Error())
		return
	}

	if !dryRun {
		if err := s.checkForcedReceive(r.Context(), svc, targetDataset, req.Force); err != nil {
			api.SendError(w, r, err)
			return
		}
	}

	// a dry run is refused as well, so that a pushing engine does not start to stream.
	if err := s.checkReceiveIntoPool(svc, targetDataset); err != nil {
		api.SendError(w, r, err)
		return
	}

	// ReceiveStream compares the token with the pending one of the target under the receive lock.
	resumeToken := strings.TrimSpace(req.ResumeToken)
	if resumeToken != "" && !pull.IsValidResumeToken(resumeToken) {
		api.SendBadRequestError(w, r, fmt.Sprintf("invalid resume_token %q", resumeToken))
		return
	}

	manifest := pushRequestToManifest(branch, req)

	// Enforce live governance policy (requireMaskedForPull) before compatibility or ZFS receive.
	if decision := s.evaluatePushGovernance(r, manifest); !decision.Allowed {
		sendPolicyDenied(w, r, decision)

		return
	}

	serverEnv := s.resolvePushServerEnv(r.Context(), svc, targetDataset)

	if !dryRun && svc.StreamRunner == nil {
		api.SendError(w, r, errors.New("stream runner is not configured"))
		return
	}

	var streamBody = r.Body
	if !hasStreamBody || dryRun {
		streamBody = nil
	}

	result, err := pull.ReceiveStream(r.Context(), svc.StreamRunner, streamBody, pull.ReceiveOptions{
		Branch:        branch,
		TargetDataset: targetDataset,
		Force:         req.Force,
		DryRun:        dryRun,
		ResumeToken:   resumeToken,
		Manifest:      manifest,
		ServerEnv:     serverEnv,
	})

	// a receive that failed keeps the snapshots it completed, so the list is refreshed whatever came of it.
	if !dryRun {
		s.refreshSnapshotsAfterReceive(svc, targetDataset)
	}

	if err != nil {
		if errors.Is(err, pull.ErrResumeTokenUnauthorized) {
			_ = api.WriteJSON(w, http.StatusForbidden, models.New(models.ErrCodeBadRequest, err.Error()))
			return
		}

		if sendPushReceiveConflict(w, err) {
			return
		}

		if result != nil && !result.Compatible {
			_ = api.WriteJSON(w, http.StatusConflict, result)
			return
		}

		if errors.Is(err, pull.ErrReceiveInProgress) {
			sendReceiveInProgress(w, err)

			return
		}

		if result != nil && errors.Is(err, pull.ErrResumeEndedBeforeHead) {
			resp := models.PushReceiveError{
				Code:          models.PullCodeResumeEndedBeforeHead,
				Message:       err.Error(),
				Branch:        result.Branch,
				Dataset:       result.Dataset,
				Snapshot:      result.Snapshot,
				BytesReceived: result.BytesReceived,
			}
			_ = api.WriteJSON(w, http.StatusBadGateway, resp)

			return
		}

		if result != nil && result.ResumeToken != "" {
			resp := models.PushReceiveError{
				Code:          string(models.ErrCodeBadRequest),
				Message:       err.Error(),
				Branch:        result.Branch,
				Dataset:       result.Dataset,
				BytesReceived: result.BytesReceived,
				ResumeToken:   result.ResumeToken,
			}
			_ = api.WriteJSON(w, http.StatusBadGateway, resp)

			return
		}

		api.SendBadRequestError(w, r, err.Error())

		return
	}

	if !dryRun && result != nil && result.Snapshot != "" {
		// Inbound push headers are self-declared and never trusted as authoritative masked provenance.
		s.getGovernance().stampReceivedSnapshot(result.Snapshot, branch, manifest, false)
	}

	if err := api.WriteJSON(w, http.StatusOK, result); err != nil {
		api.SendError(w, r, err)
	}
}

const maxAbortReceiveBodyBytes = 64 * 1024

type abortPullReceiveRequest struct {
	TargetDataset string `json:"target_dataset,omitempty"`
}

type abortPullReceiveResponse struct {
	Aborted       bool   `json:"aborted"`
	TargetDataset string `json:"target_dataset"`
}

func (s *Server) abortPullReceive(w http.ResponseWriter, r *http.Request) {
	var req abortPullReceiveRequest

	if r.Body != nil {
		raw, err := io.ReadAll(io.LimitReader(r.Body, maxAbortReceiveBodyBytes+1))
		if err != nil {
			api.SendDecodeError(w, r, err)
			return
		}

		if len(raw) > maxAbortReceiveBodyBytes {
			api.SendBadRequestError(w, r, "request body too large")
			return
		}

		if trimmed := bytes.TrimSpace(raw); len(trimmed) > 0 {
			if err := json.Unmarshal(trimmed, &req); err != nil {
				api.SendDecodeError(w, r, err)
				return
			}
		}
	}

	svc := s.getPullService()
	if svc.StreamRunner == nil {
		api.SendError(w, r, errors.New("stream runner is not configured"))
		return
	}

	targetDataset, err := s.resolvePushTargetDataset(svc, req.TargetDataset)
	if err != nil {
		api.SendBadRequestError(w, r, err.Error())
		return
	}

	if err := s.checkPoolWriteActivity(r.Context(), svc, targetDataset); err != nil {
		api.SendError(w, r, err)
		return
	}

	release, err := pull.LockReceive(targetDataset, pull.LockHolderAbortReceive)
	if err != nil {
		sendReceiveInProgress(w, err)

		return
	}

	defer release()

	if err := pull.CompletePendingReceive(r.Context(), svc.StreamRunner, targetDataset); err != nil {
		api.SendError(w, r, err)
		return
	}

	if err := pull.AbortReceive(r.Context(), svc.StreamRunner, targetDataset); err != nil {
		api.SendError(w, r, err)
		return
	}

	resp := abortPullReceiveResponse{
		Aborted:       true,
		TargetDataset: targetDataset,
	}

	if err := api.WriteJSON(w, http.StatusOK, resp); err != nil {
		api.SendError(w, r, err)
	}
}

// sendReceiveInProgress answers a request for a target dataset that another request is receiving into.
// The status is not 409: a pushing engine reads that one as an incompatible snapshot.
func sendReceiveInProgress(w http.ResponseWriter, err error) {
	resp := models.Error{Code: models.ErrorCode(models.PullCodeReceiveInProgress), Message: err.Error()}
	_ = api.WriteJSON(w, http.StatusLocked, resp)
}

// sendPushReceiveConflict reports a conflict that requires a different request or target state.
func sendPushReceiveConflict(w http.ResponseWriter, err error) bool {
	var code string

	switch {
	case errors.Is(err, pull.ErrBranchOwnedLocally):
		code = models.PullCodeBranchOwnedLocally
	case errors.Is(err, pull.ErrPartialReceiveExists):
		code = models.PullCodePartialReceiveExists
	default:
		return false
	}

	_ = api.WriteJSON(w, http.StatusConflict, models.Error{Code: models.ErrorCode(code), Message: err.Error()})

	return true
}

func (s *Server) resolvePushTargetDataset(svc *PullService, requested string) (string, error) {
	target := strings.TrimSpace(requested)
	if target == "" {
		switch {
		case svc != nil && strings.TrimSpace(svc.PoolName) != "":
			target = s.defaultReceiveTargetDataset(svc, svc.PoolName)
		case svc != nil && svc.FSManager != nil && svc.FSManager.Pool() != nil:
			target = s.defaultReceiveTargetDataset(svc, svc.FSManager.Pool().Name)
		case svc != nil && svc.Syncer != nil && strings.TrimSpace(svc.Syncer.DefaultDataset) != "":
			target = s.defaultReceiveTargetDataset(svc, svc.Syncer.DefaultDataset)
		case s.pm != nil && s.pm.First() != nil && s.pm.First().Pool() != nil:
			target = s.defaultReceiveTargetDataset(svc, s.pm.First().Pool().Name)
		}
	}

	if target == "" {
		return "", errors.New("cannot accept push stream: no configured DBLab storage pools")
	}

	if err := s.validatePullTargetDataset(svc, target); err != nil {
		return "", err
	}

	return target, nil
}

func (s *Server) resolvePushServerEnv(ctx context.Context, svc *PullService, targetDataset string) pull.LocalEnv {
	var (
		runner  runners.StreamRunner
		fsm     pool.FSManager
		img     string
		baseEnv pull.LocalEnv
	)

	if svc != nil {
		runner = svc.StreamRunner
		fsm = svc.FSManager
		img = svc.DockerImage
		baseEnv = svc.LocalEnv
	}

	env := baseEnv
	if env.Arch == "" || env.PGMajor <= 0 || env.GlibcVersion == "" ||
		env.CollationVersion == "" || len(env.ZFSFeatures) == 0 {
		detected := s.detectLocalEnv(ctx, runner, fsm, targetDataset, img, false)
		env = mergeLocalEnv(baseEnv, detected)
	}

	if svc != nil && svc.RequireMasked {
		env.RequireMasked = true

		if len(env.AllowedMaskingPolicySHAs) == 0 {
			switch {
			case len(svc.AllowedMaskingPolicySHAs) > 0:
				env.AllowedMaskingPolicySHAs = svc.AllowedMaskingPolicySHAs
			case svc.MaskingPolicySHA != "":
				env.AllowedMaskingPolicySHAs = []string{svc.MaskingPolicySHA}
			}
		}
	}

	return env
}

func (s *Server) evaluatePushGovernance(r *http.Request, manifest models.SnapshotManifest) governance.Decision {
	gov := s.getGovernance()
	actor := governance.Actor{
		User:  authenticatedUserFromRequest(r),
		Agent: r.Header.Get(AgentHeader),
	}

	normSHA := models.NormalizeMaskingPolicySHA(manifest.MaskingPolicySHA)
	// Inbound push headers are self-declared and never trusted as authoritative masked provenance,
	// matching stampReceivedSnapshot(..., trustedMasked=false). When requireMaskedForPull is enabled,
	// inbound pushes are refused until local masking or signed provenance verification is wired.
	prov := models.Provenance{
		SnapshotID:       manifest.SnapshotName,
		ParentBranch:     manifest.Branch,
		Masked:           false,
		MaskingPolicySHA: normSHA,
	}

	return governance.Evaluate(
		gov.policy.Get(),
		governance.Request{
			Actor:      actor,
			Action:     governance.ActionPull,
			Provenance: &prov,
		},
		gov.usage(),
	)
}

func pushRequestToManifest(branch string, req models.PushPlanRequest) models.SnapshotManifest {
	if req.Manifest != nil {
		m := req.Manifest
		if req.SnapshotGUID == "" {
			req.SnapshotGUID = m.GUID
		}

		if req.SnapshotName == "" {
			req.SnapshotName = m.SnapshotName
		}

		if req.DataStateAt == "" {
			req.DataStateAt = m.DataStateAt
		}

		if req.Arch == "" {
			req.Arch = m.Arch
		}

		if req.PGMajor == 0 {
			req.PGMajor = m.PGMajor
		}

		if req.PGMinor == 0 {
			req.PGMinor = m.PGMinor
		}

		if req.GlibcVersion == "" {
			req.GlibcVersion = m.GlibcVersion
		}

		if req.CollationVersion == "" {
			req.CollationVersion = m.CollationVersion
		}

		if len(req.ZFSFeatures) == 0 && len(m.ZFSFeatures) > 0 {
			req.ZFSFeatures = m.ZFSFeatures
		}

		if req.MaskingPolicySHA == "" {
			req.MaskingPolicySHA = m.MaskingPolicySHA
		}

		if !req.MaskedOnly && m.MaskedOnly {
			req.MaskedOnly = true
		}

		if !req.HasBRTSubclones && m.HasBRTSubclones {
			req.HasBRTSubclones = true
		}

		if len(req.DLEProperties) == 0 && len(m.DLEProperties) > 0 {
			req.DLEProperties = m.DLEProperties
		}
	}

	props := make(map[string]string, len(req.DLEProperties)+pushExtraDLEPropSlots)

	for k, v := range req.DLEProperties {
		if pull.IsAllowedUserPropertyKey(k) {
			props[k] = strings.TrimSpace(v)
		}
	}

	if req.MaskedOnly {
		props["dle:masked_only"] = "true"
	}

	if sha := strings.TrimSpace(req.MaskingPolicySHA); sha != "" {
		if _, exists := props["dle:masking_policy_sha"]; !exists {
			props["dle:masking_policy_sha"] = sha
		}
	}

	if dsa := strings.TrimSpace(req.DataStateAt); dsa != "" {
		if _, exists := props["dblab:datastateat"]; !exists {
			props["dblab:datastateat"] = dsa
		}
	}

	return models.SnapshotManifest{
		GUID:             strings.TrimSpace(req.SnapshotGUID),
		SnapshotName:     strings.TrimSpace(req.SnapshotName),
		Branch:           branch,
		DataStateAt:      strings.TrimSpace(req.DataStateAt),
		Arch:             strings.TrimSpace(req.Arch),
		PGMajor:          req.PGMajor,
		PGMinor:          req.PGMinor,
		GlibcVersion:     strings.TrimSpace(req.GlibcVersion),
		CollationVersion: strings.TrimSpace(req.CollationVersion),
		ZFSFeatures:      append([]string(nil), req.ZFSFeatures...),
		MaskingPolicySHA: strings.TrimSpace(req.MaskingPolicySHA),
		MaskedOnly:       req.MaskedOnly,
		HasBRTSubclones:  req.HasBRTSubclones,
		DLEProperties:    props,
	}
}

func (s *Server) validatePullTargetDataset(svc *PullService, targetDataset string) error {
	if !pull.IsChildDatasetName(targetDataset) {
		return fmt.Errorf(
			"invalid target_dataset %q: must be a child dataset under a configured DBLab storage pool",
			targetDataset,
		)
	}

	targetRoot, _, _ := strings.Cut(targetDataset, "/")
	allowedRoots := s.configuredPullPoolRoots(svc)

	if len(allowedRoots) == 0 {
		return fmt.Errorf("cannot accept target_dataset %q: no configured DBLab storage pools", targetDataset)
	}

	if _, ok := allowedRoots[targetRoot]; !ok {
		return fmt.Errorf(
			"target_dataset %q must be a child dataset under a configured DBLab storage pool",
			targetDataset,
		)
	}

	return nil
}

// checkReceiveIntoPool refuses to receive into a pool dataset that the engine snapshots itself: those
// snapshots would hold the received data without dle:received, and their clones would keep the
// postgresql.auto.conf of the remote.
func (s *Server) checkReceiveIntoPool(svc *PullService, targetDataset string) error {
	if s.Retrieval == nil || !s.Retrieval.HasSnapshotJobs() || !slices.Contains(s.enginePoolDatasets(svc), targetDataset) {
		return nil
	}

	return models.New(models.ErrCodeBadRequest, fmt.Sprintf(
		"refusing to receive into %q: the engine takes its own snapshots of this pool dataset, and they would not be marked "+
			"as received; receive into a child dataset such as %q", targetDataset, targetDataset+"/received"))
}

func (s *Server) refreshSnapshotsAfterReceive(svc *PullService, targetDataset string) {
	refreshed := false

	if s.pm != nil {
		for _, fsm := range s.pm.GetFSManagerList() {
			if fsm == nil || fsm.Pool() == nil {
				continue
			}

			poolName := fsm.Pool().Name
			if targetDataset == "" || targetDataset == poolName ||
				strings.HasPrefix(targetDataset, poolName+"/") ||
				strings.HasPrefix(poolName, targetDataset+"/") {
				fsm.RefreshSnapshotList()
				s.pm.ActivateIfPopulated(poolName)

				refreshed = true
			}
		}
	}

	if !refreshed && svc != nil && svc.FSManager != nil {
		svc.FSManager.RefreshSnapshotList()
	}

	if s.Cloning != nil {
		if reloadErr := s.Cloning.ReloadSnapshots(); reloadErr != nil {
			log.Dbg("failed to reload snapshots after pull receive:", reloadErr)
		}
	}
}

// checkForcedReceive refuses a forced receive that would discard data the engine serves. zfs receive -F
// rolls the target back to the base of the stream and destroys what is newer. The branch area of a
// pool holds the datasets of branches and clones, so a forced receive into it is refused whatever
// retrieval is doing; any other dataset of a pool is refused while the engine writes to that pool.
func (s *Server) checkForcedReceive(ctx context.Context, svc *PullService, targetDataset string, force bool) error {
	if !force {
		return nil
	}

	if !s.liesInEnginePool(svc, targetDataset) {
		return models.New(models.ErrCodeBadRequest, fmt.Sprintf(
			"refusing a forced receive into %q: it is not a dataset of a DBLab pool or one inside it, and force rolls the "+
				"dataset back and destroys what is newer; retry without force", targetDataset))
	}

	if s.isBranchAreaDataset(svc, targetDataset) {
		return models.New(models.ErrCodeBadRequest, fmt.Sprintf(
			"refusing a forced receive into %q: it lies in the branch area of a pool, where the engine keeps the datasets of "+
				"branches and clones, and force rolls the dataset back; choose a target outside <pool>/%s or retry without force",
			targetDataset, branching.BranchDir))
	}

	return s.checkPoolWriteActivity(ctx, svc, targetDataset)
}

// checkPoolWriteActivity refuses to touch the receive state of a pool dataset while the engine writes
// to that pool: a rollback or an abort would cut the data directory from under a running refresh or
// a sync instance.
func (s *Server) checkPoolWriteActivity(ctx context.Context, svc *PullService, targetDataset string) error {
	if s.Retrieval == nil || !s.isEnginePoolDataset(svc, targetDataset) {
		return nil
	}

	activity := s.poolWriteActivity(ctx)
	if activity == "" {
		return nil
	}

	return models.New(models.ErrCodeBadRequest, fmt.Sprintf(
		"refusing a forced receive into %q: %s, and force rolls the dataset back to its latest snapshot; "+
			"retry when it has finished or without force", targetDataset, activity))
}

// poolWriteActivity names what is writing to the engine's pools right now, or returns an empty string.
func (s *Server) poolWriteActivity(ctx context.Context) string {
	switch status := s.Retrieval.GetRetrievalStatus(); status {
	case models.Refreshing, models.Snapshotting, models.Renewed:
		return fmt.Sprintf("data retrieval is %s", status)
	}

	if s.Retrieval.GetRetrievalMode() != models.Physical {
		return ""
	}

	syncState, err := s.Retrieval.ReportSyncStatus(ctx)
	if err != nil || syncState == nil {
		return ""
	}

	switch syncState.Status.Code {
	case models.SyncStatusOK, models.SyncStatusStarting:
		return "the sync instance is running"
	}

	return ""
}

// liesInEnginePool reports whether dataset is a dataset of an engine pool or lies inside one.
func (s *Server) liesInEnginePool(svc *PullService, dataset string) bool {
	target := strings.Trim(strings.TrimSpace(dataset), "/")

	return slices.ContainsFunc(s.enginePoolDatasets(svc), func(poolDataset string) bool {
		return target == poolDataset || strings.HasPrefix(target, poolDataset+"/")
	})
}

// isEnginePoolDataset reports whether dataset is a pool the engine serves, lies inside one, or
// contains one.
func (s *Server) isEnginePoolDataset(svc *PullService, dataset string) bool {
	target := strings.Trim(strings.TrimSpace(dataset), "/")

	for _, poolDataset := range s.enginePoolDatasets(svc) {
		if target == poolDataset || strings.HasPrefix(target, poolDataset+"/") || strings.HasPrefix(poolDataset, target+"/") {
			return true
		}
	}

	return false
}

// isBranchAreaDataset reports whether dataset is the branch directory of a pool the engine serves or
// lies inside it, which is where branch and clone datasets are created.
func (s *Server) isBranchAreaDataset(svc *PullService, dataset string) bool {
	target := strings.Trim(strings.TrimSpace(dataset), "/")

	for _, poolDataset := range s.enginePoolDatasets(svc) {
		branchArea := poolDataset + "/" + branching.BranchDir
		if target == branchArea || strings.HasPrefix(target, branchArea+"/") {
			return true
		}
	}

	return false
}

// enginePoolDatasets lists the datasets of the pools the engine serves.
func (s *Server) enginePoolDatasets(svc *PullService) []string {
	datasets := make([]string, 0)

	add := func(name string) {
		if trimmed := strings.Trim(strings.TrimSpace(name), "/"); trimmed != "" {
			datasets = append(datasets, trimmed)
		}
	}

	if s.pm != nil {
		for _, fsm := range s.pm.GetFSManagerList() {
			if fsm != nil && fsm.Pool() != nil {
				add(fsm.Pool().Name)
			}
		}
	}

	if svc != nil {
		if svc.FSManager != nil && svc.FSManager.Pool() != nil {
			add(svc.FSManager.Pool().Name)
		}

		add(svc.PoolName)
	}

	return datasets
}

func (s *Server) configuredPullPoolRoots(svc *PullService) map[string]struct{} {
	roots := make(map[string]struct{})
	addRoot := func(datasetOrPool string) {
		trimmed := strings.TrimSpace(datasetOrPool)
		if trimmed == "" {
			return
		}

		root, _, _ := strings.Cut(trimmed, "/")
		if root != "" {
			roots[root] = struct{}{}
		}
	}

	if s.pm != nil {
		for _, fsm := range s.pm.GetFSManagerList() {
			if fsm != nil && fsm.Pool() != nil {
				addRoot(fsm.Pool().Name)
			}
		}
	}

	if svc != nil {
		if svc.FSManager != nil && svc.FSManager.Pool() != nil {
			addRoot(svc.FSManager.Pool().Name)
		}

		addRoot(svc.PoolName)

		if svc.Syncer != nil {
			addRoot(svc.Syncer.DefaultDataset)
		}
	}

	return roots
}

var errPullBranchNotFound = errors.New("branch not found")

func (s *Server) resolveFSManagerForPull(svc *PullService, branch string) (pool.FSManager, error) {
	if svc.FSManager != nil {
		return svc.FSManager, nil
	}

	if s.pm == nil {
		return nil, errors.New("no available pools")
	}

	if fsm, err := s.getFSManagerForBranch(branch); err == nil && fsm != nil {
		return fsm, nil
	}

	if first := s.pm.First(); first != nil {
		return first, nil
	}

	return nil, errors.New("no available pools")
}

func (s *Server) resolvePullManifest(
	ctx context.Context,
	svc *PullService,
	branch string,
) (models.SnapshotManifest, error) {
	if svc.ManifestProvider != nil {
		return svc.ManifestProvider(ctx, branch)
	}

	fsm, err := s.resolveFSManagerForPull(svc, branch)
	if err != nil {
		return models.SnapshotManifest{}, err
	}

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

	fsmDSA := make(map[string]time.Time)

	for _, snap := range fsm.SnapshotList() {
		if !snap.DataStateAt.IsZero() {
			fsmDSA[snap.ID] = snap.DataStateAt
		}
	}

	snapMeta := pull.ReadSnapshotEntriesMetadata(ctx, svc.StreamRunner, poolName)
	origins := pull.ReadDatasetOrigins(ctx, svc.StreamRunner, poolName)
	available := make([]models.SnapshotEntry, 0, len(localSnaps))

	for _, sn := range localSnaps {
		meta := snapMeta[sn.Name]
		dsa := meta.DataStateAt

		if dsa == "" {
			if ts, hasTS := fsmDSA[sn.Name]; hasTS {
				dsa = ts.UTC().Format(time.RFC3339)
			} else if sn.Creation > 0 {
				dsa = time.Unix(sn.Creation, 0).UTC().Format(time.RFC3339)
			}
		}

		masked, policySHA := s.snapshotMaskingForManifest(sn.Name)
		maskedOnly := &masked

		available = append(available, models.SnapshotEntry{
			GUID:             sn.GUID,
			SnapshotName:     sn.Name,
			DataStateAt:      dsa,
			Creation:         sn.Creation,
			MaskedOnly:       maskedOnly,
			MaskingPolicySHA: policySHA,
			OriginSnapshot:   origins[pull.SnapshotDataset(sn.Name)],
		})
	}

	detected := s.detectLocalEnv(ctx, svc.StreamRunner, fsm, poolName, svc.DockerImage, true)
	effectiveEnv := mergeLocalEnv(svc.LocalEnv, detected)

	manifest, err := pull.BuildManifest(
		ctx,
		svc.StreamRunner,
		snapID,
		branch,
		effectiveEnv,
		false,
		"",
		svc.HasBRTSubclones,
		repo,
		available,
	)
	if err != nil {
		return models.SnapshotManifest{}, err
	}

	manifest.MaskedOnly, manifest.MaskingPolicySHA = s.snapshotMaskingForManifest(snapID)
	delete(manifest.DLEProperties, "dle:masked_only")
	delete(manifest.DLEProperties, "dle:masking_policy_sha")

	if manifest.MaskedOnly {
		manifest.DLEProperties["dle:masked_only"] = "true"
		manifest.DLEProperties["dle:masking_policy_sha"] = manifest.MaskingPolicySHA
	}

	return manifest, nil
}

func (s *Server) snapshotMaskingForManifest(snapshotID string) (bool, string) {
	p, ok := s.getGovernance().stamper.Get(governance.KindSnapshot, snapshotID)

	sha := models.NormalizeMaskingPolicySHA(p.MaskingPolicySHA)
	if !ok || !p.Masked || !models.IsValidMaskingPolicySHA(sha) {
		return false, ""
	}

	return true, sha
}

func mergeLocalEnv(configured, detected pull.LocalEnv) pull.LocalEnv {
	out := configured

	if out.Arch == "" {
		out.Arch = detected.Arch
	}

	if out.PGMajor <= 0 {
		out.PGMajor = detected.PGMajor
	}

	if out.PGMinor <= 0 {
		out.PGMinor = detected.PGMinor
	}

	if out.GlibcVersion == "" {
		out.GlibcVersion = detected.GlibcVersion
	}

	if out.CollationVersion == "" {
		out.CollationVersion = detected.CollationVersion
	}

	if len(out.ZFSFeatures) == 0 {
		out.ZFSFeatures = detected.ZFSFeatures
	}

	return out
}

func findSnapshotByGUID(entries []models.SnapshotEntry, guid string) (models.SnapshotEntry, bool) {
	for _, e := range entries {
		if e.GUID == guid {
			return e, true
		}
	}

	return models.SnapshotEntry{}, false
}
