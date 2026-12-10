/*
2026 © Postgres.ai
*/

package srv

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/mux"

	"gitlab.com/postgres-ai/database-lab/v3/internal/cloning"
	"gitlab.com/postgres-ai/database-lab/v3/internal/governance"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/runners"
	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/api"
	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/mw"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/log"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/util"
)

// AgentHeader names the AI agent acting for the authenticated user.
const AgentHeader = "X-DBLab-Agent"

const (
	subcloneOpTimeout        = 10 * time.Minute
	governancePolicyFileName = "governance_policy.json"
	governancePolicyDirMode  = 0o750
	governancePolicyFileMode = 0o600
)

// governanceClones is the part of the clone manager the governance routes read.
type governanceClones interface {
	GetClone(id string) (*models.Clone, error)
	GetClones() []*models.Clone
	GetSnapshotByID(id string) (*models.Snapshot, error)
}

// subcloneConn is a connection to a database inside a clone.
type subcloneConn interface {
	cloning.SubcloneDB
	Close(ctx context.Context) error
}

type governanceAPI struct {
	clones      func() governanceClones
	connect     func(ctx context.Context, cloneID, dbName string) (subcloneConn, error)
	probe       func(pool string) (cloning.BlockCloningProbe, error)
	authorize   func(r *http.Request, clone *models.Clone) error
	policy      *governance.PolicyStore
	policyPath  string
	stamper     *governance.Stamper
	subclones   *cloning.SubcloneRegistry
	agentMu     sync.RWMutex
	cloneAgents map[string]string
	cloneOwners map[string]string
	now         func() time.Time
}

func defaultGovernancePolicyPath() string {
	if metaPath, err := util.GetMetaPath(governancePolicyFileName); err == nil && metaPath != "" {
		return metaPath
	}

	return filepath.Join(defaultFallbackMetaDir, governancePolicyFileName)
}

func failClosedGovernancePolicy() models.QuotaPolicy {
	return models.QuotaPolicy{
		RequireMaskedForAgents:        true,
		RequireMaskedForPull:          true,
		RequireNetworkIsolationForPII: true,
	}
}

func loadGovernancePolicy(path string) models.QuotaPolicy {
	if path == "" {
		return models.QuotaPolicy{}
	}

	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return models.QuotaPolicy{}
		}

		log.Err(fmt.Sprintf("failed to read governance policy %s (failing closed): %v", path, err))

		return failClosedGovernancePolicy()
	}

	if len(strings.TrimSpace(string(data))) == 0 {
		return models.QuotaPolicy{}
	}

	var policy models.QuotaPolicy
	if err := json.Unmarshal(data, &policy); err != nil {
		log.Err(fmt.Sprintf("failed to parse governance policy %s (failing closed): %v", path, err))

		return failClosedGovernancePolicy()
	}

	validated, err := governance.ValidatePolicy(policy)
	if err != nil {
		log.Err(fmt.Sprintf("invalid persisted governance policy %s (failing closed): %v", path, err))

		return failClosedGovernancePolicy()
	}

	return validated
}

func saveGovernancePolicy(path string, policy models.QuotaPolicy) error {
	if path == "" {
		return nil
	}

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, governancePolicyDirMode); err != nil {
		return fmt.Errorf("failed to create governance policy directory %s: %w", dir, err)
	}

	data, err := json.MarshalIndent(policy, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal governance policy: %w", err)
	}

	tmp, err := os.CreateTemp(dir, ".governance_policy-*.tmp")
	if err != nil {
		return fmt.Errorf("failed to create temp governance policy file: %w", err)
	}

	tmpName := tmp.Name()
	cleanup := true

	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if err := tmp.Chmod(governancePolicyFileMode); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("failed to set permissions on temp governance policy file: %w", err)
	}

	if _, err := tmp.Write(append(data, '\n')); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("failed to write temp governance policy file: %w", err)
	}

	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("failed to sync temp governance policy file: %w", err)
	}

	if err := tmp.Close(); err != nil {
		return fmt.Errorf("failed to close temp governance policy file: %w", err)
	}

	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("failed to replace governance policy file %s: %w", path, err)
	}

	cleanup = false

	return nil
}

func (s *Server) newGovernanceAPI() *governanceAPI {
	useSudo := s.provisioner != nil && s.provisioner.Config().UseSudo
	runner := runners.NewLocalRunner(useSudo)

	var propStore governance.PropertyStore
	if s.provisioner != nil {
		propStore = governance.NewZFSProperties(useSudo)
	}

	policyPath := firstNonEmpty(s.governancePolicyPath, defaultGovernancePolicyPath())
	initialPolicy := loadGovernancePolicy(policyPath)

	g := &governanceAPI{
		clones: func() governanceClones {
			if s.Cloning == nil {
				return nil
			}

			return s.Cloning
		},
		connect: func(ctx context.Context, cloneID, dbName string) (subcloneConn, error) {
			return s.Cloning.ConnectToCloneDB(ctx, cloneID, dbName)
		},
		probe: func(pool string) (cloning.BlockCloningProbe, error) {
			return cloning.ProbeBlockCloning(runner, pool)
		},
		authorize:   s.authorizeCloneAccess,
		policy:      governance.NewPolicyStore(initialPolicy),
		policyPath:  policyPath,
		stamper:     governance.NewStamper(propStore),
		subclones:   cloning.NewSubcloneRegistry(),
		cloneAgents: make(map[string]string),
		cloneOwners: make(map[string]string),
		now:         time.Now,
	}

	return g
}

