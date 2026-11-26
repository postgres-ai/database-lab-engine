/*
2026 © Postgres.ai
*/

package srv

import (
	"context"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/mux"

	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/engine/postgres/physical"
	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/parity"
	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/probe"
	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/api"
	srvCfg "gitlab.com/postgres-ai/database-lab/v3/internal/srv/config"
	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/mw"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/log"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const (
	giBShift           = 30
	minValidPGMajor    = 10
	supportedPG14Major = 14
	supportedPG15Major = 15
	supportedPG16Major = 16
	supportedPG17Major = 17
	supportedPG18Major = 18
)

// ParityMatrixResponse is returned by GET /parity/matrix.
type ParityMatrixResponse struct {
	SupportedPGMajors []int                           `json:"supported_pg_majors"`
	SupportedArches   []string                        `json:"supported_arches"`
	PG19Extensions    []parity.ExtensionCompatibility `json:"pg19_extensions"`
	GlibcMatrix       []parity.GlibcEntry             `json:"glibc_matrix"`
}

// ParityCheckRequest is accepted by POST /parity/check.
type ParityCheckRequest struct {
	SourceVersion          string              `json:"source_version"`
	SourceVersionNum       int                 `json:"source_version_num,omitempty"`
	TargetVersion          string              `json:"target_version,omitempty"`
	TargetImage            string              `json:"target_image,omitempty"`
	MinorPolicy            string              `json:"minor_policy,omitempty"`
	CollationProvider      string              `json:"collation_provider,omitempty"`
	SourceLocale           string              `json:"source_locale,omitempty"`
	SourceCollationVersion string              `json:"source_collation_version,omitempty"`
	TargetCollationVersion string              `json:"target_collation_version,omitempty"`
	GlibcVersion           string              `json:"glibc_version,omitempty"`
	TargetGlibcVersion     string              `json:"target_glibc_version,omitempty"`
	Extensions             []string            `json:"extensions,omitempty"`
	DatabaseSizeBytes      int64               `json:"database_size_bytes,omitempty"`
	Columns                []parity.ColumnMeta `json:"columns,omitempty"`
	Provider               string              `json:"provider,omitempty"`
	Arch                   string              `json:"arch,omitempty"`
	PinnedDigest           string              `json:"pinned_digest,omitempty"`
}

// ParityCheckResponse is returned by POST /parity/check.
type ParityCheckResponse struct {
	Enriched       parity.EnrichedProbeResult  `json:"enriched"`
	MinorCheck     *parity.MinorCheckResult    `json:"minor_check,omitempty"`
	CollationCheck parity.CollationCheckResult `json:"collation_check"`
	PG19Extensions *parity.PG19ExtensionReport `json:"pg19_extensions,omitempty"`
}

// SyncHealthSampleRequest is accepted by POST /sync/health/sample.
type SyncHealthSampleRequest struct {
	ReplayLagSeconds float64   `json:"replay_lag_seconds"`
	WALBacklogBytes  int64     `json:"wal_backlog_bytes"`
	LastReplayedLSN  string    `json:"last_replayed_lsn"`
	PostgresUp       *bool     `json:"postgres_up,omitempty"`
	RecordRestart    bool      `json:"record_restart,omitempty"`
	Timestamp        time.Time `json:"timestamp,omitempty"`
}

// SyncHealthResponse is returned by GET /sync/health and POST /sync/health/sample.
type SyncHealthResponse struct {
	Mode                 string                            `json:"mode"`
	Sync                 *models.Sync                      `json:"sync,omitempty"`
	Health               physical.SyncHealthStatus         `json:"health"`
	Samples              []physical.SyncHealthSample       `json:"samples"`
	TuningRecommendation physical.SyncTuningRecommendation `json:"tuning_recommendation"`
}

// registerParityRoutes wires the PG19/minor/glibc parity and sync health HTTP routes.
func (s *Server) registerParityRoutes(r *mux.Router, authMW *mw.Auth) {
	r.HandleFunc("/parity/matrix", authMW.Authorized(s.getParityMatrix)).Methods(http.MethodGet)
	r.HandleFunc("/parity/check", authMW.Authorized(s.checkParity)).Methods(http.MethodPost)
	r.HandleFunc("/sync/health", authMW.Authorized(s.getSyncHealth)).Methods(http.MethodGet)
	r.Handle("/sync/health/sample", authMW.AdminMW(http.HandlerFunc(s.postSyncHealthSample))).Methods(http.MethodPost)
}

func buildSyncAlertConfig(cfg *srvCfg.Config) physical.SyncLagAlertConfig {
	base := physical.DefaultSyncLagAlertConfig()

	if cfg != nil {
		if cfg.SyncAlerts.WarnLagSeconds > 0 {
			base.WarnLagSeconds = cfg.SyncAlerts.WarnLagSeconds
		}

		if cfg.SyncAlerts.CriticalLagSeconds > 0 {
			base.CriticalLagSeconds = cfg.SyncAlerts.CriticalLagSeconds
		}

		if cfg.SyncAlerts.WarnBacklogBytes > 0 {
			base.WarnBacklogBytes = cfg.SyncAlerts.WarnBacklogBytes
		}

		if cfg.SyncAlerts.CriticalBacklogBytes > 0 {
			base.CriticalBacklogBytes = cfg.SyncAlerts.CriticalBacklogBytes
		}

		if cfg.SyncAlerts.StallIntervals > 0 {
			base.StallIntervals = cfg.SyncAlerts.StallIntervals
		}

		if strings.TrimSpace(cfg.SyncAlerts.WebhookURL) != "" {
			base.WebhookURL = strings.TrimSpace(cfg.SyncAlerts.WebhookURL)
		}
	}

	return physical.SyncLagAlertConfigFromEnv(base)
}

// syncLagMonitor returns the persistent Server-owned SyncLagMonitor, lazily
// initializing it once when a Server is constructed directly without NewServer.
func (s *Server) syncLagMonitor() *physical.SyncLagMonitor {
	if s.syncMonitor != nil {
		return s.syncMonitor
	}

	s.syncMonitorOnce.Do(func() {
		mon := physical.NewSyncLagMonitor(buildSyncAlertConfig(s.Config))
		if s.metricsRegistry != nil {
			if err := mon.Metrics().Register(s.metricsRegistry); err != nil {
				log.Err("failed to register sync reliability prometheus metrics:", err)
			}
		}

		s.syncMonitor = mon
	})

	return s.syncMonitor
}

func (s *Server) runSyncHealthPoller(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	s.pollSyncHealthOnce(ctx)

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.pollSyncHealthOnce(ctx)
		}
	}
}

