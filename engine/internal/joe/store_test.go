/*
2026 © Postgres.ai
*/

package joe

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

func newStoreTestService(t *testing.T, path string) *Service {
	t.Helper()

	svc := NewService(newFakeCloneProvider(
		&models.Clone{ID: "clone-a", Branch: "main"},
		&models.Clone{ID: "clone-b", Branch: "feature"},
	), &fakeExecutor{})

	_, err := svc.RestoreSessions(path)
	require.NoError(t, err)

	return svc
}

func readStoredSessions(t *testing.T, path string) map[string]storedSession {
	t.Helper()

	data, err := os.ReadFile(path)
	require.NoError(t, err)

	var file sessionsFile
	require.NoError(t, json.Unmarshal(data, &file))
	require.Equal(t, sessionsFileVersion, file.Version)

	sessions := make(map[string]storedSession, len(file.Sessions))
	for _, st := range file.Sessions {
		sessions[st.ID] = st
	}

	return sessions
}

func writeStoredSessions(t *testing.T, path string, sessions ...storedSession) {
	t.Helper()

	data, err := json.Marshal(sessionsFile{Version: sessionsFileVersion, Sessions: sessions})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0o600))
}

func TestSessionStoreWritesEveryChangeAndRestoresIt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "joe_sessions.json")
	svc := newStoreTestService(t, path)
	alice := WithCaller(context.Background(), "alice@example.com")

	_, err := os.Stat(path)
	require.ErrorIs(t, err, os.ErrNotExist, "restoring from no file writes nothing")

	kept, err := svc.CreateSession(alice, CreateSessionRequest{CloneID: "clone-a", Name: "kept"})
	require.NoError(t, err)
	removed, err := svc.CreateSession(alice, CreateSessionRequest{CloneID: "clone-a"})
	require.NoError(t, err)
	assert.Len(t, readStoredSessions(t, path), 2)

	cloneB := "clone-b"
	_, err = svc.UpdateSession(alice, kept.ID, UpdateSessionRequest{CloneID: &cloneB})
	require.NoError(t, err)
	assert.Equal(t, "clone-b", readStoredSessions(t, path)[kept.ID].CloneID)
	assert.Equal(t, "feature", readStoredSessions(t, path)[kept.ID].Branch)

	require.NoError(t, svc.DeleteSession(alice, removed.ID))
	assert.NotContains(t, readStoredSessions(t, path), removed.ID)

	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(sessionsFileMode), info.Mode().Perm())

	restarted := NewService(newFakeCloneProvider(&models.Clone{ID: "clone-b", Branch: "feature"}), &fakeExecutor{})
	report, err := restarted.RestoreSessions(path)
	require.NoError(t, err)
	assert.Equal(t, RestoreReport{Restored: 1}, report)

	got, err := restarted.GetSession(alice, kept.ID)
	require.NoError(t, err)
	assert.Equal(t, "alice@example.com", got.User)
	assert.Equal(t, "kept", got.Name)
	assert.Equal(t, "clone-b", got.CloneID)
	assert.Equal(t, "feature", got.Branch)
	assert.True(t, kept.CreatedAt.Equal(got.CreatedAt))
}

func TestSessionStoreLeavesOutSessionsOfRemovedClones(t *testing.T) {
	path := filepath.Join(t.TempDir(), "joe_sessions.json")
	now := time.Now().UTC()
	writeStoredSessions(t, path,
		storedSession{ID: "joe-live", User: "alice@example.com", CloneID: "clone-a", CreatedAt: now, LastActiveAt: now},
		storedSession{ID: "joe-gone", User: "alice@example.com", CloneID: "clone-destroyed", CreatedAt: now, LastActiveAt: now},
	)

	svc := NewService(newFakeCloneProvider(&models.Clone{ID: "clone-a"}), &fakeExecutor{})
	report, err := svc.RestoreSessions(path)
	require.NoError(t, err)
	assert.Equal(t, RestoreReport{Restored: 1, Dropped: 1}, report)

	assert.Len(t, svc.ListSessions(context.Background(), ""), 1)
	assert.Equal(t, []string{"joe-live"}, mapKeys(readStoredSessions(t, path)))
}

