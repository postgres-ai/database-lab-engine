/*
2026 © Postgres.ai
*/

package v5

import (
	"net/http"
	"regexp"
	"slices"
)

const (
	capabilitiesPath = "/capabilities"

	// specPath is where the engine serves the OpenAPI description of this API.
	specPath = "/api/openapi-v5.yaml"

	// authHeader is the header that carries the verification token or a personal token.
	authHeader = "Verification-Token"

	poolModeZFS = "zfs"

	// subclonesMinMajor is the first PostgreSQL major with file_copy_method = clone.
	subclonesMinMajor = 18
)

// FeatureStatus tells a client whether it can use a feature on this engine.
type FeatureStatus string

// Feature statuses.
const (
	// StatusAvailable: every endpoint is mounted and every requirement is met.
	StatusAvailable FeatureStatus = "available"
	// StatusPartial: some endpoints are mounted; check them one by one.
	StatusPartial FeatureStatus = "partial"
	// StatusUnavailable: no endpoint is mounted, or a requirement is not met.
	StatusUnavailable FeatureStatus = "unavailable"
)

// Requirement is a property of the engine a feature depends on.
type Requirement string

// Requirements the engine can check by itself.
const (
	// RequireZFS needs at least one ZFS pool.
	RequireZFS Requirement = "zfs"
	// RequirePG18 needs clones that run PostgreSQL 18 or newer.
	RequirePG18 Requirement = "postgres>=18"
)

// EngineInfo identifies the engine build.
type EngineInfo struct {
	Version string `json:"version"`
	Edition string `json:"edition"`
}

// Runtime holds the facts about this engine that decide whether a feature can work.
type Runtime struct {
	Postgres PostgresRuntime `json:"postgres"`
	Pools    []PoolRuntime   `json:"pools"`
}

// PostgresRuntime describes the PostgreSQL the clones run.
type PostgresRuntime struct {
	// DockerImage is the image of a clone container.
	DockerImage string `json:"dockerImage,omitempty"`
	// Major is the PostgreSQL major named by the image tag; zero when the tag does not name one.
	Major int `json:"major,omitempty"`
	// SupportedMajors are the majors the engine ships a default configuration for.
	SupportedMajors []int `json:"supportedMajors"`
	// CloneUpgradeTarget is the major a clone upgrade leads to; zero when it is not configured.
	CloneUpgradeTarget int `json:"cloneUpgradeTarget,omitempty"`
}

// PoolRuntime describes one storage pool.
type PoolRuntime struct {
	Name   string `json:"name"`
	Mode   string `json:"mode"`
	Status string `json:"status"`
}

// Capabilities is the report of GET /capabilities.
type Capabilities struct {
	APIVersion string     `json:"apiVersion"`
	BasePath   string     `json:"basePath"`
	OpenAPI    string     `json:"openapi"`
	Engine     EngineInfo `json:"engine"`
	Contract   Contract   `json:"contract"`
	Runtime    Runtime    `json:"runtime"`
	Features   []Feature  `json:"features"`
}

// Contract states the rules every response follows.
type Contract struct {
	Envelope        []string            `json:"envelope"`
	ExitCodes       map[string]ExitCode `json:"exitCodes"`
	ErrorCodes      []ErrorCodeInfo     `json:"errorCodes"`
	AuthHeader      string              `json:"authHeader"`
	RequestIDHeader string              `json:"requestIdHeader"`
	MaxBodyBytes    int64               `json:"maxBodyBytes"`
	ContentType     string              `json:"contentType"`
}

// ErrorCodeInfo ties an error code to its HTTP status and exit code.
type ErrorCodeInfo struct {
	Code       Code     `json:"code"`
	HTTPStatus int      `json:"httpStatus"`
	ExitCode   ExitCode `json:"exitCode"`
}

// Feature is one capability of DBLab with the endpoints that implement it.
type Feature struct {
	ID       string          `json:"id"`
	Summary  string          `json:"summary"`
	Status   FeatureStatus   `json:"status"`
	Reason   string          `json:"reason,omitempty"`
	Requires []Requirement   `json:"requires,omitempty"`
	Unmet    []Requirement   `json:"unmet,omitempty"`
	Routes   []EndpointState `json:"endpoints"`
}

