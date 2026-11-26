/*
2026 © Postgres.ai
*/

package srv

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/gorilla/mux"

	"gitlab.com/postgres-ai/database-lab/v3/internal/logicalcdc"
	"gitlab.com/postgres-ai/database-lab/v3/internal/masking"
	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/api"
	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/mw"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const (
	maxMaskingTables      = 500
	maxMaskingFKs         = 2000
	maxMaskingRules       = 2000
	maxMaskingConstraints = 2000
)

// CDCTracker returns the persistent server-owned CDC status and slot-guard tracker,
// initializing it lazily if the Server was constructed without NewServer.
func (s *Server) CDCTracker() *logicalcdc.StatusTracker {
	s.cdcTrackerMu.Lock()
	defer s.cdcTrackerMu.Unlock()

	if s.cdcTracker == nil {
		s.cdcTracker = logicalcdc.NewStatusTracker(
			logicalcdc.SlotGuardConfig{},
			logicalcdc.DDLCaptureModeEventTrigger,
		)
	}

	return s.cdcTracker
}

// RecordCDCSlotSample records a replication slot lag snapshot into the server-owned
// CDC status tracker and returns the resulting guard decision.
func (s *Server) RecordCDCSlotSample(snap logicalcdc.SlotLagSnapshot) logicalcdc.SlotGuardDecision {
	return s.CDCTracker().RecordSample(snap)
}

// AttachCDCPipeline binds a live masking/CDC pipeline to the server-owned CDC status tracker.
func (s *Server) AttachCDCPipeline(pipe *logicalcdc.Pipeline) {
	s.CDCTracker().AttachPipeline(pipe)
}

func (s *Server) registerMaskingRoutes(r *mux.Router, authMW *mw.Auth) {
	r.HandleFunc("/masking/validate", authMW.Authorized(s.validateMasking)).Methods(http.MethodPost)
	r.HandleFunc("/masking/discover", authMW.Authorized(s.discoverMaskingPII)).Methods(http.MethodPost)
	r.HandleFunc("/masking/subset-plan", authMW.Authorized(s.planMaskingSubset)).Methods(http.MethodPost)
	r.HandleFunc("/cdc/status", authMW.Authorized(s.getCDCStatus)).Methods(http.MethodGet)
}

type maskingValidateRequest struct {
	ConfigYAML string                 `json:"config_yaml,omitempty"`
	Config     *models.MaskingConfig  `json:"config,omitempty"`
	Schema     *models.DatabaseSchema `json:"schema"`
}

type maskingDiscoverRequest struct {
	Schema         *models.DatabaseSchema `json:"schema"`
	BaseConfigYAML string                 `json:"base_config_yaml,omitempty"`
	BaseConfig     *models.MaskingConfig  `json:"base_config,omitempty"`
}

type maskingSubsetPlanRequest struct {
	ConfigYAML string                   `json:"config_yaml,omitempty"`
	Config     *models.MaskingConfig    `json:"config,omitempty"`
	Subsetting *models.SubsettingConfig `json:"subsetting,omitempty"`
	Schema     *models.DatabaseSchema   `json:"schema"`
}

func (s *Server) validateMasking(w http.ResponseWriter, r *http.Request) {
	var req maskingValidateRequest
	if err := api.ReadJSON(r, &req); err != nil {
		api.SendDecodeError(w, r, err)

		return
	}

	cfg, err := resolveMaskingConfig(req.ConfigYAML, req.Config)
	if err != nil {
		api.SendBadRequestError(w, r, err.Error())

		return
	}

	if err := validateMaskingRequestLimits(req.Schema, cfg); err != nil {
		api.SendBadRequestError(w, r, err.Error())

		return
	}

	report, err := masking.ValidateAndDryRun(cfg, req.Schema, "")
	if err != nil {
		api.SendBadRequestError(w, r, err.Error())

		return
	}

	if err := api.WriteJSON(w, http.StatusOK, report); err != nil {
		api.SendError(w, r, err)
	}
}

