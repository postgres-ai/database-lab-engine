/*
2026 © Postgres.ai
*/

package srv

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"gitlab.com/postgres-ai/database-lab/v3/internal/logicalcdc"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/log"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/util"
)

const (
	cdcStateFileName = "cdc.json"
	cdcStateFileMode = 0o600
	cdcStateDirMode  = 0o750
)

// cdcDesiredState is kept in the meta directory so a CDC pipeline that was running when the
// engine stopped starts again when it comes back. It never holds a secret: a connection string
// that embeds a password, and an explicit masking_salt, are left out and named in OmittedSecrets.
// What it keeps are references: source_password_env, target_password_env and their sslpassword
// counterparts name environment variables, as the masking config's salt_env does, and credentials
// can also come from the engine's environment (PGPASSWORD, PGPASSFILE) as at the original start.
type cdcDesiredState struct {
	Running        bool            `json:"running"`
	Start          cdcStartRequest `json:"start"`
	OmittedSecrets []string        `json:"omitted_secrets,omitempty"`
	UpdatedAt      time.Time       `json:"updated_at"`
}

// hasStart reports whether the state holds a start request; the record a stop leaves behind does not.
func (st cdcDesiredState) hasStart() bool {
	return st.Start != (cdcStartRequest{}) || len(st.OmittedSecrets) > 0
}

func defaultCDCStatePath() string {
	if metaPath, err := util.GetMetaPath(cdcStateFileName); err == nil && metaPath != "" {
		return metaPath
	}

	return filepath.Join(defaultFallbackMetaDir, cdcStateFileName)
}

// persistableCDCStart returns req without its secrets and the names of the fields it left out.
// start_lsn acts on one start only, so a restart does not repeat it. force_resync is kept until the
// start acting on it has recorded it on the target (recordCDCResyncDone), so a restart in between
// still performs it.
func persistableCDCStart(req cdcStartRequest) (cdcStartRequest, []string) {
	out := req
	out.StartLSN = ""

	var omitted []string

	if connStringCarriesSecret(out.SourceDSN) {
		omitted = append(omitted, "source_dsn")
		out.SourceDSN = ""
	}

	if connStringCarriesSecret(out.TargetDSN) {
		omitted = append(omitted, "target_dsn")
		out.TargetDSN = ""
	}

	if strings.TrimSpace(out.MaskingSalt) != "" {
		omitted = append(omitted, "masking_salt")
		out.MaskingSalt = ""
	}

	return out, omitted
}

// connStringCarriesSecret reports whether a connection string must stay off disk: it embeds a
// password or an sslpassword in any spelling, or it cannot be read well enough to tell.
func connStringCarriesSecret(connStr string) bool {
	return logicalcdc.ConnStringCarriesSecret(connStr)
}

// omittedSecretHints says, for each field left out of the stored state, how to pass the secret so
// the pipeline can start again by itself.
var omittedSecretHints = map[string]string{
	"source_dsn":   "source_dsn embeds a password: give it through source_password_env (or source_sslpassword_env)",
	"target_dsn":   "target_dsn embeds a password: give it through target_password_env (or target_sslpassword_env)",
	"masking_salt": "masking_salt is explicit: give it through salt_env in the masking config",
}

func omittedSecretsNotice(omitted []string) string {
	hints := make([]string, 0, len(omitted))

	for _, field := range omitted {
		hint, ok := omittedSecretHints[field]
		if !ok {
			hint = field + " is not stored"
		}

		hints = append(hints, hint)
	}

	return "CDC was running before the engine restarted and was not started again because its start request " +
		"carries secrets that are never stored on disk (" + strings.Join(hints, "; ") + "); start it with POST /cdc/start"
}

func loadCDCDesiredState(path string) (cdcDesiredState, bool, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return cdcDesiredState{}, false, nil
	}

	if err != nil {
		return cdcDesiredState{}, false, fmt.Errorf("read CDC state file %s: %w", path, err)
	}

	var st cdcDesiredState
	if err := json.Unmarshal(data, &st); err != nil {
		return cdcDesiredState{}, false, fmt.Errorf("decode CDC state file %s: %w", path, err)
	}

	return st, true, nil
}

// writeCDCDesiredState replaces the state file atomically with an owner-only file.
func writeCDCDesiredState(path string, st cdcDesiredState) error {
	return writeCDCFile(path, st)
}