// EndpointState is one endpoint of a feature and whether this engine serves it.
type EndpointState struct {
	Method    string `json:"method"`
	Path      string `json:"path"`
	Available bool   `json:"available"`
}

// endpoint is a method and a path template relative to the prefix, in the OpenAPI syntax.
type endpoint struct {
	method string
	path   string
}

// featureSpec is a catalog entry: what a feature is and which endpoints make it up.
type featureSpec struct {
	id        string
	summary   string
	requires  []Requirement
	endpoints []endpoint
}

func get(path string) endpoint    { return endpoint{method: http.MethodGet, path: path} }
func head(path string) endpoint   { return endpoint{method: http.MethodHead, path: path} }
func post(path string) endpoint   { return endpoint{method: http.MethodPost, path: path} }
func put(path string) endpoint    { return endpoint{method: http.MethodPut, path: path} }
func patch(path string) endpoint  { return endpoint{method: http.MethodPatch, path: path} }
func remove(path string) endpoint { return endpoint{method: http.MethodDelete, path: path} }

// catalog is the list of DBLab 5 features and the endpoints of the contract. It is the single
// place that names them: the capability report is computed from it, and a test keeps it equal to
// the OpenAPI description. An entry says what the contract is; whether this build serves an
// endpoint is decided by asking the router, never by the catalog.
var catalog = []featureSpec{
	{id: "capabilities", summary: "this report: the contract, the runtime facts and the state of every feature",
		endpoints: []endpoint{get(capabilitiesPath)}},
	{id: "instance", summary: "engine status, health, data retrieval state and full refresh",
		endpoints: []endpoint{get("/status"), get("/healthz"), get("/metrics"), get("/instance/retrieval"), post("/full-refresh")}},
	{id: "snapshots", summary: "list, create, protect and delete snapshots of a pool",
		endpoints: []endpoint{get("/snapshots"), post("/snapshot"), get("/snapshot/{id}"), patch("/snapshot/{id}"),
			remove("/snapshot/{id}"), post("/snapshot/clone")}},
	{id: "clones", summary: "thin copy-on-write clones: create in seconds, reset, protect, delete",
		endpoints: []endpoint{get("/clones"), post("/clone"), get("/clone/{id}"), patch("/clone/{id}"),
			remove("/clone/{id}"), post("/clone/{id}/reset")}},
	{id: "branches", summary: "named lines of snapshots: create, commit, log, protect, delete",
		endpoints: []endpoint{get("/branches"), post("/branch"), post("/branch/snapshot"), get("/branch/snapshot/{id}"),
			get("/branch/{branchName}/log"), patch("/branch/{branchName}"), remove("/branch/{branchName}")}},
	{id: "observation", summary: "watch a clone while a change runs and collect lock and duration artifacts",
		endpoints: []endpoint{post("/observation/start"), post("/observation/stop"),
			get("/observation/summary/{clone_id}/{session_id}"), get("/observation/download")}},
	{id: "admin", summary: "engine configuration, source test and source probe; shared verification token only",
		endpoints: []endpoint{get("/admin/config"), post("/admin/config"), get("/admin/config.yaml"),
			post("/admin/test-db-source"), post("/admin/probe-source"), get("/admin/billing-status"),
			post("/admin/activate"), get("/admin/ws-auth")}},
	{
		id:      "clone-upgrade",
		summary: "move one clone to a newer PostgreSQL major with pg_upgrade, with preflight, skip-release planning and verification",
		endpoints: []endpoint{post("/clone/{id}/upgrade"), post("/clone/{id}/upgrade/preflight"),
			post("/clone/{id}/upgrade/skip-release"), post("/clone/{id}/upgrade/verify")},
	},
	{id: "checkpoints", summary: "crash-consistent checkpoints of a clone and rewind with the same host, port and DSN",
		requires: []Requirement{RequireZFS},
		endpoints: []endpoint{get("/clone/{id}/checkpoint"), get("/clone/{id}/checkpoints"), post("/clone/{id}/checkpoint"),
			remove("/clone/{id}/checkpoint/{checkpoint}"), post("/clone/{id}/checkpoint/{checkpoint}/rewind")}},
	{id: "migration-verdicts", summary: "run or statically analyze a migration on a clone and return a structured verdict",
		endpoints: []endpoint{post("/clone/{id}/verify-migration"), post("/verify-migration/analyze")}},
	{id: "diff", summary: "schema and data diff between clones, branches or a clone and its checkpoint",
		endpoints: []endpoint{post("/diff")}},
	{id: "joe", summary: "embedded Joe: explain, exec, plan and format on a clone, with sessions and history",
		endpoints: []endpoint{get("/joe/sessions"), post("/joe/sessions"), get("/joe/sessions/{id}"),
			patch("/joe/sessions/{id}"), remove("/joe/sessions/{id}"), post("/joe/explain"),
			post("/joe/exec"), post("/joe/plan"), post("/joe/reset"), post("/joe/format"), get("/joe/history")}},
	{
		id:        "parity",
		summary:   "compare the engine with the source and monitor sync health: PostgreSQL minor version, glibc and collation versions",
		endpoints: []endpoint{get("/parity/matrix"), post("/parity/check"), get("/sync/health"), post("/sync/health/sample")},
	},
	{
		id: "supabase",
		summary: "per-branch Supabase companion stack (including zero-egress PII preview isolation), " +
			"Auth impersonation, captured mail, safe sinks and storage overlay proxy",
		endpoints: []endpoint{get("/supabase/branch/{id}/stack"), post("/supabase/branch/{id}/stack"),
			remove("/supabase/branch/{id}/stack"), post("/supabase/branch/{id}/auth-as"),
			get("/supabase/branch/{id}/inbox"), post("/supabase/branch/{id}/sinks/apply"),
			get("/supabase/branch/{id}/storage/{bucket}/{key}"), head("/supabase/branch/{id}/storage/{bucket}/{key}"),
			put("/supabase/branch/{id}/storage/{bucket}/{key}"), post("/supabase/branch/{id}/storage/{bucket}/{key}"),
			remove("/supabase/branch/{id}/storage/{bucket}/{key}")},
	},
	{id: "masking", summary: "offline validation, PII discovery and subset planning for the production-boundary masking policy",
		endpoints: []endpoint{post("/masking/validate"), post("/masking/discover"), post("/masking/subset-plan")}},
	{id: "cdc", summary: "continuous logical sync (pgoutput consumer, masked applier, preflight, lifecycle, and slot-guard)",
		endpoints: []endpoint{get("/cdc/status"), post("/cdc/check"), post("/cdc/start"), post("/cdc/stop"), post("/cdc/approve-column")}},
	{id: "subclones", summary: "logical database subclones inside one clone, made with file_copy_method = clone",
		requires: []Requirement{RequireZFS, RequirePG18},
		endpoints: []endpoint{get("/clone/{id}/subclones"), post("/clone/{id}/subclones"),
			remove("/clone/{id}/subclones/{db}"), post("/clone/{id}/subclones/{db}/reset")}},
	{id: "governance", summary: "provenance of clones and snapshots, quota policy and access evaluation for users and agents",
		endpoints: []endpoint{get("/governance/policy"), put("/governance/policy"),
			get("/governance/provenance/{id}"), post("/governance/evaluate")}},
	{id: "pull", summary: "remotes, manifests and bidirectional ZFS send and receive (pull from remote and push/receive back)",
		requires: []Requirement{RequireZFS},
		endpoints: []endpoint{get("/pull/manifest/{branch}"), get("/pull/stream"), get("/pull/remotes"),
			post("/pull/remotes"), remove("/pull/remotes/{name}"), post("/pull/sync"),
			post("/pull/push"), post("/pull/push-plan"), post("/pull/receive"), post("/pull/abort-receive")}},
	{id: "cloud", summary: "cloud deployment planning across providers, architectures and NVMe modes",
		endpoints: []endpoint{post("/cloud/plan-config")}},
	{id: "plan-history", summary: "record and query linked query execution plan history by fingerprint",
		endpoints: []endpoint{get("/plans/history"), post("/plans/history")}},
}

