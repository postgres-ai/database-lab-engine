/*
2026 © Postgres.ai
*/

package joe

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/rs/xid"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const (
	defaultMaxSessions = 500
	defaultSessionUser = "anonymous"
	maxBranchLength    = 255
)

var validBranchRe = regexp.MustCompile(`^[a-zA-Z0-9._/-]+$`)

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

	branch := strings.TrimSpace(req.Branch)
	if branch != "" {
		if err := validateBranchName(branch); err != nil {
			return nil, err
		}
	}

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

	s.mu.Lock()

	if s.maxSessions > 0 && len(s.sessions) >= s.maxSessions {
		s.evictOldestSessionLocked(user)
	}

	s.sessions[id] = sess
	cp := *sess

	s.mu.Unlock()

	return &cp, nil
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

		cp := *sess
		result = append(result, &cp)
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

	cp := *sess

	s.mu.RUnlock()

	if err := checkSessionOwnership(ctx, &cp); err != nil {
		return nil, err
	}

	return &cp, nil
}

// UpdateSession atomically validates all PATCH fields and switches a session's target clone_id,
// branch, or name. Rejected requests leave the session completely unchanged.
func (s *Service) UpdateSession(ctx context.Context, id string, req UpdateSessionRequest) (*Session, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, models.New(models.ErrCodeBadRequest, "session id is required")
	}

	if req.CloneID == nil && req.Branch == nil && req.Name == nil {
		return nil, models.New(models.ErrCodeBadRequest, "at least one of clone_id, branch, or name must be specified")
	}

	var (
		newName       string
		newBranch     string
		newCloneID    string
		resolvedClone *models.Clone
	)

	if req.Name != nil {
		newName = strings.TrimSpace(*req.Name)
		if newName == "" {
			return nil, models.New(models.ErrCodeBadRequest, "name cannot be empty")
		}
	}

	if req.Branch != nil {
		newBranch = strings.TrimSpace(*req.Branch)
		if err := validateBranchName(newBranch); err != nil {
			return nil, err
		}
	}

	if req.CloneID != nil {
		newCloneID = strings.TrimSpace(*req.CloneID)
		if newCloneID == "" {
			return nil, models.New(models.ErrCodeBadRequest, "clone_id cannot be empty")
		}

		if s.cloning != nil {
			clone, err := s.resolveClone(ctx, newCloneID)
			if err != nil {
				return nil, err
			}

			resolvedClone = clone
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	sess, ok := s.sessions[id]
	if !ok {
		return nil, models.New(models.ErrCodeNotFound, fmt.Sprintf("joe session %q not found", id))
	}

	if err := checkSessionOwnership(ctx, sess); err != nil {
		return nil, err
	}

	if req.CloneID != nil {
		sess.CloneID = newCloneID
		if req.Branch == nil && resolvedClone != nil && resolvedClone.Branch != "" {
			sess.Branch = resolvedClone.Branch
		}
	}

	if req.Branch != nil {
		sess.Branch = newBranch
	}

	if req.Name != nil {
		sess.Name = newName
	}

	sess.LastActiveAt = s.nowFn()
	cp := *sess

	return &cp, nil
}

// DeleteSession removes a Joe session after verifying caller ownership.
func (s *Service) DeleteSession(ctx context.Context, id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return models.New(models.ErrCodeBadRequest, "session id is required")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	sess, ok := s.sessions[id]
	if !ok {
		return models.New(models.ErrCodeNotFound, fmt.Sprintf("joe session %q not found", id))
	}

	if err := checkSessionOwnership(ctx, sess); err != nil {
		return err
	}

	delete(s.sessions, id)

	return nil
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

	if err := checkCloneOwnership(ctx, clone); err != nil {
		return nil, err
	}

	return clone, nil
}

func (s *Service) evictOldestSessionLocked(preferredUser string) {
	var (
		victimSameUser *Session
		victimAny      *Session
	)

	for _, sess := range s.sessions {
		if victimAny == nil || isOlderSession(sess, victimAny) {
			victimAny = sess
		}

		if preferredUser != "" && strings.EqualFold(sess.User, preferredUser) {
			if victimSameUser == nil || isOlderSession(sess, victimSameUser) {
				victimSameUser = sess
			}
		}
	}

	victim := victimSameUser
	if victim == nil {
		victim = victimAny
	}

	if victim != nil {
		delete(s.sessions, victim.ID)
	}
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
		return models.New(models.ErrCodeUnauthorized, fmt.Sprintf("access denied to joe session %q", sess.ID))
	}

	return nil
}

func checkCloneOwnership(ctx context.Context, clone *models.Clone) error {
	if clone == nil {
		return nil
	}

	owner := strings.TrimSpace(clone.DB.OwnerUser)
	if owner == "" {
		return nil
	}

	caller, ok := CallerFromContext(ctx)
	if !ok || !strings.EqualFold(caller, owner) {
		return models.New(models.ErrCodeUnauthorized, fmt.Sprintf("access denied to clone %q", clone.ID))
	}

	return nil
}

func validateBranchName(branch string) error {
	if branch == "" {
		return models.New(models.ErrCodeBadRequest, "branch cannot be empty")
	}

	if len(branch) > maxBranchLength || !validBranchRe.MatchString(branch) {
		return models.New(models.ErrCodeBadRequest, fmt.Sprintf("invalid branch name %q", branch))
	}

	return nil
}