func TestSessionStoreMovesAnUnreadableFileAside(t *testing.T) {
	testCases := []struct {
		name          string
		content       string
		wantUntracked []string
	}{
		{name: "not json", content: "{not json"},
		{name: "another version", content: `{"version":2,"sessions":[{"id":"joe-x","clone_id":"clone-a"}],` +
			`"session_clones":["clone-a","clone-gone"]}`, wantUntracked: []string{"clone-a"}},
		{name: "a session that does not decode", content: `{"version":1,"sessions":[{"id":7}],"session_clones":["clone-a"]}`,
			wantUntracked: []string{"clone-a"}},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "joe_sessions.json")
			require.NoError(t, os.WriteFile(path, []byte(tc.content), 0o600))

			svc := NewService(newFakeCloneProvider(&models.Clone{ID: "clone-a"}), &fakeExecutor{})
			report, err := svc.RestoreSessions(path)
			require.NoError(t, err)
			assert.True(t, strings.HasPrefix(report.SetAside, path+unreadableSuffix+"."), report.SetAside)
			require.Error(t, report.ReadErr)
			assert.Zero(t, report.Restored)
			assert.Equal(t, tc.wantUntracked, report.Untracked)
			assert.Empty(t, report.Unused, "an untracked clone is not destroyed")

			aside, err := os.ReadFile(report.SetAside)
			require.NoError(t, err)
			assert.Equal(t, tc.content, string(aside))
			assert.Empty(t, readStoredSessions(t, path))
		})
	}
}

func TestSessionStoreKeepsEverySetAsideFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "joe_sessions.json")
	asides := make(map[string]string)

	for _, content := range []string{"{first", "{second"} {
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))

		svc := NewService(newFakeCloneProvider(), &fakeExecutor{})
		svc.nowFn = func() time.Time { return time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC) }

		report, err := svc.RestoreSessions(path)
		require.NoError(t, err)
		asides[report.SetAside] = content
	}

	require.Len(t, asides, 2, "the second file set aside in the same second gets a name of its own")

	for aside, content := range asides {
		data, err := os.ReadFile(aside)
		require.NoError(t, err)
		assert.Equal(t, content, string(data))
	}
}

func TestSessionStoreLeavesAFileItCannotTakeOverInPlace(t *testing.T) {
	testCases := []struct {
		name    string
		prepare func(t *testing.T, dir string) string
		wantErr string
	}{
		{
			name: "a file it cannot read",
			// a directory at the path makes the read fail with something other than a missing file.
			prepare: func(t *testing.T, dir string) string {
				path := filepath.Join(dir, "joe_sessions.json")
				require.NoError(t, os.Mkdir(path, 0o700))

				return path
			},
			wantErr: "failed to read joe sessions file",
		},
		{
			name: "a file it cannot move aside",
			// the name leaves no room for the suffix of the set-aside name.
			prepare: func(t *testing.T, dir string) string {
				path := filepath.Join(dir, strings.Repeat("j", 240))
				require.NoError(t, os.WriteFile(path, []byte("{not json"), 0o600))

				return path
			},
			wantErr: "failed to move unreadable joe sessions file aside",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			path := tc.prepare(t, t.TempDir())
			before, err := os.Lstat(path)
			require.NoError(t, err)

			svc := NewService(newFakeCloneProvider(&models.Clone{ID: "clone-a"}), &fakeExecutor{})
			report, err := svc.RestoreSessions(path)
			require.ErrorContains(t, err, tc.wantErr)
			assert.Equal(t, RestoreReport{}, report)

			_, err = svc.CreateSession(context.Background(), CreateSessionRequest{CloneID: "clone-a"})
			require.NoError(t, err, "the service keeps sessions in memory")

			var modelErr *models.Error
			require.ErrorAs(t, svc.AddSessionClone("joe-clone-new"), &modelErr, "a clone it could not record is never created")
			assert.Equal(t, models.ErrCodeInternal, modelErr.Code)
			assert.Empty(t, svc.sessionClones)

			after, err := os.Lstat(path)
			require.NoError(t, err)
			assert.True(t, os.SameFile(before, after), "the path is not moved")
			assert.Equal(t, before.ModTime(), after.ModTime(), "the path is not written")
		})
	}
}

func TestAddSessionCloneRefusesARecordTheDirectoryDidNotSync(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("directory permissions are not enforced for root")
	}

	dir := filepath.Join(t.TempDir(), "meta")
	require.NoError(t, os.Mkdir(dir, 0o700))

	svc := newStoreTestService(t, filepath.Join(dir, "joe_sessions.json"))

	// without read permission the rename succeeds, but the directory cannot be opened to sync it.
	require.NoError(t, os.Chmod(dir, 0o300))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	_, err := svc.CreateSession(context.Background(), CreateSessionRequest{CloneID: "clone-a"})
	require.NoError(t, err, "a session change the file already holds is kept")

	var modelErr *models.Error
	require.ErrorAs(t, svc.AddSessionClone("joe-clone-new"), &modelErr)
	assert.Equal(t, models.ErrCodeInternal, modelErr.Code)
	assert.NotContains(t, svc.sessionClones, "joe-clone-new", "no clone is created on a record a crash can take back")
}

