/*
2026 © Postgres.ai
*/

package joe

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

// newSessionCloneService returns a persisted service whose discarder records the clones it receives
// and forgets them the way the engine's destroy hook does.
func newSessionCloneService(t *testing.T, path string) (*Service, *[]string) {
	t.Helper()

	svc := newStoreTestService(t, path)
	discarded := &[]string{}

	svc.SetCloneDiscarder(func(cloneID string) error {
		*discarded = append(*discarded, cloneID)
		require.NoError(t, svc.ForgetClone(cloneID))

		return nil
	})

	return svc, discarded
}

func TestSessionClonesAreDiscardedOnceNoSessionUsesThem(t *testing.T) {
	path := filepath.Join(t.TempDir(), "joe_sessions.json")
	svc, discarded := newSessionCloneService(t, path)
	ctx := context.Background()

	require.NoError(t, svc.AddSessionClone("clone-a"))

	readFile := func() sessionsFile {
		var file sessionsFile

		data, err := os.ReadFile(path)
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(data, &file))

		return file
	}
	assert.Equal(t, []string{"clone-a"}, readFile().SessionClones, "the clone is recorded before any session holds it")

	first, err := svc.CreateSession(ctx, CreateSessionRequest{CloneID: "clone-a"})
	require.NoError(t, err)
	assert.True(t, first.CloneCreated)

	second, err := svc.CreateSession(ctx, CreateSessionRequest{CloneID: "clone-a"})
	require.NoError(t, err)
	assert.True(t, second.CloneCreated)

	onOther, err := svc.CreateSession(ctx, CreateSessionRequest{CloneID: "clone-b"})
	require.NoError(t, err)
	assert.False(t, onOther.CloneCreated)

	require.NoError(t, svc.DeleteSession(ctx, first.ID))
	assert.Empty(t, *discarded, "another session still uses the clone")

	cloneB := "clone-b"
	_, err = svc.UpdateSession(ctx, second.ID, UpdateSessionRequest{CloneID: &cloneB})
	require.NoError(t, err)
	assert.Equal(t, []string{"clone-a"}, *discarded)
	assert.Empty(t, readFile().SessionClones)

	require.NoError(t, svc.DeleteSession(ctx, onOther.ID))
	assert.Equal(t, []string{"clone-a"}, *discarded, "a clone the engine did not create is never discarded")
}

func TestSessionCloneOfAnEvictedSessionIsDiscarded(t *testing.T) {
	svc, discarded := newSessionCloneService(t, filepath.Join(t.TempDir(), "joe_sessions.json"))
	svc.maxSessions = 1
	ctx := context.Background()

	require.NoError(t, svc.AddSessionClone("clone-a"))
	_, err := svc.CreateSession(ctx, CreateSessionRequest{CloneID: "clone-a"})
	require.NoError(t, err)

	svc.nowFn = func() time.Time { return time.Now().UTC().Add(time.Minute) }
	_, err = svc.CreateSession(ctx, CreateSessionRequest{CloneID: "clone-b"})
	require.NoError(t, err)

	assert.Equal(t, []string{"clone-a"}, *discarded)
}

func TestSetSessionLimits(t *testing.T) {
	testCases := []struct {
		name                    string
		maxSessions, maxPerUser int
		wantSessions, wantUser  int
	}{
		{name: "set", maxSessions: 10, maxPerUser: 2, wantSessions: 10, wantUser: 2},
		{name: "zero keeps the defaults", wantSessions: defaultMaxSessions, wantUser: defaultMaxUserSessions},
		{name: "negative keeps the defaults", maxSessions: -1, maxPerUser: -1,
			wantSessions: defaultMaxSessions, wantUser: defaultMaxUserSessions},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			svc := NewService(nil, &fakeExecutor{})
			svc.SetSessionLimits(7, 7)
			svc.SetSessionLimits(tc.maxSessions, tc.maxPerUser)

			assert.Equal(t, tc.wantSessions, svc.maxSessions)
			assert.Equal(t, tc.wantUser, svc.maxUserSessions)
		})
	}
}

