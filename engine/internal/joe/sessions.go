/*
2026 © Postgres.ai
*/

package joe

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/rs/xid"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/util/branching"
)

const (
	defaultMaxSessions     = 500
	defaultMaxUserSessions = 50
	defaultSessionUser     = "anonymous"
	maxBranchLength        = 255
	maxTextLength          = 255
)

type callerContextKey struct{}

// WithCaller returns a context bound to the authenticated caller identity (for example, user email).
func WithCaller(ctx context.Context, caller string) context.Context {
	trimmed := strings.TrimSpace(caller)
	if trimmed == "" {
		return ctx
	}

	return context.WithValue(ctx, callerContextKey{}, trimmed)
}

// CallerFromContext returns the authenticated caller bound to ctx, if present.
func CallerFromContext(ctx context.Context) (string, bool) {
	if ctx == nil {
		return "", false
	}

	caller, ok := ctx.Value(callerContextKey{}).(string)
	if !ok || strings.TrimSpace(caller) == "" {
		return "", false
	}

	return caller, true
}

// CreateSession opens a new Joe experimentation session bound to a clone and authenticated caller.
func (s *Service) CreateSession(ctx context.Context, req CreateSessionRequest) (*Session, error) {
	cloneID := strings.TrimSpace(req.CloneID)
	if cloneID == "" {
		return nil, models.New(models.ErrCodeBadRequest, "clone_id is required")
	}

	if strings.TrimSpace(req.SnapshotID) != "" {
		return nil, models.New(models.ErrCodeBadRequest, "snapshot_id applies only when the engine creates the clone")
	}

	if err := req.Validate(); err != nil {
		return nil, err
	}

	branch := strings.TrimSpace(req.Branch)

	if s.cloning != nil {
		clone, err := s.resolveClone(ctx, cloneID)
		if err != nil {
			return nil, err
		}

		if branch == "" && clone != nil {
			branch = clone.Branch
		}
	}

	user := resolveSessionOwner(ctx, req.User)
	now := s.nowFn()
	id := "joe-" + xid.New().String()

	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = id
	}

	sess := &Session{
		ID:           id,
		User:         user,
		Name:         name,
		CloneID:      cloneID,
		Branch:       branch,
		CreatedAt:    now,
		LastActiveAt: now,
		HistoryCount: 0,
	}

	created, release, err := s.addSession(sess)
	if err != nil {
		return nil, err
	}

	s.discard(release)

	return created, nil
}

// addSession stores sess, making room for it at a session cap, and returns a copy of it and the session
// clone the eviction left unused.
func (s *Service) addSession(sess *Session) (*Session, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.refuseUnattachableLocked(sess.CloneID); err != nil {
		return nil, "", err
	}

	evicted, err := s.makeRoomLocked(sess.User)
	if err != nil {
		return nil, "", err
	}

	s.sessions[sess.ID] = sess

	if err := s.saveLocked(); err != nil {
		delete(s.sessions, sess.ID)

		if evicted != nil {
			s.sessions[evicted.ID] = evicted
		}

		return nil, "", err
	}

	release := ""
	if evicted != nil {
		release = s.releaseLocked(evicted.CloneID)
	}

	return s.sessionCopyLocked(sess), release, nil
}

// ListSessions returns active sessions, scoped to the authenticated caller when present,
// ordered by last_active_at desc.
func (s *Service) ListSessions(ctx context.Context, userFilter string) []*Session {
	userFilter = strings.TrimSpace(userFilter)
	if caller, ok := CallerFromContext(ctx); ok {
		userFilter = caller
	}

	s.mu.RLock()

	result := make([]*Session, 0, len(s.sessions))

	for _, sess := range s.sessions {
		if userFilter != "" && !strings.EqualFold(sess.User, userFilter) {
			continue
		}

		result = append(result, s.sessionCopyLocked(sess))
	}

	s.mu.RUnlock()

	sort.Slice(result, func(i, j int) bool {
		if result[i].LastActiveAt.Equal(result[j].LastActiveAt) {
			return result[i].ID > result[j].ID
		}

		return result[i].LastActiveAt.After(result[j].LastActiveAt)
	})

	return result
}

// GetSession returns a single session by ID after verifying caller ownership.
func (s *Service) GetSession(ctx context.Context, id string) (*Session, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, models.New(models.ErrCodeBadRequest, "session id is required")
	}

	s.mu.RLock()

	sess, ok := s.sessions[id]
	if !ok {
		s.mu.RUnlock()

		return nil, models.New(models.ErrCodeNotFound, fmt.Sprintf("joe session %q not found", id))
	}

	cp := s.sessionCopyLocked(sess)

	s.mu.RUnlock()

	if err := checkSessionOwnership(ctx, cp); err != nil {
		return nil, err
	}

	return cp, nil
}

// Validate checks the fields of a new session that do not depend on its clone.
func (req CreateSessionRequest) Validate() error {
	if err := validateTextLength("name", req.Name); err != nil {
		return err
	}

	if err := validateTextLength("user", req.User); err != nil {
		return err
	}

	if branch := strings.TrimSpace(req.Branch); branch != "" {
		return validateBranchName(branch)
	}

	return nil
}

