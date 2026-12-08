/*
2026 © Postgres.ai
*/

package joe

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/log"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/util"
)

const (
	sessionsFileVersion = 1
	sessionsFileMode    = 0o600
	unreadableSuffix    = ".unreadable"
	asideTimeLayout     = "20060102T150405Z"
)

// sessionsFile is the on-disk form of the sessions. It has its own field names so that renaming a
// field of the API's Session does not change what an engine reads back after an upgrade.
type sessionsFile struct {
	Version  int             `json:"version"`
	Sessions []storedSession `json:"sessions"`
	// SessionClones lists the clones the engine created for sessions, including one being created.
	SessionClones []string `json:"session_clones,omitempty"`
}

type storedSession struct {
	ID           string    `json:"id"`
	User         string    `json:"user"`
	Name         string    `json:"name"`
	CloneID      string    `json:"clone_id"`
	Branch       string    `json:"branch,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
	LastActiveAt time.Time `json:"last_active_at"`
	HistoryCount int       `json:"history_count"`
}

func toStoredSession(sess *Session) storedSession {
	return storedSession{
		ID:           sess.ID,
		User:         sess.User,
		Name:         sess.Name,
		CloneID:      sess.CloneID,
		Branch:       sess.Branch,
		CreatedAt:    sess.CreatedAt,
		LastActiveAt: sess.LastActiveAt,
		HistoryCount: sess.HistoryCount,
	}
}

func (st storedSession) session() *Session {
	return &Session{
		ID:           st.ID,
		User:         st.User,
		Name:         st.Name,
		CloneID:      st.CloneID,
		Branch:       st.Branch,
		CreatedAt:    st.CreatedAt,
		LastActiveAt: st.LastActiveAt,
		HistoryCount: st.HistoryCount,
	}
}

// RestoreReport describes what RestoreSessions found in the sessions file.
type RestoreReport struct {
	// Restored is the number of sessions loaded.
	Restored int
	// Dropped is the number of sessions left out because their clone no longer exists.
	Dropped int
	// SetAside is where a file that could not be decoded was moved; empty when the file was decoded or
	// absent.
	SetAside string
	// ReadErr says why the file could not be decoded; set together with SetAside.
	ReadErr error
	// Untracked lists the clones a set-aside file names as session clones that still exist. The engine no
	// longer knows whether a session needs them, so it leaves them for an operator to remove.
	Untracked []string
	// Unused lists the clones the engine created for sessions that no restored session uses, such as
	// one whose creation a crash interrupted. The engine destroys them.
	Unused []string
}

// RestoreSessions loads the sessions saved at path, leaves out those whose clone the cloning service
// no longer has, and saves every later change of a session to the same file. A file that cannot be
// decoded is moved aside rather than overwritten, and the service starts without sessions. A file that
// cannot be read is left in place and not written: the service keeps its sessions in memory until the
// next start. last_active_at and history_count are not written on every command, so after a crash they
// can be older than they were.
func (s *Service) RestoreSessions(path string) (RestoreReport, error) {
	var report RestoreReport

	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return report, s.storeUnavailable(
			fmt.Errorf("failed to read joe sessions file; sessions are kept in memory until the next start: %w", err))
	}

	file, err := decodeSessionsFile(data)
	if err != nil {
		aside, asideErr := s.moveAside(path)
		if asideErr != nil {
			return report, s.storeUnavailable(
				fmt.Errorf("failed to move unreadable joe sessions file aside: %w (decode error: %v)", asideErr, err))
		}

		report.SetAside = aside
		report.ReadErr = err
		report.Untracked = s.listedSessionClones(data)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	for _, st := range file.Sessions {
		if !s.cloneExists(st.CloneID) {
			report.Dropped++
			continue
		}

		s.sessions[st.ID] = st.session()
		report.Restored++
	}

	goneClones := 0

	for _, cloneID := range file.SessionClones {
		if !s.cloneExists(cloneID) {
			goneClones++
			continue
		}

		s.sessionClones[cloneID] = struct{}{}
	}

	for cloneID := range s.sessionClones {
		if s.isUnusedSessionCloneLocked(cloneID) {
			report.Unused = append(report.Unused, cloneID)
		}
	}

	sort.Strings(report.Unused)

	s.storePath = path

	if report.Dropped == 0 && goneClones == 0 && report.SetAside == "" {
		return report, nil
	}

	return report, s.saveLocked()
}

func (s *Service) cloneExists(cloneID string) bool {
	if s.cloning == nil {
		return true
	}

	_, err := s.cloning.GetClone(cloneID)

	return err == nil
}

// Flush writes every session to the sessions file, including the activity of the commands run
// since the last change to a session.
func (s *Service) Flush() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.saveLocked()
}

// storeUnavailable records that the service could not take over the sessions file, and returns err.
func (s *Service) storeUnavailable(err error) error {
	s.mu.Lock()
	s.storeErr = err
	s.mu.Unlock()

	return err
}

// moveAside renames the sessions file to a name of its own, so a later unreadable file never replaces
// an earlier one, and returns that name.
func (s *Service) moveAside(path string) (string, error) {
	pattern := filepath.Base(path) + unreadableSuffix + "." + s.nowFn().Format(asideTimeLayout) + ".*"

	placeholder, err := os.CreateTemp(filepath.Dir(path), pattern)
	if err != nil {
		return "", err
	}

	aside := placeholder.Name()
	_ = placeholder.Close()

	if err := os.Rename(path, aside); err != nil {
		_ = os.Remove(aside)

		return "", err
	}

	return aside, nil
}

// listedSessionClones returns the session clones an undecodable sessions file still names, as far as
// its session_clones list decodes, that the cloning service has.
func (s *Service) listedSessionClones(data []byte) []string {
	var listed struct {
		SessionClones []string `json:"session_clones"`
	}

	_ = json.Unmarshal(data, &listed)

	var existing []string

	for _, cloneID := range listed.SessionClones {
		if cloneID != "" && s.cloneExists(cloneID) {
			existing = append(existing, cloneID)
		}
	}

	return existing
}

// decodeSessionsFile decodes the content of the sessions file; no content means no sessions.
func decodeSessionsFile(data []byte) (sessionsFile, error) {
	if data == nil {
		return sessionsFile{}, nil
	}

	var file sessionsFile
	if err := json.Unmarshal(data, &file); err != nil {
		return sessionsFile{}, fmt.Errorf("failed to decode joe sessions file: %w", err)
	}

	if file.Version != sessionsFileVersion {
		return sessionsFile{}, fmt.Errorf("joe sessions file has version %d, this engine reads version %d",
			file.Version, sessionsFileVersion)
	}

	return file, nil
}

// saveLocked replaces the sessions file with the sessions in memory; the caller holds s.mu. A service
// without a sessions file keeps its sessions in memory only. A save whose directory sync failed counts as
// done: the file already holds the change, so memory keeps it too. The returned error carries a fixed
// message for the client and the cause for the engine log.
func (s *Service) saveLocked() error {
	err := s.writeLocked()
	if errors.Is(err, util.ErrNotDurable) {
		log.Warn("joe sessions file is saved, but a crash can bring back its previous content:", err)
		return nil
	}

	return saveError(err)
}

func saveError(err error) error {
	if err == nil {
		return nil
	}

	return fmt.Errorf("%w: %v", models.New(models.ErrCodeInternal, "failed to save joe sessions"), err)
}

// writeLocked replaces the sessions file with the sessions in memory and returns the error of the write
// as it is; the caller holds s.mu.
func (s *Service) writeLocked() error {
	if s.storePath == "" {
		return nil
	}

	file := sessionsFile{Version: sessionsFileVersion, Sessions: make([]storedSession, 0, len(s.sessions))}

	for _, sess := range s.sessions {
		file.Sessions = append(file.Sessions, toStoredSession(sess))
	}

	sort.Slice(file.Sessions, func(i, j int) bool { return file.Sessions[i].ID < file.Sessions[j].ID })

	for cloneID := range s.sessionClones {
		file.SessionClones = append(file.SessionClones, cloneID)
	}

	sort.Strings(file.SessionClones)

	data, err := json.MarshalIndent(file, "", "  ")
	if err != nil {
		return err
	}

	return util.WriteFileAtomic(s.storePath, data, sessionsFileMode)
}
