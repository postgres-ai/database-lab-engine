package cloning

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/moby/moby/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/internal/provision"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/pool"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/resources"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/runners"
	"gitlab.com/postgres-ai/database-lab/v3/internal/telemetry"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/config/global"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const (
	testingCloneState = `
{
  "c5bfsk0hmvjd7kau71jg": {
    "clone": {
      "id": "c5bfsk0hmvjd7kau71jg",
      "snapshot": {
        "id": "east5@snapshot_20211001112229",
        "createdAt": "2021-10-01T11:23:11+00:00",
        "dataStateAt": "2021-10-01T11:22:29+00:00"
      },
      "protected": false,
      "deleteAt": "",
      "createdAt": "2021-10-01T12:25:52+00:00",
      "status": {
        "code": "OK",
        "message": "Clone is ready to accept Postgres connections."
      },
      "db": {
        "connStr": "host=localhost port=6003 user=john dbname=postgres",
        "host": "localhost",
        "port": "6003",
        "username": "john",
        "password": "",
        "db_name": ""
      },
      "metadata": {
        "cloneDiffSize": 0,
        "cloneDiffSizeHR": "",
        "cloningTime": 0.749808646,
        "maxIdleMinutes": 10
      }
    },
    "session": {
      "id": "1",
      "pool": "east5",
      "port": 6003,
      "user": "postgres",
      "socket_host": "/var/lib/dblab/east5/sockets/dblab_clone_6003",
      "ephemeral_user": {
        "name": "john",
        "password": "test",
        "restricted": false,
        "available_db": ""
      },
      "extra_config": {}
    },
    "time_created_at": "2021-10-01T12:25:52.285539333Z",
    "time_started_at": "2021-10-01T12:25:53.03534795Z"
  }
}`
)

func prepareStateFile(data string) (string, error) {
	f, err := os.CreateTemp("", "dblab-clone-state-test-*.json")
	if err != nil {
		return "", err
	}

	if _, err := f.WriteString(data); err != nil {
		return "", err
	}

	return f.Name(), f.Close()
}

func newProvisioner() (*provision.Provisioner, error) {
	return provision.New(context.Background(), &provision.Config{
		PortPool: provision.PortPool{
			From: 1,
			To:   5,
		},
	}, &resources.DB{}, nil, pool.NewPoolManager(&pool.Config{}, runners.NewLocalRunner(false)), "instID", "nwID", "")
}

func TestLoadingSessionState(t *testing.T) {
	t.Run("it shouldn't panic if a state file is absent", func(t *testing.T) {
		s := &Base{}
		err := s.loadSessionState(t.TempDir() + "/absent_session_file.json")
		assert.NoError(t, err)
		assert.Equal(t, 0, s.lenClones())
	})

	t.Run("it loads sessions.json", func(t *testing.T) {
		filepath, err := prepareStateFile(testingCloneState)
		assert.NoError(t, err)

		defer func() { _ = os.Remove(filepath) }()

		s := &Base{}
		err = s.loadSessionState(filepath)
		assert.NoError(t, err)

		t.Run("it should restore valid clone's data", func(t *testing.T) {
			assert.Equal(t, 1, s.lenClones())
			w, ok := s.findWrapper("c5bfsk0hmvjd7kau71jg")
			require.True(t, ok)
			assert.Equal(t, "east5@snapshot_20211001112229", w.Clone.Snapshot.ID)
			assert.Equal(t, "east5", w.Session.Pool)
			assert.Equal(t, uint(6003), w.Session.Port)
		})
	})
}

func TestSavingSessionState(t *testing.T) {
	t.Run("it should save even if a clone list is empty", func(t *testing.T) {
		f, err := os.CreateTemp("", "dblab-clone-state-test-*.json")
		assert.NoError(t, err)
		defer func() { _ = os.Remove(f.Name()) }()

		prov, err := newProvisioner()
		assert.NoError(t, err)

		s := NewBase(&Config{}, &global.Config{}, prov, &telemetry.Agent{}, nil, nil)
		err = s.saveClonesState(f.Name())
		assert.NoError(t, err)

		data, err := os.ReadFile(f.Name())
		assert.NoError(t, err)

		assert.Equal(t, "{}", string(data))
	})
}