func (s *Server) pollSyncHealthOnce(ctx context.Context) (*models.Sync, bool) {
	if s.Retrieval == nil || s.Retrieval.State.Mode() != models.Physical {
		return nil, false
	}

	st, err := s.Retrieval.ReportSyncStatus(ctx)
	s.syncLagMonitor().Evaluate(ctx, sampleFromSyncStatus(st, err))

	return st, true
}

func sampleFromSyncStatus(st *models.Sync, err error) physical.SyncHealthSample {
	sample := physical.SyncHealthSample{
		PostgresUp: true,
		Timestamp:  time.Now().UTC(),
	}

	switch {
	case err != nil:
		sample.PostgresUp = false
	case st != nil:
		sample.ReplayLagSeconds = float64(st.ReplicationLag)
		sample.LastReplayedLSN = st.LastReplayedLsn
		sample.PostgresUp = st.Status.Code == models.SyncStatusOK ||
			st.Status.Code == models.SyncStatusNotAvailable
	}

	return sample
}

func (s *Server) getParityMatrix(w http.ResponseWriter, r *http.Request) {
	resp := ParityMatrixResponse{
		SupportedPGMajors: []int{
			supportedPG14Major,
			supportedPG15Major,
			supportedPG16Major,
			supportedPG17Major,
			supportedPG18Major,
			parity.PG19Major,
		},
		SupportedArches: []string{"linux/amd64", "linux/arm64"},
		PG19Extensions:  parity.PG19ExtensionMatrix(),
		GlibcMatrix:     parity.GlibcMatrix(),
	}

	if err := api.WriteJSON(w, http.StatusOK, resp); err != nil {
		api.SendError(w, r, err)
	}
}