func (s *Server) getGovernance() *governanceAPI {
	s.governanceOnce.Do(func() {
		if s.governance == nil {
			s.governance = s.newGovernanceAPI()
		}
	})

	return s.governance
}

func (s *Server) registerGovernanceRoutes(r *mux.Router, authMW *mw.Auth) {
	s.getGovernance().register(r, authMW)
}

func (g *governanceAPI) register(r *mux.Router, authMW *mw.Auth) {
	r.HandleFunc("/clone/{id}/subclones", authMW.Authorized(g.createSubclones)).Methods(http.MethodPost)
	r.HandleFunc("/clone/{id}/subclones", authMW.Authorized(g.listSubclones)).Methods(http.MethodGet)
	r.HandleFunc("/clone/{id}/subclones/{db}/reset", authMW.Authorized(g.resetSubclone)).Methods(http.MethodPost)
	r.HandleFunc("/clone/{id}/subclones/{db}", authMW.Authorized(g.deleteSubclone)).Methods(http.MethodDelete)
	r.HandleFunc("/governance/policy", authMW.Authorized(g.getPolicy)).Methods(http.MethodGet)
	r.Handle("/governance/policy", authMW.AdminMW(http.HandlerFunc(g.setPolicy))).Methods(http.MethodPut)
	r.HandleFunc("/governance/provenance/{id:.*}", authMW.Authorized(g.getProvenance)).Methods(http.MethodGet)
	r.HandleFunc("/governance/evaluate", authMW.Authorized(g.evaluate)).Methods(http.MethodPost)
}

func (g *governanceAPI) onCloneDestroyed(cloneID string) {
	g.subclones.DeleteClone(cloneID)
	g.stamper.Delete(governance.KindClone, cloneID)

	g.agentMu.Lock()
	delete(g.cloneAgents, cloneID)
	delete(g.cloneOwners, cloneID)
	g.agentMu.Unlock()
}

func (g *governanceAPI) cloneAgent(cloneID string) string {
	g.agentMu.RLock()
	defer g.agentMu.RUnlock()

	return g.cloneAgents[cloneID]
}

func (g *governanceAPI) setCloneAgent(cloneID, agent string) {
	if agent == "" {
		return
	}

	g.agentMu.Lock()
	if g.cloneAgents == nil {
		g.cloneAgents = make(map[string]string)
	}

	g.cloneAgents[cloneID] = agent
	g.agentMu.Unlock()
}

func (g *governanceAPI) cloneOwner(cloneID string) string {
	g.agentMu.RLock()
	defer g.agentMu.RUnlock()

	return g.cloneOwners[cloneID]
}

func (g *governanceAPI) setCloneOwner(cloneID, owner string) {
	owner = strings.TrimSpace(owner)
	if owner == "" {
		return
	}

	g.agentMu.Lock()
	if g.cloneOwners == nil {
		g.cloneOwners = make(map[string]string)
	}

	g.cloneOwners[cloneID] = owner
	g.agentMu.Unlock()
}

func authenticatedUserFromRequest(r *http.Request) string {
	if r == nil {
		return ""
	}

	if owner := ownerFromContext(r.Context()); owner != "" {
		return owner
	}

	if identity, ok := mw.UserIdentityFromContext(r.Context()); ok {
		return strings.TrimSpace(identity.Email)
	}

	return ""
}

// effectiveAgentForRequest binds agent identity to authenticated credentials for non-admin
// personal-token callers so omitting or rotating X-DBLab-Agent cannot bypass requireMaskedForAgents
// or maxClonesPerAgent. Shared-token admin requests continue honoring X-DBLab-Agent as an opt-in
// agent marker.
func effectiveAgentForRequest(r *http.Request) string {
	if r == nil {
		return ""
	}

	if identity, ok := mw.UserIdentityFromContext(r.Context()); ok {
		caller := callerOwnerFromEmail(identity.Email)
		if caller != "" {
			return "user:" + strings.ToLower(caller)
		}

		return "personal-token"
	}

	return strings.TrimSpace(r.Header.Get(AgentHeader))
}

func (g *governanceAPI) evaluateCloneCreate(
	r *http.Request, snapshotID, ownerUser string,
) governance.Decision {
	actor := governance.Actor{
		User:  firstNonEmpty(authenticatedUserFromRequest(r), ownerUser),
		Agent: effectiveAgentForRequest(r),
	}

	policyReq := governance.Request{Actor: actor, Action: governance.ActionClone}

	if snapshotID != "" {
		if resp, ok := g.resolveProvenance(snapshotID); ok {
			policyReq.Provenance = &resp.Provenance
		}
	}

	return governance.Evaluate(g.policy.Get(), policyReq, g.usage())
}

