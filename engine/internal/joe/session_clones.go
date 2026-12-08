/*
2026 © Postgres.ai
*/

package joe

import (
	"fmt"
	"strings"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

// CloneDiscarder destroys a clone the engine created for sessions once no session uses it. The engine
// owns the clone lifecycle, so the service only names the clone. It returns nil once the clone is gone or
// its destruction has started, and the clone then reports DELETING until it is gone; a clone that leaves
// DELETING without going away is one whose destruction failed. It returns an error when it keeps the
// clone, which makes the clone available to sessions again.
type CloneDiscarder func(cloneID string) error

// SetCloneDiscarder installs the function that receives every session clone no session uses anymore.
// Without one such a clone keeps running.
func (s *Service) SetCloneDiscarder(discard CloneDiscarder) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.discardClone = discard
}

// AddSessionClone records cloneID as a clone the engine creates for sessions. The engine calls it
// before it creates the clone, so a crash before any session holds the clone still leaves a record:
// RestoreSessions reports the clone as unused and the engine destroys it. The record goes away with
// the clone, in ForgetClone. A record a crash could take back is refused, so the clone is not created:
// a save whose directory sync failed, or a service that could not take over the sessions file.
func (s *Service) AddSessionClone(cloneID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.storeErr != nil {
		return models.New(models.ErrCodeInternal, "the engine could not load its joe sessions file, so it creates "+
			"no clone for a session until a restart loads it; pass clone_id to open the session on an existing clone")
	}

	if _, ok := s.sessionClones[cloneID]; ok {
		return nil
	}

	s.sessionClones[cloneID] = struct{}{}

	// a failed save, even one the rename already put in place, creates no clone. A copy of the record the
	// file may still hold names a clone that never existed, and the next start drops it.
	if err := s.writeLocked(); err != nil {
		delete(s.sessionClones, cloneID)

		return saveError(err)
	}

	return nil
}

// DiscardUnusedSessionClone hands cloneID to the discarder when it is a session clone no session uses.
// The engine calls it for a clone it created for a request that then failed, so a session that attached
// to the clone in the meantime keeps it.
func (s *Service) DiscardUnusedSessionClone(cloneID string) {
	s.mu.Lock()
	release := s.releaseLocked(cloneID)
	s.mu.Unlock()

	s.discard(release)
}

// isUnusedSessionCloneLocked reports whether cloneID is a session clone that no session uses; the caller
// holds s.mu.
func (s *Service) isUnusedSessionCloneLocked(cloneID string) bool {
	if _, ok := s.sessionClones[cloneID]; !ok {
		return false
	}

	for _, sess := range s.sessions {
		if sess.CloneID == cloneID {
			return false
		}
	}

	return true
}

// releaseLocked returns cloneID when it is a session clone that no session uses, and an empty string
// otherwise. A returned clone is marked as being discarded in the same critical section, so no session
// can attach to it between this decision and its destruction; the caller holds s.mu and passes the
// result to discard.
func (s *Service) releaseLocked(cloneID string) string {
	if !s.isUnusedSessionCloneLocked(cloneID) {
		return ""
	}

	s.discarding[cloneID] = false

	return cloneID
}

// discard hands an unused session clone to the discarder. The caller must not hold s.mu: destroying a
// clone can call ForgetClone before the discarder returns. A clone the discarder keeps, or one that no
// discarder receives, is no longer marked as being discarded.
func (s *Service) discard(cloneID string) {
	if cloneID == "" {
		return
	}

	s.mu.RLock()
	discardClone := s.discardClone
	s.mu.RUnlock()

	started := discardClone != nil && discardClone(cloneID) == nil

	s.mu.Lock()
	defer s.mu.Unlock()

	// ForgetClone may have run already, when the clone went at once.
	if _, ok := s.discarding[cloneID]; !ok {
		return
	}

	if started {
		s.discarding[cloneID] = true
		return
	}

	delete(s.discarding, cloneID)
}

// cloneStatusReader is implemented by cloning.Base: it reads the status of a clone without the call to
// the pool GetClone makes, so the service can read it under s.mu.
type cloneStatusReader interface {
	CloneStatus(cloneID string) (models.Status, error)
}

// cloneStatusLocked returns the current status of cloneID; the caller holds s.mu.
func (s *Service) cloneStatusLocked(cloneID string) (models.Status, error) {
	if reader, ok := s.cloning.(cloneStatusReader); ok {
		return reader.CloneStatus(cloneID)
	}

	clone, err := s.cloning.GetClone(cloneID)
	if err != nil {
		return models.Status{}, err
	}

	return clone.Status, nil
}

// refuseUnattachableLocked refuses to bind a session to a clone that is being discarded, no longer exists
// or does not run. It is called under s.mu, so the answer holds until the session is stored: the engine
// drops a session together with its clone, and a session bound to such a clone would disappear without
// a request to remove it.
func (s *Service) refuseUnattachableLocked(cloneID string) error {
	started, marked := s.discarding[cloneID]

	if s.cloning == nil {
		if marked {
			return cloneBeingRemoved(cloneID)
		}

		return nil
	}

	status, err := s.cloneStatusLocked(cloneID)
	if err != nil {
		return models.New(models.ErrCodeNotFound, fmt.Sprintf("clone %q not found", cloneID))
	}

	if marked {
		if !started || status.Code == models.StatusDeleting {
			return cloneBeingRemoved(cloneID)
		}

		// the destruction ended without removing the clone, so nothing removes it now.
		delete(s.discarding, cloneID)
	}

	if !Attachable(status) {
		return models.New(models.ErrCodeConflict,
			fmt.Sprintf("clone %q is %s; a session needs a running clone", cloneID, strings.ToLower(string(status.Code))))
	}

	return nil
}

func cloneBeingRemoved(cloneID string) error {
	return models.New(models.ErrCodeConflict, fmt.Sprintf("clone %q is being removed", cloneID))
}

// Attachable reports whether a session can be bound to a clone in status: not one being created, being
// removed or failed.
func Attachable(status models.Status) bool {
	switch status.Code {
	case models.StatusCreating, models.StatusDeleting, models.StatusFatal:
		return false
	default:
		return true
	}
}

// sessionCopyLocked returns a copy of sess for a caller, with CloneCreated filled in; the caller holds
// s.mu.
func (s *Service) sessionCopyLocked(sess *Session) *Session {
	cp := *sess
	_, cp.CloneCreated = s.sessionClones[sess.CloneID]

	return &cp
}
