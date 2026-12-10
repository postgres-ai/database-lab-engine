/*
2026 © Postgres.ai
*/

package srv

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"gitlab.com/postgres-ai/database-lab/v3/internal/logicalcdc"
	"gitlab.com/postgres-ai/database-lab/v3/internal/masking"
	srvCfg "gitlab.com/postgres-ai/database-lab/v3/internal/srv/config"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/log"
)

const cdcReloadStopTimeout = 15 * time.Second

// SetLogicalCDC stores the declarative logicalCDC server.yml configuration.
func (s *Server) SetLogicalCDC(cfg srvCfg.LogicalCDC) {
	s.logicalCDCMu.Lock()
	s.logicalCDC = cfg
	s.logicalCDCMu.Unlock()
}

// LogicalCDC returns a copy of the declarative logicalCDC configuration.
func (s *Server) LogicalCDC() srvCfg.LogicalCDC {
	s.logicalCDCMu.RLock()
	defer s.logicalCDCMu.RUnlock()

	return s.logicalCDC
}

// ReloadLogicalCDC updates the declarative logicalCDC configuration on SIGHUP and reconciles or
// restarts the CDC runner when declarative settings change without a masking policy change.
func (s *Server) ReloadLogicalCDC(ctx context.Context, cfg srvCfg.LogicalCDC) {
	prev := s.LogicalCDC()
	s.SetLogicalCDC(cfg)

	if s.hasExplicitRuntimeCDCState() {
		return
	}

	runner := s.CDCRunner()

	if !cfg.Enabled {
		if prev.Enabled && runner.Active() {
			stopCtx, cancel := context.WithTimeout(ctx, cdcReloadStopTimeout)
			defer cancel()

			if _, err := runner.Stop(stopCtx, logicalcdc.TeardownOptions{}); err != nil {
				log.Err("failed to stop declarative logical CDC during SIGHUP reload:", err)

				return
			}

			s.releaseCDCHold()
			log.Msg("declarative logical CDC stopped after SIGHUP reload")
		}

		return
	}

	if s.isDeclarativeCDCExplicitlyStopped() && prev == cfg {
		return
	}

	req, err := buildDeclarativeCDCStartRequest(cfg)
	if err != nil {
		log.Err("failed to reload declarative logical CDC (keeping current runner):", err)

		if !runner.Active() {
			runner.ReportNotStarted(fmt.Sprintf("declarative logicalCDC config is invalid: %v", err))
		}

		return
	}

	consumerCfg, err := cdcConsumerConfig(req)
	if err == nil {
		err = s.validateCDCPool(req.Pool)
	}

	if err != nil {
		log.Err("failed to validate reloaded declarative logical CDC (keeping current runner):", err)

		if !runner.Active() {
			runner.ReportNotStarted(fmt.Sprintf("declarative logicalCDC config is invalid: %v", err))
		}

		return
	}

	newPolicySHA, shaErr := masking.ComputePolicySHA(consumerCfg.MaskingConfig)
	if shaErr != nil || newPolicySHA == "" {
		msg := fmt.Sprintf("logical CDC masking policy SHA could not be computed on SIGHUP reload: %v", shaErr)
		log.Err(msg)
		runner.RecordAlert(msg)

		if !runner.Active() {
			runner.ReportNotStarted(msg)
		}

		return
	}

	status := runner.Status()
	currentPolicySHA := ""

	if status.Provenance != nil {
		currentPolicySHA = status.Provenance.MaskingPolicySHA
	}

	policyChanged := (currentPolicySHA != "" && currentPolicySHA != newPolicySHA) || runner.PolicySHAMismatched()
	if policyChanged {
		msg := fmt.Sprintf(
			"logical CDC masking policy SHA changed (%s -> %s); refusing silent SIGHUP reload without re-copy — "+
				"start with force_resync=true and run_initial_copy=true to re-copy with the new policy",
			currentPolicySHA, newPolicySHA,
		)
		log.Err(msg)
		runner.RecordAlert(msg)

		if !runner.Active() {
			runner.ReportNotStarted(msg)
		}

		return
	}

	configChanged := prev != cfg

	if runner.Active() && !configChanged {
		return
	}

	if runner.Active() {
		stopCtx, cancel := context.WithTimeout(ctx, cdcReloadStopTimeout)
		defer cancel()

		if _, err := runner.Stop(stopCtx, logicalcdc.TeardownOptions{}); err != nil {
			log.Err("failed to stop logical CDC before SIGHUP restart:", err)

			return
		}
	}

	consumerCfg.OnResyncRecorded = s.recordCDCResyncDone

	if _, err := s.startCDCRunner(consumerCfg, req.Pool); err != nil {
		if errors.Is(err, logicalcdc.ErrConsumerAlreadyRunning) {
			return
		}

		runner.ReportNotStarted(fmt.Sprintf("declarative logicalCDC failed to restart on reload: %v", err))
		log.Err("failed to restart declarative logical CDC on SIGHUP reload:", err)

		return
	}

	log.Msg("declarative logical CDC reloaded from server.yml")
}