func (g *governanceAPI) evaluateCloneReset(
	r *http.Request, cloneID, snapshotID, ownerUser string,
) governance.Decision {
	actor := governance.Actor{
		User:  firstNonEmpty(authenticatedUserFromRequest(r), ownerUser, g.cloneOwner(cloneID)),
		Agent: firstNonEmpty(effectiveAgentForRequest(r), g.cloneAgent(cloneID)),
	}

	policyReq := governance.Request{Actor: actor, Action: governance.ActionClone}

	if snapshotID != "" {
		if resp, ok := g.resolveProvenance(snapshotID); ok {
			policyReq.Provenance = &resp.Provenance
		}
	}

	return governance.Evaluate(g.policy.Get(), policyReq, g.usageExcluding(cloneID))
}

func (g *governanceAPI) evaluatePull(
	r *http.Request, snapshotID string,
) governance.Decision {
	actor := governance.Actor{
		User:  authenticatedUserFromRequest(r),
		Agent: r.Header.Get(AgentHeader),
	}

	policyReq := governance.Request{Actor: actor, Action: governance.ActionPull}

	if snapshotID != "" {
		if resp, ok := g.resolveProvenance(snapshotID); ok {
			policyReq.Provenance = &resp.Provenance
		}
	}

	return governance.Evaluate(g.policy.Get(), policyReq, g.usage())
}

// pullRequiresMasked reports whether the policy lets this request pull masked data only.
func (g *governanceAPI) pullRequiresMasked(r *http.Request) bool {
	// with no snapshot to judge, a pull is denied by the masking rules and by nothing else.
	return !g.evaluatePull(r, "").Allowed
}

func (g *governanceAPI) evaluatePreviewIsolation(branchID, snapshotID string, piiIsolated bool) governance.Decision {
	policy := g.policy.Get()
	if !policy.RequireNetworkIsolationForPII {
		return governance.CheckPreviewIsolation(policy, false, piiIsolated)
	}

	// Only evaluate server-verified provenance. When a clone or branch head snapshot ID is resolved
	// from server state, check that exact snapshot ID so a stale branch stamp cannot mask an unmasked
	// clone. When no snapshot ID is available, fall back to server-verified branch/clone provenance
	// and fail closed (treat as unmasked) if none resolves to masked.
	candidate := strings.TrimSpace(snapshotID)
	if candidate == "" {
		candidate = strings.TrimSpace(branchID)
	}

	isMasked := false

	if candidate != "" {
		if resp, ok := g.resolveProvenance(candidate); ok && governance.IsMaskedProvenance(policy, &resp.Provenance) {
			isMasked = true
		}
	}

	return governance.CheckPreviewIsolation(policy, !isMasked, piiIsolated)
}

func (g *governanceAPI) recordCloneCreated(r *http.Request, clone *models.Clone) {
	if clone == nil {
		return
	}

	g.setCloneAgent(clone.ID, effectiveAgentForRequest(r))
	g.setCloneOwner(clone.ID, firstNonEmpty(clone.DB.OwnerUser, authenticatedUserFromRequest(r)))
	g.stampClone(clone)
}

func (g *governanceAPI) stampClone(clone *models.Clone) {
	if clone == nil || clone.ID == "" {
		return
	}

	var parent models.Provenance

	if clone.Snapshot != nil {
		if resp, ok := g.resolveProvenance(clone.Snapshot.ID); ok {
			parent = resp.Provenance
		}

		parent.SnapshotID = firstNonEmpty(parent.SnapshotID, clone.Snapshot.ID)
	}

	parent.PGVersion = firstNonEmpty(clone.DBVersion, parent.PGVersion)

	if _, err := g.stamper.Inherit(governance.KindClone, clone.ID, "", parent, clone.Branch); err != nil &&
		!errors.Is(err, governance.ErrAlreadyStamped) {
		log.Warn(fmt.Sprintf("failed to stamp clone provenance for %s: %v", clone.ID, err))
	}
}

// stampSnapshot records unmasked provenance for a snapshot created directly from a pool's dataset
// by a retrieval snapshot job. Clone snapshots use stampCloneSnapshot instead so they inherit
// their parent clone's provenance.
func (g *governanceAPI) stampSnapshot(snapshot *models.Snapshot) {
	// cdc covers a publication, while a pool snapshot can contain other tables and databases.
	if snapshot == nil || snapshot.ID == "" {
		return
	}

	p := models.Provenance{
		SnapshotID:        snapshot.ID,
		SourceDataStateAt: snapshot.DataStateAt,
		ParentBranch:      snapshot.Branch,
		CreatedAt:         snapshot.CreatedAt,
	}

	if _, err := g.stamper.Stamp(governance.KindSnapshot, snapshot.ID, snapshot.ID, p); err != nil &&
		!errors.Is(err, governance.ErrAlreadyStamped) {
		log.Warn(fmt.Sprintf("failed to stamp snapshot provenance for %s: %v", snapshot.ID, err))
	}
}