func TestSessionCapsEvictOnlyTheCallersOwnSession(t *testing.T) {
	alice := WithCaller(context.Background(), "alice@example.com")
	bob := WithCaller(context.Background(), "bob@example.com")

	t.Run("at the engine cap a user with no session is refused", func(t *testing.T) {
		svc, discarded := newSessionCloneService(t, filepath.Join(t.TempDir(), "joe_sessions.json"))
		svc.maxSessions = 1

		require.NoError(t, svc.AddSessionClone("clone-a"))
		held, err := svc.CreateSession(alice, CreateSessionRequest{CloneID: "clone-a"})
		require.NoError(t, err)

		_, err = svc.CreateSession(bob, CreateSessionRequest{CloneID: "clone-b"})

		var modelErr *models.Error
		require.ErrorAs(t, err, &modelErr)
		assert.Equal(t, models.ErrCodeConflict, modelErr.Code)

		_, err = svc.GetSession(alice, held.ID)
		require.NoError(t, err)
		assert.Empty(t, *discarded)

		_, err = svc.CreateSession(alice, CreateSessionRequest{CloneID: "clone-b"})
		require.NoError(t, err)
		assert.Equal(t, []string{"clone-a"}, *discarded)
	})

	t.Run("at the user cap the user's oldest session makes room", func(t *testing.T) {
		svc, discarded := newSessionCloneService(t, filepath.Join(t.TempDir(), "joe_sessions.json"))
		svc.maxUserSessions = 1

		require.NoError(t, svc.AddSessionClone("clone-a"))
		first, err := svc.CreateSession(alice, CreateSessionRequest{CloneID: "clone-a"})
		require.NoError(t, err)

		other, err := svc.CreateSession(bob, CreateSessionRequest{CloneID: "clone-b"})
		require.NoError(t, err)

		_, err = svc.CreateSession(alice, CreateSessionRequest{CloneID: "clone-b"})
		require.NoError(t, err)

		_, err = svc.GetSession(alice, first.ID)
		require.Error(t, err)

		_, err = svc.GetSession(bob, other.ID)
		require.NoError(t, err)
		assert.Len(t, svc.ListSessions(context.Background(), ""), 2)
		assert.Equal(t, []string{"clone-a"}, *discarded)
	})
}

func TestSessionCloneRecordFailsWithoutAWritableFile(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "meta")
	require.NoError(t, os.Mkdir(dir, 0o700))

	svc := newStoreTestService(t, filepath.Join(dir, "joe_sessions.json"))
	require.NoError(t, os.RemoveAll(dir))

	var modelErr *models.Error
	require.ErrorAs(t, svc.AddSessionClone("clone-a"), &modelErr)
	assert.Equal(t, models.ErrCodeInternal, modelErr.Code)

	sess, err := svc.CreateSession(context.Background(), CreateSessionRequest{CloneID: "clone-a"})
	require.Error(t, err)
	assert.Nil(t, sess)
	assert.Empty(t, svc.sessionClones)
}

func TestRestoreReportsUnusedSessionClones(t *testing.T) {
	path := filepath.Join(t.TempDir(), "joe_sessions.json")
	now := time.Now().UTC()

	data, err := json.Marshal(sessionsFile{
		Version: sessionsFileVersion,
		Sessions: []storedSession{
			{ID: "joe-1", User: "alice@example.com", CloneID: "clone-held", CreatedAt: now, LastActiveAt: now},
		},
		SessionClones: []string{"clone-held", "clone-interrupted", "clone-destroyed"},
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0o600))

	svc := NewService(newFakeCloneProvider(
		&models.Clone{ID: "clone-held"},
		&models.Clone{ID: "clone-interrupted"},
	), &fakeExecutor{})

	report, err := svc.RestoreSessions(path)
	require.NoError(t, err)
	assert.Equal(t, 1, report.Restored)
	assert.Equal(t, []string{"clone-interrupted"}, report.Unused)

	held, err := svc.GetSession(context.Background(), "joe-1")
	require.NoError(t, err)
	assert.True(t, held.CloneCreated)

	var file sessionsFile
	saved, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(saved, &file))
	assert.Equal(t, []string{"clone-held", "clone-interrupted"}, file.SessionClones)
}

