/*
2026 © Postgres.ai
*/

package srv

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/mw"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/util/branching"
)

// authorizeCloneAccess enforces clone ownership against the authenticated user identity on r.
// Shared-token/admin callers (no user identity in context) and matching clone owners are allowed;
// non-owner user identities are rejected with HTTP 403 Forbidden whenever clone.DB.OwnerUser is set.
func (s *Server) authorizeCloneAccess(r *http.Request, clone *models.Clone) error {
	return authorizeCloneAccess(r, clone)
}

func authorizeCloneAccess(r *http.Request, clone *models.Clone) error {
	return authorizeCloneForContext(r.Context(), clone)
}

// authorizeCloneForContext is the single place that decides whether the identity carried by ctx
// may use a clone. Every route and embedded service that touches a clone goes through it.
func authorizeCloneForContext(ctx context.Context, clone *models.Clone) error {
	if clone == nil {
		return nil
	}

	owner := strings.TrimSpace(clone.DB.OwnerUser)
	if owner == "" {
		return nil
	}

	identity, hasIdentity := mw.UserIdentityFromContext(ctx)
	if !hasIdentity {
		// Shared verification token without a forwarded user identity has admin access.
		return nil
	}

	caller := callerOwnerFromEmail(identity.Email)
	if caller == "" || !strings.EqualFold(caller, owner) {
		return models.New(models.ErrCodeForbidden, fmt.Sprintf("access denied to clone %q", clone.ID))
	}

	return nil
}

// filterAuthorizedClones returns only the clones ctx is permitted to access, preserving order.
// Callers without a user identity (shared verification token / admin) see all clones.
func filterAuthorizedClones(ctx context.Context, clones []*models.Clone) []*models.Clone {
	filtered := make([]*models.Clone, 0, len(clones))

	for _, clone := range clones {
		if authorizeCloneForContext(ctx, clone) == nil {
			filtered = append(filtered, clone)
		}
	}

	return filtered
}

// authorizedCloneIDSet returns the set of clone IDs visible to ctx when ctx carries a personal-token
// identity. The boolean reports whether filtering is active (true for personal-token callers, false
// for admin callers who see all clones).
func (s *Server) authorizedCloneIDSet(ctx context.Context) (map[string]bool, bool) {
	if _, hasIdentity := mw.UserIdentityFromContext(ctx); !hasIdentity {
		return nil, false
	}

	allowed := make(map[string]bool)
	if s.Cloning == nil {
		return allowed, true
	}

	for _, clone := range filterAuthorizedClones(ctx, s.Cloning.GetClones()) {
		if clone != nil && clone.ID != "" {
			allowed[clone.ID] = true
		}
	}

	return allowed, true
}

func isCloneRefAllowed(ref, poolName string, allowed map[string]bool) bool {
	if allowed[ref] {
		return true
	}

	if poolName != "" {
		if cloneID, ok := branching.ParseCloneName(ref, poolName); ok && allowed[cloneID] {
			return true
		}
	}

	return false
}

func (s *Server) filterAuthorizedCloneRefs(ctx context.Context, poolName string, refs []string) []string {
	allowed, active := s.authorizedCloneIDSet(ctx)
	if !active {
		return refs
	}

	filtered := make([]string, 0, len(refs))

	for _, ref := range refs {
		if isCloneRefAllowed(ref, poolName, allowed) {
			filtered = append(filtered, ref)
		}
	}

	return filtered
}

func (s *Server) filterAuthorizedSnapshot(ctx context.Context, snapshot *models.Snapshot) *models.Snapshot {
	if snapshot == nil {
		return nil
	}

	allowed, active := s.authorizedCloneIDSet(ctx)
	if !active {
		return snapshot
	}

	cp := *snapshot
	filtered := make([]string, 0, len(snapshot.Clones))

	for _, cloneRef := range snapshot.Clones {
		if isCloneRefAllowed(cloneRef, snapshot.Pool, allowed) {
			filtered = append(filtered, cloneRef)
		}
	}

	cp.Clones = filtered
	cp.NumClones = len(filtered)

	return &cp
}

func (s *Server) filterAuthorizedSnapshots(ctx context.Context, snapshots []models.Snapshot) []models.Snapshot {
	allowed, active := s.authorizedCloneIDSet(ctx)
	if !active {
		return snapshots
	}

	out := make([]models.Snapshot, len(snapshots))

	for i, sn := range snapshots {
		filtered := make([]string, 0, len(sn.Clones))

		for _, cloneRef := range sn.Clones {
			if isCloneRefAllowed(cloneRef, sn.Pool, allowed) {
				filtered = append(filtered, cloneRef)
			}
		}

		sn.Clones = filtered
		sn.NumClones = len(filtered)
		out[i] = sn
	}

	return out
}

func (s *Server) filterAuthorizedSnapshotDetails(ctx context.Context, poolName string, details *models.SnapshotDetails) {
	if details == nil {
		return
	}

	details.Clones = s.filterAuthorizedCloneRefs(ctx, poolName, details.Clones)
}

func (s *Server) filterAuthorizedPoolEntries(ctx context.Context, pools []models.PoolEntry) []models.PoolEntry {
	allowed, active := s.authorizedCloneIDSet(ctx)
	if !active {
		return pools
	}

	out := make([]models.PoolEntry, len(pools))

	for i, entry := range pools {
		filtered := make([]string, 0, len(entry.CloneList))

		for _, cloneRef := range entry.CloneList {
			if isCloneRefAllowed(cloneRef, entry.Name, allowed) {
				filtered = append(filtered, cloneRef)
			}
		}

		entry.CloneList = filtered
		out[i] = entry
	}

	return out
}

func (s *Server) hasUnauthorizedCloneRef(ctx context.Context, poolName string, refs []string) bool {
	allowed, active := s.authorizedCloneIDSet(ctx)
	if !active {
		return false
	}

	for _, ref := range refs {
		if !isCloneRefAllowed(ref, poolName, allowed) {
			return true
		}
	}

	return false
}

func callerOwnerFromEmail(email string) string {
	trimmed := strings.TrimSpace(email)
	if trimmed == "" {
		return ""
	}

	if parsed, err := ownerFromEmail(trimmed); err == nil && parsed != "" {
		return parsed
	}

	return trimmed
}

const errRestrictedCloneSQL = "clone %q was created with a restricted user: the engine runs statements as a superuser, " +
	"so it does not run them on this clone; connect to the clone as its own user instead"

// cloneUserInspector tells whether a clone's user is a superuser in that clone.
type cloneUserInspector interface {
	CloneUserIsSuperuser(ctx context.Context, cloneID string) (bool, error)
}

// refuseRestrictedClone guards every route that runs caller-supplied SQL over the engine's own
// connection. That connection is a superuser one and a session cannot give the privilege up for
// good, so on a clone whose user is not a superuser the statement would escape the restriction.
func refuseRestrictedClone(ctx context.Context, inspector cloneUserInspector, cloneID string) error {
	isSuperuser, err := inspector.CloneUserIsSuperuser(ctx, cloneID)
	if err != nil {
		return err
	}

	if !isSuperuser {
		return models.New(models.ErrCodeForbidden, fmt.Sprintf(errRestrictedCloneSQL, cloneID))
	}

	return nil
}
