/*
2026 © Postgres.ai
*/

package srv

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/internal/platform"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/runners"
	"gitlab.com/postgres-ai/database-lab/v3/internal/pull"
	srvCfg "gitlab.com/postgres-ai/database-lab/v3/internal/srv/config"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

func newTestPullServer(t *testing.T, token string) *Server {
	t.Helper()

	pl, err := platform.New(context.Background(), platform.Config{}, "test-instance")
	require.NoError(t, err)

	s := &Server{
		Config:   &srvCfg.Config{VerificationToken: token},
		Platform: pl,
	}
	t.Cleanup(s.ClearPullService)

	return s
}

type stubStreamRunner struct {
	mu      sync.Mutex
	calls   [][]string
	handler func(ctx context.Context, name string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error)
}

func (r *stubStreamRunner) RunStream(
	ctx context.Context,
	name string,
	args []string,
	opts runners.StreamOptions,
) (*runners.StreamResult, error) {
	r.mu.Lock()
	r.calls = append(r.calls, append([]string{name}, args...))
	r.mu.Unlock()

	if r.handler != nil {
		return r.handler(ctx, name, args, opts)
	}

	return &runners.StreamResult{}, nil
}

func testPullManifest() models.SnapshotManifest {
	return models.SnapshotManifest{
		GUID:             "9002",
		SnapshotName:     "cloud_pool@snap_02",
		Branch:           "main",
		DataStateAt:      "20261126020000",
		Arch:             "arm64",
		PGMajor:          18,
		PGMinor:          1,
		GlibcVersion:     "2.39",
		CollationVersion: "2.39",
		ZFSFeatures:      []string{"lz4_compress"},
		MaskingPolicySHA: "sha256:policy01",
		MaskedOnly:       true,
		HasBRTSubclones:  false,
		DLEProperties: map[string]string{
			"dle:branch":        "main",
			"dblab:datastateat": "20261126020000",
		},
		AvailableSnapshots: []models.SnapshotEntry{
			{GUID: "9001", SnapshotName: "cloud_pool@snap_01", Creation: 1700000100},
			{GUID: "9002", SnapshotName: "cloud_pool@snap_02", Creation: 1700000200},
		},
	}
}

func TestPullRoutes_ManifestAndRemotes(t *testing.T) {
	s := newTestPullServer(t, "secret")

	manifest := testPullManifest()
	remotes := pull.NewRemoteStore(filepath.Join(t.TempDir(), "remotes.json"))
	s.SetPullService(&PullService{
		Remotes: remotes,
		ManifestProvider: func(_ context.Context, branch string) (models.SnapshotManifest, error) {
			if branch != "main" {
				return models.SnapshotManifest{}, errPullBranchNotFound
			}
			return manifest, nil
		},
	})

	router := s.newRouter()

	t.Run("requires authorization token", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/pull/manifest/main", nil)
		router.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusUnauthorized, rec.Code)
	})

	t.Run("GET /pull/manifest/{branch} returns manifest with available GUIDs", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/pull/manifest/main", nil)
		req.Header.Set("Verification-Token", "secret")
		router.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		var got models.SnapshotManifest
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
		assert.Equal(t, "9002", got.GUID)
		assert.Len(t, got.AvailableSnapshots, 2)
	})

	t.Run("POST, GET, DELETE /pull/remotes lifecycle", func(t *testing.T) {
		body := `{"name":"cloud","url":"https://cloud.example.com:2345","token_env":"CLOUD_TOK"}`
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/pull/remotes", strings.NewReader(body))
		req.Header.Set("Verification-Token", "secret")
		router.ServeHTTP(rec, req)
		require.Equal(t, http.StatusCreated, rec.Code)

		// List remotes.
		rec = httptest.NewRecorder()
		req = httptest.NewRequest(http.MethodGet, "/pull/remotes", nil)
		req.Header.Set("Verification-Token", "secret")
		router.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)
		var list []models.RemoteConfig
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &list))
		require.Len(t, list, 1)
		assert.Equal(t, "cloud", list[0].Name)

		// Delete remote.
		rec = httptest.NewRecorder()
		req = httptest.NewRequest(http.MethodDelete, "/pull/remotes/cloud", nil)
		req.Header.Set("Verification-Token", "secret")
		router.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusNoContent, rec.Code)

		// Deleting again returns 404.
		rec = httptest.NewRecorder()
		req = httptest.NewRequest(http.MethodDelete, "/pull/remotes/cloud", nil)
		req.Header.Set("Verification-Token", "secret")
		router.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusNotFound, rec.Code)
	})
}