func TestCreateSessionRefusesASnapshotWithAClone(t *testing.T) {
	svc := newStoreTestService(t, filepath.Join(t.TempDir(), "joe_sessions.json"))

	var modelErr *models.Error

	_, err := svc.CreateSession(context.Background(), CreateSessionRequest{CloneID: "clone-a", SnapshotID: "pool@snap"})
	require.ErrorAs(t, err, &modelErr)
	assert.Equal(t, models.ErrCodeBadRequest, modelErr.Code)
}

func TestUpdateSessionRequestValidate(t *testing.T) {
	str := func(v string) *string { return &v }

	testCases := []struct {
		name    string
		req     UpdateSessionRequest
		wantErr bool
	}{
		{name: "nothing to change", req: UpdateSessionRequest{}, wantErr: true},
		{name: "empty name", req: UpdateSessionRequest{Name: str(" ")}, wantErr: true},
		{name: "branch outside the engine rule", req: UpdateSessionRequest{Branch: str("feature/x")}, wantErr: true},
		{name: "empty clone id", req: UpdateSessionRequest{CloneID: str("")}, wantErr: true},
		{name: "name too long", req: UpdateSessionRequest{Name: str(strings.Repeat("n", maxTextLength+1))}, wantErr: true},
		{name: "branch", req: UpdateSessionRequest{Branch: str("b2")}},
		{name: "name and clone", req: UpdateSessionRequest{Name: str("n"), CloneID: str("clone-a")}},
		{name: "longest name", req: UpdateSessionRequest{Name: str(strings.Repeat("n", maxTextLength))}},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.req.Validate()
			if tc.wantErr {
				var modelErr *models.Error
				require.ErrorAs(t, err, &modelErr)
				assert.Equal(t, models.ErrCodeBadRequest, modelErr.Code)

				return
			}

			require.NoError(t, err)
		})
	}
}

func TestCreateSessionRequestValidate(t *testing.T) {
	long := strings.Repeat("x", maxTextLength+1)

	testCases := []struct {
		name    string
		req     CreateSessionRequest
		wantErr string
	}{
		{name: "name too long", req: CreateSessionRequest{Name: long}, wantErr: "name is longer than 255 bytes"},
		{name: "user too long", req: CreateSessionRequest{User: long}, wantErr: "user is longer than 255 bytes"},
		{name: "branch outside the engine rule", req: CreateSessionRequest{Branch: "feature/x"}, wantErr: "invalid branch name"},
		{name: "nothing set", req: CreateSessionRequest{}},
		{name: "every field", req: CreateSessionRequest{Name: "n", User: "alice@example.com", Branch: "b2", CloneID: "clone-a"}},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.req.Validate()
			if tc.wantErr != "" {
				var modelErr *models.Error
				require.ErrorAs(t, err, &modelErr)
				assert.Equal(t, models.ErrCodeBadRequest, modelErr.Code)
				assert.Contains(t, modelErr.Message, tc.wantErr)

				return
			}

			require.NoError(t, err)
		})
	}
}

func requireConflict(t *testing.T, err error) {
	t.Helper()

	var modelErr *models.Error
	require.ErrorAs(t, err, &modelErr)
	assert.Equal(t, models.ErrCodeConflict, modelErr.Code)
}

func TestSessionCloneBeingDiscardedCannotBeAttached(t *testing.T) {
	ctx := context.Background()
	cloneA := "clone-a"

	svc := newStoreTestService(t, filepath.Join(t.TempDir(), "joe_sessions.json"))
	clones := svc.cloning.(*fakeCloneProvider)
	// the discarder starts the destruction and returns; ForgetClone runs once the clone is gone.
	svc.SetCloneDiscarder(func(cloneID string) error {
		clones.setStatus(cloneID, models.StatusDeleting)
		return nil
	})

	require.NoError(t, svc.AddSessionClone(cloneA))
	held, err := svc.CreateSession(ctx, CreateSessionRequest{CloneID: cloneA})
	require.NoError(t, err)
	other, err := svc.CreateSession(ctx, CreateSessionRequest{CloneID: "clone-b"})
	require.NoError(t, err)

	require.NoError(t, svc.DeleteSession(ctx, held.ID))

	_, err = svc.CreateSession(ctx, CreateSessionRequest{CloneID: cloneA})
	requireConflict(t, err)

	_, err = svc.UpdateSession(ctx, other.ID, UpdateSessionRequest{CloneID: &cloneA})
	requireConflict(t, err)

	moved, err := svc.GetSession(ctx, other.ID)
	require.NoError(t, err)
	assert.Equal(t, "clone-b", moved.CloneID, "a refused switch leaves the session where it was")

	require.NoError(t, svc.ForgetClone(cloneA))

	svc.mu.RLock()
	defer svc.mu.RUnlock()
	assert.NotContains(t, svc.discarding, cloneA, "once the clone is forgotten it is no longer being discarded")
}

