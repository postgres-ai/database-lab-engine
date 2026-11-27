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
