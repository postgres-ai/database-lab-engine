/*
2026 © Postgres.ai
*/

package srv

import (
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
	if clone == nil {
		return nil
	}

	owner := strings.TrimSpace(clone.DB.OwnerUser)
	if owner == "" {
		return nil
	}

	identity, hasIdentity := mw.UserIdentityFromContext(r.Context())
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