// templateVar matches one variable of a path template.
var templateVar = regexp.MustCompile(`\{[^}]+\}`)

// samplePath turns a path template into a concrete path a router can match.
func samplePath(template string) string {
	return templateVar.ReplaceAllString(template, "x")
}

// capabilities serves the report.
func (a *API) capabilities(_ *http.Request) (any, error) {
	runtime := Runtime{}
	if a.cfg.Runtime != nil {
		runtime = a.cfg.Runtime()
	}

	if runtime.Postgres.SupportedMajors == nil {
		runtime.Postgres.SupportedMajors = []int{}
	}

	if runtime.Pools == nil {
		runtime.Pools = []PoolRuntime{}
	}

	features := make([]Feature, 0, len(catalog))
	for _, spec := range catalog {
		features = append(features, a.feature(spec, runtime))
	}

	return Capabilities{
		APIVersion: APIVersion,
		BasePath:   a.cfg.Prefix,
		OpenAPI:    specPath,
		Engine:     a.cfg.Engine(),
		Contract:   a.contract(),
		Runtime:    runtime,
		Features:   features,
	}, nil
}

// feature computes the state of one catalog entry on this engine.
func (a *API) feature(spec featureSpec, runtime Runtime) Feature {
	feature := Feature{ID: spec.id, Summary: spec.summary, Requires: spec.requires, Routes: make([]EndpointState, 0, len(spec.endpoints))}
	mounted := 0

	for _, e := range spec.endpoints {
		available := a.mounted(e.method, samplePath(e.path))
		if available {
			mounted++
		}

		feature.Routes = append(feature.Routes, EndpointState{Method: e.method, Path: e.path, Available: available})
	}

	for _, req := range spec.requires {
		if !runtime.meets(req) {
			feature.Unmet = append(feature.Unmet, req)
		}
	}

	switch {
	case mounted == 0:
		feature.Status = StatusUnavailable
		feature.Reason = "this engine build does not serve the endpoints"
	case len(feature.Unmet) > 0:
		feature.Status = StatusUnavailable
		feature.Reason = "this engine does not meet the requirements listed in unmet"
	case mounted < len(spec.endpoints):
		feature.Status = StatusPartial
		feature.Reason = "this engine build serves only the endpoints marked available"
	default:
		feature.Status = StatusAvailable
	}

	return feature
}