// stampCloneSnapshot records provenance for a snapshot taken from a clone by inheriting the parent
// clone's (or parent snapshot's) provenance.
func (g *governanceAPI) stampCloneSnapshot(snapshot *models.Snapshot, clone *models.Clone) {
	if snapshot == nil || snapshot.ID == "" {
		return
	}

	var parent models.Provenance

	if clone != nil {
		if resp, ok := g.resolveProvenance(clone.ID); ok {
			parent = resp.Provenance
		} else if clone.Snapshot != nil {
			if resp, ok := g.resolveProvenance(clone.Snapshot.ID); ok {
				parent = resp.Provenance
			}
		}

		parent.PGVersion = firstNonEmpty(clone.DBVersion, parent.PGVersion)
	}

	p := parent
	p.SnapshotID = snapshot.ID
	p.ParentBranch = firstNonEmpty(snapshot.Branch, parent.ParentBranch)

	if snapshot.DataStateAt != nil {
		p.SourceDataStateAt = snapshot.DataStateAt
	}

	if snapshot.CreatedAt != nil {
		p.CreatedAt = snapshot.CreatedAt
	}

	if _, err := g.stamper.Stamp(governance.KindSnapshot, snapshot.ID, snapshot.ID, p); err != nil &&
		!errors.Is(err, governance.ErrAlreadyStamped) {
		log.Warn(fmt.Sprintf("failed to stamp clone snapshot provenance for %s: %v", snapshot.ID, err))
	}
}

// StampLocalMaskedSnapshot records authoritative masked provenance after a local masking run.
func (s *Server) StampLocalMaskedSnapshot(snapshotID, branch, policySHA string) error {
	return s.getGovernance().stampLocalMaskedSnapshot(snapshotID, branch, policySHA)
}

func (g *governanceAPI) stampReceivedSnapshot(
	snapshotID, branch string,
	manifest models.SnapshotManifest,
	trustedMasked bool,
) {
	snapshotID = strings.TrimSpace(snapshotID)
	if snapshotID == "" {
		return
	}

	var pgVersion string

	if manifest.PGMajor > 0 {
		if manifest.PGMinor > 0 {
			pgVersion = fmt.Sprintf("%d.%d", manifest.PGMajor, manifest.PGMinor)
		} else {
			pgVersion = strconv.Itoa(manifest.PGMajor)
		}
	}

	normSHA := models.NormalizeMaskingPolicySHA(manifest.MaskingPolicySHA)
	masked := trustedMasked && manifest.MaskedOnly && models.IsValidMaskingPolicySHA(normSHA)

	var dataStateAt *models.LocalTime

	if dsa := strings.TrimSpace(manifest.DataStateAt); dsa != "" {
		if parsed, err := time.Parse("20060102150405", dsa); err == nil {
			dataStateAt = models.NewLocalTime(parsed.UTC())
		}

		if dataStateAt == nil {
			if parsed, err := time.Parse(time.RFC3339, dsa); err == nil {
				dataStateAt = models.NewLocalTime(parsed.UTC())
			}
		}
	}

	p := models.Provenance{
		SnapshotID:        snapshotID,
		SourceDataStateAt: dataStateAt,
		Masked:            masked,
		MaskingPolicySHA:  normSHA,
		PGVersion:         pgVersion,
		GlibcVersion:      strings.TrimSpace(manifest.GlibcVersion),
		CollationVersion:  strings.TrimSpace(manifest.CollationVersion),
		ParentBranch:      strings.TrimSpace(branch),
	}

	if _, err := g.stamper.Stamp(governance.KindSnapshot, snapshotID, "", p); err != nil &&
		!errors.Is(err, governance.ErrAlreadyStamped) {
		log.Warn(fmt.Sprintf("failed to stamp received snapshot provenance for %s: %v", snapshotID, err))
	}
}

// stampLocalMaskedSnapshot records authoritative masked provenance after a local masking run.
// If the snapshot was already stamped with a different masking state or policy SHA, an error is returned.
func (g *governanceAPI) stampLocalMaskedSnapshot(snapshotID, branch, policySHA string) error {
	snapshotID = strings.TrimSpace(snapshotID)
	if snapshotID == "" {
		return errors.New("snapshot ID is required")
	}

	normSHA := models.NormalizeMaskingPolicySHA(policySHA)
	if !models.IsValidMaskingPolicySHA(normSHA) {
		return fmt.Errorf("invalid masking policy SHA %q", policySHA)
	}

	p := models.Provenance{
		SnapshotID:       snapshotID,
		Masked:           true,
		MaskingPolicySHA: normSHA,
		ParentBranch:     strings.TrimSpace(branch),
	}

	_, err := g.stamper.Stamp(governance.KindSnapshot, snapshotID, "", p)
	if err == nil {
		return nil
	}

	if errors.Is(err, governance.ErrAlreadyStamped) {
		if existing, ok := g.stamper.Get(governance.KindSnapshot, snapshotID); ok &&
			existing.Masked && existing.MaskingPolicySHA == normSHA {
			return nil
		}

		return fmt.Errorf("snapshot %q already stamped with incompatible provenance: %w", snapshotID, err)
	}

	return err
}

