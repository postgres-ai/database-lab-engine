/*
2026 © Postgres.ai
*/

package srv

import (
	"net/http"
	"strings"
	"sync"

	"github.com/gorilla/mux"

	"gitlab.com/postgres-ai/database-lab/v3/internal/logicalcdc"
	"gitlab.com/postgres-ai/database-lab/v3/internal/masking"
	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/api"
	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/mw"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

var (
	cdcStatusProvidersMu sync.RWMutex
	cdcStatusProviders   = map[*Server]func() models.CDCStatus{}
)

// SetCDCStatusProvider attaches a live CDC status callback for the given Server instance
// without requiring structural changes to Server.
func SetCDCStatusProvider(s *Server, fn func() models.CDCStatus) {
	cdcStatusProvidersMu.Lock()
	defer cdcStatusProvidersMu.Unlock()

	if fn == nil {
		delete(cdcStatusProviders, s)
		return
	}

	cdcStatusProviders[s] = fn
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

	if strings.TrimSpace(req.ConfigYAML) != "" || req.Config != nil {
		cfg, err := resolveMaskingConfig(req.ConfigYAML, req.Config)
		if err != nil {
			api.SendBadRequestError(w, r, err.Error())
			return
		}
		if subCfg == nil {
			subCfg = cfg.Subsetting
		}
		for _, rule := range cfg.Rules {
			if rule.Transform == models.TransformExcludeTable {
				excluded[models.NormalizeTableName("", rule.Table)] = true
			}
		}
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
	cdcStatusProvidersMu.RLock()
	provider := cdcStatusProviders[s]
	cdcStatusProvidersMu.RUnlock()

	var status models.CDCStatus
	if provider != nil {
		status = provider()
	} else {
		status = models.CDCStatus{
			State:          "idle",
			DDLCaptureMode: logicalcdc.DDLCaptureModeEventTrigger,
		}
	}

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
		return cfg, nil
	}

	return nil, models.New(models.ErrCodeBadRequest, "either config_yaml or config must be provided")
}
