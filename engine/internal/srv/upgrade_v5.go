/*
2026 © Postgres.ai
*/

package srv

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/gorilla/mux"

	"gitlab.com/postgres-ai/database-lab/v3/internal/cloud"
	"gitlab.com/postgres-ai/database-lab/v3/internal/observer"
	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/engine/postgres/tools/defaults"
	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/api"
	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/mw"
	"gitlab.com/postgres-ai/database-lab/v3/internal/upgrade"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/util/branching"
)

// upgradeContainerCloneDir is where the upgrade container sees the clone directory; plan
// previews are expressed in these paths.
const upgradeContainerCloneDir = "/clone"

// previewPort and previewNewPort are the ports plan previews show for the old and new cluster.
const (
	previewPort    = 5432
	previewNewPort = 5433
)

// upgradeV5Clones is the clone registry the v5 upgrade routes read.
type upgradeV5Clones interface {
	GetClone(id string) (*models.Clone, error)
	GetClones() []*models.Clone
}

// upgradeV5API serves the skip-release upgrade, verification, cloud planning and plan history
// routes. Every dependency on the running engine is a function so the handlers are testable.
type upgradeV5API struct {
	clones upgradeV5Clones
	// targetMajor is the major the instance's upgrade image converts to.
	targetMajor func() (int, error)
	// sourceMajor is the major a clone runs now.
	sourceMajor func(clone *models.Clone) string
	// startUpgrade starts the in-place pg_upgrade the engine owns for the instance target.
	startUpgrade func(clone *models.Clone) (models.CloneUpgradePlan, error)
	// connect opens a connection to a clone; the returned func closes it.
	connect   func(ctx context.Context, clone *models.Clone) (upgrade.PGExecutor, func(), error)
	authorize func(r *http.Request, clone *models.Clone) error
	history   *cloud.PlanHistoryStore
	verifier  *upgrade.Verifier
	maxJump   int
}

// registerUpgradeV5Routes registers the DBLab 5 upgrade, verification, cloud and plan history routes.
func (s *Server) registerUpgradeV5Routes(r *mux.Router, authMW *mw.Auth) {
	s.newUpgradeV5API().register(r, authMW)
}

func (s *Server) newUpgradeV5API() *upgradeV5API {
	a := &upgradeV5API{
		authorize: s.authorizeCloneAccess,
		history:   cloud.NewPlanHistoryStore(0, 0, nil),
		verifier:  &upgrade.Verifier{},
		maxJump:   maxUpgradeMajorJump,
	}

	if s.Cloning != nil {
		a.clones = s.Cloning
	}

	if s.provisioner != nil {
		a.targetMajor = s.provisioner.UpgradeTargetVersion
		a.sourceMajor = func(c *models.Clone) string { return firstNonEmpty(c.DBVersion, s.provisioner.DetectDBVersion()) }
		a.startUpgrade = func(c *models.Clone) (models.CloneUpgradePlan, error) { return s.startCloneUpgrade(c, "") }
	}

	if s.pm != nil {
		a.connect = func(_ context.Context, c *models.Clone) (upgrade.PGExecutor, func(), error) {
			fsm := s.pm.First()
			if fsm == nil {
				return nil, nil, errors.New("no available pools")
			}

			conn, err := observer.InitConnection(c, fsm.Pool().SocketDir())
			if err != nil {
				return nil, nil, fmt.Errorf("failed to connect to clone %s: %w", c.ID, err)
			}

			return upgrade.PgxExecutor{Conn: conn}, func() { _ = conn.Close(context.Background()) }, nil
		}
	}

	return a
}

func (a *upgradeV5API) register(r *mux.Router, authMW *mw.Auth) {
	r.HandleFunc("/clone/{id}/upgrade/preflight", authMW.Authorized(a.preflight)).Methods(http.MethodPost)
	r.HandleFunc("/clone/{id}/upgrade/skip-release", authMW.Authorized(a.skipRelease)).Methods(http.MethodPost)
	r.HandleFunc("/clone/{id}/upgrade/verify", authMW.Authorized(a.verify)).Methods(http.MethodPost)
	r.HandleFunc("/cloud/plan-config", authMW.Authorized(a.cloudPlanConfig)).Methods(http.MethodPost)
	r.HandleFunc("/plans/history", authMW.Authorized(a.listPlanHistory)).Methods(http.MethodGet)
	r.HandleFunc("/plans/history", authMW.Authorized(a.recordPlanHistory)).Methods(http.MethodPost)
}

// readOptionalUpgradeJSON decodes the body when there is one; an absent body leaves v untouched.
func readOptionalUpgradeJSON(r *http.Request, v any) error {
	if r.Body == nil || r.Body == http.NoBody || r.ContentLength == 0 {
		return nil
	}

	return api.ReadJSON(r, v)
}