// subcloneRequest mints one named subclone when Name is set, otherwise pre-creates db_1..db_Count.
type subcloneRequest struct {
	models.SubcloneConfig
	Name string `json:"name,omitempty"`
}

type subcloneResponse struct {
	Subclones []models.SubcloneInfo `json:"subclones"`
	Warnings  []string              `json:"warnings"`
}

func (g *governanceAPI) cloneOrNotFound(w http.ResponseWriter, r *http.Request) (*models.Clone, bool) {
	clones := g.clones()
	if clones == nil {
		api.SendError(w, r, errors.New("clone manager is not ready"))
		return nil, false
	}

	clone, err := clones.GetClone(mux.Vars(r)["id"])
	if err != nil || clone == nil {
		api.SendNotFoundError(w, r)
		return nil, false
	}

	authFn := g.authorize
	if authFn == nil {
		authFn = authorizeCloneAccess
	}

	if err := authFn(r, clone); err != nil {
		api.SendError(w, r, err)
		return nil, false
	}

	return clone, true
}

// resolveTemplateTarget picks the immutable template database for a subclone request.
// It never locks clone.DB.DBName: an explicit template has to be another database, and when none
// is specified, it derives a dedicated template database (<dbname>_template) cloned from
// clone.DB.DBName.
func resolveTemplateTarget(clone *models.Clone, req subcloneRequest) (templateDB, sourceDB string, err error) {
	explicit := strings.TrimSpace(req.TemplateDB)
	target := strings.TrimSpace(req.TargetDB)

	if explicit != "" && target != "" && explicit != target {
		return "", "", models.New(
			models.ErrCodeBadRequest,
			"templateDb and targetDb must match when both are specified",
		)
	}

	if explicit == "" {
		explicit = target
	}

	if explicit != "" {
		if err := cloning.ValidateTemplateDB(explicit); err != nil {
			return "", "", models.New(models.ErrCodeBadRequest, err.Error())
		}

		// a template is locked with allow_connections = false and nothing unlocks it again, so the
		// clone's own database as a template would cut the clone's connection string for good.
		if explicit == clone.DB.DBName {
			return "", "", models.New(models.ErrCodeBadRequest, fmt.Sprintf(
				"templateDb must differ from the clone database %q, which would be locked against connections; "+
					"omit templateDb to use a dedicated copy", explicit))
		}

		return explicit, "", nil
	}

	if clone.DB.DBName == "" {
		return "", "", models.New(
			models.ErrCodeBadRequest,
			"templateDb is required when clone has no default database",
		)
	}

	dedicated, err := cloning.DedicatedTemplateDBName(clone.DB.DBName)
	if err != nil {
		return "", "", models.New(models.ErrCodeBadRequest, err.Error())
	}

	return dedicated, clone.DB.DBName, nil
}

func (g *governanceAPI) createSubclones(w http.ResponseWriter, r *http.Request) {
	clone, ok := g.cloneOrNotFound(w, r)
	if !ok {
		return
	}

	var req subcloneRequest
	if err := api.ReadJSON(r, &req); err != nil {
		api.SendDecodeError(w, r, err)
		return
	}

	templateDB, sourceDB, err := resolveTemplateTarget(clone, req)
	if err != nil {
		api.SendError(w, r, err)

		return
	}

	if req.Name != "" {
		req.Count = 1
	}

	ctx, cancel := context.WithTimeout(r.Context(), subcloneOpTimeout)
	defer cancel()

	maintDB := cloning.MaintenanceDB(firstNonEmpty(sourceDB, templateDB))

	conn, err := g.connect(ctx, clone.ID, maintDB)
	if err != nil {
		api.SendError(w, r, fmt.Errorf("failed to connect to clone %s: %w", clone.ID, err))
		return
	}

	defer func() { _ = conn.Close(context.Background()) }()

	warnings, err := g.preflight(ctx, conn, clone, templateDB, sourceDB, req)
	if err != nil {
		api.SendError(w, r, err)

		return
	}

	infos := make([]models.SubcloneInfo, 0, req.Count)
	register := func(name string) {
		info := models.SubcloneInfo{
			Name:       name,
			CloneID:    clone.ID,
			TemplateDB: templateDB,
			CreatedAt:  g.now().UTC(),
			DSN:        cloning.SubcloneDSN(clone, name),
			Status:     cloning.SubcloneStatusReady,
		}
		g.subclones.Put(info)
		infos = append(infos, info)
	}

	if err := mintRequested(ctx, conn, templateDB, sourceDB, req, register); err != nil {
		if len(infos) > 0 {
			createdNames := make([]string, 0, len(infos))
			for _, info := range infos {
				createdNames = append(createdNames, info.Name)
			}

			err = fmt.Errorf(
				"partially created and registered %d subclone(s) [%s] before error: %w",
				len(infos), strings.Join(createdNames, ", "), err,
			)
		}

		api.SendError(w, r, err)

		return
	}

	resp := subcloneResponse{
		Subclones: infos,
		Warnings:  append(warnings, cloning.JoeBenchmarkWarning()),
	}
	if err := api.WriteJSON(w, http.StatusCreated, resp); err != nil {
		log.Err("failed to write subclones response:", err)
	}
}