func TestSessionCloneIsRefusedBeforeItsDestructionStarts(t *testing.T) {
	ctx := context.Background()

	svc := newStoreTestService(t, filepath.Join(t.TempDir(), "joe_sessions.json"))
	clones := svc.cloning.(*fakeCloneProvider)

	var attachErr error

	svc.SetCloneDiscarder(func(cloneID string) error {
		// a request that arrives before the destruction marks the clone DELETING.
		_, attachErr = svc.CreateSession(ctx, CreateSessionRequest{CloneID: cloneID})
		clones.setStatus(cloneID, models.StatusDeleting)

		return nil
	})

	require.NoError(t, svc.AddSessionClone("clone-a"))
	held, err := svc.CreateSession(ctx, CreateSessionRequest{CloneID: "clone-a"})
	require.NoError(t, err)
	require.NoError(t, svc.DeleteSession(ctx, held.ID))

	requireConflict(t, attachErr)
	assert.Empty(t, svc.ListSessions(ctx, ""))
}

func TestSessionCloneWhoseDestructionFailedCanBeAttachedOnceItRuns(t *testing.T) {
	ctx := context.Background()

	svc := newStoreTestService(t, filepath.Join(t.TempDir(), "joe_sessions.json"))
	clones := svc.cloning.(*fakeCloneProvider)
	svc.SetCloneDiscarder(func(cloneID string) error {
		clones.setStatus(cloneID, models.StatusDeleting)
		return nil
	})

	require.NoError(t, svc.AddSessionClone("clone-a"))
	held, err := svc.CreateSession(ctx, CreateSessionRequest{CloneID: "clone-a"})
	require.NoError(t, err)
	require.NoError(t, svc.DeleteSession(ctx, held.ID))

	clones.setStatus("clone-a", models.StatusFatal)

	_, err = svc.CreateSession(ctx, CreateSessionRequest{CloneID: "clone-a"})
	requireConflict(t, err)
	assert.ErrorContains(t, err, "is fatal")

	clones.setStatus("clone-a", models.StatusOK)

	_, err = svc.CreateSession(ctx, CreateSessionRequest{CloneID: "clone-a"})
	require.NoError(t, err)
}

func TestAttachRefusesACloneWhoseDestructionStartsWhileItIsAuthorized(t *testing.T) {
	ctx := context.Background()
	cloneA := "clone-a"

	svc := newStoreTestService(t, filepath.Join(t.TempDir(), "joe_sessions.json"))
	clones := svc.cloning.(*fakeCloneProvider)

	other, err := svc.CreateSession(ctx, CreateSessionRequest{CloneID: "clone-b"})
	require.NoError(t, err)

	// in the engine the authorizer connects to the clone, which leaves time for a destruction to start.
	svc.SetCloneAuthorizer(func(_ context.Context, clone *models.Clone) error {
		if clone.ID == cloneA {
			clones.setStatus(cloneA, models.StatusDeleting)
		}

		return nil
	})

	_, err = svc.CreateSession(ctx, CreateSessionRequest{CloneID: cloneA})
	requireConflict(t, err)

	clones.setStatus(cloneA, models.StatusOK)

	_, err = svc.UpdateSession(ctx, other.ID, UpdateSessionRequest{CloneID: &cloneA})
	requireConflict(t, err)

	sessions := svc.ListSessions(ctx, "")
	require.Len(t, sessions, 1)
	assert.Equal(t, "clone-b", sessions[0].CloneID)
}