// Validate checks the fields of a session update without looking at the session.
func (req UpdateSessionRequest) Validate() error {
	if req.CloneID == nil && req.Branch == nil && req.Name == nil {
		return models.New(models.ErrCodeBadRequest, "at least one of clone_id, branch, or name must be specified")
	}

	if req.Name != nil && strings.TrimSpace(*req.Name) == "" {
		return models.New(models.ErrCodeBadRequest, "name cannot be empty")
	}

	if req.Name != nil {
		if err := validateTextLength("name", *req.Name); err != nil {
			return err
		}
	}

	if req.Branch != nil {
		if err := validateBranchName(strings.TrimSpace(*req.Branch)); err != nil {
			return err
		}
	}

	if req.CloneID != nil && strings.TrimSpace(*req.CloneID) == "" {
		return models.New(models.ErrCodeBadRequest, "clone_id cannot be empty")
	}

	return nil
}

// UpdateSession atomically validates all PATCH fields and switches a session's target clone_id,
// branch, or name. Rejected requests leave the session completely unchanged. A session clone the
// switch leaves unused goes to the clone discarder.
func (s *Service) UpdateSession(ctx context.Context, id string, req UpdateSessionRequest) (*Session, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, models.New(models.ErrCodeBadRequest, "session id is required")
	}

	if err := req.Validate(); err != nil {
		return nil, err
	}

	var resolvedClone *models.Clone

	if req.CloneID != nil && s.cloning != nil {
		clone, err := s.resolveClone(ctx, strings.TrimSpace(*req.CloneID))
		if err != nil {
			return nil, err
		}

		resolvedClone = clone
	}

	updated, release, err := s.applySessionUpdate(ctx, id, req, resolvedClone)
	if err != nil {
		return nil, err
	}

	s.discard(release)

	return updated, nil
}

// applySessionUpdate changes the session under s.mu and returns a copy of it and the session clone the
// change left unused.
func (s *Service) applySessionUpdate(
	ctx context.Context, id string, req UpdateSessionRequest, resolvedClone *models.Clone,
) (*Session, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	sess, ok := s.sessions[id]
	if !ok {
		return nil, "", models.New(models.ErrCodeNotFound, fmt.Sprintf("joe session %q not found", id))
	}

	if err := checkSessionOwnership(ctx, sess); err != nil {
		return nil, "", err
	}

	if req.CloneID != nil {
		if err := s.refuseUnattachableLocked(strings.TrimSpace(*req.CloneID)); err != nil {
			return nil, "", err
		}
	}

	previous := *sess

	if req.CloneID != nil {
		sess.CloneID = strings.TrimSpace(*req.CloneID)
		if req.Branch == nil && resolvedClone != nil && resolvedClone.Branch != "" {
			sess.Branch = resolvedClone.Branch
		}
	}

	if req.Branch != nil {
		sess.Branch = strings.TrimSpace(*req.Branch)
	}

	if req.Name != nil {
		sess.Name = strings.TrimSpace(*req.Name)
	}

	sess.LastActiveAt = s.nowFn()

	if err := s.saveLocked(); err != nil {
		*sess = previous

		return nil, "", err
	}

	release := ""
	if previous.CloneID != sess.CloneID {
		release = s.releaseLocked(previous.CloneID)
	}

	return s.sessionCopyLocked(sess), release, nil
}

// DeleteSession removes a Joe session after verifying caller ownership. A session clone no other
// session uses goes to the clone discarder.
func (s *Service) DeleteSession(ctx context.Context, id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return models.New(models.ErrCodeBadRequest, "session id is required")
	}

	release, err := s.removeSession(ctx, id)
	if err != nil {
		return err
	}

	s.discard(release)

	return nil
}

func (s *Service) removeSession(ctx context.Context, id string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	sess, ok := s.sessions[id]
	if !ok {
		return "", models.New(models.ErrCodeNotFound, fmt.Sprintf("joe session %q not found", id))
	}

	if err := checkSessionOwnership(ctx, sess); err != nil {
		return "", err
	}

	delete(s.sessions, id)

	if err := s.saveLocked(); err != nil {
		s.sessions[id] = sess

		return "", err
	}

	return s.releaseLocked(sess.CloneID), nil
}

// ForgetClone drops every session bound to cloneID, and the record of it as a session clone, for a
// clone the engine has removed. The sessions are gone from memory even when the file cannot be
// written; the next start leaves them out too, because their clone no longer exists.
func (s *Service) ForgetClone(cloneID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	forgotten := 0

	delete(s.discarding, cloneID)

	if _, ok := s.sessionClones[cloneID]; ok {
		delete(s.sessionClones, cloneID)

		forgotten++
	}

	for id, sess := range s.sessions {
		if sess.CloneID == cloneID {
			delete(s.sessions, id)

			forgotten++
		}
	}

	if forgotten == 0 {
		return nil
	}

	return s.saveLocked()
}

