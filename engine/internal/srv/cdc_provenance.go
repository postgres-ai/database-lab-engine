/*
2026 © Postgres.ai
*/

package srv

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"gitlab.com/postgres-ai/database-lab/v3/internal/logicalcdc"
	srvCfg "gitlab.com/postgres-ai/database-lab/v3/internal/srv/config"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/log"
)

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
