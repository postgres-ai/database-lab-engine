/*
2026 © Postgres.ai
*/

package srv

import (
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
	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/mw"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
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

// SyncHealthResponse is returned by GET /sync/health.
type SyncHealthResponse struct {
	Mode                 string                            `json:"mode"`
	Sync                 *models.Sync                      `json:"sync,omitempty"`
	Health               physical.SyncHealthStatus         `json:"health"`
	TuningRecommendation physical.SyncTuningRecommendation `json:"tuning_recommendation"`
}

// registerParityRoutes wires the PG19/minor/glibc parity and sync health HTTP routes.
func (s *Server) registerParityRoutes(r *mux.Router, authMW *mw.Auth) {
	r.HandleFunc("/parity/matrix", authMW.Authorized(s.getParityMatrix)).Methods(http.MethodGet)
	r.HandleFunc("/parity/check", authMW.Authorized(s.checkParity)).Methods(http.MethodPost)
	r.HandleFunc("/sync/health", authMW.Authorized(s.getSyncHealth)).Methods(http.MethodGet)
}

func (s *Server) getParityMatrix(w http.ResponseWriter, r *http.Request) {
	resp := ParityMatrixResponse{
		SupportedPGMajors: []int{14, 15, 16, 17, 18, 19},
		SupportedArches:   []string{"linux/amd64", "linux/arm64"},
		PG19Extensions:    parity.PG19ExtensionMatrix(),
		GlibcMatrix:       parity.GlibcMatrix(),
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

	var sourceVer parity.PGVersion
	if strings.TrimSpace(req.SourceVersion) != "" {
		sourceVer, err = parity.ParsePGVersion(req.SourceVersion)
		if err != nil {
			api.SendBadRequestError(w, r, err.Error())
			return
		}
	} else {
		sourceVer, err = parity.ParseServerVersionNum(req.SourceVersionNum)
		if err != nil {
			api.SendBadRequestError(w, r, err.Error())
			return
		}
	}

	enriched := parity.EnrichProbe(parity.SourceProbeInput{
		PGVersion:         sourceVer.Raw,
		ServerVersionNum:  sourceVer.VersionNum,
		GlibcVersion:      req.GlibcVersion,
		CollationProvider: req.CollationProvider,
		CollationVersion:  req.SourceCollationVersion,
		SourceLocale:      req.SourceLocale,
		Extensions:        req.Extensions,
		DatabaseSizeBytes: req.DatabaseSizeBytes,
		Columns:           req.Columns,
		Provider:          req.Provider,
		Arch:              req.Arch,
		TargetImage:       req.TargetImage,
		TargetGlibc:       req.TargetGlibcVersion,
		MinorPolicy:       policy,
		PinnedDigest:      req.PinnedDigest,
	})

	var minorCheck *parity.MinorCheckResult

	if strings.TrimSpace(req.TargetVersion) != "" {
		targetVer, parseErr := parity.ParsePGVersion(req.TargetVersion)
		if parseErr != nil {
			api.SendBadRequestError(w, r, "invalid target_version: "+parseErr.Error())
			return
		}

		glibcSuffix := ""
		if enriched.GlibcEntry != nil {
			glibcSuffix = enriched.GlibcEntry.TagSuffix
		}

		mc := parity.CheckMinorVersion(sourceVer, targetVer, policy, req.TargetImage, glibcSuffix, req.PinnedDigest)
		minorCheck = &mc
	} else if enriched.MinorCheck != nil {
		minorCheck = enriched.MinorCheck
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

func (s *Server) getSyncHealth(w http.ResponseWriter, r *http.Request) {
	mode := "unknown"
	var syncStatus *models.Sync

	sample := physical.SyncHealthSample{
		PostgresUp: true,
		Timestamp:  time.Now().UTC(),
	}

	if s.Retrieval != nil {
		mode = string(s.Retrieval.State.Mode())

		st, err := s.Retrieval.ReportSyncStatus(r.Context())
		if err == nil && st != nil {
			syncStatus = st
			sample.ReplayLagSeconds = float64(st.ReplicationLag)
			sample.LastReplayedLSN = st.LastReplayedLsn
			sample.PostgresUp = st.Status.Code == models.SyncStatusOK ||
				st.Status.Code == models.SyncStatusNotAvailable
		} else if err != nil {
			sample.PostgresUp = false
		}
	}

	monitor := physical.NewSyncLagMonitor(physical.DefaultSyncLagAlertConfig())
	health := monitor.Evaluate(r.Context(), sample)

	hostRAMBytes := probe.DetectHostMemoryBytes(os.DirFS("/"))
	if ramParam := r.URL.Query().Get("host_ram_gb"); ramParam != "" {
		if gb, err := strconv.ParseUint(ramParam, 10, 64); err == nil && gb > 0 {
			hostRAMBytes = gb * (1 << 30)
		}
	}

	pgMajor := parity.PG19Major
	if pgParam := r.URL.Query().Get("pg_major"); pgParam != "" {
		if major, err := strconv.Atoi(pgParam); err == nil && major >= 10 {
			pgMajor = major
		}
	}

	resp := SyncHealthResponse{
		Mode:                 mode,
		Sync:                 syncStatus,
		Health:               health,
		TuningRecommendation: physical.RecommendSyncTuning(hostRAMBytes, pgMajor),
	}

	if err := api.WriteJSON(w, http.StatusOK, resp); err != nil {
		api.SendError(w, r, err)
	}
}