// meets reports whether the engine meets a requirement. A fact the engine cannot establish, such
// as the major of an image pinned by digest, does not block a feature.
func (rt Runtime) meets(req Requirement) bool {
	switch req {
	case RequireZFS:
		return slices.ContainsFunc(rt.Pools, func(p PoolRuntime) bool { return p.Mode == poolModeZFS })
	case RequirePG18:
		return rt.Postgres.Major == 0 || rt.Postgres.Major >= subclonesMinMajor
	}

	return true
}

func (a *API) contract() Contract {
	codes := make([]ErrorCodeInfo, 0, len(outcomes))
	for code, o := range outcomes {
		codes = append(codes, ErrorCodeInfo{Code: code, HTTPStatus: o.status, ExitCode: o.exit})
	}

	slices.SortFunc(codes, func(x, y ErrorCodeInfo) int {
		if x.HTTPStatus != y.HTTPStatus {
			return x.HTTPStatus - y.HTTPStatus
		}

		return int(x.ExitCode - y.ExitCode)
	})

	return Contract{
		Envelope: []string{"ok", "requestId", "exitCode", "data", "error", "meta"},
		ExitCodes: map[string]ExitCode{
			"ok": ExitOK, "failure": ExitFailure, "validation": ExitValidation,
			"actionRequired": ExitActionRequired, "policy": ExitPolicy,
		},
		ErrorCodes:      codes,
		AuthHeader:      authHeader,
		RequestIDHeader: RequestIDHeader,
		MaxBodyBytes:    a.cfg.MaxBodyBytes,
		ContentType:     "application/json",
	}
}