func (g *governanceAPI) preflight(
	ctx context.Context, conn subcloneConn, clone *models.Clone,
	templateDB, sourceDB string, req subcloneRequest,
) ([]string, error) {
	if err := cloning.ValidateTemplateDB(templateDB); err != nil {
		return nil, models.New(models.ErrCodeBadRequest, err.Error())
	}

	if req.Name != "" {
		if err := cloning.ValidateSubcloneName(req.Name); err != nil {
			return nil, models.New(models.ErrCodeBadRequest, err.Error())
		}

		if req.Name == templateDB {
			return nil, models.New(
				models.ErrCodeBadRequest,
				fmt.Sprintf("subclone %q must differ from its template", req.Name),
			)
		}
	}

	major, err := cloning.ServerMajor(ctx, conn)
	if err != nil {
		return nil, err
	}

	countDB := templateDB

	if sourceDB != "" {
		exists, err := cloning.DatabaseExists(ctx, conn, templateDB)
		if err != nil {
			return nil, err
		}

		if !exists {
			countDB = sourceDB
		}
	}

	files, err := cloning.CountRelationFiles(ctx, conn, countDB)
	if err != nil {
		return nil, err
	}

	pool := ""
	if clone.Snapshot != nil {
		pool = cloning.RootPoolName(clone.Snapshot.Pool)
	}

	probed, err := g.probe(pool)
	if err != nil {
		return nil, err
	}

	warnings, err := cloning.SubclonePreflight(cloning.SubclonePreflightInput{
		PGMajor:          major,
		ZFSVersion:       probed.ZFSVersion,
		BlockCloning:     probed.BlockCloning,
		BcloneEnabled:    probed.BcloneEnabled,
		RelationFiles:    files,
		Count:            req.Count,
		MaxRelationFiles: req.MaxRelationFiles,
		RecordSize:       req.RecordSize,
	})
	if err != nil {
		return nil, models.New(models.ErrCodeBadRequest, err.Error())
	}

	return warnings, nil
}

func mintRequested(
	ctx context.Context, conn subcloneConn, templateDB, sourceDB string,
	req subcloneRequest, onCreated func(name string),
) error {
	if sourceDB != "" {
		if err := cloning.EnsureTemplateDB(ctx, conn, sourceDB, templateDB); err != nil {
			return err
		}
	}

	if req.Name == "" {
		_, err := cloning.PreCreateSubclonesWithHook(
			ctx, conn, templateDB, req.Count, req.MaxRelationFiles, onCreated,
		)

		return err
	}

	if sourceDB == "" {
		if err := cloning.LockTemplateDB(ctx, conn, templateDB); err != nil {
			return err
		}
	}

	if err := cloning.MintSubclone(ctx, conn, templateDB, req.Name); err != nil {
		return err
	}

	if onCreated != nil {
		onCreated(req.Name)
	}

	return nil
}

func (g *governanceAPI) listSubclones(w http.ResponseWriter, r *http.Request) {
	clone, ok := g.cloneOrNotFound(w, r)
	if !ok {
		return
	}

	if err := api.WriteJSON(w, http.StatusOK, g.subclones.List(clone.ID)); err != nil {
		log.Err("failed to write subclones response:", err)
	}
}

func (g *governanceAPI) subcloneOp(
	w http.ResponseWriter, r *http.Request,
	op func(ctx context.Context, conn subcloneConn, info models.SubcloneInfo) error,
	after func(info models.SubcloneInfo) models.SubcloneInfo,
) (models.SubcloneInfo, bool) {
	clone, ok := g.cloneOrNotFound(w, r)
	if !ok {
		return models.SubcloneInfo{}, false
	}

	dbName := mux.Vars(r)["db"]

	unlock := g.subclones.LockSubclone(clone.ID, dbName)
	defer unlock()

	info, err := g.subclones.Get(clone.ID, dbName)
	if err != nil {
		api.SendNotFoundError(w, r)
		return models.SubcloneInfo{}, false
	}

	ctx, cancel := context.WithTimeout(r.Context(), subcloneOpTimeout)
	defer cancel()

	conn, err := g.connect(ctx, clone.ID, cloning.MaintenanceDB(info.TemplateDB))
	if err != nil {
		api.SendError(w, r, fmt.Errorf("failed to connect to clone %s: %w", clone.ID, err))
		return models.SubcloneInfo{}, false
	}

	defer func() { _ = conn.Close(context.Background()) }()

	if err := op(ctx, conn, info); err != nil {
		api.SendError(w, r, err)
		return models.SubcloneInfo{}, false
	}

	if after != nil {
		info = after(info)
	}

	return info, true
}