func TestPullRoutes_StreamCompatibilityAndIncremental(t *testing.T) {
	s := newTestPullServer(t, "secret")

	manifest := testPullManifest()
	stub := &stubStreamRunner{
		handler: func(_ context.Context, _ string, _ []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
			n, err := io.WriteString(opts.Stdout, "ZFS-STREAM-DATA")
			return &runners.StreamResult{BytesOut: int64(n)}, err
		},
	}

	s.SetPullService(&PullService{
		StreamRunner:  stub,
		RequireMasked: true,
		ManifestProvider: func(_ context.Context, _ string) (models.SnapshotManifest, error) {
			return manifest, nil
		},
	})

	router := s.newRouter()

	compatibleEnv := pull.LocalEnv{
		Arch:             "arm64",
		PGMajor:          18,
		GlibcVersion:     "2.39",
		CollationVersion: "2.39",
		ZFSFeatures:      []string{"lz4_compress"},
		RequireMasked:    true,
	}

	t.Run("streams incremental zfs send -c -i when compatible", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/pull/stream?branch=main&base_guid=9001&target_guid=9002", nil)
		req.Header.Set("Verification-Token", "secret")
		pull.ApplyEnvHeaders(req.Header, compatibleEnv)

		router.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, "ZFS-STREAM-DATA", rec.Body.String())
		assert.Equal(t, "incremental", rec.Header().Get(pull.HeaderPullMode))
		assert.Equal(t, "9002", rec.Header().Get(pull.HeaderSnapshotGUID))

		require.Len(t, stub.calls, 1)
		assert.Equal(t, []string{"zfs", "send", "-c", "-i", "cloud_pool@snap_01", "cloud_pool@snap_02"}, stub.calls[0])
	})

	t.Run("rejects incompatible arch header with 409 before streaming", func(t *testing.T) {
		stub.calls = nil
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/pull/stream?branch=main", nil)
		req.Header.Set("Verification-Token", "secret")
		badArchEnv := compatibleEnv
		badArchEnv.Arch = "amd64"
		pull.ApplyEnvHeaders(req.Header, badArchEnv)

		router.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusConflict, rec.Code)
		assert.Empty(t, stub.calls)

		var report models.CompatibilityReport
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &report))
		assert.False(t, report.Compatible)
		require.Len(t, report.Issues, 1)
		assert.Equal(t, "arch", report.Issues[0].Check)
	})

	t.Run("rejects unmasked snapshot when RequireMasked policy enabled", func(t *testing.T) {
		manifest.MaskedOnly = false
		defer func() { manifest.MaskedOnly = true }()

		stub.calls = nil
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/pull/stream?branch=main", nil)
		req.Header.Set("Verification-Token", "secret")
		pull.ApplyEnvHeaders(req.Header, compatibleEnv)

		router.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusConflict, rec.Code)
		assert.Empty(t, stub.calls)

		var report models.CompatibilityReport
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &report))
		assert.False(t, report.Compatible)
		require.Len(t, report.Issues, 1)
		assert.Equal(t, "masking_provenance", report.Issues[0].Check)
	})

	t.Run("streams resume token with zfs send -t", func(t *testing.T) {
		stub.calls = nil
		token := "1-c6454242b-130-789c636010600002"
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/pull/stream?branch=main&resume_token="+token, nil)
		req.Header.Set("Verification-Token", "secret")
		pull.ApplyEnvHeaders(req.Header, compatibleEnv)

		router.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, "resume", rec.Header().Get(pull.HeaderPullMode))
		require.Len(t, stub.calls, 1)
		assert.Equal(t, []string{"zfs", "send", "-t", token}, stub.calls[0])
	})
}