func TestSaveAndLoadRoundTrip(t *testing.T) {
	tmpDir := t.TempDir()
	sessionsPath := tmpDir + "/sessions.json"

	prov, err := newProvisioner()
	require.NoError(t, err)

	base := NewBase(&Config{}, &global.Config{}, prov, &telemetry.Agent{}, nil, nil)
	base.setWrapper("clone1", &CloneWrapper{
		Clone: &models.Clone{
			ID:       "clone1",
			Status:   models.Status{Code: models.StatusOK, Message: models.CloneMessageOK},
			Snapshot: &models.Snapshot{ID: "snap1"},
			DB:       models.Database{Username: "testuser", DBName: "testdb", Port: "6000", Host: "localhost"},
		},
	})
	base.setWrapper("clone2", &CloneWrapper{
		Clone: &models.Clone{
			ID:     "clone2",
			Status: models.Status{Code: models.StatusCreating, Message: models.CloneMessageCreating},
		},
	})

	err = base.saveClonesState(sessionsPath)
	require.NoError(t, err)

	restored := &Base{}
	err = restored.loadSessionState(sessionsPath)
	require.NoError(t, err)

	assert.Equal(t, 2, restored.lenClones())

	w1, ok1 := restored.findWrapper("clone1")
	require.True(t, ok1)

	w2, ok2 := restored.findWrapper("clone2")
	require.True(t, ok2)

	assert.Equal(t, "clone1", w1.Clone.ID)
	assert.Equal(t, "snap1", w1.Clone.Snapshot.ID)
	assert.Equal(t, "testuser", w1.Clone.DB.Username)
	assert.Equal(t, models.StatusCreating, w2.Clone.Status.Code)
}

func TestLoadSessionStateInvalidJSON(t *testing.T) {
	testCases := []struct {
		name string
		data string
	}{
		{name: "not json", data: "not valid json"},
		{name: "truncated", data: testingCloneState[:len(testingCloneState)/2]},
		{name: "empty file", data: ""},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			sessionsPath := t.TempDir() + "/sessions.json"
			require.NoError(t, os.WriteFile(sessionsPath, []byte(tc.data), 0600))

			base := &Base{}
			err := base.loadSessionState(sessionsPath)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "failed to decode sessions data")
		})
	}
}

func TestSaveClonesStateIsAtomic(t *testing.T) {
	prov, err := newProvisioner()
	require.NoError(t, err)

	t.Run("it leaves no temporary files after a successful save", func(t *testing.T) {
		tmpDir := t.TempDir()
		sessionsPath := filepath.Join(tmpDir, "sessions.json")

		base := NewBase(&Config{}, &global.Config{}, prov, &telemetry.Agent{}, nil, nil)
		require.NoError(t, base.saveClonesState(sessionsPath))

		entries, err := os.ReadDir(tmpDir)
		require.NoError(t, err)
		require.Len(t, entries, 1)
		assert.Equal(t, "sessions.json", entries[0].Name())
	})

	t.Run("it keeps the previous file when the directory is not writable", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("directory permissions are not enforced for root")
		}

		tmpDir := t.TempDir()
		sessionsPath := filepath.Join(tmpDir, "sessions.json")
		require.NoError(t, os.WriteFile(sessionsPath, []byte(testingCloneState), 0600))
		require.NoError(t, os.Chmod(tmpDir, 0500))

		t.Cleanup(func() { _ = os.Chmod(tmpDir, 0700) })

		base := NewBase(&Config{}, &global.Config{}, prov, &telemetry.Agent{}, nil, nil)
		require.Error(t, base.saveClonesState(sessionsPath))

		data, err := os.ReadFile(sessionsPath)
		require.NoError(t, err)
		assert.Equal(t, testingCloneState, string(data))

		entries, err := os.ReadDir(tmpDir)
		require.NoError(t, err)
		assert.Len(t, entries, 1)
	})

	t.Run("it fails without a partial file when the directory does not exist", func(t *testing.T) {
		tmpDir := t.TempDir()
		sessionsPath := filepath.Join(tmpDir, "missing", "sessions.json")

		base := NewBase(&Config{}, &global.Config{}, prov, &telemetry.Agent{}, nil, nil)
		require.Error(t, base.saveClonesState(sessionsPath))

		entries, err := os.ReadDir(tmpDir)
		require.NoError(t, err)
		assert.Empty(t, entries)
	})
}