func TestSessionCloneTheDiscarderKeepsCanBeAttachedAgain(t *testing.T) {
	ctx := context.Background()

	svc := newStoreTestService(t, filepath.Join(t.TempDir(), "joe_sessions.json"))
	svc.SetCloneDiscarder(func(cloneID string) error { return fmt.Errorf("clone %s is still being created", cloneID) })

	require.NoError(t, svc.AddSessionClone("clone-a"))
	held, err := svc.CreateSession(ctx, CreateSessionRequest{CloneID: "clone-a"})
	require.NoError(t, err)
	require.NoError(t, svc.DeleteSession(ctx, held.ID))

	again, err := svc.CreateSession(ctx, CreateSessionRequest{CloneID: "clone-a"})
	require.NoError(t, err)
	assert.True(t, again.CloneCreated, "the kept clone is still a session clone")
}

func TestDiscardUnusedSessionClone(t *testing.T) {
	ctx := context.Background()
	svc, discarded := newSessionCloneService(t, filepath.Join(t.TempDir(), "joe_sessions.json"))

	require.NoError(t, svc.AddSessionClone("clone-a"))
	require.NoError(t, svc.AddSessionClone("clone-b"))
	_, err := svc.CreateSession(ctx, CreateSessionRequest{CloneID: "clone-a"})
	require.NoError(t, err)

	svc.DiscardUnusedSessionClone("clone-a")
	assert.Empty(t, *discarded, "a session attached to the clone keeps it")

	svc.DiscardUnusedSessionClone("clone-b")
	svc.DiscardUnusedSessionClone("clone-unknown")
	assert.Equal(t, []string{"clone-b"}, *discarded, "only a recorded session clone is discarded")
}

func TestSessionsAttachOnlyToARunningClone(t *testing.T) {
	testCases := []struct {
		status   models.StatusCode
		attaches bool
	}{
		{status: models.StatusCreating}, {status: models.StatusDeleting}, {status: models.StatusFatal},
		{status: models.StatusOK, attaches: true}, {status: models.StatusWarning, attaches: true},
		{status: models.StatusResetting, attaches: true}, {status: "", attaches: true},
	}

	for _, tc := range testCases {
		t.Run(string(tc.status), func(t *testing.T) {
			ctx := context.Background()
			target := "clone-target"
			svc := NewService(newFakeCloneProvider(
				&models.Clone{ID: "clone-home", Status: models.Status{Code: models.StatusOK}},
				&models.Clone{ID: target, Status: models.Status{Code: tc.status}},
			), &fakeExecutor{})

			home, err := svc.CreateSession(ctx, CreateSessionRequest{CloneID: "clone-home"})
			require.NoError(t, err)

			_, createErr := svc.CreateSession(ctx, CreateSessionRequest{CloneID: target})
			_, switchErr := svc.UpdateSession(ctx, home.ID, UpdateSessionRequest{CloneID: &target})

			if tc.attaches {
				require.NoError(t, createErr)
				require.NoError(t, switchErr)

				return
			}

			requireConflict(t, createErr)
			requireConflict(t, switchErr)
		})
	}
}

func TestCheckRoom(t *testing.T) {
	alice := WithCaller(context.Background(), "alice@example.com")
	bob := WithCaller(context.Background(), "bob@example.com")

	svc := newStoreTestService(t, filepath.Join(t.TempDir(), "joe_sessions.json"))
	svc.maxSessions = 1

	require.NoError(t, svc.CheckRoom(alice, ""), "below the cap")

	_, err := svc.CreateSession(alice, CreateSessionRequest{CloneID: "clone-a"})
	require.NoError(t, err)

	require.NoError(t, svc.CheckRoom(alice, ""), "the caller can give up its own session")
	requireConflict(t, svc.CheckRoom(bob, ""))
	requireConflict(t, svc.CheckRoom(context.Background(), "bob@example.com"))
	assert.Len(t, svc.ListSessions(context.Background(), ""), 1, "a check removes nothing")
}