func (s *Service) resolveTarget(ctx context.Context, sessionID, cloneID string) (string, string, *models.Clone, error) {
	sessionID = strings.TrimSpace(sessionID)
	cloneID = strings.TrimSpace(cloneID)

	sessionUser, _ := CallerFromContext(ctx)

	if sessionID != "" {
		sess, err := s.GetSession(ctx, sessionID)
		if err != nil {
			return "", "", nil, err
		}

		sessionUser = sess.User

		if cloneID == "" {
			cloneID = sess.CloneID
		}
	}

	if cloneID == "" {
		return "", "", nil, models.New(models.ErrCodeBadRequest, "clone_id or session_id is required")
	}

	clone, err := s.resolveClone(ctx, cloneID)
	if err != nil {
		return "", "", nil, err
	}

	return sessionID, sessionUser, clone, nil
}

func (s *Service) resolveClone(ctx context.Context, cloneID string) (*models.Clone, error) {
	if s.cloning == nil {
		return &models.Clone{ID: cloneID}, nil
	}

	clone, err := s.cloning.GetClone(cloneID)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "not found") {
			return nil, models.New(models.ErrCodeNotFound, fmt.Sprintf("clone %q not found", cloneID))
		}

		return nil, err
	}

	authorize := s.cloneAuthorizer()
	if authorize == nil {
		return clone, nil
	}

	if err := authorize(ctx, clone); err != nil {
		return nil, err
	}

	return clone, nil
}

// CheckRoom refuses with 409 when the caller could not open one more session: the service is at
// maxSessions and the caller has no session of its own to give up. The engine asks before it creates a
// clone for a new session, so a request the cap refuses creates no clone.
func (s *Service) CheckRoom(ctx context.Context, requestedUser string) error {
	user := resolveSessionOwner(ctx, requestedUser)

	s.mu.RLock()
	defer s.mu.RUnlock()

	_, err := s.roomForLocked(user)

	return err
}

// makeRoomLocked removes the session roomForLocked picks and returns it.
func (s *Service) makeRoomLocked(user string) (*Session, error) {
	evict, err := s.roomForLocked(user)
	if err != nil || evict == nil {
		return nil, err
	}

	delete(s.sessions, evict.ID)

	return evict, nil
}

// roomForLocked returns the least recently active session of user when user is at maxUserSessions or the
// service is at maxSessions, and nil when there is room. A session of another user is never picked:
// evicting it would destroy that user's session clone, so a user with no session to give up is refused
// at the maxSessions cap.
func (s *Service) roomForLocked(user string) (*Session, error) {
	var (
		oldest *Session
		owned  int
	)

	for _, sess := range s.sessions {
		if !strings.EqualFold(sess.User, user) {
			continue
		}

		owned++

		if oldest == nil || isOlderSession(sess, oldest) {
			oldest = sess
		}
	}

	atUserCap := s.maxUserSessions > 0 && owned >= s.maxUserSessions
	atCap := s.maxSessions > 0 && len(s.sessions) >= s.maxSessions

	if !atUserCap && !atCap {
		return nil, nil
	}

	if oldest == nil {
		return nil, models.New(models.ErrCodeConflict,
			fmt.Sprintf("the engine already holds its limit of %d joe sessions; retry once other sessions end", s.maxSessions))
	}

	return oldest, nil
}

func isOlderSession(candidate, current *Session) bool {
	if candidate.LastActiveAt.Equal(current.LastActiveAt) {
		return candidate.ID < current.ID
	}

	return candidate.LastActiveAt.Before(current.LastActiveAt)
}

func resolveSessionOwner(ctx context.Context, requestedUser string) string {
	if caller, ok := CallerFromContext(ctx); ok {
		return caller
	}

	user := strings.TrimSpace(requestedUser)
	if user == "" {
		return defaultSessionUser
	}

	return user
}

func checkSessionOwnership(ctx context.Context, sess *Session) error {
	caller, ok := CallerFromContext(ctx)
	if !ok {
		return nil
	}

	if !strings.EqualFold(sess.User, caller) {
		return models.New(models.ErrCodeForbidden, fmt.Sprintf("access denied to joe session %q", sess.ID))
	}

	return nil
}

// validateTextLength bounds a free-text field, since every session is written to the sessions file on
// each change.
func validateTextLength(field, value string) error {
	if len(strings.TrimSpace(value)) > maxTextLength {
		return models.New(models.ErrCodeBadRequest, fmt.Sprintf("%s is longer than %d bytes", field, maxTextLength))
	}

	return nil
}

func validateBranchName(branch string) error {
	if branch == "" {
		return models.New(models.ErrCodeBadRequest, "branch cannot be empty")
	}

	if len(branch) > maxBranchLength || !branching.IsValidBranchName(branch) {
		return models.New(models.ErrCodeBadRequest, fmt.Sprintf("invalid branch name %q", branch))
	}

	return nil
}