func (s *Server) checkParity(w http.ResponseWriter, r *http.Request) {
	var req ParityCheckRequest
	if err := api.ReadJSON(r, &req); err != nil {
		api.SendDecodeError(w, r, err)
		return
	}

	if strings.TrimSpace(req.SourceVersion) == "" && req.SourceVersionNum == 0 {
		api.SendBadRequestError(w, r, "source_version or source_version_num is required")
		return
	}

	policy, err := parity.ParseMinorVersionPolicy(req.MinorPolicy)
	if err != nil {
		api.SendBadRequestError(w, r, err.Error())
		return
	}

	sourceVer, err := parseParitySourceVersion(req.SourceVersion, req.SourceVersionNum)
	if err != nil {
		api.SendBadRequestError(w, r, err.Error())
		return
	}

	var resolver parity.ImageResolver
	if s.imageRegistry != nil {
		resolver = s.imageRegistry
	}

	enriched := parity.EnrichProbeWithResolver(r.Context(), parity.SourceProbeInput{
		PGVersion:              sourceVer.Raw,
		ServerVersionNum:       sourceVer.VersionNum,
		GlibcVersion:           req.GlibcVersion,
		CollationProvider:      req.CollationProvider,
		CollationVersion:       req.SourceCollationVersion,
		TargetCollationVersion: req.TargetCollationVersion,
		SourceLocale:           req.SourceLocale,
		Extensions:             req.Extensions,
		DatabaseSizeBytes:      req.DatabaseSizeBytes,
		Columns:                req.Columns,
		Provider:               req.Provider,
		Arch:                   req.Arch,
		TargetImage:            req.TargetImage,
		TargetGlibc:            req.TargetGlibcVersion,
		MinorPolicy:            policy,
		PinnedDigest:           req.PinnedDigest,
	}, resolver)

	minorCheck, err := resolveParityMinorCheck(r.Context(), resolver, req, sourceVer, policy, &enriched)
	if err != nil {
		api.SendBadRequestError(w, r, err.Error())
		return
	}

	collCheck := parity.CollationCheckResult{Match: true, RiskLevel: "none"}
	if enriched.CollationCheck != nil {
		collCheck = *enriched.CollationCheck
	}

	resp := ParityCheckResponse{
		Enriched:       enriched,
		MinorCheck:     minorCheck,
		CollationCheck: collCheck,
		PG19Extensions: enriched.PG19ExtensionReport,
	}

	if err := api.WriteJSON(w, http.StatusOK, resp); err != nil {
		api.SendError(w, r, err)
	}
}

func parseParitySourceVersion(raw string, versionNum int) (parity.PGVersion, error) {
	if strings.TrimSpace(raw) != "" {
		return parity.ParsePGVersion(raw)
	}

	return parity.ParseServerVersionNum(versionNum)
}

func resolveParityMinorCheck(
	ctx context.Context,
	resolver parity.ImageResolver,
	req ParityCheckRequest,
	sourceVer parity.PGVersion,
	policy parity.MinorVersionPolicy,
	enriched *parity.EnrichedProbeResult,
) (*parity.MinorCheckResult, error) {
	if strings.TrimSpace(req.TargetVersion) == "" {
		return enriched.MinorCheck, nil
	}

	targetVer, err := parity.ParsePGVersion(req.TargetVersion)
	if err != nil {
		return nil, err
	}

	glibcVersion := ""
	if enriched.GlibcEntry != nil {
		glibcVersion = enriched.GlibcEntry.GlibcVersion
	}

	mc := parity.CheckMinorVersionWithResolver(
		ctx, resolver, req.Provider, sourceVer, targetVer, policy, req.TargetImage, glibcVersion, req.Arch, req.PinnedDigest,
	)

	return &mc, nil
}

