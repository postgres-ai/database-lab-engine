/*
2019 © Postgres.ai
*/

// Package cloning provides a cloning service.
package cloning

import (
	"time"

	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/resources"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

// CloneWrapper represents a cloning service wrapper.
type CloneWrapper struct {
	Clone   *models.Clone      `json:"clone"`
	Session *resources.Session `json:"session"`

	// cleanup pending means the session has stopped and its port may already be in use again.
	CleanupPending bool `json:"cleanup_pending,omitempty"`

	// guarded by cloneMutex and held only for the duration of snapshot requests.
	snapshotsInProgress int

	// guarded by cloneMutex: whether the clone was FATAL when the current reset or destroy claimed it.
	wasFatal bool

	TimeCreatedAt time.Time `json:"time_created_at"`
	TimeStartedAt time.Time `json:"time_started_at"`
}

// NewCloneWrapper constructs a new CloneWrapper.
func NewCloneWrapper(clone *models.Clone, createdAt time.Time) *CloneWrapper {
	w := &CloneWrapper{
		Clone:         clone,
		TimeCreatedAt: createdAt,
	}

	return w
}

func (cw *CloneWrapper) deleting() bool {
	return cw.CleanupPending || cw.Clone.Status.Code == models.StatusDeleting
}

// the session retains the released port for the final deletion webhook.
func (cw *CloneWrapper) markCleanupPending() {
	cw.CleanupPending = true
	cw.Clone.DB.Port = ""
	cw.Clone.DB.ConnStr = ""
}

// IsProtected checks if clone is protected.
func (cw CloneWrapper) IsProtected() bool {
	return cw.Clone != nil && cw.Clone.Protected
}
