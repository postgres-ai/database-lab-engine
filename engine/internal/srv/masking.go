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
	"strings"
	"time"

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
	maxCDCStopBodyBytes   = 1 << 16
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

// CDCRunner returns the server-owned logical CDC consumer lifecycle runner,
// initializing it lazily when the Server was constructed without NewServer.
func (s *Server) CDCRunner() *logicalcdc.Runner {
	tracker := s.CDCTracker()

	s.cdcTrackerMu.Lock()
	defer s.cdcTrackerMu.Unlock()

	if s.cdcRunner == nil {
		s.cdcRunner = logicalcdc.NewRunner(tracker)
	}

	return s.cdcRunner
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
	r.Handle("/cdc/check", authMW.AdminMW(http.HandlerFunc(s.checkCDC))).Methods(http.MethodPost)
	r.Handle("/cdc/start", authMW.AdminMW(http.HandlerFunc(s.startCDC))).Methods(http.MethodPost)
	r.Handle("/cdc/stop", authMW.AdminMW(http.HandlerFunc(s.stopCDC))).Methods(http.MethodPost)
	r.Handle("/cdc/approve-column", authMW.AdminMW(http.HandlerFunc(s.approveCDCColumn))).Methods(http.MethodPost)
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

type cdcStartRequest struct {
	SourceDSN              string                `json:"source_dsn"`
	TargetDSN              string                `json:"target_dsn"`
	SourcePasswordEnv      string                `json:"source_password_env,omitempty"`
	TargetPasswordEnv      string                `json:"target_password_env,omitempty"`
	SourceSSLPasswordEnv   string                `json:"source_sslpassword_env,omitempty"`
	TargetSSLPasswordEnv   string                `json:"target_sslpassword_env,omitempty"`
	SlotName               string                `json:"slot_name,omitempty"`
	PublicationName        string                `json:"publication_name,omitempty"`
	CreatePublication      bool                  `json:"create_publication,omitempty"`
	CreateSlot             bool                  `json:"create_slot,omitempty"`
	TemporarySlot          bool                  `json:"temporary_slot,omitempty"`
	ForceResync            bool                  `json:"force_resync,omitempty"`
	InstallDDLEventTrigger bool                  `json:"install_ddl_trigger,omitempty"`
	RunInitialCopy         bool                  `json:"run_initial_copy,omitempty"`
	StartLSN               string                `json:"start_lsn,omitempty"`
	DDLCaptureMode         string                `json:"ddl_capture_mode,omitempty"`
	SlotPollSeconds        int                   `json:"slot_poll_seconds,omitempty"`
	CatalogPollSeconds     int                   `json:"catalog_poll_seconds,omitempty"`
	WarnLagPercent         float64               `json:"warn_lag_percent,omitempty"`
	PauseLagPercent        float64               `json:"pause_lag_percent,omitempty"`
	MaxLagBytes            int64                 `json:"max_lag_bytes,omitempty"`
	MaskingConfigYAML      string                `json:"masking_config_yaml,omitempty"`
	MaskingConfig          *models.MaskingConfig `json:"masking_config,omitempty"`
	MaskingSalt            string                `json:"masking_salt,omitempty"`
	Pool                   string                `json:"pool,omitempty"`
}

type cdcStopRequest struct {
	DropSlot            bool `json:"drop_slot,omitempty"`
	DropPublication     bool `json:"drop_publication,omitempty"`
	UninstallDDLTrigger bool `json:"uninstall_ddl_trigger,omitempty"`
}

type cdcApproveColumnRequest struct {
	Table         string `json:"table"`
	Column        string `json:"column"`
	Rule          string `json:"rule,omitempty"`
	AllowUnmasked bool   `json:"allow_unmasked,omitempty"`
	Resume        *bool  `json:"resume,omitempty"`
}

type cdcStatusResponse struct {
	models.CDCStatus
	HoldYAMLDiffs []string `json:"hold_yaml_diffs,omitempty"`
}

func (s *Server) getCDCStatus(w http.ResponseWriter, r *http.Request) {
	resp := cdcStatusResponse{
		CDCStatus:     s.CDCRunner().Status(),
		HoldYAMLDiffs: s.CDCRunner().HoldYAMLDiffs(),
	}

	// hide raw SQL error strings from non-admin personal-token callers so PostgreSQL
	// conversion errors cannot leak unmasked column literals.
	if _, hasPersonalIdentity := mw.UserIdentityFromContext(r.Context()); hasPersonalIdentity &&
		!s.isAdminRequest(r) {
		if resp.LastError != "" {
			resp.LastError = "error details restricted to admin token"
		}

		resp.Alerts = nil
		resp.HoldYAMLDiffs = nil
	}

	if err := api.WriteJSON(w, http.StatusOK, resp); err != nil {
		api.SendError(w, r, err)
	}
}

func (s *Server) isAdminRequest(r *http.Request) bool {
	if s.Config == nil || s.Config.VerificationToken == "" {
		return true
	}

	return r.Header.Get(mw.VerificationTokenHeader) == s.Config.VerificationToken
}

func (s *Server) checkCDC(w http.ResponseWriter, r *http.Request) {
	var req cdcStartRequest
	if err := api.ReadJSON(r, &req); err != nil {
		api.SendDecodeError(w, r, err)

		return
	}

	cfg, err := cdcConsumerConfig(req)
	if err == nil {
		err = s.validateCDCPool(req.Pool)
	}

	if err != nil {
		api.SendBadRequestError(w, r, err.Error())

		return
	}

	report, err := logicalcdc.CheckPreflight(r.Context(), cfg)
	if err != nil {
		api.SendError(w, r, err)

		return
	}

	if err := api.WriteJSON(w, http.StatusOK, report); err != nil {
		api.SendError(w, r, err)
	}
}

func (s *Server) startCDC(w http.ResponseWriter, r *http.Request) {
	var req cdcStartRequest
	if err := api.ReadJSON(r, &req); err != nil {
		api.SendDecodeError(w, r, err)

		return
	}

	cfg, err := cdcConsumerConfig(req)
	if err == nil {
		err = s.validateCDCPool(req.Pool)
	}

	if err != nil {
		api.SendBadRequestError(w, r, err.Error())

		return
	}

	cfg.OnResyncRecorded = s.recordCDCResyncDone

	s.cdcStateMu.Lock()
	status, err := s.startCDCRunner(cfg, req.Pool)

	if err == nil {
		s.recordCDCStarted(req)
	}
	s.cdcStateMu.Unlock()

	if err != nil {
		if errors.Is(err, logicalcdc.ErrConsumerAlreadyRunning) {
			_ = api.WriteJSON(w, http.StatusConflict, models.New(models.ErrCodeBadRequest, err.Error()))

			return
		}

		api.SendBadRequestError(w, r, err.Error())

		return
	}

	if err := api.WriteJSON(w, http.StatusAccepted, status); err != nil {
		api.SendError(w, r, err)
	}
}

// cdcConsumerConfig builds and validates the consumer configuration of a start request; POST
// /cdc/start and the resume after an engine restart share it.
func cdcConsumerConfig(req cdcStartRequest) (logicalcdc.ConsumerConfig, error) {
	maskCfg, err := resolveMaskingConfig(req.MaskingConfigYAML, req.MaskingConfig)
	if err != nil {
		return logicalcdc.ConsumerConfig{}, err
	}

	if err := validateMaskingRequestLimits(nil, maskCfg); err != nil {
		return logicalcdc.ConsumerConfig{}, err
	}

	cfg := logicalcdc.ConsumerConfig{
		SourceDSN:              req.SourceDSN,
		TargetDSN:              req.TargetDSN,
		SourcePasswordEnv:      req.SourcePasswordEnv,
		TargetPasswordEnv:      req.TargetPasswordEnv,
		SourceSSLPasswordEnv:   req.SourceSSLPasswordEnv,
		TargetSSLPasswordEnv:   req.TargetSSLPasswordEnv,
		SlotName:               req.SlotName,
		PublicationName:        req.PublicationName,
		CreatePublication:      req.CreatePublication,
		CreateSlot:             req.CreateSlot,
		TemporarySlot:          req.TemporarySlot,
		ForceResync:            req.ForceResync,
		InstallDDLEventTrigger: req.InstallDDLEventTrigger,
		RunInitialCopy:         req.RunInitialCopy,
		StartLSN:               req.StartLSN,
		DDLCaptureMode:         req.DDLCaptureMode,
		MaskingConfig:          maskCfg,
		MaskingSalt:            req.MaskingSalt,
		GuardConfig: logicalcdc.SlotGuardConfig{
			SlotName:    req.SlotName,
			WarnPct:     req.WarnLagPercent,
			PausePct:    req.PauseLagPercent,
			MaxLagBytes: req.MaxLagBytes,
		},
	}

	if req.SlotPollSeconds > 0 {
		cfg.SlotPollInterval = time.Duration(req.SlotPollSeconds) * time.Second
	}

	if req.CatalogPollSeconds > 0 {
		cfg.CatalogPollInterval = time.Duration(req.CatalogPollSeconds) * time.Second
	}

	if err := cfg.Validate(); err != nil {
		return logicalcdc.ConsumerConfig{}, err
	}

	return cfg, nil
}

func (s *Server) stopCDC(w http.ResponseWriter, r *http.Request) {
	var req cdcStopRequest

	if r.Body != nil {
		raw, err := io.ReadAll(io.LimitReader(r.Body, maxCDCStopBodyBytes))
		if err != nil {
			api.SendDecodeError(w, r, err)

			return
		}

		if len(bytes.TrimSpace(raw)) > 0 {
			if err := json.Unmarshal(raw, &req); err != nil {
				api.SendDecodeError(w, r, err)

				return
			}
		}
	}

	opts := logicalcdc.TeardownOptions{
		DropSlot:            req.DropSlot,
		DropPublication:     req.DropPublication,
		UninstallDDLTrigger: req.UninstallDDLTrigger,
	}

	// the pipeline is not resumed after an engine restart even when the teardown below fails, while
	// the stored start is kept until that teardown is done.
	s.recordCDCStopRequested()

	status, err := s.stopAndTearDownCDC(r.Context(), opts)

	// the pipeline is stopped even when its teardown failed, so its hold no longer gates snapshots.
	s.releaseCDCHold()

	// the stored start names a slot the target has no record of, so no later stop may tear down from it.
	if errors.Is(err, logicalcdc.ErrSlotNotRecorded) {
		s.recordCDCStopped()
	}

	if errors.Is(err, logicalcdc.ErrSlotNotRecorded) || errors.Is(err, logicalcdc.ErrInvalidConfig) {
		api.SendBadRequestError(w, r, err.Error())

		return
	}

	if err != nil {
		api.SendError(w, r, err)

		return
	}

	s.recordCDCStopped()

	if err := api.WriteJSON(w, http.StatusOK, status); err != nil {
		api.SendError(w, r, err)
	}
}

// stopAndTearDownCDC stops the consumer and performs opts with it, or from the stored start when
// this engine process has none.
func (s *Server) stopAndTearDownCDC(ctx context.Context, opts logicalcdc.TeardownOptions) (models.CDCStatus, error) {
	status, err := s.CDCRunner().Stop(ctx, opts)
	if !errors.Is(err, logicalcdc.ErrNoConsumer) {
		return status, err
	}

	if err := s.tearDownStoredCDC(ctx, opts); err != nil {
		return status, err
	}

	return s.CDCRunner().Stop(ctx, logicalcdc.TeardownOptions{})
}

func (s *Server) approveCDCColumn(w http.ResponseWriter, r *http.Request) {
	var req cdcApproveColumnRequest
	if err := api.ReadJSON(r, &req); err != nil {
		api.SendDecodeError(w, r, err)

		return
	}

	if strings.TrimSpace(req.Table) == "" || strings.TrimSpace(req.Column) == "" {
		api.SendBadRequestError(w, r, "table and column are required")

		return
	}

	if strings.TrimSpace(req.Rule) != "" {
		if _, err := logicalcdc.NormalizeApproveTransform(req.Rule); err != nil {
			api.SendBadRequestError(w, r, err.Error())

			return
		}
	}

	resume := true
	if req.Resume != nil {
		resume = *req.Resume
	}

	opts := logicalcdc.ApproveColumnOptions{
		Rule:          req.Rule,
		AllowUnmasked: req.AllowUnmasked,
	}

	runner := s.CDCRunner()
	endedOnHold := runner.EndedOnHold()
	resumeCfg, hasResumeCfg := runner.ResumeConfig()

	status, err := runner.ApproveColumnWithOptions(r.Context(), req.Table, req.Column, opts, false)

	// a start that has not loaded the masking state of its target yet accepts the same request shortly.
	if errors.Is(err, logicalcdc.ErrConsumerNotPrepared) {
		_ = api.WriteJSON(w, http.StatusServiceUnavailable, models.New(models.ErrCodeBadRequest, err.Error()))

		return
	}

	if err != nil {
		api.SendBadRequestError(w, r, err.Error())

		return
	}

	// Only auto-resume when the runner exited specifically due to ErrSnapshotPromotionHeld
	// (never after an explicit POST /cdc/stop) and go through startCDCRunner so server-side
	// hold/pool/stopped state stays synchronized.
	if resume && endedOnHold && hasResumeCfg && !status.HeldPromotion && !runner.Active() {
		s.cdcHoldMu.Lock()
		pool := s.cdcPool
		s.cdcHoldMu.Unlock()

		resumed, startErr := s.startCDCRunner(resumeCfg, pool)
		if startErr == nil {
			status = resumed
		} else if !errors.Is(startErr, logicalcdc.ErrConsumerAlreadyRunning) {
			api.SendBadRequestError(w, r, fmt.Sprintf("column approved, but automatic CDC resume failed: %v", startErr))

			return
		}
	}

	resp := cdcStatusResponse{
		CDCStatus:     status,
		HoldYAMLDiffs: runner.HoldYAMLDiffs(),
	}

	if err := api.WriteJSON(w, http.StatusOK, resp); err != nil {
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

		if err := validateColumnTypes(tbl); err != nil {
			return err
		}
	}

	return nil
}

func validateColumnTypes(tbl models.TableSchema) error {
	for _, col := range tbl.Columns {
		for _, dataType := range []string{col.DataType, col.BaseType} {
			if err := masking.ValidateDataType(dataType); err != nil {
				return fmt.Errorf("schema column %s.%s: %w", tbl.QualifiedName(), col.Name, err)
			}
		}
	}

	return nil
}
