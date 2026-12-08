/*
2026 © Postgres.ai
*/

package srv

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/rs/xid"

	"gitlab.com/postgres-ai/database-lab/v3/internal/joe"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/client/dblabapi/types"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/log"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/util/goroutine"
)

const (
	sessionCloneIDPrefix = "joe-clone-"
	// sessionCloneDBUser is the database user of a session clone. Joe connects through the engine's own
	// socket connection, so the user's password is generated and never returned.
	sessionCloneDBUser        = "dblab_joe"
	sessionClonePasswordBytes = 24
	sessionCloneReadyTimeout  = 10 * time.Minute
	sessionCloneSettleTimeout = time.Hour
	sessionClonePollInterval  = 250 * time.Millisecond
)

// createJoeSessionOnNewClone opens a session on a clone the engine creates for it.
func (s *Server) createJoeSessionOnNewClone(
	ctx context.Context, w http.ResponseWriter, r *http.Request, req joe.CreateSessionRequest,
) (*joe.Session, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}

	if err := s.joeSvc().CheckRoom(ctx, req.User); err != nil {
		return nil, err
	}

	liftWriteDeadline(w)

	clone, err := s.createSessionClone(r, strings.TrimSpace(req.Branch), strings.TrimSpace(req.SnapshotID))
	if err != nil {
		return nil, err
	}

	req.CloneID = clone.ID
	req.Branch = clone.Branch
	req.SnapshotID = ""

	sess, err := s.joeSvc().CreateSession(ctx, req)
	if err != nil {
		s.joeSvc().DiscardUnusedSessionClone(clone.ID)
		return nil, err
	}

	return sess, nil
}

// switchJoeSessionBranch moves a session to a new clone on the head of the requested branch. Any failure
// leaves the session on its clone; the clone the switch leaves unused is destroyed when the engine
// created it.
func (s *Server) switchJoeSessionBranch(
	ctx context.Context, w http.ResponseWriter, r *http.Request, id string, req joe.UpdateSessionRequest,
) (*joe.Session, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}

	if _, err := s.joeSvc().GetSession(ctx, id); err != nil {
		return nil, err
	}

	liftWriteDeadline(w)

	clone, err := s.createSessionClone(r, strings.TrimSpace(*req.Branch), "")
	if err != nil {
		return nil, err
	}

	sess, err := s.joeSvc().UpdateSession(ctx, id, joe.UpdateSessionRequest{Name: req.Name, CloneID: &clone.ID})
	if err != nil {
		s.joeSvc().DiscardUnusedSessionClone(clone.ID)
		return nil, err
	}

	return sess, nil
}

// createSessionClone creates a clone for a Joe session through provisionClone, as POST /clone would for
// the same caller, and waits until it is ready. The clone is recorded as a session clone before it
// exists, so a crash at any point leaves the next start a clone to destroy rather than an orphan.
func (s *Server) createSessionClone(r *http.Request, branch, snapshotID string) (*models.Clone, error) {
	if s.Cloning == nil {
		return nil, models.New(models.ErrCodeInternal, "cloning service is not available")
	}

	password, err := sessionClonePassword()
	if err != nil {
		return nil, err
	}

	cloneID := sessionCloneIDPrefix + xid.New().String()

	if err := s.joeSvc().AddSessionClone(cloneID); err != nil {
		return nil, err
	}

	cloneRequest := &types.CloneCreateRequest{
		ID:     cloneID,
		Branch: branch,
		DB:     &types.DatabaseRequest{Username: sessionCloneDBUser, Password: password},
	}

	if snapshotID != "" {
		cloneRequest.Snapshot = &types.SnapshotCloneFieldRequest{ID: snapshotID}
	}

	if _, err := s.provisionClone(r, cloneRequest); err != nil {
		s.joeSvc().DiscardUnusedSessionClone(cloneID)
		return nil, err
	}

	clone, err := s.awaitSessionClone(cloneID, sessionCloneReadyTimeout)
	if err != nil {
		goroutine.Go("joe session clone cleanup", func() { s.discardWhenSettled(cloneID) })
		return nil, err
	}

	if clone.Status.Code != models.StatusOK {
		s.joeSvc().DiscardUnusedSessionClone(cloneID)

		return nil, models.New(models.ErrCodeInternal,
			fmt.Sprintf("session clone %s did not start: %s", cloneID, clone.Status.Message))
	}

	return clone, nil
}

// awaitSessionClone waits until a new session clone leaves CREATING and returns it. A clone is never
// destroyed while it is being created: the creation would go on and leave its dataset and container
// behind.
func (s *Server) awaitSessionClone(cloneID string, timeout time.Duration) (*models.Clone, error) {
	deadline := time.Now().Add(timeout)

	for {
		clone, err := s.Cloning.GetClone(cloneID)
		if err != nil {
			return nil, models.New(models.ErrCodeInternal, fmt.Sprintf("session clone %s was removed while it was created", cloneID))
		}

		if clone.Status.Code != models.StatusCreating {
			return clone, nil
		}

		if time.Now().After(deadline) {
			return nil, models.New(models.ErrCodeInternal,
				fmt.Sprintf("session clone %s was not ready within %s; it is removed once its creation ends", cloneID, timeout))
		}

		time.Sleep(sessionClonePollInterval)
	}
}

func (s *Server) discardWhenSettled(cloneID string) {
	if _, err := s.awaitSessionClone(cloneID, sessionCloneSettleTimeout); err != nil {
		log.Err(fmt.Sprintf("joe session clone %s is left for the next start to remove:", cloneID), err)
		return
	}

	s.joeSvc().DiscardUnusedSessionClone(cloneID)
}

// discardSessionClone is the Joe service's clone discarder: it destroys a clone the engine created for
// Joe sessions that no session uses, unless it is still being created; such a clone keeps its record
// and the next start removes it. It returns an error for a clone it keeps.
func (s *Server) discardSessionClone(cloneID string) error {
	if s.Cloning == nil {
		return models.New(models.ErrCodeInternal, "cloning service is not available")
	}

	clone, err := s.Cloning.GetClone(cloneID)
	if err == nil && clone.Status.Code == models.StatusCreating {
		log.Warn(fmt.Sprintf("joe session clone %s is still being created; the next start removes it", cloneID))
		return fmt.Errorf("joe session clone %s is still being created", cloneID)
	}

	return s.destroySessionClone(cloneID)
}

// destroySessionClone destroys a session clone whatever its status: discardSessionClone keeps the clones
// being created out, and at startup no clone is being created. Its record goes away with the clone
// through onCloneDestroyed; a clone that does not exist loses the record at once, and one that cannot be
// destroyed keeps it, so the next start tries again.
func (s *Server) destroySessionClone(cloneID string) error {
	if s.Cloning == nil {
		return models.New(models.ErrCodeInternal, "cloning service is not available")
	}

	if _, err := s.Cloning.GetClone(cloneID); err != nil {
		s.forgetJoeClone(cloneID)
		return nil
	}

	if err := s.Cloning.DestroyClone(cloneID); err != nil {
		log.Err(fmt.Sprintf("failed to destroy joe session clone %s; the next start tries again:", cloneID), err)
		return err
	}

	return nil
}

// liftWriteDeadline lets a handler that waits for a clone answer after the server's write timeout.
func liftWriteDeadline(w http.ResponseWriter) {
	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
}

func sessionClonePassword() (string, error) {
	buf := make([]byte, sessionClonePasswordBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("failed to generate a session clone password: %w", err)
	}

	return hex.EncodeToString(buf), nil
}