// writeCDCFile replaces the file at path with v as JSON, atomically: a reader sees the old file or the
// new one, never a part of it.
func writeCDCFile(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return fmt.Errorf("encode CDC state: %w", err)
	}

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, cdcStateDirMode); err != nil {
		return fmt.Errorf("create CDC state directory %s: %w", dir, err)
	}

	tmp, err := os.CreateTemp(dir, ".cdc-*.tmp")
	if err != nil {
		return fmt.Errorf("create temporary CDC state file: %w", err)
	}

	tmpName := tmp.Name()

	writeErr := errors.Join(tmp.Chmod(cdcStateFileMode), writeAll(tmp, data), tmp.Sync())
	if closeErr := tmp.Close(); writeErr == nil {
		writeErr = closeErr
	}

	if writeErr == nil {
		writeErr = os.Rename(tmpName, path)
	}

	if writeErr != nil {
		_ = os.Remove(tmpName)

		return fmt.Errorf("write CDC state file %s: %w", path, writeErr)
	}

	return nil
}

func writeAll(f *os.File, data []byte) error {
	_, err := f.Write(append(data, '\n'))

	return err
}

func clearCDCDesiredState(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove CDC state file %s: %w", path, err)
	}

	return nil
}

// recordCDCStarted keeps the start request of an accepted POST /cdc/start, without its secrets.
// The caller holds cdcStateMu across the start and this call, so the resync hook of that start
// cannot run before the state it clears is written.
func (s *Server) recordCDCStarted(req cdcStartRequest) {
	if s.cdcStatePath == "" {
		return
	}

	start, omitted := persistableCDCStart(req)

	st := cdcDesiredState{Running: true, Start: start, OmittedSecrets: omitted, UpdatedAt: time.Now().UTC()}
	if err := writeCDCDesiredState(s.cdcStatePath, st); err != nil {
		log.Err("failed to persist logical CDC state, it will not start again after an engine restart:", err)
	}
}

// recordCDCStopRequested marks the stored start as not running on an explicit POST /cdc/stop, so no
// engine restart resumes it, and keeps it: a teardown that fails has to be able to run again. With an
// enabled logicalCDC section and nothing stored it leaves a stopped record, so the section does not
// start CDC again until the next POST /cdc/start. An engine shutdown is not a stop and never calls it.
func (s *Server) recordCDCStopRequested() {
	if s.cdcStatePath == "" {
		return
	}

	s.cdcStateMu.Lock()
	defer s.cdcStateMu.Unlock()

	st, ok, err := loadCDCDesiredState(s.cdcStatePath)
	if err != nil {
		log.Err("failed to load logical CDC state:", err)

		return
	}

	alreadyStopped := ok && !st.Running
	nothingToStop := !ok && !s.LogicalCDC().Enabled

	if alreadyStopped || nothingToStop {
		return
	}

	st.Running = false
	st.UpdatedAt = time.Now().UTC()

	if err := writeCDCDesiredState(s.cdcStatePath, st); err != nil {
		log.Err("failed to record the logical CDC stop:", err)
	}
}

// recordCDCStopped forgets the stored start once its explicit stop, with any teardown it asked for,
// is complete. With an enabled logicalCDC section a stopped record takes its place. A start accepted
// meanwhile has stored itself as running and is kept.
func (s *Server) recordCDCStopped() {
	if s.cdcStatePath == "" {
		return
	}

	s.cdcStateMu.Lock()
	defer s.cdcStateMu.Unlock()

	if st, ok, err := loadCDCDesiredState(s.cdcStatePath); err == nil && ok && st.Running {
		return
	}

	if err := s.storeCDCStopped(); err != nil {
		log.Err("failed to record the logical CDC stop:", err)
	}
}

func (s *Server) storeCDCStopped() error {
	if !s.LogicalCDC().Enabled {
		return clearCDCDesiredState(s.cdcStatePath)
	}

	return writeCDCDesiredState(s.cdcStatePath, cdcDesiredState{UpdatedAt: time.Now().UTC()})
}

