/*
2026 © Postgres.ai
*/

package srv

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/internal/cloning"
	"gitlab.com/postgres-ai/database-lab/v3/internal/joe"
	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/mw"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/client/dblabapi/types"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

// superuserClones answers the superuser check Joe applies to a clone, which needs a running clone; with
// no Docker no clone runs.
type superuserClones struct {
	*cloning.Base
}

func (superuserClones) CloneUserIsSuperuser(context.Context, string) (bool, error) { return true, nil }

// newJoeSessionCloneEnv wires Joe into the compat environment the way NewServer does. Its cloning
// service is real, and with no Docker every clone it creates ends in FATAL.
func newJoeSessionCloneEnv(t *testing.T) (*gitlabCompatEnv, string) {
	t.Helper()

	env := newGitLabCompatEnv(t)
	srv := env.server
	srv.supabaseStateRoot = t.TempDir()
	srv.joeService = newJoeService(superuserClones{srv.Cloning}, &stubJoeExecutor{})
	srv.joeService.SetCloneDiscarder(srv.discardSessionClone)
	srv.Cloning.SetOnCloneDestroyed(srv.onCloneDestroyed)

	path := filepath.Join(t.TempDir(), joeSessionsFileName)
	srv.restoreJoeSessions(path)

	return env, path
}

func storedSessionClones(t *testing.T, path string) []string {
	t.Helper()

	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}

	require.NoError(t, err)

	var file struct {
		SessionClones []string `json:"session_clones"`
	}
	require.NoError(t, json.Unmarshal(data, &file))

	return file.SessionClones
}

func listJoeSessions(t *testing.T, env *gitlabCompatEnv) []joe.Session {
	t.Helper()

	code, _, body := env.rawRequest(t, http.MethodGet, "/joe/sessions", compatSharedToken, nil)
	require.Equal(t, http.StatusOK, code, string(body))

	var sessions []joe.Session
	require.NoError(t, json.Unmarshal(body, &sessions))

	return sessions
}

func TestJoeSessionOnNewClone_LeavesNothingBehindOnFailure(t *testing.T) {
	testCases := []struct {
		name    string
		body    map[string]any
		status  int
		message string
	}{
		{name: "the clone does not start", body: map[string]any{"branch": "main"}, status: http.StatusInternalServerError, message: "did not start"},
		{name: "the branch does not exist", body: map[string]any{"branch": "missing"}, status: http.StatusBadRequest, message: "dataset of the branch"},
		{name: "the branch name is invalid", body: map[string]any{"branch": "bad/name"}, status: http.StatusBadRequest, message: "invalid branch name"},
		{name: "the name is too long", body: map[string]any{"branch": "main", "name": strings.Repeat("n", 256)},
			status: http.StatusBadRequest, message: "name is longer than 255 bytes"},
		{name: "the snapshot does not exist", body: map[string]any{"snapshot_id": "missing-snapshot"},
			status: http.StatusBadRequest, message: "invalid snapshot ID given"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			env, path := newJoeSessionCloneEnv(t)

			code, _, body := env.rawRequest(t, http.MethodPost, "/joe/sessions", compatSharedToken, tc.body)
			require.Equal(t, tc.status, code, string(body))
			assert.Contains(t, string(body), tc.message)

			assert.Empty(t, listJoeSessions(t, env))
			assert.Empty(t, env.server.Cloning.GetCloningState().Clones)
			assert.Empty(t, storedSessionClones(t, path))
		})
	}
}

func TestJoeSessionOnNewClone_RefusedAtTheCapBeforeAnyCloneIsCreated(t *testing.T) {
	env, path := newJoeSessionCloneEnv(t)
	srv := env.server
	srv.joeService.SetSessionLimits(1, 0)

	createRunningClone(t, srv, "user-clone")

	code, _, body := env.rawRequest(t, http.MethodPost, "/joe/sessions", compatSharedToken,
		map[string]any{"clone_id": "user-clone", "user": "alice@example.com"})
	require.Equal(t, http.StatusCreated, code, string(body))

	code, _, body = env.rawRequest(t, http.MethodPost, "/joe/sessions", compatSharedToken, map[string]any{"user": "bob@example.com"})
	require.Equal(t, http.StatusConflict, code, string(body))
	assert.Contains(t, string(body), "limit of 1 joe sessions")

	assert.Len(t, srv.Cloning.GetCloningState().Clones, 1, "the refused request created no clone")
	assert.Empty(t, storedSessionClones(t, path))
}

// createRunningClone creates a clone outside Joe and marks it running, which a clone never gets to
// without Docker.
func createRunningClone(t *testing.T, srv *Server, cloneID string) {
	t.Helper()

	_, err := srv.Cloning.CreateClone(&types.CloneCreateRequest{
		ID:     cloneID,
		Branch: "main",
		DB:     &types.DatabaseRequest{Username: "joe_user", Password: "StrongCompatPassword!2026"},
	})
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		clone, getErr := srv.Cloning.GetClone(cloneID)
		return getErr == nil && clone.Status.Code != models.StatusCreating
	}, 5*time.Second, 10*time.Millisecond)
	require.NoError(t, srv.Cloning.UpdateCloneStatus(cloneID, models.Status{Code: models.StatusOK, Message: models.CloneMessageOK}))
}