// hasExplicitRuntimeCDCState reports whether an API-started cdc.json owns the runner.
func (s *Server) hasExplicitRuntimeCDCState() bool {
	if s.cdcStatePath == "" {
		return false
	}

	st, ok, err := loadCDCDesiredState(s.cdcStatePath)
	if err != nil || !ok {
		return false
	}

	return st.Running && st.hasStart()
}

// isDeclarativeCDCExplicitlyStopped reports whether POST /cdc/stop left a stopped marker for
// declarative CDC.
func (s *Server) isDeclarativeCDCExplicitlyStopped() bool {
	if s.cdcStatePath == "" {
		return false
	}

	st, ok, err := loadCDCDesiredState(s.cdcStatePath)
	if err != nil || !ok {
		return false
	}

	return !st.Running && !st.hasStart()
}

// buildDeclarativeCDCStartRequest converts the server.yml logicalCDC section into a validated
// cdcStartRequest. Embedded secrets in sourceDSN/targetDSN are refused; passwords must be supplied
// via sourcePasswordEnv (DBLAB_CDC_SOURCE_*) / targetPasswordEnv (DBLAB_CDC_TARGET_*) or PGPASSFILE.
func buildDeclarativeCDCStartRequest(cfg srvCfg.LogicalCDC) (cdcStartRequest, error) {
	if connStringCarriesSecret(cfg.SourceDSN) {
		return cdcStartRequest{}, errors.New(
			"logicalCDC.sourceDSN must not embed a password; use logicalCDC.sourcePasswordEnv (DBLAB_CDC_SOURCE_*)",
		)
	}

	if connStringCarriesSecret(cfg.TargetDSN) {
		return cdcStartRequest{}, errors.New(
			"logicalCDC.targetDSN must not embed a password; use logicalCDC.targetPasswordEnv (DBLAB_CDC_TARGET_*)",
		)
	}

	maskPath := strings.TrimSpace(cfg.MaskingConfigPath)
	if maskPath == "" {
		return cdcStartRequest{}, errors.New("logicalCDC.maskingConfigPath is required when logicalCDC.enabled is true")
	}

	rawMask, err := os.ReadFile(maskPath)
	if err != nil {
		return cdcStartRequest{}, fmt.Errorf("read logicalCDC.maskingConfigPath %q: %w", maskPath, err)
	}

	return cdcStartRequest{
		SourceDSN:              cfg.SourceDSN,
		TargetDSN:              cfg.TargetDSN,
		SourcePasswordEnv:      cfg.SourcePasswordEnv,
		TargetPasswordEnv:      cfg.TargetPasswordEnv,
		SourceSSLPasswordEnv:   cfg.SourceSSLPasswordEnv,
		TargetSSLPasswordEnv:   cfg.TargetSSLPasswordEnv,
		SlotName:               cfg.SlotName,
		PublicationName:        cfg.PublicationName,
		CreatePublication:      cfg.CreatePublication,
		CreateSlot:             cfg.CreateSlot,
		InstallDDLEventTrigger: cfg.InstallDDLEventTrigger,
		RunInitialCopy:         cfg.RunInitialCopy,
		DDLCaptureMode:         cfg.DDLCaptureMode,
		SlotPollSeconds:        cfg.SlotPollSeconds,
		CatalogPollSeconds:     cfg.CatalogPollSeconds,
		WarnLagPercent:         cfg.WarnLagPercent,
		PauseLagPercent:        cfg.PauseLagPercent,
		MaxLagBytes:            cfg.MaxLagBytes,
		MaskingConfigYAML:      string(rawMask),
		Pool:                   cfg.Pool,
	}, nil
}

// startDeclarativeCDC starts the logical CDC pipeline configured in server.yml when no persisted
// runtime cdc.json state is active.
func (s *Server) startDeclarativeCDC() {
	decl := s.LogicalCDC()
	if !decl.Enabled {
		return
	}

	runner := s.CDCRunner()

	req, err := buildDeclarativeCDCStartRequest(decl)
	if err != nil {
		runner.ReportNotStarted(fmt.Sprintf("declarative logicalCDC config is invalid: %v", err))
		log.Err("failed to start declarative logical CDC:", err)

		return
	}

	cfg, err := cdcConsumerConfig(req)
	if err == nil {
		err = s.validateCDCPool(req.Pool)
	}

	if err != nil {
		runner.ReportNotStarted(fmt.Sprintf("declarative logicalCDC config is invalid: %v", err))
		log.Err("failed to validate declarative logical CDC:", err)

		return
	}

	cfg.OnResyncRecorded = s.recordCDCResyncDone

	if _, err := s.startCDCRunner(cfg, req.Pool); err != nil {
		if errors.Is(err, logicalcdc.ErrConsumerAlreadyRunning) {
			return
		}

		runner.ReportNotStarted(fmt.Sprintf("declarative logicalCDC failed to start: %v", err))
		log.Err("failed to start declarative logical CDC:", err)

		return
	}

	log.Msg("declarative logical CDC started from server.yml")
}
