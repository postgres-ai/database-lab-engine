/*
2026 © Postgres.ai
*/

package srv

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/gorilla/mux"

	"gitlab.com/postgres-ai/database-lab/v3/internal/cloning"
	"gitlab.com/postgres-ai/database-lab/v3/internal/governance"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/runners"
	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/api"
	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/mw"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/log"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

// AgentHeader names the AI agent acting for the authenticated user.
const AgentHeader = "X-DBLab-Agent"

const subcloneOpTimeout = 10 * time.Minute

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
	clones    func() governanceClones
	connect   func(ctx context.Context, cloneID, dbName string) (subcloneConn, error)
	probe     func(pool string) (version, state string, err error)
	policy    *governance.PolicyStore
	stamper   *governance.Stamper
	subclones *cloning.SubcloneRegistry
	now       func() time.Time
}

func (s *Server) newGovernanceAPI() *governanceAPI {
	runner := runners.NewLocalRunner(s.provisioner != nil && s.provisioner.Config().UseSudo)

	return &governanceAPI{
		clones: func() governanceClones {
			if s.Cloning == nil {
				return nil
			}

			return s.Cloning
		},
		connect: func(ctx context.Context, cloneID, dbName string) (subcloneConn, error) {
			return s.Cloning.ConnectToCloneDB(ctx, cloneID, dbName)
		},
		probe:     func(pool string) (string, string, error) { return cloning.ProbeBlockCloning(runner, pool) },
		policy:    governance.NewPolicyStore(models.QuotaPolicy{}),
		stamper:   governance.NewStamper(governance.NewZFSProperties(runner)),
		subclones: cloning.NewSubcloneRegistry(),
		now:       time.Now,
	}
}

func (s *Server) registerGovernanceRoutes(r *mux.Router, authMW *mw.Auth) {
	s.newGovernanceAPI().register(r, authMW)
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
	if err != nil {
		api.SendNotFoundError(w, r)
		return nil, false
	}

	return clone, true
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

	if req.TargetDB == "" {
		req.TargetDB = clone.DB.DBName
	}

	if req.Name != "" {
		req.Count = 1
	}

	ctx, cancel := context.WithTimeout(r.Context(), subcloneOpTimeout)
	defer cancel()

	conn, err := g.connect(ctx, clone.ID, cloning.MaintenanceDB(req.TargetDB))
	if err != nil {
		api.SendError(w, r, fmt.Errorf("failed to connect to clone %s: %w", clone.ID, err))
		return
	}

	defer func() { _ = conn.Close(context.Background()) }()

	warnings, err := g.preflight(ctx, conn, clone, req)
	if err != nil {
		api.SendBadRequestError(w, r, err.Error())
		return
	}

	names, err := mintRequested(ctx, conn, req)
	if err != nil {
		api.SendError(w, r, err)
		return
	}

	infos := make([]models.SubcloneInfo, 0, len(names))

	for _, name := range names {
		info := models.SubcloneInfo{Name: name, CloneID: clone.ID, TemplateDB: req.TargetDB, CreatedAt: g.now().UTC(),
			DSN: cloning.SubcloneDSN(clone, name), Status: cloning.SubcloneStatusReady}
		g.subclones.Put(info)
		infos = append(infos, info)
	}

	resp := subcloneResponse{Subclones: infos, Warnings: append(warnings, cloning.JoeBenchmarkWarning())}
	if err := api.WriteJSON(w, http.StatusCreated, resp); err != nil {
		log.Err("failed to write subclones response:", err)
	}
}

func (g *governanceAPI) preflight(ctx context.Context, conn subcloneConn, clone *models.Clone, req subcloneRequest) ([]string, error) {
	if err := cloning.ValidateSubcloneName(req.TargetDB); err != nil {
		return nil, fmt.Errorf("template: %w", err)
	}

	if req.Name != "" {
		if err := cloning.ValidateSubcloneName(req.Name); err != nil {
			return nil, err
		}
	}

	major, err := cloning.ServerMajor(ctx, conn)
	if err != nil {
		return nil, err
	}

	files, err := cloning.CountRelationFiles(ctx, conn, req.TargetDB)
	if err != nil {
		return nil, err
	}

	pool := ""
	if clone.Snapshot != nil {
		pool = clone.Snapshot.Pool
	}

	version, state, err := g.probe(pool)
	if err != nil {
		return nil, err
	}

	return cloning.SubclonePreflight(cloning.SubclonePreflightInput{PGMajor: major, ZFSVersion: version, BlockCloning: state,
		RelationFiles: files, Count: req.Count, MaxRelationFiles: req.MaxRelationFiles, RecordSize: req.RecordSize})
}