func TestJoeSessionBranchSwitch_KeepsTheSessionWhenTheNewCloneFails(t *testing.T) {
	env, path := newJoeSessionCloneEnv(t)
	srv := env.server

	createRunningClone(t, srv, "user-clone")

	code, _, body := env.rawRequest(t, http.MethodPost, "/joe/sessions", compatSharedToken, map[string]any{"clone_id": "user-clone"})
	require.Equal(t, http.StatusCreated, code, string(body))

	var sess joe.Session
	require.NoError(t, json.Unmarshal(body, &sess))
	assert.False(t, sess.CloneCreated)

	code, _, body = env.rawRequest(t, http.MethodPatch, "/joe/sessions/"+sess.ID, compatSharedToken,
		map[string]any{"branch": "main", "name": "renamed"})
	require.Equal(t, http.StatusInternalServerError, code, string(body))

	sessions := listJoeSessions(t, env)
	require.Len(t, sessions, 1)
	assert.Equal(t, "user-clone", sessions[0].CloneID)
	assert.Equal(t, sess.Name, sessions[0].Name)

	clones := srv.Cloning.GetCloningState().Clones
	require.Len(t, clones, 1)
	assert.Equal(t, "user-clone", clones[0].ID)
	assert.Empty(t, storedSessionClones(t, path))
}

func TestJoeSessionBranchSwitch_RefusedBeforeAnyCloneIsCreated(t *testing.T) {
	env, path := newJoeSessionCloneEnv(t)
	srv := env.server
	alice := [2]string{mw.ForwardedUserEmailHeader, "alice@example.com"}
	bob := [2]string{mw.ForwardedUserEmailHeader, "bob@example.com"}

	createRunningClone(t, srv, "user-clone")

	code, _, body := env.rawRequest(t, http.MethodPost, "/joe/sessions", compatSharedToken, map[string]any{"clone_id": "user-clone"}, alice)
	require.Equal(t, http.StatusCreated, code, string(body))

	var sess joe.Session
	require.NoError(t, json.Unmarshal(body, &sess))

	testCases := []struct {
		name   string
		id     string
		caller [2]string
		status int
	}{
		{name: "another user's session", id: sess.ID, caller: bob, status: http.StatusForbidden},
		{name: "a missing session", id: "joe-missing", caller: alice, status: http.StatusNotFound},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			code, _, body := env.rawRequest(t, http.MethodPatch, "/joe/sessions/"+tc.id, compatSharedToken,
				map[string]any{"branch": "main"}, tc.caller)
			require.Equal(t, tc.status, code, string(body))

			clones := srv.Cloning.GetCloningState().Clones
			require.Len(t, clones, 1)
			assert.Equal(t, "user-clone", clones[0].ID)
			assert.Empty(t, storedSessionClones(t, path))
		})
	}

	sessions := listJoeSessions(t, env)
	require.Len(t, sessions, 1)
	assert.Equal(t, "user-clone", sessions[0].CloneID)
}

func TestRestoreJoeSessions_DestroysSessionClonesNoSessionUses(t *testing.T) {
	const stored = `{"version":1,"sessions":[],"session_clones":["joe-clone-interrupted","joe-clone-gone"]}`

	testCases := []struct {
		name       string
		fileName   string
		wantStored []string
	}{
		{name: "the records go with the clones", fileName: joeSessionsFileName},
		// the name leaves no room for the suffix of the temporary file, so every save fails.
		{name: "the sessions file cannot be saved", fileName: strings.Repeat("j", 250),
			wantStored: []string{"joe-clone-interrupted", "joe-clone-gone"}},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			env, sessionsPath := newJoeSessionCloneEnv(t)
			srv := env.server
			path := filepath.Join(filepath.Dir(sessionsPath), tc.fileName)

			_, err := srv.Cloning.CreateClone(&types.CloneCreateRequest{
				ID:     "joe-clone-interrupted",
				Branch: "main",
				DB:     &types.DatabaseRequest{Username: sessionCloneDBUser, Password: "StrongCompatPassword!2026"},
			})
			require.NoError(t, err)

			require.Eventually(t, func() bool {
				clone, getErr := srv.Cloning.GetClone("joe-clone-interrupted")
				return getErr == nil && clone.Status.Code != models.StatusCreating
			}, 5*time.Second, 10*time.Millisecond)

			require.NoError(t, os.WriteFile(path, []byte(stored), 0o600))

			srv.joeService = newJoeService(superuserClones{srv.Cloning}, &stubJoeExecutor{})
			srv.joeService.SetCloneDiscarder(srv.discardSessionClone)
			srv.restoreJoeSessions(path)

			assert.Empty(t, srv.Cloning.GetCloningState().Clones)
			assert.Equal(t, tc.wantStored, storedSessionClones(t, path))
		})
	}
}