// upgradeContext is a resolved skip-release request.
type upgradeContext struct {
	clone     *models.Clone
	req       models.SkipReleaseUpgradeRequest
	isolation *upgrade.IsolationInput
	blockers  []string
}

func (a *upgradeV5API) authorizeClone(r *http.Request, clone *models.Clone) error {
	authFn := a.authorize
	if authFn == nil {
		authFn = authorizeCloneAccess
	}

	return authFn(r, clone)
}

func (a *upgradeV5API) resolve(w http.ResponseWriter, r *http.Request) (upgradeContext, bool) {
	var uc upgradeContext

	if a.clones == nil {
		api.SendError(w, r, errors.New("cloning service is not available"))
		return uc, false
	}

	if err := readOptionalUpgradeJSON(r, &uc.req); err != nil {
		api.SendDecodeError(w, r, err)
		return uc, false
	}

	uc.req.CloneID = mux.Vars(r)["id"]

	clone, err := a.clones.GetClone(uc.req.CloneID)
	if err != nil {
		api.SendNotFoundError(w, r)
		return uc, false
	}

	if err := a.authorizeClone(r, clone); err != nil {
		api.SendError(w, r, err)
		return uc, false
	}

	uc.clone = clone

	if uc.req.SourcePGMajor == 0 && a.sourceMajor != nil {
		uc.req.SourcePGMajor, _ = strconv.Atoi(a.sourceMajor(clone))
	}

	if uc.req.TargetPGMajor == 0 && a.targetMajor != nil {
		target, err := a.targetMajor()
		if err != nil {
			uc.blockers = append(uc.blockers, "no target major given and the instance has none: "+err.Error())
		}

		uc.req.TargetPGMajor = target
	}

	uc.isolation = isolationFor(clone, a.clones.GetClones())

	return uc, true
}

// isolationFor describes where a clone and its siblings live in the pool.
func isolationFor(clone *models.Clone, all []*models.Clone) *upgrade.IsolationInput {
	if clone.Snapshot == nil || clone.Snapshot.Pool == "" {
		return &upgrade.IsolationInput{Clone: upgrade.CloneRef{ID: clone.ID, Branch: clone.Branch}}
	}

	pool := clone.Snapshot.Pool
	ref := func(c *models.Clone) upgrade.CloneRef {
		branch := firstNonEmpty(c.Branch, branching.DefaultBranch)
		return upgrade.CloneRef{ID: c.ID, Branch: branch, Dataset: branching.CloneName(pool, branch, c.ID, c.Revision)}
	}

	in := &upgrade.IsolationInput{PoolDataset: pool, SnapshotID: clone.Snapshot.ID, Clone: ref(clone)}

	for _, c := range all {
		if c == nil || c.ID == clone.ID || c.Snapshot == nil || c.Snapshot.Pool != pool {
			continue
		}

		in.Siblings = append(in.Siblings, ref(c))
	}

	return in
}

func (a *upgradeV5API) runPreflight(uc upgradeContext) models.UpgradePreflightResult {
	res := upgrade.Preflight(upgrade.PreflightInput{Request: uc.req, MaxPGUpgradeJump: a.maxJump, Isolation: uc.isolation})

	if len(uc.blockers) > 0 {
		res.Blockers = append(uc.blockers, res.Blockers...)
		res.Ready = false
	}

	return res
}

func (a *upgradeV5API) preflight(w http.ResponseWriter, r *http.Request) {
	uc, ok := a.resolve(w, r)
	if !ok {
		return
	}

	if err := api.WriteJSON(w, http.StatusOK, a.runPreflight(uc)); err != nil {
		api.SendError(w, r, err)
	}
}

// skipReleaseResponse is the answer of the skip-release route.
type skipReleaseResponse struct {
	Plan    upgrade.Plan             `json:"plan"`
	Started bool                     `json:"started"`
	Upgrade *models.CloneUpgradePlan `json:"upgrade,omitempty"`
	Notes   []string                 `json:"notes"`
}

func previewLayout(clone *models.Clone) upgrade.CloneLayout {
	return upgrade.CloneLayout{CloneDir: upgradeContainerCloneDir, DataDir: upgradeContainerCloneDir + "/data",
		NewDataDir: upgradeContainerCloneDir + "/data_new", DumpDir: upgradeContainerCloneDir + "/upgrade/dump",
		BinDirPattern: "/usr/lib/postgresql/%d/bin", SocketDir: upgradeContainerCloneDir + "/upgrade/socket",
		Port: previewPort, NewPort: previewNewPort, Username: firstNonEmpty(clone.DB.Username, defaults.Username),
		Database: firstNonEmpty(clone.DB.DBName, defaults.DBName)}
}