func TestPullRoutes_SyncEndpoint(t *testing.T) {
	// Upstream cloud server serving manifest + stream using the same HTTP handlers.
	cloudSrv := newTestPullServer(t, "cloud-secret")

	cloudManifest := testPullManifest()
	cloudStub := &stubStreamRunner{
		handler: func(_ context.Context, _ string, _ []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
			n, err := io.WriteString(opts.Stdout, "INCREMENTAL-ZFS-BYTES")
			return &runners.StreamResult{BytesOut: int64(n)}, err
		},
	}
	cloudSrv.SetPullService(&PullService{
		StreamRunner:  cloudStub,
		RequireMasked: true,
		ManifestProvider: func(_ context.Context, _ string) (models.SnapshotManifest, error) {
			return cloudManifest, nil
		},
	})
	ts := httptest.NewServer(cloudSrv.newRouter())
	defer ts.Close()

	// Local DBLab server pulling from cloudSrv via POST /pull/sync.
	localSrv := newTestPullServer(t, "local-secret")

	remotes := pull.NewRemoteStore(filepath.Join(t.TempDir(), "remotes.json"))
	t.Setenv("CLOUD_PULL_TOKEN", "cloud-secret")
	_, err := remotes.AddRemote(models.RemoteConfig{
		Name:     "cloud",
		URL:      ts.URL,
		TokenEnv: "CLOUD_PULL_TOKEN",
	})
	require.NoError(t, err)

	localStub := &stubStreamRunner{
		handler: func(_ context.Context, _ string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
			if len(args) >= 5 && args[0] == "list" && args[4] == "snapshot" {
				_, _ = io.WriteString(opts.Stdout, "9001\tlocal_pool@snap_01\t1700000100\n")
				return &runners.StreamResult{}, nil
			}
			if len(args) >= 5 && args[0] == "get" && args[4] == "receive_resume_token" {
				_, _ = io.WriteString(opts.Stdout, "-\n")
				return &runners.StreamResult{}, nil
			}
			if len(args) >= 1 && args[0] == "receive" {
				data, err := io.ReadAll(opts.Stdin)
				return &runners.StreamResult{BytesIn: int64(len(data))}, err
			}
			return &runners.StreamResult{}, nil
		},
	}

	localEnv := pull.LocalEnv{
		Arch:             "arm64",
		PGMajor:          18,
		PGMinor:          1,
		GlibcVersion:     "2.39",
		CollationVersion: "2.39",
		ZFSFeatures:      []string{"lz4_compress"},
		RequireMasked:    true,
	}

	localSrv.SetPullService(&PullService{
		StreamRunner:  localStub,
		Remotes:       remotes,
		Syncer:        pull.NewSyncer(remotes, localStub, localEnv, "local_pool"),
		LocalEnv:      localEnv,
		RequireMasked: true,
	})

	localRouter := localSrv.newRouter()
	body, err := json.Marshal(models.PullRequest{Remote: "cloud", Branch: "main"})
	require.NoError(t, err)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/pull/sync", bytes.NewReader(body))
	req.Header.Set("Verification-Token", "local-secret")
	localRouter.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var res models.PullResult
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &res))
	assert.Equal(t, models.PullModeIncremental, res.Mode)
	assert.Equal(t, "9001", res.BaseGUID)
	assert.Equal(t, "9002", res.TargetGUID)
	assert.Equal(t, "local_pool@snap_02", res.LocalSnapshot)
	assert.Equal(t, int64(len("INCREMENTAL-ZFS-BYTES")), res.BytesTransferred)
	assert.Equal(t, "dle_pull_cloud", res.HoldTag)
}