func (s *Server) discoverMaskingPII(w http.ResponseWriter, r *http.Request) {
	var req maskingDiscoverRequest
	if err := api.ReadJSON(r, &req); err != nil {
		api.SendDecodeError(w, r, err)

		return
	}

	var baseCfg *models.MaskingConfig

	if strings.TrimSpace(req.BaseConfigYAML) != "" || req.BaseConfig != nil {
		var err error

		baseCfg, err = resolveMaskingConfig(req.BaseConfigYAML, req.BaseConfig)
		if err != nil {
			api.SendBadRequestError(w, r, err.Error())

			return
		}
	}

	if err := validateMaskingRequestLimits(req.Schema, baseCfg); err != nil {
		api.SendBadRequestError(w, r, err.Error())

		return
	}

	result, err := masking.DiscoverPII(req.Schema, baseCfg)
	if err != nil {
		api.SendBadRequestError(w, r, err.Error())

		return
	}

	if err := api.WriteJSON(w, http.StatusOK, result); err != nil {
		api.SendError(w, r, err)
	}
}

func (s *Server) planMaskingSubset(w http.ResponseWriter, r *http.Request) {
	var req maskingSubsetPlanRequest
	if err := api.ReadJSON(r, &req); err != nil {
		api.SendDecodeError(w, r, err)

		return
	}

	subCfg := req.Subsetting
	excluded := make(map[string]bool)

	var resolvedCfg *models.MaskingConfig

	if strings.TrimSpace(req.ConfigYAML) != "" || req.Config != nil {
		cfg, err := resolveMaskingConfig(req.ConfigYAML, req.Config)
		if err != nil {
			api.SendBadRequestError(w, r, err.Error())

			return
		}

		resolvedCfg = cfg

		if subCfg == nil {
			subCfg = cfg.Subsetting
		}

		for _, rule := range cfg.Rules {
			if rule.Transform == models.TransformExcludeTable {
				excluded[models.NormalizeTableName("", rule.Table)] = true
			}
		}
	}

	if err := validateMaskingRequestLimits(req.Schema, resolvedCfg); err != nil {
		api.SendBadRequestError(w, r, err.Error())

		return
	}

	plan, err := masking.BuildSubsetPlan(subCfg, req.Schema, excluded)
	if err != nil {
		api.SendBadRequestError(w, r, err.Error())

		return
	}

	if err := api.WriteJSON(w, http.StatusOK, plan); err != nil {
		api.SendError(w, r, err)
	}
}

func (s *Server) getCDCStatus(w http.ResponseWriter, r *http.Request) {
	status := s.CDCTracker().Status()

	if err := api.WriteJSON(w, http.StatusOK, status); err != nil {
		api.SendError(w, r, err)
	}
}

func resolveMaskingConfig(configYAML string, cfg *models.MaskingConfig) (*models.MaskingConfig, error) {
	if strings.TrimSpace(configYAML) != "" {
		return masking.ParseConfigYAML([]byte(configYAML))
	}

	if cfg != nil {
		masking.ApplyConfigDefaults(cfg)

		if err := masking.ValidateConfigStructure(cfg); err != nil {
			return nil, err
		}

		return cfg, nil
	}

	return nil, models.New(models.ErrCodeBadRequest, "either config_yaml or config must be provided")
}

func validateMaskingRequestLimits(schema *models.DatabaseSchema, cfg *models.MaskingConfig) error {
	if cfg != nil && len(cfg.Rules) > maxMaskingRules {
		return fmt.Errorf("masking config exceeds maximum allowed rules (%d > %d)", len(cfg.Rules), maxMaskingRules)
	}

	if schema == nil {
		return nil
	}

	if len(schema.Tables) > maxMaskingTables {
		return fmt.Errorf("schema exceeds maximum allowed tables (%d > %d)", len(schema.Tables), maxMaskingTables)
	}

	totalFKs := 0
	totalConstraints := 0

	for _, tbl := range schema.Tables {
		totalFKs += len(tbl.ForeignKeys)
		if totalFKs > maxMaskingFKs {
			return fmt.Errorf("schema exceeds maximum allowed foreign keys (%d)", maxMaskingFKs)
		}

		totalConstraints += len(tbl.CheckConstraints) + len(tbl.FunctionalIndexes) + len(tbl.UniqueConstraints)
		if totalConstraints > maxMaskingConstraints {
			return fmt.Errorf("schema exceeds maximum allowed constraints (%d)", maxMaskingConstraints)
		}
	}

	return nil
}