func TestSessionStoreKeepsMemoryUnchangedWhenTheFileCannotBeWritten(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "meta")
	require.NoError(t, os.Mkdir(dir, 0o700))

	svc := newStoreTestService(t, filepath.Join(dir, "joe_sessions.json"))
	svc.maxSessions = 1
	ctx := context.Background()

	existing, err := svc.CreateSession(ctx, CreateSessionRequest{CloneID: "clone-a", Name: "existing"})
	require.NoError(t, err)

	require.NoError(t, os.RemoveAll(dir))

	var modelErr *models.Error

	t.Run("create keeps the session it would have evicted", func(t *testing.T) {
		_, err := svc.CreateSession(ctx, CreateSessionRequest{CloneID: "clone-b"})
		require.ErrorAs(t, err, &modelErr)
		assert.Equal(t, models.ErrCodeInternal, modelErr.Code)
		assert.Equal(t, "failed to save joe sessions", modelErr.Message)

		sessions := svc.ListSessions(ctx, "")
		require.Len(t, sessions, 1)
		assert.Equal(t, existing.ID, sessions[0].ID)
	})

	t.Run("update leaves the session as it was", func(t *testing.T) {
		name := "renamed"
		cloneB := "clone-b"
		_, err := svc.UpdateSession(ctx, existing.ID, UpdateSessionRequest{Name: &name, CloneID: &cloneB})
		require.ErrorAs(t, err, &modelErr)

		got, err := svc.GetSession(ctx, existing.ID)
		require.NoError(t, err)
		assert.Equal(t, "existing", got.Name)
		assert.Equal(t, "clone-a", got.CloneID)
	})

	t.Run("delete keeps the session", func(t *testing.T) {
		require.ErrorAs(t, svc.DeleteSession(ctx, existing.ID), &modelErr)

		_, err := svc.GetSession(ctx, existing.ID)
		require.NoError(t, err)
	})
}

func TestSessionStoreForgetCloneAndFlush(t *testing.T) {
	path := filepath.Join(t.TempDir(), "joe_sessions.json")
	svc := newStoreTestService(t, path)
	ctx := context.Background()

	onA1, err := svc.CreateSession(ctx, CreateSessionRequest{CloneID: "clone-a"})
	require.NoError(t, err)
	_, err = svc.CreateSession(ctx, CreateSessionRequest{CloneID: "clone-a"})
	require.NoError(t, err)
	onB, err := svc.CreateSession(ctx, CreateSessionRequest{CloneID: "clone-b"})
	require.NoError(t, err)

	_, err = svc.Explain(ctx, ExplainRequest{SessionID: onA1.ID, Query: "select 1"})
	require.NoError(t, err)
	_, err = svc.Explain(ctx, ExplainRequest{SessionID: onB.ID, Query: "select 1"})
	require.NoError(t, err)
	assert.Zero(t, readStoredSessions(t, path)[onB.ID].HistoryCount, "a command is not written on its own")

	require.NoError(t, svc.ForgetClone("clone-a"))
	assert.Len(t, svc.ListSessions(ctx, ""), 1)
	assert.Equal(t, []string{onB.ID}, mapKeys(readStoredSessions(t, path)))

	require.NoError(t, svc.ForgetClone("clone-without-sessions"))

	require.NoError(t, svc.Flush())
	assert.Equal(t, 1, readStoredSessions(t, path)[onB.ID].HistoryCount)
}

func TestSessionStoreOffKeepsSessionsInMemory(t *testing.T) {
	svc := NewService(newFakeCloneProvider(&models.Clone{ID: "clone-a"}), &fakeExecutor{})
	ctx := context.Background()

	_, err := svc.CreateSession(ctx, CreateSessionRequest{CloneID: "clone-a"})
	require.NoError(t, err)
	require.NoError(t, svc.Flush())
	assert.Len(t, svc.ListSessions(ctx, ""), 1)

	require.NoError(t, svc.ForgetClone("clone-a"))
	assert.Empty(t, svc.ListSessions(ctx, ""))
}

func mapKeys(m map[string]storedSession) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}

	return keys
}