func (s *Server) getSyncHealth(w http.ResponseWriter, r *http.Request) {
	mode := "unknown"
	var syncStatus *models.Sync

	mon := s.syncLagMonitor()

	if s.Retrieval != nil {
		mode = string(s.Retrieval.State.Mode())
		st, err := s.Retrieval.ReportSyncStatus(r.Context())
		syncStatus = st
		mon.Evaluate(r.Context(), sampleFromSyncStatus(st, err))
	}

	resp := SyncHealthResponse{
		Mode:                 mode,
		Sync:                 syncStatus,
		Health:               mon.Status(),
		Samples:              mon.Samples(),
		TuningRecommendation: physical.RecommendSyncTuning(detectSyncHostRAM(r), s.detectPGMajor(r)),
	}

	if err := api.WriteJSON(w, http.StatusOK, resp); err != nil {
		api.SendError(w, r, err)
	}
}

func (s *Server) postSyncHealthSample(w http.ResponseWriter, r *http.Request) {
	var req SyncHealthSampleRequest
	if err := api.ReadJSON(r, &req); err != nil {
		api.SendDecodeError(w, r, err)
		return
	}

	mon := s.syncLagMonitor()

	if req.RecordRestart {
		mon.RecordRestart()
	}

	pgUp := true
	if req.PostgresUp != nil {
		pgUp = *req.PostgresUp
	}

	sample := physical.SyncHealthSample{
		ReplayLagSeconds: req.ReplayLagSeconds,
		WALBacklogBytes:  req.WALBacklogBytes,
		LastReplayedLSN:  req.LastReplayedLSN,
		PostgresUp:       pgUp,
		Timestamp:        req.Timestamp,
	}

	health := mon.Evaluate(r.Context(), sample)

	mode := "unknown"
	if s.Retrieval != nil {
		mode = string(s.Retrieval.State.Mode())
	}

	resp := SyncHealthResponse{
		Mode:                 mode,
		Health:               health,
		Samples:              mon.Samples(),
		TuningRecommendation: physical.RecommendSyncTuning(detectSyncHostRAM(r), s.detectPGMajor(r)),
	}

	if err := api.WriteJSON(w, http.StatusOK, resp); err != nil {
		api.SendError(w, r, err)
	}
}

func detectSyncHostRAM(r *http.Request) uint64 {
	hostRAMBytes := probe.DetectHostMemoryBytes(os.DirFS("/"))

	if ramParam := r.URL.Query().Get("host_ram_gb"); ramParam != "" {
		if gb, err := strconv.ParseUint(ramParam, 10, 64); err == nil && gb > 0 {
			hostRAMBytes = gb * (1 << giBShift)
		}
	}

	return hostRAMBytes
}

// detectPGMajor resolves the PostgreSQL major version from the optional pg_major
// query parameter, then from the live provisioner (PG_VERSION or container image).
// Returns 0 when unknown so RecommendSyncTuning never assumes PG18+/PG19.
func (s *Server) detectPGMajor(r *http.Request) int {
	if pgParam := r.URL.Query().Get("pg_major"); pgParam != "" {
		if major, err := strconv.Atoi(pgParam); err == nil && major >= minValidPGMajor {
			return major
		}
	}

	if s.provisioner == nil {
		return 0
	}

	return parsePGMajorHint(s.provisioner.DetectDBVersion(), s.provisioner.ContainerOptions().DockerImage)
}

func parsePGMajorHint(detectedVersion, dockerImage string) int {
	if detected := strings.TrimSpace(detectedVersion); detected != "" {
		if ver, err := parity.ParsePGVersion(detected); err == nil && ver.Major >= minValidPGMajor {
			return ver.Major
		}
	}

	if major, ok := probe.MajorFromImage(dockerImage); ok && major >= minValidPGMajor {
		return major
	}

	return 0
}