// skipRelease plans a skip-release upgrade and, unless dryRun is set, starts it. Execution goes
// through the engine's own in-place upgrade so that its recovery and status invariants hold; the
// logical strategy and any target other than the instance's are available as plans only.
func (a *upgradeV5API) skipRelease(w http.ResponseWriter, r *http.Request) {
	uc, ok := a.resolve(w, r)
	if !ok {
		return
	}

	orchestrator := &upgrade.Orchestrator{MaxPGUpgradeJump: a.maxJump}
	plan, err := orchestrator.Plan(uc.req, previewLayout(uc.clone), uc.isolation)

	if len(uc.blockers) > 0 {
		plan.Preflight.Blockers = append(uc.blockers, plan.Preflight.Blockers...)
		plan.Preflight.Ready = false
		err = upgrade.ErrNotReady
	}

	resp := skipReleaseResponse{Plan: plan, Notes: []string{"step paths are as seen inside the upgrade container"}}

	if uc.req.DryRun {
		writeOrFail(w, r, http.StatusOK, resp)
		return
	}

	if err != nil {
		api.SendBadRequestError(w, r, describePlanError(err, plan.Preflight))
		return
	}

	if reason := a.executionUnsupported(uc.req, plan.Preflight); reason != "" {
		api.SendBadRequestError(w, r, reason+"; retry with dryRun to get the plan")
		return
	}

	started, err := a.startUpgrade(uc.clone)
	if err != nil {
		api.SendError(w, r, err)
		return
	}

	resp.Started, resp.Upgrade = true, &started

	if uc.req.RunVerification {
		resp.Notes = append(resp.Notes, "the upgrade runs in the background; call POST /clone/"+uc.clone.ID+
			"/upgrade/verify once the clone status is OK")
	}

	writeOrFail(w, r, http.StatusAccepted, resp)
}

func describePlanError(err error, pre models.UpgradePreflightResult) string {
	if errors.Is(err, upgrade.ErrNotReady) {
		return "upgrade preflight failed: " + strings.Join(pre.Blockers, "; ")
	}

	return err.Error()
}

func (a *upgradeV5API) executionUnsupported(req models.SkipReleaseUpgradeRequest, pre models.UpgradePreflightResult) string {
	if a.startUpgrade == nil || a.targetMajor == nil {
		return "upgrade execution is not available on this instance"
	}

	if pre.Strategy != models.UpgradeStrategyPGUpgrade {
		return fmt.Sprintf("the %s strategy cannot be executed by the engine yet", pre.Strategy)
	}

	target, err := a.targetMajor()
	if err != nil {
		return err.Error()
	}

	if req.TargetPGMajor != target {
		return fmt.Sprintf("this instance upgrades clones to PostgreSQL %d, not %d", target, req.TargetPGMajor)
	}

	if req.TransferMode == models.TransferModeClone {
		return "the engine upgrades clones with --link; --clone is available as a plan only"
	}

	return ""
}

// verifyRequest is the body of the verify route.
type verifyRequest struct {
	BaselineCloneID string                        `json:"baselineCloneId"`
	SourceVersion   int                           `json:"sourceVersion"`
	TargetVersion   int                           `json:"targetVersion"`
	SourceGlibc     string                        `json:"sourceGlibc"`
	TargetGlibc     string                        `json:"targetGlibc"`
	GlibcChanged    bool                          `json:"glibcChanged"`
	ParentCheck     bool                          `json:"parentCheck"`
	SkipAmcheck     bool                          `json:"skipAmcheck"`
	Queries         []upgrade.RepresentativeQuery `json:"queries"`
}

func (a *upgradeV5API) verify(w http.ResponseWriter, r *http.Request) {
	if a.clones == nil || a.connect == nil {
		api.SendError(w, r, errors.New("clone connections are not available"))
		return
	}

	var req verifyRequest
	if err := readOptionalUpgradeJSON(r, &req); err != nil {
		api.SendDecodeError(w, r, err)
		return
	}

	clone, err := a.clones.GetClone(mux.Vars(r)["id"])
	if err != nil {
		api.SendNotFoundError(w, r)
		return
	}

	if err := a.authorizeClone(r, clone); err != nil {
		api.SendError(w, r, err)
		return
	}

	var baseline *models.Clone

	if req.BaselineCloneID != "" {
		if baseline, err = a.clones.GetClone(req.BaselineCloneID); err != nil {
			api.SendBadRequestError(w, r, fmt.Sprintf("baseline clone %q does not exist", req.BaselineCloneID))
			return
		}

		if err := a.authorizeClone(r, baseline); err != nil {
			api.SendError(w, r, err)
			return
		}
	}

	for _, c := range []*models.Clone{clone, baseline} {
		if c != nil && c.Status.Code != models.StatusOK {
			api.SendBadRequestError(w, r, fmt.Sprintf("clone %s is %s; verification needs a running clone", c.ID, c.Status.Code))
			return
		}
	}

	report, err := a.runVerification(r.Context(), req, clone, baseline)
	if err != nil {
		api.SendError(w, r, err)
		return
	}

	writeOrFail(w, r, http.StatusOK, report)
}