// recordCDCResyncDone forgets a stored force_resync once the start acting on it has recorded it on
// the target, so a later engine restart resumes instead of resyncing again.
func (s *Server) recordCDCResyncDone() {
	s.updateCDCDesiredState(func(st *cdcDesiredState) bool {
		if !st.Start.ForceResync {
			return false
		}

		st.Start.ForceResync = false

		return true
	})
}

// updateCDCDesiredState writes the stored state back when change reports that it changed it.
func (s *Server) updateCDCDesiredState(change func(*cdcDesiredState) bool) {
	if s.cdcStatePath == "" {
		return
	}

	s.cdcStateMu.Lock()
	defer s.cdcStateMu.Unlock()

	st, ok, err := loadCDCDesiredState(s.cdcStatePath)
	if err != nil {
		log.Err("failed to load logical CDC state:", err)

		return
	}

	if !ok || !change(&st) {
		return
	}

	st.UpdatedAt = time.Now().UTC()

	if err := writeCDCDesiredState(s.cdcStatePath, st); err != nil {
		log.Err("failed to persist logical CDC state:", err)
	}
}

// tearDownStoredCDC performs the teardown of a stop from the stored start, for a pipeline this
// engine process has not run, such as one not resumed after a restart.
func (s *Server) tearDownStoredCDC(ctx context.Context, opts logicalcdc.TeardownOptions) error {
	st, ok, err := loadCDCDesiredState(s.cdcStatePath)
	if err != nil {
		return err
	}

	if !ok || !st.hasStart() {
		return models.New(models.ErrCodeBadRequest, "nothing was torn down: there is no consumer and no stored CDC start "+
			"to tear down from; drop the replication slot and publication on the source")
	}

	if slices.Contains(st.OmittedSecrets, "source_dsn") {
		return models.New(models.ErrCodeBadRequest, "nothing was torn down: the stored CDC start leaves out source_dsn, "+
			"which carried a password; drop the objects on the source, or start with POST /cdc/start and stop again")
	}

	cfg := logicalcdc.ConsumerConfig{
		SourceDSN:            st.Start.SourceDSN,
		SourcePasswordEnv:    st.Start.SourcePasswordEnv,
		SourceSSLPasswordEnv: st.Start.SourceSSLPasswordEnv,
		SlotName:             st.Start.SlotName,
		PublicationName:      st.Start.PublicationName,
	}

	return logicalcdc.TeardownSource(ctx, cfg, opts)
}

// resumeCDC starts the CDC pipeline that was running when the engine stopped, with the stored
// start request and the same supervision as POST /cdc/start, so a pipeline that had failed is
// tried once more and a held one comes back held. A request whose secrets were not stored
// cannot start: the status then reports stopped with a notice that a start is required.
func (s *Server) resumeCDC() {
	if s.cdcStatePath == "" {
		s.startDeclarativeCDC()

		return
	}

	st, ok, err := loadCDCDesiredState(s.cdcStatePath)
	if err != nil {
		log.Err("failed to load logical CDC state:", err)

		return
	}

	if !ok {
		s.startDeclarativeCDC()

		return
	}

	if !st.Running {
		return
	}

	runner := s.CDCRunner()

	if len(st.OmittedSecrets) > 0 {
		runner.ReportNotStarted(omittedSecretsNotice(st.OmittedSecrets))
		log.Msg("logical CDC is not resumed after the engine restart: its start request carried secrets that are not stored")

		return
	}

	cfg, err := cdcConsumerConfig(st.Start)
	if err == nil {
		err = s.validateCDCPool(st.Start.Pool)
	}

	if err != nil {
		runner.ReportNotStarted(fmt.Sprintf(
			"CDC was running before the engine restarted and was not started again: stored start request is invalid: %v", err,
		))

		return
	}

	cfg.OnResyncRecorded = s.recordCDCResyncDone

	_, err = s.startCDCRunner(cfg, st.Start.Pool)

	// a manual start that won the race is running: that is what the stored state asked for.
	if errors.Is(err, logicalcdc.ErrConsumerAlreadyRunning) {
		return
	}

	if err != nil {
		runner.ReportNotStarted(fmt.Sprintf(
			"CDC was running before the engine restarted and could not be started again: %v; fix it and start "+
				"with POST /cdc/start", err,
		))
		log.Err("failed to resume logical CDC after the engine restart:", err)

		return
	}

	log.Msg("logical CDC resumed after the engine restart")
}