func (g *governanceAPI) resetSubclone(w http.ResponseWriter, r *http.Request) {
	info, ok := g.subcloneOp(w, r,
		func(ctx context.Context, conn subcloneConn, info models.SubcloneInfo) error {
			return cloning.ResetSubclone(ctx, conn, info.TemplateDB, info.Name)
		},
		func(info models.SubcloneInfo) models.SubcloneInfo {
			g.subclones.Touch(info.CloneID, info.Name, g.now().UTC())
			updated, _ := g.subclones.Get(info.CloneID, info.Name)

			return updated
		},
	)
	if !ok {
		return
	}

	if err := api.WriteJSON(w, http.StatusOK, info); err != nil {
		log.Err("failed to write subclone response:", err)
	}
}

func (g *governanceAPI) deleteSubclone(w http.ResponseWriter, r *http.Request) {
	_, ok := g.subcloneOp(w, r,
		func(ctx context.Context, conn subcloneConn, info models.SubcloneInfo) error {
			return cloning.DropSubclone(ctx, conn, info.TemplateDB, info.Name)
		},
		func(info models.SubcloneInfo) models.SubcloneInfo {
			g.subclones.Delete(info.CloneID, info.Name)
			return info
		},
	)
	if !ok {
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

func (g *governanceAPI) getPolicy(w http.ResponseWriter, r *http.Request) {
	if err := api.WriteJSON(w, http.StatusOK, g.policy.Get()); err != nil {
		log.Err("failed to write policy response:", err)
	}
}

func (g *governanceAPI) setPolicy(w http.ResponseWriter, r *http.Request) {
	var policy models.QuotaPolicy
	if err := api.ReadJSON(r, &policy); err != nil {
		api.SendDecodeError(w, r, err)
		return
	}

	validated, err := governance.ValidatePolicy(policy)
	if err != nil {
		api.SendBadRequestError(w, r, err.Error())
		return
	}

	if err := saveGovernancePolicy(g.policyPath, validated); err != nil {
		api.SendError(w, r, err)

		return
	}

	updated, err := g.policy.Set(validated)
	if err != nil {
		api.SendBadRequestError(w, r, err.Error())
		return
	}

	if err := api.WriteJSON(w, http.StatusOK, updated); err != nil {
		log.Err("failed to write policy response:", err)
	}
}

type provenanceResponse struct {
	Kind       governance.Kind   `json:"kind"`
	ID         string            `json:"id"`
	Stamped    bool              `json:"stamped"`
	Provenance models.Provenance `json:"provenance"`
}

// resolveProvenance returns the stamped provenance of a clone or snapshot. An entity that was never
// stamped gets provenance derived from its metadata, reported with stamped = false and masked = false:
// masking is only ever proven by a stamp.
func (g *governanceAPI) resolveProvenance(id string) (provenanceResponse, bool) {
	clones := g.clones()

	for _, kind := range []governance.Kind{governance.KindClone, governance.KindBranch, governance.KindSnapshot} {
		if p, ok := g.stamper.Get(kind, id); ok {
			return provenanceResponse{Kind: kind, ID: id, Stamped: true, Provenance: p}, true
		}
	}

	if clones == nil {
		return provenanceResponse{}, false
	}

	if clone, err := clones.GetClone(id); err == nil && clone != nil {
		p := models.Provenance{
			ParentBranch: clone.Branch,
			PGVersion:    clone.DBVersion,
			CreatedAt:    clone.CreatedAt,
		}

		if clone.Snapshot != nil {
			parent, _ := g.resolveProvenance(clone.Snapshot.ID)
			p = parent.Provenance
			p.ParentBranch, p.CreatedAt = clone.Branch, clone.CreatedAt
			p.PGVersion = firstNonEmpty(clone.DBVersion, p.PGVersion)
		}

		return provenanceResponse{Kind: governance.KindClone, ID: id, Provenance: p}, true
	}

	snapshot, err := clones.GetSnapshotByID(id)
	if err != nil {
		return provenanceResponse{}, false
	}

	p := models.Provenance{
		SnapshotID:        snapshot.ID,
		SourceDataStateAt: snapshot.DataStateAt,
		ParentBranch:      snapshot.Branch,
		CreatedAt:         snapshot.CreatedAt,
	}
	if snapshot.DataStateAt != nil {
		p.LagSeconds = governance.LagSeconds(snapshot.DataStateAt.Time, g.now())
	}

	return provenanceResponse{Kind: governance.KindSnapshot, ID: id, Provenance: p}, true
}

func (g *governanceAPI) getProvenance(w http.ResponseWriter, r *http.Request) {
	resp, ok := g.resolveProvenance(mux.Vars(r)["id"])
	if !ok {
		api.SendNotFoundError(w, r)
		return
	}

	if resp.Kind == governance.KindClone {
		if _, ok := g.cloneOrNotFound(w, r); !ok {
			return
		}
	}

	if err := api.WriteJSON(w, http.StatusOK, resp); err != nil {
		log.Err("failed to write provenance response:", err)
	}
}

type evaluateRequest struct {
	Action                governance.Action `json:"action"`
	SnapshotID            string            `json:"snapshotId"`
	User                  string            `json:"user,omitempty"`
	Agent                 string            `json:"agent,omitempty"`
	RequestedStorageBytes uint64            `json:"requestedStorageBytes,omitempty"`
}

// actorFor trusts the authenticated identity over the body; the body user is honored only for
// callers on the shared verification token, which carry no identity.
func actorFor(r *http.Request, req evaluateRequest) governance.Actor {
	actor := governance.Actor{
		User:  req.User,
		Agent: firstNonEmpty(r.Header.Get(AgentHeader), req.Agent),
	}

	if owner := ownerFromContext(r.Context()); owner != "" {
		actor.User = owner
	}

	return actor
}

func (g *governanceAPI) usage() []governance.CloneUsage {
	return g.usageExcluding("")
}

func (g *governanceAPI) usageExcluding(excludeCloneID string) []governance.CloneUsage {
	clones := g.clones()
	if clones == nil {
		return nil
	}

	list := clones.GetClones()
	usage := make([]governance.CloneUsage, 0, len(list))

	for _, c := range list {
		if c == nil || (excludeCloneID != "" && c.ID == excludeCloneID) {
			continue
		}

		usage = append(usage, governance.CloneUsage{
			CloneID:        c.ID,
			Owner:          firstNonEmpty(c.DB.OwnerUser, g.cloneOwner(c.ID)),
			Agent:          g.cloneAgent(c.ID),
			StorageBytes:   c.Metadata.CloneDiffSize,
			MaxIdleMinutes: c.Metadata.MaxIdleMinutes,
			Protected:      c.IsProtected(),
		})
	}

	return usage
}

func (g *governanceAPI) evaluate(w http.ResponseWriter, r *http.Request) {
	var req evaluateRequest
	if err := api.ReadJSON(r, &req); err != nil {
		api.SendDecodeError(w, r, err)
		return
	}

	req.Action = governance.Action(strings.ToLower(string(req.Action)))
	if req.Action != governance.ActionClone && req.Action != governance.ActionPull {
		msg := fmt.Sprintf("action must be %q or %q", governance.ActionClone, governance.ActionPull)
		api.SendBadRequestError(w, r, msg)

		return
	}

	policyReq := governance.Request{
		Actor:                 actorFor(r, req),
		Action:                req.Action,
		RequestedStorageBytes: req.RequestedStorageBytes,
	}

	if req.SnapshotID != "" {
		if resp, ok := g.resolveProvenance(req.SnapshotID); ok {
			policyReq.Provenance = &resp.Provenance
		}
	}

	decision := governance.Evaluate(g.policy.Get(), policyReq, g.usage())

	if err := api.WriteJSON(w, http.StatusOK, decision); err != nil {
		log.Err("failed to write policy decision:", err)
	}
}

const policyDeniedMessage = "request denied by the governance policy"

// policyDenial is the body of a governance refusal. The code and message fields make it decode as
// models.Error for clients of the unversioned routes; the remaining fields carry the decision.
type policyDenial struct {
	Code     models.ErrorCode `json:"code"`
	Message  string           `json:"message"`
	Allowed  bool             `json:"allowed"`
	ExitCode int              `json:"exit_code"`
	Rule     string           `json:"rule,omitempty"`
	Reason   string           `json:"reason,omitempty"`
}

func newPolicyDenial(decision governance.Decision) policyDenial {
	message := strings.TrimSpace(decision.Reason)
	if message == "" {
		message = policyDeniedMessage
	}

	return policyDenial{
		Code:     models.ErrCodeForbidden,
		Message:  message,
		Allowed:  false,
		ExitCode: decision.ExitCode,
		Rule:     decision.Rule,
		Reason:   decision.Reason,
	}
}

// policyDeniedError carries a governance denial out of provisionClone, so that every caller answers
// with the denial body of sendPolicyDenied.
type policyDeniedError struct {
	decision governance.Decision
}

func (e *policyDeniedError) Error() string {
	return fmt.Sprintf("denied by policy rule %s: %s", e.decision.Rule, e.decision.Reason)
}

// sendProvisionError answers a provisionClone error: a policy denial with its denial body, anything
// else as api.SendError does.
func sendProvisionError(w http.ResponseWriter, r *http.Request, err error) {
	var denied *policyDeniedError
	if errors.As(err, &denied) {
		sendPolicyDenied(w, r, denied.decision)
		return
	}

	api.SendError(w, r, err)
}

func sendPolicyDenied(w http.ResponseWriter, r *http.Request, decision governance.Decision) {
	if err := api.WriteJSON(w, http.StatusForbidden, newPolicyDenial(decision)); err != nil {
		api.SendError(w, r, err)
	}
}