func TestDiscardWhenSettled_WaitsUntilTheCloneIsCreated(t *testing.T) {
	env, path := newJoeSessionCloneEnv(t)
	srv := env.server
	const cloneID = "joe-clone-settling"

	createRunningClone(t, srv, cloneID)
	require.NoError(t, srv.joeService.AddSessionClone(cloneID))
	require.NoError(t, srv.Cloning.UpdateCloneStatus(cloneID, models.Status{Code: models.StatusCreating}))

	settled := make(chan struct{})

	go func() {
		srv.discardWhenSettled(cloneID)
		close(settled)
	}()

	assert.Never(t, func() bool {
		_, err := srv.Cloning.GetClone(cloneID)
		return err != nil
	}, 3*sessionClonePollInterval, 50*time.Millisecond, "a clone being created is never destroyed")

	require.NoError(t, srv.Cloning.UpdateCloneStatus(cloneID, models.Status{Code: models.StatusOK}))

	select {
	case <-settled:
	case <-time.After(5 * time.Second):
		t.Fatal("discardWhenSettled did not return once the clone was created")
	}

	require.Eventually(t, func() bool {
		_, err := srv.Cloning.GetClone(cloneID)
		return err != nil
	}, 5*time.Second, 10*time.Millisecond)
	assert.Empty(t, storedSessionClones(t, path))
}

func TestJoeSessionOnAnExistingClone_RefusesOneThatDoesNotRun(t *testing.T) {
	for _, status := range []models.StatusCode{models.StatusCreating, models.StatusDeleting, models.StatusFatal} {
		t.Run(string(status), func(t *testing.T) {
			env, _ := newJoeSessionCloneEnv(t)
			srv := env.server
			// the engine's own superuser check, which cannot connect to a clone that does not run.
			srv.joeService = newJoeService(srv.Cloning, &stubJoeExecutor{})
			const cloneID = "joe-clone-stopped"

			createRunningClone(t, srv, cloneID)
			require.NoError(t, srv.Cloning.UpdateCloneStatus(cloneID, models.Status{Code: status}))

			code, _, body := env.rawRequest(t, http.MethodPost, "/joe/sessions", compatSharedToken, map[string]any{"clone_id": cloneID})
			require.Equal(t, http.StatusConflict, code, string(body))
			assert.Contains(t, string(body), "a session needs a running clone")
		})
	}
}

func TestDiscardSessionClone_KeepsACloneBeingCreated(t *testing.T) {
	env, path := newJoeSessionCloneEnv(t)
	srv := env.server
	const cloneID = "joe-clone-creating"

	createRunningClone(t, srv, cloneID)
	require.NoError(t, srv.joeService.AddSessionClone(cloneID))
	require.NoError(t, srv.Cloning.UpdateCloneStatus(cloneID, models.Status{Code: models.StatusCreating}))

	srv.joeService.DiscardUnusedSessionClone(cloneID)

	_, err := srv.Cloning.GetClone(cloneID)
	require.NoError(t, err)
	assert.Equal(t, []string{cloneID}, storedSessionClones(t, path))

	code, _, body := env.rawRequest(t, http.MethodPost, "/joe/sessions", compatSharedToken, map[string]any{"clone_id": cloneID})
	require.Equal(t, http.StatusConflict, code, string(body))
	assert.Contains(t, string(body), "a session needs a running clone")

	require.NoError(t, srv.Cloning.UpdateCloneStatus(cloneID, models.Status{Code: models.StatusOK}))

	code, _, body = env.rawRequest(t, http.MethodPost, "/joe/sessions", compatSharedToken, map[string]any{"clone_id": cloneID})
	require.Equal(t, http.StatusCreated, code, string(body))

	var sess joe.Session
	require.NoError(t, json.Unmarshal(body, &sess))
	assert.True(t, sess.CloneCreated, "the kept clone is still a session clone")
}

func TestShutdown_SavesJoeSessionActivity(t *testing.T) {
	env, path := newJoeSessionCloneEnv(t)
	srv := env.server

	createRunningClone(t, srv, "user-clone")

	code, _, body := env.rawRequest(t, http.MethodPost, "/joe/sessions", compatSharedToken, map[string]any{"clone_id": "user-clone"})
	require.Equal(t, http.StatusCreated, code, string(body))

	var sess joe.Session
	require.NoError(t, json.Unmarshal(body, &sess))

	code, _, body = env.rawRequest(t, http.MethodPost, "/joe/explain", compatSharedToken,
		map[string]any{"session_id": sess.ID, "query": "select 1"})
	require.Equal(t, http.StatusOK, code, string(body))

	historyCount := func() int {
		data, err := os.ReadFile(path)
		require.NoError(t, err)

		var file struct {
			Sessions []struct {
				HistoryCount int `json:"history_count"`
			} `json:"sessions"`
		}
		require.NoError(t, json.Unmarshal(data, &file))
		require.Len(t, file.Sessions, 1)

		return file.Sessions[0].HistoryCount
	}

	require.Zero(t, historyCount(), "a command does not write the sessions file")

	srv.httpSrv = &http.Server{}
	require.NoError(t, srv.Shutdown(context.Background()))
	assert.Equal(t, 1, historyCount())
}