func mintRequested(ctx context.Context, conn subcloneConn, req subcloneRequest) ([]string, error) {
	if req.Name == "" {
		return cloning.PreCreateSubclones(ctx, conn, req.TargetDB, req.Count, req.MaxRelationFiles)
	}

	if err := cloning.LockTemplateDB(ctx, conn, req.TargetDB); err != nil {
		return nil, err
	}

	if err := cloning.MintSubclone(ctx, conn, req.TargetDB, req.Name); err != nil {
		return nil, err
	}

	return []string{req.Name}, nil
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

func (g *governanceAPI) subcloneOp(w http.ResponseWriter, r *http.Request,
	op func(ctx context.Context, conn subcloneConn, info models.SubcloneInfo) error) (models.SubcloneInfo, bool) {
	clone, ok := g.cloneOrNotFound(w, r)
	if !ok {
		return models.SubcloneInfo{}, false
	}

	info, err := g.subclones.Get(clone.ID, mux.Vars(r)["db"])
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

	return info, true
}

func (g *governanceAPI) resetSubclone(w http.ResponseWriter, r *http.Request) {
	info, ok := g.subcloneOp(w, r, func(ctx context.Context, conn subcloneConn, info models.SubcloneInfo) error {
		return cloning.ResetSubclone(ctx, conn, info.TemplateDB, info.Name)
	})
	if !ok {
		return
	}

	g.subclones.Touch(info.CloneID, info.Name, g.now().UTC())

	info, _ = g.subclones.Get(info.CloneID, info.Name)
	if err := api.WriteJSON(w, http.StatusOK, info); err != nil {
		log.Err("failed to write subclone response:", err)
	}
}

func (g *governanceAPI) deleteSubclone(w http.ResponseWriter, r *http.Request) {
	info, ok := g.subcloneOp(w, r, func(ctx context.Context, conn subcloneConn, info models.SubcloneInfo) error {
		return cloning.DropSubclone(ctx, conn, info.TemplateDB, info.Name)
	})
	if !ok {
		return
	}

	g.subclones.Delete(info.CloneID, info.Name)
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

	updated, err := g.policy.Set(policy)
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

	if clone, err := clones.GetClone(id); err == nil {
		p := models.Provenance{ParentBranch: clone.Branch, PGVersion: clone.DBVersion, CreatedAt: clone.CreatedAt}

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

	p := models.Provenance{SnapshotID: snapshot.ID, SourceDataStateAt: snapshot.DataStateAt, ParentBranch: snapshot.Branch,
		CreatedAt: snapshot.CreatedAt}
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
	actor := governance.Actor{User: req.User, Agent: firstNonEmpty(r.Header.Get(AgentHeader), req.Agent)}

	if owner := ownerFromContext(r.Context()); owner != "" {
		actor.User = owner
	}

	return actor
}

func (g *governanceAPI) usage() []governance.CloneUsage {
	clones := g.clones()
	if clones == nil {
		return nil
	}

	list := clones.GetClones()
	usage := make([]governance.CloneUsage, 0, len(list))

	for _, c := range list {
		usage = append(usage, governance.CloneUsage{CloneID: c.ID, Owner: c.DB.OwnerUser, StorageBytes: c.Metadata.CloneDiffSize,
			MaxIdleMinutes: c.Metadata.MaxIdleMinutes, Protected: c.IsProtected()})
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
		api.SendBadRequestError(w, r, fmt.Sprintf("action must be %q or %q", governance.ActionClone, governance.ActionPull))
		return
	}

	policyReq := governance.Request{Actor: actorFor(r, req), Action: req.Action, RequestedStorageBytes: req.RequestedStorageBytes}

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