func (a *upgradeV5API) runVerification(ctx context.Context, req verifyRequest, clone, baseline *models.Clone) (
	models.UpgradeVerificationReport, error) {
	upgradedDB, closeUpgraded, err := a.connect(ctx, clone)
	if err != nil {
		return models.UpgradeVerificationReport{}, err
	}

	defer closeUpgraded()

	in := upgrade.VerifyInput{CloneID: clone.ID, Database: firstNonEmpty(clone.DB.DBName, defaults.DBName),
		SourceVersion: req.SourceVersion, TargetVersion: req.TargetVersion, ParentCheck: req.ParentCheck, SkipAmcheck: req.SkipAmcheck,
		GlibcChanged: req.GlibcChanged || upgrade.GlibcChanged(req.SourceGlibc, req.TargetGlibc), Queries: req.Queries}

	if in.TargetVersion == 0 {
		in.TargetVersion = majorOf(clone.DBVersion)
	}

	var baselineDB upgrade.PGExecutor

	if baseline != nil {
		in.BaselineCloneID = baseline.ID
		if in.SourceVersion == 0 {
			in.SourceVersion = majorOf(baseline.DBVersion)
		}

		db, closeBaseline, err := a.connect(ctx, baseline)
		if err != nil {
			return models.UpgradeVerificationReport{}, err
		}

		defer closeBaseline()

		baselineDB = db
	}

	return a.verifier.Verify(ctx, in, upgradedDB, baselineDB)
}

func majorOf(version string) int {
	major, _ := strconv.Atoi(version)
	return major
}

func (a *upgradeV5API) cloudPlanConfig(w http.ResponseWriter, r *http.Request) {
	var profile models.CloudProfileConfig
	if err := api.ReadJSON(r, &profile); err != nil {
		api.SendDecodeError(w, r, err)
		return
	}

	plan, err := cloud.PlanDeployment(profile)
	if err != nil {
		api.SendBadRequestError(w, r, err.Error())
		return
	}

	writeOrFail(w, r, http.StatusOK, plan)
}

func (a *upgradeV5API) listPlanHistory(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	filter := cloud.HistoryFilter{Fingerprint: q.Get("fingerprint"), Query: q.Get("query")}

	if identity, hasIdentity := mw.UserIdentityFromContext(r.Context()); hasIdentity {
		owner := callerOwnerFromEmail(identity.Email)
		if owner == "" {
			writeOrFail(w, r, http.StatusOK, []models.LinkedPlanEntry{})
			return
		}

		filter.Owner = owner
	} else if owner := strings.TrimSpace(q.Get("owner")); owner != "" {
		filter.Owner = callerOwnerFromEmail(owner)
	}

	if raw := q.Get("limit"); raw != "" {
		limit, err := strconv.Atoi(raw)
		if err != nil || limit < 0 {
			api.SendBadRequestError(w, r, "limit must be a non-negative integer")
			return
		}

		filter.Limit = limit
	}

	writeOrFail(w, r, http.StatusOK, a.history.List(filter))
}

func (a *upgradeV5API) recordPlanHistory(w http.ResponseWriter, r *http.Request) {
	var in cloud.RecordInput
	if err := api.ReadJSON(r, &in); err != nil {
		api.SendDecodeError(w, r, err)
		return
	}

	if identity, hasIdentity := mw.UserIdentityFromContext(r.Context()); hasIdentity {
		owner := callerOwnerFromEmail(identity.Email)
		if owner == "" {
			api.SendError(w, r, models.New(models.ErrCodeForbidden, "authenticated user identity has no email"))
			return
		}

		in.Owner = owner
	} else if strings.TrimSpace(in.Owner) != "" {
		in.Owner = callerOwnerFromEmail(in.Owner)
	}

	entry, err := a.history.Record(in)
	if err != nil {
		api.SendBadRequestError(w, r, err.Error())
		return
	}

	writeOrFail(w, r, http.StatusCreated, entry)
}

func writeOrFail(w http.ResponseWriter, r *http.Request, status int, v any) {
	if err := api.WriteJSON(w, status, v); err != nil {
		api.SendError(w, r, err)
	}
}