func TestSaveClonesStateFilePermissions(t *testing.T) {
	tmpDir := t.TempDir()
	sessionsPath := tmpDir + "/sessions.json"

	prov, err := newProvisioner()
	require.NoError(t, err)

	base := NewBase(&Config{}, &global.Config{}, prov, &telemetry.Agent{}, nil, nil)
	err = base.saveClonesState(sessionsPath)
	require.NoError(t, err)

	info, err := os.Stat(sessionsPath)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0600), info.Mode().Perm())
}

func TestFilterInterruptedOperations(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("API-Version", "1.52")
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/json") {
			_, _ = w.Write([]byte(`{"State":{"Running":true}}`))
		}
	}))
	defer server.Close()

	docker, err := client.New(client.WithHost("tcp://" + server.Listener.Addr().String()))
	require.NoError(t, err)
	defer docker.Close()

	pm := pool.NewPoolManager(&pool.Config{}, runners.NewLocalRunner(false))
	prov, err := provision.New(t.Context(), &provision.Config{PortPool: provision.PortPool{From: 1, To: 5}},
		&resources.DB{}, docker, pm, "instance", "network", "")
	require.NoError(t, err)

	for _, code := range []models.StatusCode{models.StatusDeleting, models.StatusResetting, models.StatusExporting} {
		t.Run(string(code), func(t *testing.T) {
			base := NewBase(&Config{}, &global.Config{}, prov, nil, nil, nil)
			w := startedWrapper("c1", code)
			base.setWrapper("c1", w)
			base.snapshotBox.items[w.Clone.Snapshot.ID] = w.Clone.Snapshot
			base.filterRunningClones(t.Context())
			require.Equal(t, 1, base.lenClones())
			assert.Equal(t, models.StatusWarning, w.Clone.Status.Code)
			require.NoError(t, base.destroyPreChecks("c1", w))
		})
	}
}

func TestFilterKeepsInterruptedCleanup(t *testing.T) {
	w := startedWrapper("c1", models.StatusDeleting)
	w.CleanupPending = true
	w.Clone.DB.Port, w.Clone.DB.ConnStr = "6000", "port=6000"
	id := w.Clone.Snapshot.ID
	base := &Base{
		clones:      map[string]*CloneWrapper{"c1": w},
		snapshotBox: SnapshotBox{items: map[string]*models.Snapshot{id: {ID: id}}},
	}

	base.filterRunningClones(t.Context())
	require.Equal(t, 1, base.lenClones())
	assert.Equal(t, 1, base.GetCloneNumber(id))
	assert.Equal(t, models.StatusFatal, w.Clone.Status.Code)
	assert.Empty(t, w.Clone.DB.Port)
	assert.Empty(t, w.Clone.DB.ConnStr)
	retry, err := base.shouldDestroy(w)
	require.NoError(t, err)
	assert.True(t, retry)
}

func TestFilter(t *testing.T) {
	t.Run("it should filter clones with invalid metadata data", func(t *testing.T) {
		testCases := []struct {
			name      string
			stateData string
		}{
			{name: "absent clone and session", stateData: `{"c5bfsk0hmvjd7kau71jg": {}}`},
			{name: "absent session", stateData: `{"c5bfsk0hmvjd7kau71jg": {"clone": {"id": "c5bfsk0hmvjd7kau71jg"}}}`},
			{name: "absent clone", stateData: `{"c5bfsk0hmvjd7kau71jg": {"session": {"id": "1"}}}`},
			{name: "invalid session status", stateData: `{
  "c5bfsk0hmvjd7kau71jg": {
    "clone": {
      "id": "c5bfsk0hmvjd7kau71jg",
      "status": {
        "code": "FATAL"
      }
    },
    "session": {
      "id": "1"
    }
  }
}`},
		}

		prov, err := newProvisioner()
		assert.NoError(t, err)

		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				filepath, err := prepareStateFile(tc.stateData)
				assert.NoError(t, err)
				defer func() { _ = os.Remove(filepath) }()

				s := NewBase(&Config{}, &global.Config{}, prov, &telemetry.Agent{}, nil, nil)

				s.filterRunningClones(context.Background())
				assert.Equal(t, 0, s.lenClones())
			})
		}
	})
}
