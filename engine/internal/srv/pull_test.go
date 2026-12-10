/*
2026 © Postgres.ai
*/

package srv

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/internal/governance"
	"gitlab.com/postgres-ai/database-lab/v3/internal/platform"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/pool"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/resources"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/runners"
	"gitlab.com/postgres-ai/database-lab/v3/internal/pull"
	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval"
	retrievalConfig "gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/config"
	srvCfg "gitlab.com/postgres-ai/database-lab/v3/internal/srv/config"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/config/global"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const testPullPolicySHA = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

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
	return withUnsetGetDefault(name, args, opts, func(opts runners.StreamOptions) (*runners.StreamResult, error) {
		return r.runStream(ctx, name, args, opts)
	})
}

func (r *stubStreamRunner) runStream(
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

type fakePullFSManager struct {
	pool.FSManager
	poolObj   *resources.Pool
	branches  map[string]string
	repo      *models.Repo
	snapshots []resources.Snapshot
	refreshes int
}

func (f *fakePullFSManager) SnapshotList() []resources.Snapshot { return f.snapshots }

func (f *fakePullFSManager) RefreshSnapshotList() {
	f.refreshes++
}

func (f *fakePullFSManager) Pool() *resources.Pool {
	return f.poolObj
}

func (f *fakePullFSManager) ListBranches() (map[string]string, error) {
	return f.branches, nil
}

func (f *fakePullFSManager) GetRepo() (*models.Repo, error) {
	return f.repo, nil
}

func testPullManifest() models.SnapshotManifest {
	return models.SnapshotManifest{
		GUID:             "9002",
		SnapshotName:     "cloud_pool/dataset_1@snap_02",
		Branch:           "main",
		DataStateAt:      "20261126020000",
		Arch:             "arm64",
		PGMajor:          18,
		PGMinor:          1,
		GlibcVersion:     "2.39",
		CollationVersion: "2.39",
		ZFSFeatures:      []string{"lz4_compress"},
		MaskingPolicySHA: testPullPolicySHA,
		MaskedOnly:       true,
		HasBRTSubclones:  false,
		DLEProperties: map[string]string{
			"dle:branch":             "main",
			"dle:masking_policy_sha": testPullPolicySHA,
			"dblab:datastateat":      "20261126020000",
		},
		AvailableSnapshots: []models.SnapshotEntry{
			{GUID: "9001", SnapshotName: "cloud_pool/dataset_1@snap_01", Creation: 1700000100},
			{GUID: "9002", SnapshotName: "cloud_pool/dataset_1@snap_02", Creation: 1700000200},
		},
	}
}

func TestPullRoutes_AdminAuthEnforcedOnAllEndpoints(t *testing.T) {
	// Mock Platform API that would accept a personal token on regular Authorized routes.
	platformSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"personal":true,"email":"dev@example.com"}`)
	}))
	defer platformSrv.Close()

	pl, err := platform.New(context.Background(), platform.Config{
		URL:                 platformSrv.URL,
		EnablePersonalToken: true,
	}, "test-instance")
	require.NoError(t, err)

	s := &Server{
		Config:   &srvCfg.Config{VerificationToken: "admin-secret"},
		Platform: pl,
	}
	t.Cleanup(s.ClearPullService)

	remotes := pull.NewRemoteStore(filepath.Join(t.TempDir(), "remotes.json"))
	s.SetPullService(&PullService{
		Remotes:      remotes,
		StreamRunner: &stubStreamRunner{},
		ManifestProvider: func(_ context.Context, _ string) (models.SnapshotManifest, error) {
			return testPullManifest(), nil
		},
	})

	router := s.newRouter()

	endpoints := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/pull/manifest/main", ""},
		{http.MethodGet, "/pull/stream?branch=main", ""},
		{http.MethodGet, "/pull/remotes", ""},
		{http.MethodPost, "/pull/remotes", `{"name":"c","url":"https://cloud.example.com"}`},
		{http.MethodDelete, "/pull/remotes/c", ""},
		{http.MethodPost, "/pull/sync", `{"remote":"c","branch":"main"}`},
		{http.MethodPost, "/pull/push", `{"remote":"c","branch":"main","dry_run":true}`},
		{http.MethodPost, "/pull/push-plan", `{"branch":"main","arch":"arm64","pg_major":18}`},
		{http.MethodPost, "/pull/receive?branch=main&dry_run=true", ""},
	}

	for _, ep := range endpoints {
		t.Run("rejects personal token on "+ep.method+" "+ep.path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(ep.method, ep.path, strings.NewReader(ep.body))
			req.Header.Set("Verification-Token", "personal-user-token")
			router.ServeHTTP(rec, req)

			assert.Equal(t, http.StatusUnauthorized, rec.Code)
			assert.Contains(t, rec.Body.String(), "personal tokens are not accepted")
		})

		t.Run("rejects missing token on "+ep.method+" "+ep.path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(ep.method, ep.path, strings.NewReader(ep.body))
			router.ServeHTTP(rec, req)

			assert.Equal(t, http.StatusUnauthorized, rec.Code)
		})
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

	t.Run("POST /pull/remotes rejects arbitrary token_env and metadata/loopback URLs with 400", func(t *testing.T) {
		badPayloads := []string{
			`{"name":"leak1","url":"https://cloud.example.com:2345","token_env":"PGPASSWORD"}`,
			`{"name":"leak2","url":"https://cloud.example.com:2345","token_env":"AWS_SECRET_ACCESS_KEY"}`,
			`{"name":"ssrf1","url":"http://169.254.169.254/latest/meta-data"}`,
			`{"name":"ssrf2","url":"http://127.0.0.1:2345"}`,
			`{"name":"ssrf3","url":"http://metadata.google.internal"}`,
		}

		for _, body := range badPayloads {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/pull/remotes", strings.NewReader(body))
			req.Header.Set("Verification-Token", "secret")
			router.ServeHTTP(rec, req)
			assert.Equal(t, http.StatusBadRequest, rec.Code, "expected 400 for payload %s", body)
		}
	})

	t.Run("POST, GET, DELETE /pull/remotes lifecycle with DBLAB_REMOTE_* token_env", func(t *testing.T) {
		body := `{"name":"cloud","url":"https://cloud.example.com:2345","token_env":"DBLAB_REMOTE_CLOUD_TOKEN"}`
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

func TestPullRoutes_StreamCompatibilityIncrementalAndResumeGuards(t *testing.T) {
	s := newTestPullServer(t, "secret")

	manifest := testPullManifest()
	stub := &stubStreamRunner{
		handler: func(_ context.Context, _ string, _ []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
			n, err := io.WriteString(opts.Stdout, "ZFS-STREAM-DATA")
			return &runners.StreamResult{BytesOut: int64(n)}, err
		},
	}

	s.SetPullService(&PullService{
		StreamRunner:             stub,
		RequireMasked:            true,
		AllowedMaskingPolicySHAs: []string{testPullPolicySHA},
		ManifestProvider: func(_ context.Context, _ string) (models.SnapshotManifest, error) {
			return manifest, nil
		},
	})

	router := s.newRouter()

	compatibleEnv := pull.LocalEnv{
		Arch:                     "arm64",
		PGMajor:                  18,
		GlibcVersion:             "2.39",
		CollationVersion:         "2.39",
		ZFSFeatures:              []string{"lz4_compress"},
		RequireMasked:            true,
		AllowedMaskingPolicySHAs: []string{testPullPolicySHA},
	}

	t.Run("streams incremental zfs send -c -I by default when compatible", func(t *testing.T) {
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
		assert.Equal(t, []string{"zfs", "send", "-c", "-I", "cloud_pool/dataset_1@snap_01", "cloud_pool/dataset_1@snap_02"}, stub.calls[0])
	})

	t.Run("supports intermediaries=false for zfs send -c -i", func(t *testing.T) {
		stub.calls = nil
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/pull/stream?branch=main&base_guid=9001&target_guid=9002&intermediaries=false", nil)
		req.Header.Set("Verification-Token", "secret")
		pull.ApplyEnvHeaders(req.Header, compatibleEnv)

		router.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)
		require.Len(t, stub.calls, 1)
		assert.Equal(t, []string{"zfs", "send", "-c", "-i", "cloud_pool/dataset_1@snap_01", "cloud_pool/dataset_1@snap_02"}, stub.calls[0])
	})

	t.Run("rejects stream without branch query parameter", func(t *testing.T) {
		stub.calls = nil
		tok, err := pull.EncodeResumeToken(pull.ResumeTokenInfo{
			ToName: "cloud_pool/dataset_1@snap_02",
			ToGUID: "9002",
		})
		require.NoError(t, err)

		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/pull/stream?resume_token="+tok, nil)
		req.Header.Set("Verification-Token", "secret")
		router.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusBadRequest, rec.Code)
		assert.Empty(t, stub.calls)
	})

	t.Run("rejects resume_token targeting unauthorized dataset with 403 before zfs send", func(t *testing.T) {
		stub.calls = nil
		evilTok, err := pull.EncodeResumeToken(pull.ResumeTokenInfo{
			ToName: "secret_pool/unmasked@snap_secret",
			ToGUID: "9999",
		})
		require.NoError(t, err)

		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/pull/stream?branch=main&resume_token="+evilTok, nil)
		req.Header.Set("Verification-Token", "secret")
		pull.ApplyEnvHeaders(req.Header, compatibleEnv)

		router.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusForbidden, rec.Code)
		assert.Empty(t, stub.calls)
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

	t.Run("streams authorized resume token with zfs send -t", func(t *testing.T) {
		stub.calls = nil
		token, err := pull.EncodeResumeToken(pull.ResumeTokenInfo{
			ToName: "cloud_pool/dataset_1@snap_02",
			ToGUID: "9002",
		})
		require.NoError(t, err)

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

func TestResolvePullManifest_DefaultMetadataPopulation(t *testing.T) {
	s := newTestPullServer(t, "secret")

	// Prepare a fake PGDATA directory with PG_VERSION=18.
	mountDir := t.TempDir()
	dataDir := filepath.Join(mountDir, "dataset_1", "data")
	require.NoError(t, os.MkdirAll(dataDir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(dataDir, "PG_VERSION"), []byte("18\n"), 0o600))

	fakePool := &resources.Pool{
		Name:        "dblab_pool/dataset_1",
		MountDir:    mountDir,
		PoolDirName: "dataset_1",
		DataSubDir:  "data",
	}

	repo := models.NewRepo()
	repo.Branches["main"] = "dblab_pool/dataset_1@snap_02"
	fakeFSM := &fakePullFSManager{
		poolObj:  fakePool,
		branches: map[string]string{"main": "dblab_pool/dataset_1@snap_02"},
		repo:     repo,
	}

	stub := &stubStreamRunner{
		handler: func(_ context.Context, name string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
			if name == "zpool" && isZFSGet(args, "all") {
				_, _ = io.WriteString(opts.Stdout, zfsGetPairs(zfsTarget(args), "feature@lz4_compress\tactive\nfeature@bookmarks\tenabled\n"))
				return &runners.StreamResult{}, nil
			}
			if name == "zfs" && isZFSList(args, "snapshot") {
				_, _ = io.WriteString(opts.Stdout, "9001\tdblab_pool/dataset_1/branch/feature@snap_01\t1700000100\n9002\tdblab_pool/dataset_1@snap_02\t1700000200\n")
				return &runners.StreamResult{}, nil
			}
			if name == "zfs" && isZFSGet(args, "origin") && slices.Contains(args, "-r") {
				_, _ = io.WriteString(opts.Stdout,
					zfsGetRow("dblab_pool/dataset_1/branch/feature", "origin", "dblab_pool/dataset_1@snap_02"))
				return &runners.StreamResult{}, nil
			}
			if name == "zfs" && isZFSGet(args, "guid") {
				_, _ = io.WriteString(opts.Stdout, zfsGetRow(zfsTarget(args), "guid", "9002"))
				return &runners.StreamResult{}, nil
			}
			if name == "zfs" && isZFSGet(args, "all") {
				props := strings.Join([]string{
					"dle:branch\tmain",
					"dle:masked_only\ttrue",
					"dle:masking_policy_sha\t" + testPullPolicySHA,
					"dle:pg_minor\t2",
					"dblab:datastateat\t20261126020000",
				}, "\n")
				_, _ = io.WriteString(opts.Stdout, zfsGetPairs(zfsTarget(args), props))
				return &runners.StreamResult{}, nil
			}
			if name == "zfs" && isZFSGet(args, "clones") {
				_, _ = io.WriteString(opts.Stdout, zfsGetRow(zfsTarget(args), "clones", "-"))
				return &runners.StreamResult{}, nil
			}
			return &runners.StreamResult{}, nil
		},
	}

	svc := &PullService{
		StreamRunner: stub,
		FSManager:    fakeFSM,
		DockerImage:  "postgresai/extended-postgres:18-0.8.0-glibc239",
	}

	manifest, err := s.resolvePullManifest(context.Background(), svc, "main")
	require.NoError(t, err)
	assert.Equal(t, "9002", manifest.GUID)
	assert.Equal(t, 18, manifest.PGMajor)
	assert.Equal(t, 2, manifest.PGMinor)
	assert.Equal(t, "2.39", manifest.GlibcVersion)
	assert.Equal(t, "2.39", manifest.CollationVersion)
	assert.Equal(t, []string{"lz4_compress"}, manifest.ZFSFeatures)
	assert.False(t, manifest.MaskedOnly)
	assert.Empty(t, manifest.MaskingPolicySHA)
	assert.NotContains(t, manifest.DLEProperties, "dle:masked_only")
	assert.NotContains(t, manifest.DLEProperties, "dle:masking_policy_sha")
	assert.False(t, manifest.HasBRTSubclones)
	require.Len(t, manifest.AvailableSnapshots, 2)
	selected := pull.SelectSnapshotEntry(manifest, manifest.AvailableSnapshots[0])
	assert.Equal(t, "dblab_pool/dataset_1@snap_02", selected.OriginSnapshot)
	assert.Equal(t, time.Unix(1700000100, 0).UTC().Format(time.RFC3339), manifest.AvailableSnapshots[0].DataStateAt)
	assert.Equal(t, time.Unix(1700000200, 0).UTC().Format(time.RFC3339), manifest.AvailableSnapshots[1].DataStateAt)

	require.NoError(t, s.StampLocalMaskedSnapshot("dblab_pool/dataset_1@snap_02", "main", testPullPolicySHA))
	manifest, err = s.resolvePullManifest(context.Background(), svc, "main")
	require.NoError(t, err)
	assert.True(t, manifest.MaskedOnly)
	assert.Equal(t, models.NormalizeMaskingPolicySHA(testPullPolicySHA), manifest.MaskingPolicySHA)
	require.Len(t, manifest.AvailableSnapshots, 2)
	require.NotNil(t, manifest.AvailableSnapshots[0].MaskedOnly)
	require.NotNil(t, manifest.AvailableSnapshots[1].MaskedOnly)
	assert.False(t, *manifest.AvailableSnapshots[0].MaskedOnly)
	assert.True(t, *manifest.AvailableSnapshots[1].MaskedOnly)

	// Missing branch returns errPullBranchNotFound.
	_, err = s.resolvePullManifest(context.Background(), svc, "nonexistent")
	require.ErrorIs(t, err, errPullBranchNotFound)

	// Default remotes path is in engine meta dir, never inside the dataset mount dir.
	assert.True(t, strings.HasSuffix(defaultPullRemotesPath(), filepath.Join("meta", "remotes.json")))
}

func TestPullRoutes_BackgroundHoldCleanup(t *testing.T) {
	s := newTestPullServer(t, "secret")
	expiredTS := time.Now().Add(-10 * 24 * time.Hour).Unix()

	var released bool
	stub := &stubStreamRunner{
		handler: func(_ context.Context, _ string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
			if isZFSList(args, "snapshot") {
				_, _ = io.WriteString(opts.Stdout, "9001\tlocal_pool/dataset_1@snap_old\t1700000100\n")
				return &runners.StreamResult{}, nil
			}
			if len(args) >= 1 && args[0] == "holds" {
				_, _ = io.WriteString(opts.Stdout, "local_pool/dataset_1@snap_old\tdle_pull_cloud\t"+
					strings.TrimSpace(time.Unix(expiredTS, 0).Format("1136239445"))+"\n")
				// Use actual unix timestamp string.
				opts.Stdout.(*bytes.Buffer).Reset()
				_, _ = io.WriteString(opts.Stdout, "local_pool/dataset_1@snap_old\tdle_pull_cloud\t1600000000\n")
				return &runners.StreamResult{}, nil
			}
			if len(args) >= 3 && args[0] == "release" && args[1] == "dle_pull_cloud" {
				released = true
			}
			return &runners.StreamResult{}, nil
		},
	}

	s.SetPullService(&PullService{
		StreamRunner:        stub,
		PoolName:            "local_pool/dataset_1",
		HoldTTL:             24 * time.Hour,
		HoldCleanupInterval: 10 * time.Millisecond,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()

	s.runPullHoldCleanup(ctx)
	assert.True(t, released)
}

func TestPullRoutes_DefaultServiceAndSyncErrors(t *testing.T) {
	s := newTestPullServer(t, "secret")
	svc := s.getPullService()
	require.NotNil(t, svc)
	require.NotNil(t, svc.Remotes)
	require.NotNil(t, svc.Syncer)

	router := s.newRouter()

	// Without any configured storage pools, target_dataset fails closed with 400.
	bodyUnconfigured, err := json.Marshal(models.PullRequest{Remote: "missing-remote", Branch: "main", TargetDataset: "rpool/ROOT/ubuntu"})
	require.NoError(t, err)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/pull/sync", bytes.NewReader(bodyUnconfigured))
	req.Header.Set("Verification-Token", "secret")
	router.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	// Configure a DBLab pool root.
	svc.PoolName = "pool/dataset_1"

	// Arbitrary host pool dataset (e.g. rpool/ROOT/ubuntu) or prefix-spoofed pool is rejected with 400.
	for _, badTarget := range []string{"rpool/ROOT/ubuntu", "pool_evil/dataset_1", "pool"} {
		badBody, err := json.Marshal(models.PullRequest{Remote: "missing-remote", Branch: "main", TargetDataset: badTarget})
		require.NoError(t, err)
		rec = httptest.NewRecorder()
		req = httptest.NewRequest(http.MethodPost, "/pull/sync", bytes.NewReader(badBody))
		req.Header.Set("Verification-Token", "secret")
		router.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusBadRequest, rec.Code, "expected 400 for target_dataset=%s", badTarget)
	}

	// Sync against unknown remote with a valid child dataset under configured pool reaches remote lookup and returns 404.
	body, err := json.Marshal(models.PullRequest{Remote: "missing-remote", Branch: "main", TargetDataset: "pool/dataset_2"})
	require.NoError(t, err)

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/pull/sync", bytes.NewReader(body))
	req.Header.Set("Verification-Token", "secret")
	router.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusNotFound, rec.Code)
}

func TestPullStream_EnforcesGovernanceRequireMaskedForPullOnStreamedSnapshot(t *testing.T) {
	s := newTestPullServer(t, "secret")
	s.governancePolicyPath = filepath.Join(t.TempDir(), "governance_policy.json")

	manifest := testPullManifest()
	stub := &stubStreamRunner{
		handler: func(_ context.Context, _ string, _ []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
			n, err := io.WriteString(opts.Stdout, "ZFS-STREAM")
			return &runners.StreamResult{BytesOut: int64(n)}, err
		},
	}

	s.SetPullService(&PullService{
		StreamRunner: stub,
		ManifestProvider: func(_ context.Context, _ string) (models.SnapshotManifest, error) {
			return manifest, nil
		},
	})

	// Enable requireMaskedForPull via live governance policy (even when PullService.RequireMasked is false).
	gov := s.getGovernance()
	_, err := gov.policy.Set(models.QuotaPolicy{RequireMaskedForPull: true})
	require.NoError(t, err)

	// Stamp snap_02 (GUID 9002) as masked, but leave snap_01 (GUID 9001) UNSTAMPED/unmasked.
	_, err = gov.stamper.Stamp(
		governance.KindSnapshot, "cloud_pool/dataset_1@snap_02", "",
		models.Provenance{SnapshotID: "cloud_pool/dataset_1@snap_02", Masked: true},
	)
	require.NoError(t, err)

	router := s.newRouter()

	compatibleEnv := pull.LocalEnv{
		Arch:             "arm64",
		PGMajor:          18,
		GlibcVersion:     "2.39",
		CollationVersion: "2.39",
		ZFSFeatures:      []string{"lz4_compress"},
	}

	// Pulling the stamped masked head snapshot (9002) succeeds.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/pull/stream?branch=main&target_guid=9002", nil)
	req.Header.Set("Verification-Token", "secret")
	pull.ApplyEnvHeaders(req.Header, compatibleEnv)
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Len(t, stub.calls, 1)

	// Requesting an older unmasked snapshot (target_guid=9001) on the same branch is rejected with 403!
	stub.calls = nil
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/pull/stream?branch=main&target_guid=9001", nil)
	req.Header.Set("Verification-Token", "secret")
	pull.ApplyEnvHeaders(req.Header, compatibleEnv)
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	assert.Empty(t, stub.calls)

	assertPolicyDenialBody(t, rec.Body.Bytes())

	var decision governance.Decision
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &decision))
	assert.False(t, decision.Allowed)
	assert.Equal(t, governance.RuleMaskedForPull, decision.Rule)

	// Resume token targeting the unmasked snapshot (snap_01) is also rejected with 403!
	unmaskedTok, err := pull.EncodeResumeToken(pull.ResumeTokenInfo{
		ToName: "cloud_pool/dataset_1@snap_01",
		ToGUID: "9001",
	})
	require.NoError(t, err)

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/pull/stream?branch=main&resume_token="+unmaskedTok, nil)
	req.Header.Set("Verification-Token", "secret")
	pull.ApplyEnvHeaders(req.Header, compatibleEnv)
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	assertPolicyDenialBody(t, rec.Body.Bytes())
	assert.Empty(t, stub.calls)

	// an incremental stream to the masked head carries no intermediate snapshot the policy has not seen.
	stub.calls = nil
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/pull/stream?branch=main&target_guid=9002&base_guid=9001", nil)
	req.Header.Set("Verification-Token", "secret")
	pull.ApplyEnvHeaders(req.Header, compatibleEnv)
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Len(t, stub.calls, 1)
	assert.Contains(t, stub.calls[0], "-i")
	assert.NotContains(t, stub.calls[0], "-I")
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
		StreamRunner:             cloudStub,
		RequireMasked:            true,
		AllowedMaskingPolicySHAs: []string{testPullPolicySHA},
		ManifestProvider: func(_ context.Context, _ string) (models.SnapshotManifest, error) {
			return cloudManifest, nil
		},
	})
	ts := httptest.NewServer(cloudSrv.newRouter())
	defer ts.Close()

	// Local DBLab server pulling from cloudSrv via POST /pull/sync.
	localSrv := newTestPullServer(t, "local-secret")

	remotes := pull.NewRemoteStore(filepath.Join(t.TempDir(), "remotes.json"))
	remotes.AllowLoopback = true
	t.Setenv("DBLAB_REMOTE_CLOUD_TOKEN", "cloud-secret")
	_, err := remotes.AddRemote(models.RemoteConfig{
		Name:     "cloud",
		URL:      ts.URL,
		TokenEnv: "DBLAB_REMOTE_CLOUD_TOKEN",
	})
	require.NoError(t, err)

	snaps := &fakeSnapshots{
		rows:     []pull.LocalSnapshot{{GUID: "9001", Name: "local_pool/dataset_1@snap_01", Creation: 1700000100}},
		arriving: [][]pull.LocalSnapshot{{{GUID: "9002", Name: "local_pool/dataset_1@snap_02", Creation: 1700000200}}},
	}

	localStub := &stubStreamRunner{
		handler: snaps.wrap(func(_ context.Context, _ string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
			if isZFSGet(args, "dle:branch,dle:received") {
				_, _ = io.WriteString(opts.Stdout,
					zfsGetRow("local_pool/dataset_1@snap_01", "dle:branch", "main")+
						zfsGetRow("local_pool/dataset_1@snap_01", "dle:received", "true"))
				return &runners.StreamResult{}, nil
			}
			if isZFSGet(args, "receive_resume_token") {
				_, _ = io.WriteString(opts.Stdout, zfsGetRow(zfsTarget(args), "receive_resume_token", "-"))
				return &runners.StreamResult{}, nil
			}
			if len(args) >= 1 && args[0] == "receive" {
				data, err := io.ReadAll(opts.Stdin)
				return &runners.StreamResult{BytesIn: int64(len(data))}, err
			}
			return &runners.StreamResult{}, nil
		}),
	}

	localEnv := pull.LocalEnv{
		Arch:                     "arm64",
		PGMajor:                  18,
		PGMinor:                  1,
		GlibcVersion:             "2.39",
		CollationVersion:         "2.39",
		ZFSFeatures:              []string{"lz4_compress"},
		RequireMasked:            true,
		AllowedMaskingPolicySHAs: []string{testPullPolicySHA},
	}

	localSrv.SetPullService(&PullService{
		StreamRunner:  localStub,
		Remotes:       remotes,
		Syncer:        pull.NewSyncer(remotes, localStub, localEnv, "local_pool/dataset_1"),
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
	assert.Equal(t, "local_pool/dataset_1@snap_02", res.LocalSnapshot)
	assert.Equal(t, int64(len("INCREMENTAL-ZFS-BYTES")), res.BytesTransferred)
	assert.Equal(t, "dle_pull_cloud", res.HoldTag)
}

func TestPullRoutes_SyncResumeEndedBeforeHead(t *testing.T) {
	const target = "local_pool/dataset_1"

	manifest := testPullManifest()

	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/pull/manifest/") {
			_ = json.NewEncoder(w).Encode(manifest)
			return
		}

		_, _ = io.WriteString(w, "RESUMED-STREAM")
	}))
	defer remote.Close()

	remotes := pull.NewRemoteStore(filepath.Join(t.TempDir(), "remotes.json"))
	remotes.AllowLoopback = true
	_, err := remotes.AddRemote(models.RemoteConfig{Name: "cloud", URL: remote.URL})
	require.NoError(t, err)

	consumedTok, err := pull.EncodeResumeToken(pull.ResumeTokenInfo{ToName: "cloud_pool/dataset_1@snap_01", ToGUID: "9001"})
	require.NoError(t, err)

	localEnv := pull.LocalEnv{Arch: "arm64", PGMajor: 18, PGMinor: 1, GlibcVersion: "2.39", CollationVersion: "2.39", ZFSFeatures: []string{"lz4_compress"}}

	body, err := json.Marshal(models.PullRequest{Remote: "cloud", Branch: "main"})
	require.NoError(t, err)

	// outcome is what both API versions say about the pull, read from where each of them puts it.
	type outcome struct {
		code, message, localSnapshot string
		resumed                      bool
	}

	testCases := []struct {
		name string
		path string
		read func(t *testing.T, raw []byte) outcome
	}{
		{name: "4.x route", path: "/pull/sync", read: func(t *testing.T, raw []byte) outcome {
			var resp models.PullIncompleteError
			require.NoError(t, json.Unmarshal(raw, &resp))
			require.NotNil(t, resp.Result)

			return outcome{code: resp.Code, message: resp.Message, localSnapshot: resp.Result.LocalSnapshot, resumed: resp.Result.Resumed}
		}},
		{name: "v5 route", path: "/api/v5/pull/sync", read: func(t *testing.T, raw []byte) outcome {
			var env struct {
				OK       bool `json:"ok"`
				ExitCode int  `json:"exitCode"`
				Error    struct {
					Message string `json:"message"`
					Details struct {
						SourceCode string            `json:"sourceCode"`
						Result     models.PullResult `json:"result"`
					} `json:"details"`
				} `json:"error"`
			}
			require.NoError(t, json.Unmarshal(raw, &env))
			assert.False(t, env.OK)
			assert.Equal(t, 1, env.ExitCode)

			details := env.Error.Details

			return outcome{code: details.SourceCode, message: env.Error.Message, localSnapshot: details.Result.LocalSnapshot, resumed: details.Result.Resumed}
		}},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			snaps := &fakeSnapshots{arriving: [][]pull.LocalSnapshot{{{GUID: "9001", Name: target + "@snap_01", Creation: 1700000100}}}}

			stub := &stubStreamRunner{
				handler: snaps.wrap(func(_ context.Context, _ string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
					if isZFSGet(args, "receive_resume_token") {
						_, _ = io.WriteString(opts.Stdout, zfsGetRow(zfsTarget(args), "receive_resume_token", consumedTok))
					}

					return &runners.StreamResult{}, nil
				}),
			}

			srv := newTestPullServer(t, "local-secret")
			srv.SetPullService(&PullService{StreamRunner: stub, Remotes: remotes, Syncer: pull.NewSyncer(remotes, stub, localEnv, target), LocalEnv: localEnv})

			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, tc.path, bytes.NewReader(body))
			req.Header.Set("Verification-Token", "local-secret")
			req.Header.Set("Content-Type", "application/json")
			srv.newRouter().ServeHTTP(rec, req)

			require.Equal(t, http.StatusBadGateway, rec.Code, rec.Body.String())

			got := tc.read(t, rec.Body.Bytes())
			assert.Equal(t, models.PullCodeResumeEndedBeforeHead, got.code)
			assert.Contains(t, got.message, "pull again")
			assert.Equal(t, target+"@snap_01", got.localSnapshot)
			assert.True(t, got.resumed)
			assert.NotContains(t, rec.Body.String(), "resume_token")
			assert.NotContains(t, rec.Body.String(), consumedTok)
			assert.Equal(t, []string{target + "@snap_01"}, snaps.received)
		})
	}
}

func TestPullRoutes_PushPlanAndReceive(t *testing.T) {
	serverEnv := pull.LocalEnv{
		Arch:                     "arm64",
		PGMajor:                  18,
		PGMinor:                  1,
		GlibcVersion:             "2.39",
		CollationVersion:         "2.39",
		ZFSFeatures:              []string{"lz4_compress", "bookmarks"},
		RequireMasked:            true,
		AllowedMaskingPolicySHAs: []string{testPullPolicySHA},
	}

	newPushServer := func(t *testing.T, stub *stubStreamRunner) (*Server, http.Handler) {
		t.Helper()
		s := newTestPullServer(t, "admin-secret")
		s.governancePolicyPath = filepath.Join(t.TempDir(), "governance_policy.json")
		s.SetPullService(&PullService{
			StreamRunner:             stub,
			PoolName:                 "cloud_pool/dataset_1",
			LocalEnv:                 serverEnv,
			RequireMasked:            true,
			AllowedMaskingPolicySHAs: []string{testPullPolicySHA},
		})
		return s, s.newRouter()
	}

	t.Run("POST /pull/push-plan returns dry-run compatibility plan without invoking zfs receive", func(t *testing.T) {
		stub := &stubStreamRunner{}
		_, router := newPushServer(t, stub)

		body, err := json.Marshal(models.PushPlanRequest{
			Branch:           "agent-feature",
			TargetDataset:    "cloud_pool/dataset_1",
			Arch:             "arm64",
			PGMajor:          18,
			PGMinor:          1,
			GlibcVersion:     "2.39",
			CollationVersion: "2.39",
			ZFSFeatures:      []string{"lz4_compress"},
			MaskedOnly:       true,
			MaskingPolicySHA: testPullPolicySHA,
		})
		require.NoError(t, err)

		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/pull/push-plan", bytes.NewReader(body))
		req.Header.Set("Verification-Token", "admin-secret")
		req.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var res models.PushReceiveResult
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &res))
		assert.True(t, res.DryRun)
		assert.True(t, res.Compatible)
		assert.Equal(t, "agent-feature", res.Branch)
		assert.Equal(t, "cloud_pool/dataset_1", res.Dataset)
		assert.Equal(t, int64(0), res.BytesReceived)

		for _, c := range stub.calls {
			require.GreaterOrEqual(t, len(c), 2)
			assert.Equal(t, "zfs", c[0])
			assert.Contains(t, []string{"list", "get"}, c[1], "push-plan dry run may only invoke read-only zfs list/get, got: %v", c)
		}
	})

	t.Run("POST /pull/push-plan rejects incompatible arch/PG/ZFS with 409", func(t *testing.T) {
		stub := &stubStreamRunner{}
		_, router := newPushServer(t, stub)

		body, err := json.Marshal(models.PushPlanRequest{
			Branch:           "agent-feature",
			Arch:             "amd64",
			PGMajor:          17,
			GlibcVersion:     "2.36",
			CollationVersion: "2.36",
			ZFSFeatures:      []string{"unsupported_feat"},
			MaskedOnly:       true,
			MaskingPolicySHA: testPullPolicySHA,
		})
		require.NoError(t, err)

		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/pull/push-plan", bytes.NewReader(body))
		req.Header.Set("Verification-Token", "admin-secret")
		router.ServeHTTP(rec, req)

		require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
		var res models.PushReceiveResult
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &res))
		assert.False(t, res.Compatible)
		assert.GreaterOrEqual(t, len(res.Compatibility.Issues), 3)
		assert.Empty(t, stub.calls)
	})

	t.Run("POST /pull/receive streams request body directly into zfs receive -s -u and applies dle metadata", func(t *testing.T) {
		var receivedPayload string
		var appliedSets []string

		snaps := &fakeSnapshots{
			rows:     []pull.LocalSnapshot{{GUID: "100", Name: "cloud_pool/dataset_1@snap_prev"}},
			arriving: [][]pull.LocalSnapshot{{{GUID: "101", Name: "cloud_pool/dataset_1@snap_pushed"}}},
		}

		stub := &stubStreamRunner{
			handler: snaps.wrap(func(_ context.Context, _ string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
				if len(args) >= 1 && args[0] == "receive" {
					data, err := io.ReadAll(opts.Stdin)
					receivedPayload = string(data)
					return &runners.StreamResult{BytesIn: int64(len(data))}, err
				}
				if isZFSGet(args, "dle:branch,dle:received") {
					_, _ = io.WriteString(opts.Stdout,
						zfsGetRow("cloud_pool/dataset_1@snap_prev", "dle:branch", "agent-feature")+
							zfsGetRow("cloud_pool/dataset_1@snap_prev", "dle:received", "true"))
					return &runners.StreamResult{}, nil
				}
				if len(args) >= 3 && args[0] == "set" {
					appliedSets = append(appliedSets, args[1]+" "+args[2])
				}
				return &runners.StreamResult{}, nil
			}),
		}

		_, router := newPushServer(t, stub)

		streamPayload := "50GB-AGENT-PROCESSED-ZFS-STREAM"
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(
			http.MethodPost,
			"/pull/receive?branch=agent-feature&target_dataset=cloud_pool/dataset_1",
			strings.NewReader(streamPayload),
		)
		req.Header.Set("Verification-Token", "admin-secret")
		req.Header.Set("Content-Type", "application/octet-stream")
		req.Header.Set(pull.HeaderArch, "arm64")
		req.Header.Set(pull.HeaderPGMajor, "18")
		req.Header.Set(pull.HeaderPGMinor, "1")
		req.Header.Set(pull.HeaderGlibcVersion, "2.39")
		req.Header.Set(pull.HeaderCollationVersion, "2.39")
		req.Header.Set(pull.HeaderZFSFeatures, "lz4_compress")
		req.Header.Set(pull.HeaderMaskedOnly, "true")
		req.Header.Set(pull.HeaderMaskingPolicySHA, testPullPolicySHA)
		req.Header.Set(pull.HeaderSnapshotName, "local_pool/dataset_1@snap_pushed")
		req.Header.Set(pull.HeaderDataStateAt, "20261126150000")
		req.Header.Set(pull.HeaderDLEProperties, `{"dle:message":"pushed-from-laptop"}`)

		router.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var res models.PushReceiveResult
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &res))
		assert.Equal(t, "agent-feature", res.Branch)
		assert.Equal(t, "cloud_pool/dataset_1", res.Dataset)
		assert.Equal(t, "cloud_pool/dataset_1@snap_pushed", res.Snapshot)
		assert.Equal(t, int64(len(streamPayload)), res.BytesReceived)
		assert.False(t, res.Resumed)
		assert.False(t, res.DryRun)
		assert.True(t, res.Compatible)
		assert.Equal(t, streamPayload, receivedPayload)

		joinedSets := strings.Join(appliedSets, "\n")
		assert.Contains(t, joinedSets, "dle:branch=agent-feature cloud_pool/dataset_1@snap_pushed")
		assert.Contains(t, joinedSets, "dle:message=pushed-from-laptop cloud_pool/dataset_1@snap_pushed")
		assert.Contains(t, joinedSets, "dle:branch=- cloud_pool/dataset_1@snap_prev")
	})

	t.Run("POST /pull/receive?dry_run=true returns plan without invoking zfs receive", func(t *testing.T) {
		stub := &stubStreamRunner{}
		_, router := newPushServer(t, stub)

		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/pull/receive?branch=agent-feature&dry_run=true", nil)
		req.Header.Set("Verification-Token", "admin-secret")
		req.Header.Set(pull.HeaderArch, "arm64")
		req.Header.Set(pull.HeaderPGMajor, "18")
		req.Header.Set(pull.HeaderGlibcVersion, "2.39")
		req.Header.Set(pull.HeaderCollationVersion, "2.39")
		req.Header.Set(pull.HeaderMaskedOnly, "true")
		req.Header.Set(pull.HeaderMaskingPolicySHA, testPullPolicySHA)

		router.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		var res models.PushReceiveResult
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &res))
		assert.True(t, res.DryRun)
		assert.True(t, res.Compatible)

		for _, c := range stub.calls {
			require.GreaterOrEqual(t, len(c), 2)
			assert.Equal(t, "zfs", c[0])
			assert.Contains(t, []string{"list", "get"}, c[1], "dry run may only read ZFS metadata: %v", c)
		}
	})

	t.Run("rejects path traversal, foreign pool, bare pool root, and invalid branch with 400", func(t *testing.T) {
		stub := &stubStreamRunner{}
		_, router := newPushServer(t, stub)

		badCases := []string{
			"/pull/receive?branch=main&target_dataset=rpool/ROOT/ubuntu",
			"/pull/receive?branch=main&target_dataset=cloud_pool_evil/dataset_1",
			"/pull/receive?branch=main&target_dataset=cloud_pool/../rpool/dataset_1",
			"/pull/receive?branch=main&target_dataset=cloud_pool/a..b",
			"/pull/receive?branch=main&target_dataset=cloud_pool",
			"/pull/receive?branch=../escape&target_dataset=cloud_pool/dataset_1",
		}

		for _, urlPath := range badCases {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, urlPath, strings.NewReader("bytes"))
			req.Header.Set("Verification-Token", "admin-secret")
			req.Header.Set(pull.HeaderArch, "arm64")
			req.Header.Set(pull.HeaderPGMajor, "18")
			req.Header.Set(pull.HeaderMaskedOnly, "true")
			req.Header.Set(pull.HeaderMaskingPolicySHA, testPullPolicySHA)
			router.ServeHTTP(rec, req)

			assert.Equal(t, http.StatusBadRequest, rec.Code, "expected 400 for %s, got %d: %s", urlPath, rec.Code, rec.Body.String())
		}

		assert.Empty(t, stub.calls)
	})

	t.Run("rejects unauthorized XDR resume_token targeting foreign dataset with 403", func(t *testing.T) {
		stub := &stubStreamRunner{}
		_, router := newPushServer(t, stub)

		evilTok, err := pull.EncodeResumeToken(pull.ResumeTokenInfo{
			ToName: "rpool/other@snap_1",
			ToGUID: "5555",
		})
		require.NoError(t, err)

		rec := httptest.NewRecorder()
		req := httptest.NewRequest(
			http.MethodPost,
			"/pull/receive?branch=agent-feature&target_dataset=cloud_pool/dataset_1&resume_token="+evilTok,
			strings.NewReader("partial"),
		)
		req.Header.Set("Verification-Token", "admin-secret")
		req.Header.Set(pull.HeaderArch, "arm64")
		req.Header.Set(pull.HeaderPGMajor, "18")
		req.Header.Set(pull.HeaderGlibcVersion, "2.39")
		req.Header.Set(pull.HeaderCollationVersion, "2.39")
		req.Header.Set(pull.HeaderMaskedOnly, "true")
		req.Header.Set(pull.HeaderMaskingPolicySHA, testPullPolicySHA)

		router.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		for _, c := range stub.calls {
			if len(c) > 1 {
				assert.NotEqual(t, "receive", c[1], "zfs receive must not be invoked on unauthorized resume token")
			}
		}
	})

	t.Run("enforces live governance RequireMaskedForPull policy on push with 403", func(t *testing.T) {
		stub := &stubStreamRunner{}
		s := newTestPullServer(t, "admin-secret")
		s.governancePolicyPath = filepath.Join(t.TempDir(), "governance_policy.json")
		s.SetPullService(&PullService{
			StreamRunner: stub,
			PoolName:     "cloud_pool/dataset_1",
			LocalEnv: pull.LocalEnv{
				Arch:             "arm64",
				PGMajor:          18,
				GlibcVersion:     "2.39",
				CollationVersion: "2.39",
			},
			// Even if PullService.RequireMasked is false, live governance policy must block unmasked push!
			RequireMasked: false,
		})

		gov := s.getGovernance()
		_, err := gov.policy.Set(models.QuotaPolicy{RequireMaskedForPull: true})
		require.NoError(t, err)

		router := s.newRouter()

		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/pull/receive?branch=main", strings.NewReader("raw-stream"))
		req.Header.Set("Verification-Token", "admin-secret")
		req.Header.Set(pull.HeaderArch, "arm64")
		req.Header.Set(pull.HeaderPGMajor, "18")
		req.Header.Set(pull.HeaderGlibcVersion, "2.39")
		req.Header.Set(pull.HeaderCollationVersion, "2.39")
		req.Header.Set(pull.HeaderMaskedOnly, "false")

		router.ServeHTTP(rec, req)
		require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		assert.Empty(t, stub.calls)

		assertPolicyDenialBody(t, rec.Body.Bytes())

		var decision governance.Decision
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &decision))
		assert.False(t, decision.Allowed)
		assert.Equal(t, governance.RuleMaskedForPull, decision.Rule)
	})

	t.Run("partial receive failure preserves resume_token, bytes_received, dataset, and message in JSON response", func(t *testing.T) {
		resumableTok, err := pull.EncodeResumeToken(pull.ResumeTokenInfo{
			ToName: "cloud_pool/dataset_1@snap_partial",
			ToGUID: "9099",
		})
		require.NoError(t, err)

		token := "-"
		stub := &stubStreamRunner{
			handler: func(_ context.Context, _ string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
				if len(args) >= 1 && args[0] == "receive" {
					token = resumableTok
					return &runners.StreamResult{BytesIn: 4096}, io.ErrUnexpectedEOF
				}
				if isZFSGet(args, "receive_resume_token") {
					_, _ = io.WriteString(opts.Stdout, zfsGetRow(zfsTarget(args), "receive_resume_token", token))
					return &runners.StreamResult{}, nil
				}
				return &runners.StreamResult{}, nil
			},
		}

		_, router := newPushServer(t, stub)

		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/pull/receive?branch=agent-feature", strings.NewReader("partial-zfs-bytes"))
		req.Header.Set("Verification-Token", "admin-secret")
		req.Header.Set("Content-Type", "application/octet-stream")
		req.Header.Set(pull.HeaderArch, "arm64")
		req.Header.Set(pull.HeaderPGMajor, "18")
		req.Header.Set(pull.HeaderGlibcVersion, "2.39")
		req.Header.Set(pull.HeaderCollationVersion, "2.39")
		req.Header.Set(pull.HeaderMaskedOnly, "true")
		req.Header.Set(pull.HeaderMaskingPolicySHA, testPullPolicySHA)
		req.Header.Set(pull.HeaderSnapshotName, "local_pool/dataset_1@snap_partial")

		router.ServeHTTP(rec, req)
		require.Equal(t, http.StatusBadGateway, rec.Code, rec.Body.String())

		var errResp models.PushReceiveError
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
		assert.Equal(t, resumableTok, errResp.ResumeToken)
		assert.Equal(t, int64(4096), errResp.BytesReceived)
		assert.Equal(t, "cloud_pool/dataset_1", errResp.Dataset)
		assert.Equal(t, "agent-feature", errResp.Branch)
		assert.Contains(t, errResp.Message, "receive_resume_token")

		// A different fresh stream must never pick up the token left by the first request.
		rec = httptest.NewRecorder()
		fresh := httptest.NewRequest(http.MethodPost, req.URL.String(), strings.NewReader("different-stream"))
		fresh.Header = req.Header.Clone()
		router.ServeHTTP(rec, fresh)
		require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), models.PullCodePartialReceiveExists)
		assert.NotContains(t, rec.Body.String(), resumableTok)
	})

	t.Run("a resumed receive that does not reach the pushed snapshot never returns the token it consumed", func(t *testing.T) {
		const target = "cloud_pool/dataset_1"

		consumedTok, err := pull.EncodeResumeToken(pull.ResumeTokenInfo{ToName: "local_pool/dataset_1@mid_01", ToGUID: "401"})
		require.NoError(t, err)

		testCases := []struct {
			name     string
			arriving pull.LocalSnapshot
			status   int
			code     string
			snapshot string
			message  string
		}{
			{name: "the stream ended at an older snapshot", arriving: pull.LocalSnapshot{GUID: "401", Name: target + "@mid_01"},
				status: http.StatusBadGateway, code: models.PullCodeResumeEndedBeforeHead, snapshot: target + "@mid_01", message: "push again"},
			{name: "the stream brought another snapshot", arriving: pull.LocalSnapshot{GUID: "402", Name: target + "@other"},
				status: http.StatusBadRequest, code: string(models.ErrCodeBadRequest), message: "did not add snapshot"},
		}

		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				snaps := &fakeSnapshots{arriving: [][]pull.LocalSnapshot{{tc.arriving}}}

				stub := &stubStreamRunner{
					handler: snaps.wrap(func(_ context.Context, _ string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
						if isZFSGet(args, "receive_resume_token") {
							_, _ = io.WriteString(opts.Stdout, zfsGetRow(zfsTarget(args), "receive_resume_token", consumedTok))
						}

						return &runners.StreamResult{}, nil
					}),
				}

				_, router := newPushServer(t, stub)

				rec := httptest.NewRecorder()
				req := httptest.NewRequest(
					http.MethodPost,
					"/pull/receive?branch=agent-feature&target_dataset="+target+"&resume_token="+consumedTok,
					strings.NewReader("RESUMED-STREAM"),
				)
				req.Header.Set("Verification-Token", "admin-secret")
				req.Header.Set(pull.HeaderArch, "arm64")
				req.Header.Set(pull.HeaderPGMajor, "18")
				req.Header.Set(pull.HeaderGlibcVersion, "2.39")
				req.Header.Set(pull.HeaderCollationVersion, "2.39")
				req.Header.Set(pull.HeaderMaskedOnly, "true")
				req.Header.Set(pull.HeaderMaskingPolicySHA, testPullPolicySHA)
				req.Header.Set(pull.HeaderSnapshotName, "local_pool/dataset_1@agent_01")

				router.ServeHTTP(rec, req)
				require.Equal(t, tc.status, rec.Code, rec.Body.String())

				var errResp models.PushReceiveError
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
				assert.Equal(t, tc.code, errResp.Code)
				assert.Equal(t, tc.snapshot, errResp.Snapshot)
				assert.Contains(t, errResp.Message, tc.message)
				assert.NotContains(t, rec.Body.String(), "resume_token")
				assert.NotContains(t, rec.Body.String(), consumedTok)
				assert.Equal(t, []string{tc.arriving.Name}, snaps.received)
			})
		}
	})

	t.Run("POST /api/v5/pull/receive accepts application/octet-stream without 415", func(t *testing.T) {
		var receivedPayload string
		snaps := &fakeSnapshots{arriving: [][]pull.LocalSnapshot{{{GUID: "101", Name: "cloud_pool/dataset_1@snap_v5"}}}}

		stub := &stubStreamRunner{
			handler: snaps.wrap(func(_ context.Context, _ string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
				if len(args) >= 1 && args[0] == "receive" {
					data, err := io.ReadAll(opts.Stdin)
					receivedPayload = string(data)
					return &runners.StreamResult{BytesIn: int64(len(data))}, err
				}
				return &runners.StreamResult{}, nil
			}),
		}

		_, router := newPushServer(t, stub)

		payload := "V5-BRIDGED-BINARY-ZFS-STREAM"
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(
			http.MethodPost,
			"/api/v5/pull/receive?branch=agent-feature&target_dataset=cloud_pool/dataset_1",
			strings.NewReader(payload),
		)
		req.Header.Set("Verification-Token", "admin-secret")
		req.Header.Set("Content-Type", "application/octet-stream")
		req.Header.Set(pull.HeaderArch, "arm64")
		req.Header.Set(pull.HeaderPGMajor, "18")
		req.Header.Set(pull.HeaderGlibcVersion, "2.39")
		req.Header.Set(pull.HeaderCollationVersion, "2.39")
		req.Header.Set(pull.HeaderMaskedOnly, "true")
		req.Header.Set(pull.HeaderMaskingPolicySHA, testPullPolicySHA)
		req.Header.Set(pull.HeaderSnapshotName, "local_pool/dataset_1@snap_v5")

		router.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Equal(t, payload, receivedPayload)
	})
}

func TestPullRoutes_PushEndpointRoundTrip(t *testing.T) {
	remoteEnv := pull.LocalEnv{
		Arch:                     "arm64",
		PGMajor:                  18,
		PGMinor:                  1,
		GlibcVersion:             "2.39",
		CollationVersion:         "2.39",
		ZFSFeatures:              []string{"lz4_compress", "bookmarks"},
		RequireMasked:            true,
		AllowedMaskingPolicySHAs: []string{testPullPolicySHA},
	}

	// Build a real remote engine exposing POST /pull/push-plan + POST /pull/receive.
	var remoteReceived string
	var remoteAppliedSets []string
	remoteSnaps := &fakeSnapshots{
		rows:     []pull.LocalSnapshot{{GUID: "9001", Name: "cloud_pool/dataset_1@snap_01", Creation: 1700000100}},
		arriving: [][]pull.LocalSnapshot{{{GUID: "9002", Name: "cloud_pool/dataset_1@snap_02", Creation: 1700000200}}},
	}

	remoteStub := &stubStreamRunner{
		handler: remoteSnaps.wrap(func(_ context.Context, _ string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
			if len(args) >= 1 && args[0] == "receive" {
				data, err := io.ReadAll(opts.Stdin)
				remoteReceived = string(data)
				return &runners.StreamResult{BytesIn: int64(len(data))}, err
			}
			if isZFSGet(args, "dle:branch,dle:received") {
				_, _ = io.WriteString(opts.Stdout,
					zfsGetRow("cloud_pool/dataset_1@snap_01", "dle:branch", "agent-work")+
						zfsGetRow("cloud_pool/dataset_1@snap_01", "dle:received", "true"))
				return &runners.StreamResult{}, nil
			}
			if len(args) >= 3 && args[0] == "set" {
				remoteAppliedSets = append(remoteAppliedSets, args[1]+" "+args[2])
			}
			return &runners.StreamResult{}, nil
		}),
	}

	remoteSrv := newTestPullServer(t, "cloud-secret")
	remoteSrv.governancePolicyPath = filepath.Join(t.TempDir(), "remote_gov.json")
	remoteSrv.SetPullService(&PullService{
		StreamRunner:             remoteStub,
		PoolName:                 "cloud_pool/dataset_1",
		LocalEnv:                 remoteEnv,
		RequireMasked:            true,
		AllowedMaskingPolicySHAs: []string{testPullPolicySHA},
	})
	remoteTS := httptest.NewServer(remoteSrv.newRouter())
	defer remoteTS.Close()

	// Build local engine configured with remote pointing to remoteTS.
	localManifest := models.SnapshotManifest{
		GUID:             "9002",
		SnapshotName:     "local_pool/dataset_1@snap_02",
		Branch:           "agent-work",
		DataStateAt:      "20261126160000",
		Arch:             "arm64",
		PGMajor:          18,
		PGMinor:          1,
		GlibcVersion:     "2.39",
		CollationVersion: "2.39",
		ZFSFeatures:      []string{"lz4_compress"},
		MaskingPolicySHA: testPullPolicySHA,
		MaskedOnly:       true,
		DLEProperties: map[string]string{
			"dle:message":            "pushed-by-local-engine",
			"dle:masking_policy_sha": testPullPolicySHA,
		},
		AvailableSnapshots: []models.SnapshotEntry{
			{GUID: "9001", SnapshotName: "local_pool/dataset_1@snap_01", Creation: 1700000100},
			{GUID: "9002", SnapshotName: "local_pool/dataset_1@snap_02", Creation: 1700000200},
		},
	}

	streamBytes := "LOCAL-TO-CLOUD-INCREMENTAL-ZFS-STREAM-DATA"
	localStub := &stubStreamRunner{
		handler: func(_ context.Context, _ string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
			if len(args) >= 1 && args[0] == "send" {
				n, err := io.WriteString(opts.Stdout, streamBytes)
				return &runners.StreamResult{BytesOut: int64(n)}, err
			}
			return &runners.StreamResult{}, nil
		},
	}

	remotes := pull.NewRemoteStore(filepath.Join(t.TempDir(), "remotes.json"))
	remotes.AllowLoopback = true
	t.Setenv("DBLAB_REMOTE_CLOUD_PUSH_TOKEN", "cloud-secret")
	_, err := remotes.AddRemote(models.RemoteConfig{
		Name:     "cloud",
		URL:      remoteTS.URL,
		TokenEnv: "DBLAB_REMOTE_CLOUD_PUSH_TOKEN",
	})
	require.NoError(t, err)

	localSrv := newTestPullServer(t, "local-secret")
	localSrv.governancePolicyPath = filepath.Join(t.TempDir(), "local_gov.json")
	localEnv := remoteEnv
	localEnv.RequireMasked = false
	localSyncer := pull.NewSyncer(remotes, localStub, localEnv, "local_pool/dataset_1")
	localSyncer.AllowLoopback = true

	activeManifest := localManifest
	localSrv.SetPullService(&PullService{
		StreamRunner: localStub,
		Remotes:      remotes,
		Syncer:       localSyncer,
		LocalEnv:     localEnv,
		PoolName:     "local_pool/dataset_1",
		ManifestProvider: func(_ context.Context, branch string) (models.SnapshotManifest, error) {
			if branch != "agent-work" {
				return models.SnapshotManifest{}, errPullBranchNotFound
			}
			return activeManifest, nil
		},
	})
	localRouter := localSrv.newRouter()

	t.Run("dry_run=true negotiates plan against remote push-plan without streaming", func(t *testing.T) {
		localStub.calls = nil
		remoteStub.calls = nil

		body, marshalErr := json.Marshal(models.PushRequest{
			Remote:        "cloud",
			Branch:        "agent-work",
			DryRun:        true,
			TargetDataset: "cloud_pool/dataset_1",
			BaseGUID:      "9001",
		})
		require.NoError(t, marshalErr)

		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/pull/push", bytes.NewReader(body))
		req.Header.Set("Verification-Token", "local-secret")
		localRouter.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		var res models.PushResult
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &res))
		assert.Equal(t, "cloud", res.Remote)
		assert.Equal(t, "agent-work", res.Branch)
		assert.Equal(t, models.PullModeIncremental, res.Mode)
		assert.Equal(t, "9001", res.BaseGUID)
		assert.Equal(t, "9002", res.TargetGUID)
		assert.True(t, res.DryRun)
		assert.True(t, res.Compatible)
		assert.Equal(t, int64(0), res.BytesTransferred)
		assert.Empty(t, localStub.calls, "dry_run must not invoke zfs send")

		for _, c := range remoteStub.calls {
			require.GreaterOrEqual(t, len(c), 2)
			assert.Equal(t, "zfs", c[0])
			assert.Contains(t, []string{"list", "get"}, c[1], "dry run may only read ZFS metadata: %v", c)
		}
	})

	t.Run("dry_run=false streams zfs send directly into remote POST /pull/receive", func(t *testing.T) {
		localStub.calls = nil
		remoteStub.calls = nil
		remoteReceived = ""
		remoteAppliedSets = nil

		body, marshalErr := json.Marshal(models.PushRequest{
			Remote:        "cloud",
			Branch:        "agent-work",
			DryRun:        false,
			TargetDataset: "cloud_pool/dataset_1",
			BaseGUID:      "9001",
		})
		require.NoError(t, marshalErr)

		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/pull/push", bytes.NewReader(body))
		req.Header.Set("Verification-Token", "local-secret")
		localRouter.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		var res models.PushResult
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &res))
		assert.Equal(t, "cloud", res.Remote)
		assert.Equal(t, "agent-work", res.Branch)
		assert.Equal(t, models.PullModeIncremental, res.Mode)
		assert.Equal(t, "9001", res.BaseGUID)
		assert.Equal(t, "9002", res.TargetGUID)
		assert.Equal(t, "cloud_pool/dataset_1@snap_02", res.RemoteSnapshot)
		assert.Equal(t, int64(len(streamBytes)), res.BytesTransferred)
		assert.True(t, res.Compatible)
		assert.False(t, res.DryRun)

		assert.Equal(t, streamBytes, remoteReceived)
		require.Len(t, localStub.calls, 1)
		assert.Equal(t,
			[]string{"zfs", "send", "-c", "-I", "local_pool/dataset_1@snap_01", "local_pool/dataset_1@snap_02"},
			localStub.calls[0],
		)

		joinedSets := strings.Join(remoteAppliedSets, "\n")
		assert.Contains(t, joinedSets, "dle:branch=agent-work cloud_pool/dataset_1@snap_02")
		assert.Contains(t, joinedSets, "dle:message=pushed-by-local-engine cloud_pool/dataset_1@snap_02")
	})

	t.Run("a push under a masked-only policy sends no intermediate snapshots", func(t *testing.T) {
		localStub.calls = nil
		gov := localSrv.getGovernance()
		_, govErr := gov.policy.Set(models.QuotaPolicy{RequireMaskedForPull: true})
		require.NoError(t, govErr)

		defer func() { _, _ = gov.policy.Set(models.QuotaPolicy{}) }()

		_, govErr = gov.stamper.Stamp(governance.KindSnapshot, "local_pool/dataset_1@snap_02", "",
			models.Provenance{SnapshotID: "local_pool/dataset_1@snap_02", Masked: true})
		require.NoError(t, govErr)

		body, marshalErr := json.Marshal(models.PushRequest{
			Remote: "cloud", Branch: "agent-work", TargetDataset: "cloud_pool/dataset_1", BaseGUID: "9001",
		})
		require.NoError(t, marshalErr)

		req := httptest.NewRequest(http.MethodPost, "/pull/push", bytes.NewReader(body))
		req.Header.Set("Verification-Token", "local-secret")
		localRouter.ServeHTTP(httptest.NewRecorder(), req)

		require.Len(t, localStub.calls, 1)
		assert.Contains(t, localStub.calls[0], "-i")
		assert.NotContains(t, localStub.calls[0], "-I")
	})

	t.Run("incompatible local manifest returns 409 Conflict without streaming", func(t *testing.T) {
		localStub.calls = nil
		activeManifest = localManifest
		activeManifest.Arch = "amd64"
		defer func() { activeManifest = localManifest }()

		body, marshalErr := json.Marshal(models.PushRequest{
			Remote: "cloud",
			Branch: "agent-work",
		})
		require.NoError(t, marshalErr)

		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/pull/push", bytes.NewReader(body))
		req.Header.Set("Verification-Token", "local-secret")
		localRouter.ServeHTTP(rec, req)

		require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
		assert.Empty(t, localStub.calls)

		var res models.PushResult
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &res))
		assert.False(t, res.Compatible)
		require.NotNil(t, res.Compatibility)
		assert.False(t, res.Compatibility.Compatible)
	})

	t.Run("remote governance policy denial returns 403 Forbidden without streaming", func(t *testing.T) {
		localStub.calls = nil
		_, govErr := remoteSrv.getGovernance().policy.Set(models.QuotaPolicy{RequireMaskedForPull: true})
		require.NoError(t, govErr)
		defer func() { _, _ = remoteSrv.getGovernance().policy.Set(models.QuotaPolicy{}) }()

		activeManifest = localManifest
		activeManifest.MaskedOnly = false
		defer func() { activeManifest = localManifest }()

		body, marshalErr := json.Marshal(models.PushRequest{
			Remote: "cloud",
			Branch: "agent-work",
		})
		require.NoError(t, marshalErr)

		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/pull/push", bytes.NewReader(body))
		req.Header.Set("Verification-Token", "local-secret")
		localRouter.ServeHTTP(rec, req)

		require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		assert.Empty(t, localStub.calls)

		assertPolicyDenialBody(t, rec.Body.Bytes())

		var decision governance.Decision
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &decision))
		assert.False(t, decision.Allowed)
		assert.Equal(t, governance.RuleMaskedForPull, decision.Rule)
	})

	t.Run("redirects are disabled on push so Verification-Token never leaks", func(t *testing.T) {
		var leakedToken string
		attackerTS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			leakedToken = r.Header.Get("Verification-Token")
			w.WriteHeader(http.StatusOK)
		}))
		defer attackerTS.Close()

		redirectTS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, attackerTS.URL+"/steal", http.StatusTemporaryRedirect)
		}))
		defer redirectTS.Close()

		_, addErr := remotes.AddRemote(models.RemoteConfig{
			Name:     "redir",
			URL:      redirectTS.URL,
			TokenEnv: "DBLAB_REMOTE_CLOUD_PUSH_TOKEN",
		})
		require.NoError(t, addErr)

		body, marshalErr := json.Marshal(models.PushRequest{
			Remote: "redir",
			Branch: "agent-work",
			DryRun: true,
		})
		require.NoError(t, marshalErr)

		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/pull/push", bytes.NewReader(body))
		req.Header.Set("Verification-Token", "local-secret")
		localRouter.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusBadRequest, rec.Code)
		assert.Contains(t, rec.Body.String(), "redirects are disabled")
		assert.Empty(t, leakedToken, "Verification-Token must NEVER be sent to redirect target")
	})

	t.Run("cross-pool resumable receive succeeds and stamps governance provenance", func(t *testing.T) {
		crossPoolTok, err := pull.EncodeResumeToken(pull.ResumeTokenInfo{
			ToName: "laptop_pool/branch/main@snap1",
			ToGUID: "88888",
		})
		require.NoError(t, err)

		snaps := &fakeSnapshots{arriving: [][]pull.LocalSnapshot{{{GUID: "88888", Name: "cloud_pool/branch/main@snap1"}}}}

		stub := &stubStreamRunner{
			handler: snaps.wrap(func(_ context.Context, _ string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
				if isZFSGet(args, "receive_resume_token") {
					_, _ = io.WriteString(opts.Stdout, zfsGetRow(zfsTarget(args), "receive_resume_token", crossPoolTok))
					return &runners.StreamResult{}, nil
				}
				if len(args) >= 1 && args[0] == "receive" {
					data, readErr := io.ReadAll(opts.Stdin)
					return &runners.StreamResult{BytesIn: int64(len(data))}, readErr
				}
				return &runners.StreamResult{}, nil
			}),
		}

		s := newTestPullServer(t, "admin-secret")
		s.governancePolicyPath = filepath.Join(t.TempDir(), "governance_policy.json")
		bareSHA := strings.TrimPrefix(testPullPolicySHA, "sha256:")
		_, err = s.getGovernance().policy.Set(models.QuotaPolicy{
			RequireMaskedForPull: true,
			AllowedMaskingSHAs:   []string{bareSHA},
		})
		require.NoError(t, err)

		s.SetPullService(&PullService{
			StreamRunner: stub,
			PoolName:     "cloud_pool",
			LocalEnv: pull.LocalEnv{
				Arch:             "arm64",
				PGMajor:          18,
				PGMinor:          1,
				GlibcVersion:     "2.39",
				CollationVersion: "2.39",
				ZFSFeatures:      []string{"lz4_compress"},
			},
		})
		router := s.newRouter()

		newReceiveReq := func() *http.Request {
			req := httptest.NewRequest(
				http.MethodPost,
				"/pull/receive?branch=main&target_dataset=cloud_pool/branch/main&resume_token="+crossPoolTok,
				strings.NewReader("CROSS-POOL-RESUME-STREAM"),
			)
			req.Header.Set("Verification-Token", "admin-secret")
			req.Header.Set(pull.HeaderArch, "arm64")
			req.Header.Set(pull.HeaderPGMajor, "18")
			req.Header.Set(pull.HeaderPGMinor, "1")
			req.Header.Set(pull.HeaderGlibcVersion, "2.39")
			req.Header.Set(pull.HeaderCollationVersion, "2.39")
			req.Header.Set(pull.HeaderZFSFeatures, "lz4_compress")
			req.Header.Set(pull.HeaderMaskedOnly, "true")
			req.Header.Set(pull.HeaderMaskingPolicySHA, "SHA256:"+strings.ToUpper(bareSHA))
			req.Header.Set(pull.HeaderSnapshotName, "laptop_pool/branch/main@snap1")
			req.Header.Set(pull.HeaderDataStateAt, "20261126120000")

			return req
		}

		// With requireMaskedForPull enabled, a self-declared inbound X-DLE-Masked-Only header
		// must be rejected (403) because inbound push headers are never trusted as masked provenance.
		recDenied := httptest.NewRecorder()
		router.ServeHTTP(recDenied, newReceiveReq())
		require.Equal(t, http.StatusForbidden, recDenied.Code, recDenied.Body.String())

		// When requireMaskedForPull is disabled, the cross-pool resume succeeds and stamps
		// governance provenance with Masked=false regardless of the inbound header.
		_, err = s.getGovernance().policy.Set(models.QuotaPolicy{
			RequireMaskedForPull: false,
		})
		require.NoError(t, err)

		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, newReceiveReq())
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		var recvRes models.PushReceiveResult
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &recvRes))
		assert.True(t, recvRes.Resumed)
		assert.Equal(t, "cloud_pool/branch/main@snap1", recvRes.Snapshot)

		prov, ok := s.getGovernance().stamper.Get(governance.KindSnapshot, "cloud_pool/branch/main@snap1")
		require.True(t, ok, "governance provenance must be stamped after ReceiveStream succeeds")
		assert.False(t, prov.Masked, "self-declared inbound X-DLE-Masked-Only header must never set Masked=true")
		assert.Equal(t, bareSHA, prov.MaskingPolicySHA)
		assert.Equal(t, "main", prov.ParentBranch)
		assert.Equal(t, "18.1", prov.PGVersion)

		// Authoritative local masking stamp marks a snapshot Masked=true, is idempotent for the
		// same SHA, and returns an error if the snapshot was already stamped with incompatible provenance.
		require.NoError(t, s.getGovernance().stampLocalMaskedSnapshot("cloud_pool/local_masked@s1", "main", bareSHA))
		require.NoError(t, s.getGovernance().stampLocalMaskedSnapshot("cloud_pool/local_masked@s1", "main", bareSHA))
		localProv, ok := s.getGovernance().stamper.Get(governance.KindSnapshot, "cloud_pool/local_masked@s1")
		require.True(t, ok)
		assert.True(t, localProv.Masked)
		assert.Equal(t, bareSHA, localProv.MaskingPolicySHA)
		require.Error(t, s.getGovernance().stampLocalMaskedSnapshot("cloud_pool/branch/main@snap1", "main", bareSHA))
	})
}

// isZFSGet reports whether args is a "get" that asks for exactly this property list.
func isZFSGet(args []string, property string) bool {
	return len(args) > 2 && args[0] == "get" && args[len(args)-2] == property
}

// isZFSList reports whether args is a "list" of the given dataset type.
func isZFSList(args []string, datasetType string) bool {
	return len(args) > 0 && args[0] == "list" && slices.Contains(args, datasetType)
}

// zfsTarget returns the dataset a command is addressed to.
func zfsTarget(args []string) string {
	return args[len(args)-1]
}

// zfsGetRow formats one line of "get -H -o name,property,value,source".
func zfsGetRow(target, property, value string) string {
	return target + "\t" + property + "\t" + value + "\tlocal\n"
}

// zfsGetPairs turns "property<TAB>value" lines into the get rows of target.
func zfsGetPairs(target, pairs string) string {
	var b strings.Builder

	for _, line := range strings.Split(strings.TrimSpace(pairs), "\n") {
		property, value, _ := strings.Cut(line, "\t")
		b.WriteString(zfsGetRow(target, property, value))
	}

	return b.String()
}

// zfsHandler answers one command of a fake zfs.
type zfsHandler func(ctx context.Context, name string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error)

// fakeSnapshots holds the snapshots a fake zfs has, in the order they were created: the position of a
// snapshot is its createtxg. A receive that succeeds adds the next batch of arriving, and a set on a
// snapshot that is not there fails, as it does with zfs. pending is dle:receive_pending by dataset,
// and received collects the snapshots that were marked with dle:received.
type fakeSnapshots struct {
	mu       sync.Mutex
	rows     []pull.LocalSnapshot
	arriving [][]pull.LocalSnapshot
	pending  map[string]string
	received []string
}

// wrap puts the snapshot listing, the receive bookkeeping, the pending property and the set check in front of next.
func (s *fakeSnapshots) wrap(next zfsHandler) zfsHandler {
	return func(ctx context.Context, name string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
		target := zfsTarget(args)

		if isZFSList(args, "snapshot") {
			_, _ = io.WriteString(opts.Stdout, s.listing(args))

			return &runners.StreamResult{}, nil
		}

		if isZFSGet(args, pull.ReceivePendingPropKey) {
			_, _ = io.WriteString(opts.Stdout, s.pendingRow(target))

			return &runners.StreamResult{}, nil
		}

		if args[0] == "set" && strings.Contains(target, "@") && !s.has(target) {
			return &runners.StreamResult{Stderr: "cannot open '" + target + "': dataset does not exist"}, errors.New("exit status 1")
		}

		res, err := next(ctx, name, args, opts)
		if err == nil {
			s.apply(args)
		}

		return res, err
	}
}

// apply records the effect of a command that succeeded.
func (s *fakeSnapshots) apply(args []string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	target := zfsTarget(args)

	if s.pending == nil {
		s.pending = make(map[string]string)
	}

	switch {
	case args[0] == "receive" && !slices.Contains(args, "-A") && len(s.arriving) > 0:
		s.rows = append(s.rows, s.arriving[0]...)
		s.arriving = s.arriving[1:]
	case args[0] == "set" && args[1] == pull.ReceivedPropKey+"=true" && !slices.Contains(s.received, target):
		s.received = append(s.received, target)
	case args[0] == "set" && strings.HasPrefix(args[1], pull.ReceivePendingPropKey+"="):
		s.pending[target] = strings.TrimPrefix(args[1], pull.ReceivePendingPropKey+"=")
	case args[0] == "inherit" && args[1] == pull.ReceivePendingPropKey:
		delete(s.pending, target)
	}
}

// listing answers a snapshot listing with the requested columns: of the dataset itself with a depth,
// of everything below it otherwise.
func (s *fakeSnapshots) listing(args []string) string {
	s.mu.Lock()
	defer s.mu.Unlock()

	dataset := zfsTarget(args)
	columns := strings.Split(args[slices.Index(args, "-o")+1], ",")

	var b strings.Builder

	for i, snap := range s.rows {
		own := strings.HasPrefix(snap.Name, dataset+"@")
		if !own && (slices.Contains(args, "-d") || !strings.HasPrefix(snap.Name, dataset+"/")) {
			continue
		}

		values := map[string]string{"guid": snap.GUID, "name": snap.Name, "creation": strconv.FormatInt(snap.Creation, 10), "createtxg": strconv.Itoa(i + 1)}
		fields := make([]string, 0, len(columns))

		for _, column := range columns {
			fields = append(fields, values[column])
		}

		b.WriteString(strings.Join(fields, "\t") + "\n")
	}

	return b.String()
}

// pendingRow answers a get of dle:receive_pending limited to local values: nothing when it is not set.
func (s *fakeSnapshots) pendingRow(dataset string) string {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.pending[dataset] == "" {
		return ""
	}

	return zfsGetRow(dataset, pull.ReceivePendingPropKey, s.pending[dataset])
}

// state returns dle:receive_pending of dataset and the snapshots marked so far.
func (s *fakeSnapshots) state(dataset string) (pending string, received []string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.pending[dataset], slices.Clone(s.received)
}

func (s *fakeSnapshots) has(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	return slices.ContainsFunc(s.rows, func(snap pull.LocalSnapshot) bool { return snap.Name == name })
}

// withUnsetGetDefault runs a fake command and, like zfs, answers a "zfs get" of one dataset with
// a row per property even when nothing is set: a get the fake left unanswered reads as unset.
// A get limited to some sources prints no row for a property that has no value from them.
func withUnsetGetDefault(
	name string,
	args []string,
	opts runners.StreamOptions,
	run func(runners.StreamOptions) (*runners.StreamResult, error),
) (*runners.StreamResult, error) {
	if name != "zfs" || len(args) < 3 || args[0] != "get" || slices.Contains(args, "-r") || slices.Contains(args, "-s") || opts.Stdout == nil {
		return run(opts)
	}

	var buf bytes.Buffer

	out := opts.Stdout
	opts.Stdout = &buf

	res, err := run(opts)
	if err == nil && buf.Len() == 0 && args[len(args)-2] != "all" {
		for _, property := range strings.Split(args[len(args)-2], ",") {
			buf.WriteString(zfsTarget(args) + "\t" + property + "\t-\t-\n")
		}
	}

	_, _ = out.Write(buf.Bytes())

	return res, err
}

func TestPullReceive_GuardsForcedAndReplicationStreams(t *testing.T) {
	receivesOf := func(stub *stubStreamRunner) int {
		stub.mu.Lock()
		defer stub.mu.Unlock()

		count := 0

		for _, call := range stub.calls {
			if len(call) > 1 && call[1] == "receive" {
				count++
			}
		}

		return count
	}

	newServer := func(t *testing.T) (*Server, *stubStreamRunner, http.Handler) {
		t.Helper()

		snaps := &fakeSnapshots{arriving: [][]pull.LocalSnapshot{{{GUID: "101", Name: "cloud_pool/dataset_1@snap_pushed"}}}}

		stub := &stubStreamRunner{
			handler: snaps.wrap(func(_ context.Context, _ string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
				if len(args) >= 1 && args[0] == "receive" {
					data, readErr := io.ReadAll(opts.Stdin)
					return &runners.StreamResult{BytesIn: int64(len(data))}, readErr
				}

				return &runners.StreamResult{}, nil
			}),
		}

		s := newTestPullServer(t, "admin-secret")
		s.governancePolicyPath = filepath.Join(t.TempDir(), "governance_policy.json")
		s.Retrieval = &retrieval.Retrieval{}
		s.SetPullService(&PullService{
			StreamRunner: stub,
			PoolName:     "cloud_pool",
			LocalEnv:     pull.LocalEnv{Arch: "arm64", PGMajor: 18, GlibcVersion: "2.39", CollationVersion: "2.39"},
		})

		return s, stub, s.newRouter()
	}

	receive := func(router http.Handler, query string, body []byte) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/pull/receive?branch=main&"+query, bytes.NewReader(body))
		req.Header.Set("Verification-Token", "admin-secret")
		req.Header.Set(pull.HeaderArch, "arm64")
		req.Header.Set(pull.HeaderPGMajor, "18")
		req.Header.Set(pull.HeaderGlibcVersion, "2.39")
		req.Header.Set(pull.HeaderCollationVersion, "2.39")
		req.Header.Set(pull.HeaderSnapshotName, "laptop_pool/dataset_1@snap_pushed")

		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		return rec
	}

	t.Run("a forced receive is refused while retrieval writes to the pool", func(t *testing.T) {
		for _, status := range []models.RetrievalStatus{models.Refreshing, models.Snapshotting, models.Renewed} {
			s, stub, router := newServer(t)
			s.Retrieval.State.SetStatus(status)

			rec := receive(router, "target_dataset=cloud_pool/dataset_1&force=true", []byte("stream"))
			require.Equal(t, http.StatusBadRequest, rec.Code, "%s: %s", status, rec.Body.String())
			assert.Contains(t, rec.Body.String(), "refusing a forced receive")
			assert.Zero(t, receivesOf(stub), status)
		}
	})

	t.Run("the same receive without force goes through", func(t *testing.T) {
		s, stub, router := newServer(t)
		s.Retrieval.State.SetStatus(models.Refreshing)

		rec := receive(router, "target_dataset=cloud_pool/dataset_1", []byte("stream"))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Equal(t, 1, receivesOf(stub))
	})

	t.Run("a forced receive goes through when nothing writes to the pool", func(t *testing.T) {
		s, stub, router := newServer(t)
		s.Retrieval.State.SetStatus(models.Finished)

		rec := receive(router, "target_dataset=cloud_pool/dataset_1&force=true", []byte("stream"))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Equal(t, 1, receivesOf(stub))
	})

	t.Run("a forced receive into the branch area is refused whatever retrieval does", func(t *testing.T) {
		testCases := []struct {
			name        string
			target      string
			noRetrieval bool
			status      models.RetrievalStatus
			code        int
		}{
			{name: "branch directory", target: "cloud_pool/branch", status: models.Finished, code: http.StatusBadRequest},
			{name: "branch dataset", target: "cloud_pool/branch/main", status: models.Finished, code: http.StatusBadRequest},
			{name: "clone dataset", target: "cloud_pool/branch/main/clone1", status: models.Finished, code: http.StatusBadRequest},
			{name: "clone revision dataset", target: "cloud_pool/branch/dev/clone1/r0", status: models.Inactive, code: http.StatusBadRequest},
			{name: "branch dataset without retrieval", target: "cloud_pool/branch/main", noRetrieval: true, code: http.StatusBadRequest},
			{name: "branch dataset while refreshing", target: "cloud_pool/branch/main", status: models.Refreshing, code: http.StatusBadRequest},
			{name: "dataset outside the branch area", target: "cloud_pool/dataset_1", status: models.Finished, code: http.StatusOK},
		}

		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				s, stub, router := newServer(t)
				s.Retrieval.State.SetStatus(tc.status)

				if tc.noRetrieval {
					s.Retrieval = nil
				}

				rec := receive(router, "target_dataset="+tc.target+"&force=true", []byte("stream"))
				require.Equal(t, tc.code, rec.Code, rec.Body.String())

				if tc.code == http.StatusOK {
					assert.Equal(t, 1, receivesOf(stub))
					return
				}

				assert.Contains(t, rec.Body.String(), "refusing a forced receive")
				assert.Contains(t, rec.Body.String(), "branch area")
				assert.Zero(t, receivesOf(stub))
			})
		}
	})

	childPool := func(t *testing.T, jobs ...string) (http.Handler, func() int) {
		s, stub, router := newServer(t)
		s.SetPullService(&PullService{
			StreamRunner: stub,
			PoolName:     "cloud_pool/dataset_1",
			LocalEnv:     pull.LocalEnv{Arch: "arm64", PGMajor: 18, GlibcVersion: "2.39", CollationVersion: "2.39"},
		})
		s.Retrieval.Reload(context.Background(), &retrievalConfig.Config{Jobs: jobs}, global.Config{})
		s.Retrieval.State.SetStatus(models.Finished)

		return router, func() int { return receivesOf(stub) }
	}

	t.Run("a forced receive outside the datasets of the pools is refused", func(t *testing.T) {
		router, receives := childPool(t)

		rec := receive(router, "target_dataset=cloud_pool/dataset_2&force=true", []byte("stream"))
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "not a dataset of a DBLab pool")
		assert.Zero(t, receives())

		// the stub brings no snapshot to this dataset, so only that zfs receive ran is asserted.
		receive(router, "target_dataset=cloud_pool/dataset_2", []byte("stream"))
		assert.Equal(t, 1, receives(), "the same receive without force runs")
	})

	t.Run("a receive into a pool dataset the engine snapshots is refused", func(t *testing.T) {
		router, receives := childPool(t, "logicalSnapshot")

		for _, query := range []string{"target_dataset=cloud_pool/dataset_1", "target_dataset=cloud_pool/dataset_1&dry_run=true"} {
			rec := receive(router, query, []byte("stream"))
			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			assert.Contains(t, rec.Body.String(), "takes its own snapshots")
		}

		assert.Zero(t, receives())

		receive(router, "target_dataset=cloud_pool/dataset_1/received", []byte("stream"))
		assert.Equal(t, 1, receives(), "a child of the pool dataset takes a receive")
	})

	t.Run("a pool dataset takes a receive when the engine takes no snapshots", func(t *testing.T) {
		router, _ := childPool(t, "logicalDump", "logicalRestore")

		rec := receive(router, "target_dataset=cloud_pool/dataset_1", []byte("stream"))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	})

	t.Run("the snapshot list is refreshed after a receive that failed", func(t *testing.T) {
		s, stub, router := newServer(t)
		fsm := &fakePullFSManager{poolObj: resources.NewPool("cloud_pool")}
		s.SetPullService(&PullService{
			StreamRunner: stub,
			FSManager:    fsm,
			PoolName:     "cloud_pool",
			LocalEnv:     pull.LocalEnv{Arch: "arm64", PGMajor: 18, GlibcVersion: "2.39", CollationVersion: "2.39"},
		})

		// the stub brings no snapshot to this dataset, so the receive is reported as failed.
		rec := receive(router, "target_dataset=cloud_pool/other", []byte("stream"))
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		assert.Equal(t, 1, fsm.refreshes)

		rec = receive(router, "target_dataset=cloud_pool/other&dry_run=true", []byte("stream"))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Equal(t, 1, fsm.refreshes, "a dry run receives nothing")
	})

	t.Run("a receive into the branch area without force is not refused", func(t *testing.T) {
		s, stub, router := newServer(t)
		s.Retrieval.State.SetStatus(models.Finished)

		rec := receive(router, "target_dataset=cloud_pool/branch/main", []byte("stream"))
		assert.NotContains(t, rec.Body.String(), "refusing a forced receive")
		assert.Equal(t, 1, receivesOf(stub))
	})

	t.Run("a forced dry run is not refused", func(t *testing.T) {
		s, _, router := newServer(t)
		s.Retrieval.State.SetStatus(models.Refreshing)

		rec := receive(router, "target_dataset=cloud_pool/dataset_1&force=true&dry_run=true", nil)
		assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	})

	t.Run("a replication stream is refused before zfs receive runs", func(t *testing.T) {
		_, stub, router := newServer(t)

		// the begin record of a replication/properties package stream (-R, -p, -h): non-zero
		// drr_payloadlen at byte 4, magic at byte 8, compound header type (0x2) at byte 16.
		header := make([]byte, 24)
		binary.LittleEndian.PutUint32(header[4:], 128)
		binary.LittleEndian.PutUint64(header[8:], 0x2F5bacbac)
		binary.LittleEndian.PutUint64(header[16:], 0x2)

		rec := receive(router, "target_dataset=cloud_pool/dataset_1&force=true", append(header, "payload"...))
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "replication streams")
		assert.NotContains(t, rec.Body.String(), "resume")
		assert.Zero(t, receivesOf(stub))
	})

	t.Run("an incremental-with-intermediaries (-I) compound stream with zero payloadlen is accepted", func(t *testing.T) {
		_, stub, router := newServer(t)

		// zfs send -I sets DMU_COMPOUNDSTREAM (0x2) with drr_payloadlen == 0 (no nvlist package).
		header := make([]byte, 24)
		binary.LittleEndian.PutUint64(header[8:], 0x2F5bacbac)
		binary.LittleEndian.PutUint64(header[16:], 0x2)

		rec := receive(router, "target_dataset=cloud_pool/dataset_1", append(header, "substreams"...))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Equal(t, 1, receivesOf(stub))
	})
}

func TestPullRoutes_AbortReceiveAndPoolGuards(t *testing.T) {
	t.Run("accepts empty body, JSON object, and explicit target_dataset", func(t *testing.T) {
		var sawArgs [][]string

		stub := &stubStreamRunner{
			handler: func(_ context.Context, _ string, args []string, _ runners.StreamOptions) (*runners.StreamResult, error) {
				if args[0] == "receive" {
					sawArgs = append(sawArgs, append([]string(nil), args...))
				}

				return &runners.StreamResult{}, nil
			},
		}

		s := newTestPullServer(t, "admin-secret")
		s.SetPullService(&PullService{
			StreamRunner: stub,
			FSManager:    &fakePullFSManager{poolObj: resources.NewPool("cloud_pool/dataset_1")},
			PoolName:     "cloud_pool/dataset_1",
		})
		router := s.newRouter()

		// Empty body defaults to configured receive dataset.
		recEmpty := httptest.NewRecorder()
		reqEmpty := httptest.NewRequest(http.MethodPost, "/pull/abort-receive", http.NoBody)
		reqEmpty.Header.Set("Verification-Token", "admin-secret")
		router.ServeHTTP(recEmpty, reqEmpty)
		require.Equal(t, http.StatusOK, recEmpty.Code, recEmpty.Body.String())

		// Empty JSON object defaults to configured receive dataset.
		recObj := httptest.NewRecorder()
		reqObj := httptest.NewRequest(http.MethodPost, "/pull/abort-receive", strings.NewReader(`{}`))
		reqObj.Header.Set("Verification-Token", "admin-secret")
		router.ServeHTTP(recObj, reqObj)
		require.Equal(t, http.StatusOK, recObj.Code, recObj.Body.String())

		// Explicit target_dataset runs receive -A against that child dataset.
		recExplicit := httptest.NewRecorder()
		reqExplicit := httptest.NewRequest(
			http.MethodPost,
			"/pull/abort-receive",
			strings.NewReader(`{"target_dataset":"cloud_pool/branch/feature"}`),
		)
		reqExplicit.Header.Set("Verification-Token", "admin-secret")
		router.ServeHTTP(recExplicit, reqExplicit)
		require.Equal(t, http.StatusOK, recExplicit.Code, recExplicit.Body.String())

		require.Len(t, sawArgs, 3)
		assert.Equal(t, []string{"receive", "-A", "cloud_pool/dataset_1"}, sawArgs[0])
		assert.Equal(t, []string{"receive", "-A", "cloud_pool/dataset_1"}, sawArgs[1])
		assert.Equal(t, []string{"receive", "-A", "cloud_pool/branch/feature"}, sawArgs[2])
	})

	t.Run("returns 500 when stream runner is nil or zfs receive -A fails", func(t *testing.T) {
		sNil := newTestPullServer(t, "admin-secret")
		sNil.SetPullService(&PullService{PoolName: "cloud_pool/dataset_1"})
		recNil := httptest.NewRecorder()
		reqNil := httptest.NewRequest(http.MethodPost, "/pull/abort-receive", http.NoBody)
		reqNil.Header.Set("Verification-Token", "admin-secret")
		sNil.newRouter().ServeHTTP(recNil, reqNil)
		assert.Equal(t, http.StatusInternalServerError, recNil.Code)

		stubErr := &stubStreamRunner{
			handler: func(_ context.Context, _ string, _ []string, _ runners.StreamOptions) (*runners.StreamResult, error) {
				return &runners.StreamResult{Stderr: "permission denied"}, io.ErrUnexpectedEOF
			},
		}
		sErr := newTestPullServer(t, "admin-secret")
		sErr.SetPullService(&PullService{StreamRunner: stubErr, PoolName: "cloud_pool/dataset_1"})
		recErr := httptest.NewRecorder()
		reqErr := httptest.NewRequest(http.MethodPost, "/pull/abort-receive", http.NoBody)
		reqErr.Header.Set("Verification-Token", "admin-secret")
		sErr.newRouter().ServeHTTP(recErr, reqErr)
		assert.Equal(t, http.StatusInternalServerError, recErr.Code)
	})

	t.Run("finishes the marking of an earlier receive before aborting", func(t *testing.T) {
		const target = "cloud_pool/dataset_1"

		testCases := []struct {
			name     string
			markErr  bool
			status   int
			received []string
			pending  string
			aborts   int
		}{
			{name: "the snapshots left unmarked are marked", status: http.StatusOK, received: []string{target + "@snap_02"}, aborts: 1},
			{name: "nothing is aborted while they cannot be marked", markErr: true, status: http.StatusInternalServerError, pending: "1"},
		}

		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				snaps := &fakeSnapshots{
					rows:    []pull.LocalSnapshot{{GUID: "1", Name: target + "@snap_01"}, {GUID: "2", Name: target + "@snap_02"}},
					pending: map[string]string{target: "1"},
				}
				aborts := 0

				stub := &stubStreamRunner{
					handler: snaps.wrap(func(_ context.Context, _ string, args []string, _ runners.StreamOptions) (*runners.StreamResult, error) {
						if args[0] == "set" && tc.markErr {
							return &runners.StreamResult{Stderr: "permission denied"}, errors.New("exit status 1")
						}

						if args[0] == "receive" {
							aborts++
						}

						return &runners.StreamResult{}, nil
					}),
				}

				s := newTestPullServer(t, "admin-secret")
				s.SetPullService(&PullService{StreamRunner: stub, PoolName: target})

				rec := httptest.NewRecorder()
				req := httptest.NewRequest(http.MethodPost, "/pull/abort-receive", http.NoBody)
				req.Header.Set("Verification-Token", "admin-secret")
				s.newRouter().ServeHTTP(rec, req)

				require.Equal(t, tc.status, rec.Code, rec.Body.String())
				assert.Equal(t, tc.received, snaps.received)
				assert.Equal(t, tc.pending, snaps.pending[target])
				assert.Equal(t, tc.aborts, aborts)
			})
		}
	})

	t.Run("refuses abort-receive while retrieval writes to equal, parent, child, or bare pool", func(t *testing.T) {
		cases := []struct {
			name   string
			pool   string
			target string
		}{
			{name: "equal child pool", pool: "cloud_pool/dataset_1", target: "cloud_pool/dataset_1"},
			{name: "child of pool", pool: "cloud_pool/dataset_1", target: "cloud_pool/dataset_1/branch/main"},
			{name: "parent of nested pool", pool: "cloud_pool/a/b", target: "cloud_pool/a"},
			{name: "child of bare slash-less pool", pool: "dblab_pool", target: "dblab_pool/branch/main"},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var called bool

				stub := &stubStreamRunner{
					handler: func(_ context.Context, _ string, _ []string, _ runners.StreamOptions) (*runners.StreamResult, error) {
						called = true
						return &runners.StreamResult{}, nil
					},
				}

				s := newTestPullServer(t, "admin-secret")
				s.Retrieval = &retrieval.Retrieval{}
				s.Retrieval.State.SetStatus(models.Refreshing)
				s.SetPullService(&PullService{StreamRunner: stub, PoolName: tc.pool})

				rec := httptest.NewRecorder()
				req := httptest.NewRequest(
					http.MethodPost,
					"/pull/abort-receive",
					strings.NewReader(`{"target_dataset":"`+tc.target+`"}`),
				)
				req.Header.Set("Verification-Token", "admin-secret")
				s.newRouter().ServeHTTP(rec, req)

				require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
				assert.Contains(t, rec.Body.String(), "refusing a forced receive")
				assert.False(t, called)
			})
		}
	})

	t.Run("validatePullTargetDataset, isEnginePoolDataset and isBranchAreaDataset table", func(t *testing.T) {
		s := newTestPullServer(t, "admin-secret")
		svc := &PullService{PoolName: "dblab_pool"}

		assert.NoError(t, s.validatePullTargetDataset(svc, "dblab_pool/dataset_1"))
		assert.NoError(t, s.validatePullTargetDataset(svc, "dblab_pool/branch/main"))
		assert.Error(t, s.validatePullTargetDataset(svc, "dblab_pool"))
		assert.Error(t, s.validatePullTargetDataset(svc, "other_pool/dataset_1"))

		assert.True(t, s.isEnginePoolDataset(svc, "dblab_pool"))
		assert.True(t, s.isEnginePoolDataset(svc, "dblab_pool/dataset_1"))
		assert.True(t, s.isEnginePoolDataset(svc, "dblab_pool/branch/main"))
		assert.False(t, s.isEnginePoolDataset(svc, "other_pool/dataset_1"))

		assert.True(t, s.isBranchAreaDataset(svc, "dblab_pool/branch"))
		assert.True(t, s.isBranchAreaDataset(svc, "dblab_pool/branch/main"))
		assert.True(t, s.isBranchAreaDataset(svc, "dblab_pool/branch/main/clone1/r0"))
		assert.False(t, s.isBranchAreaDataset(svc, "dblab_pool"))
		assert.False(t, s.isBranchAreaDataset(svc, "dblab_pool/dataset_1"))
		assert.False(t, s.isBranchAreaDataset(svc, "dblab_pool/branches"))
		assert.False(t, s.isBranchAreaDataset(svc, "other_pool/branch/main"))

		svcNested := &PullService{PoolName: "cloud_pool/a/b"}
		assert.True(t, s.isBranchAreaDataset(svcNested, "cloud_pool/a/b/branch/main"))
		assert.False(t, s.isBranchAreaDataset(svcNested, "cloud_pool/a/branch/main"))
		assert.True(t, s.isEnginePoolDataset(svcNested, "cloud_pool/a/b"))
		assert.True(t, s.isEnginePoolDataset(svcNested, "cloud_pool/a/b/child"))
		assert.True(t, s.isEnginePoolDataset(svcNested, "cloud_pool/a"))
		assert.False(t, s.isEnginePoolDataset(svcNested, "cloud_pool/other"))
	})
}

// pullFailure is what a pull route says about a request it refused, read from where the 4.x body and
// the v5 envelope put it.
type pullFailure struct {
	code, message, remoteSnapshot string
}

func readPullFailure(t *testing.T, raw []byte) pullFailure {
	t.Helper()

	var body struct {
		Code    string             `json:"code"`
		Message string             `json:"message"`
		Result  *models.PushResult `json:"result"`
		Error   *struct {
			Message string `json:"message"`
			Details struct {
				SourceCode string             `json:"sourceCode"`
				Result     *models.PushResult `json:"result"`
			} `json:"details"`
		} `json:"error"`
	}

	require.NoError(t, json.Unmarshal(raw, &body), string(raw))

	failure, result := pullFailure{code: body.Code, message: body.Message}, body.Result
	if body.Error != nil {
		failure, result = pullFailure{code: body.Error.Details.SourceCode, message: body.Error.Message}, body.Error.Details.Result
	}

	if result != nil {
		failure.remoteSnapshot = result.RemoteSnapshot
	}

	return failure
}

func TestPullRoutes_ReceiveInFlight(t *testing.T) {
	const (
		target  = "busy_pool/dataset_1"
		other   = "busy_pool/branch/feature"
		timeout = 10 * time.Second
	)

	env := pull.LocalEnv{Arch: "arm64", PGMajor: 18, PGMinor: 1, GlibcVersion: "2.39", CollationVersion: "2.39", ZFSFeatures: []string{"lz4_compress"}}
	mid := pull.LocalSnapshot{GUID: "401", Name: target + "@mid_01"}
	head := pull.LocalSnapshot{GUID: "402", Name: target + "@agent_01"}
	snaps := &fakeSnapshots{rows: []pull.LocalSnapshot{{GUID: "400", Name: target + "@snap_01"}}, arriving: [][]pull.LocalSnapshot{{mid, head}}}

	started, resume := make(chan struct{}, 1), make(chan struct{})

	var (
		held       atomic.Bool
		resumeOnce sync.Once
	)

	letGo := func() { resumeOnce.Do(func() { close(resume) }) }
	t.Cleanup(letGo)

	// only the first receive is kept open.
	stub := &stubStreamRunner{
		handler: snaps.wrap(func(_ context.Context, _ string, args []string, _ runners.StreamOptions) (*runners.StreamResult, error) {
			if args[0] == "receive" && !slices.Contains(args, "-A") && held.CompareAndSwap(false, true) {
				started <- struct{}{}

				<-resume
			}

			return &runners.StreamResult{}, nil
		}),
	}

	abortsOf := func(dataset string) int {
		stub.mu.Lock()
		defer stub.mu.Unlock()

		return len(slices.DeleteFunc(slices.Clone(stub.calls), func(call []string) bool {
			return !slices.Equal(call, []string{"zfs", "receive", "-A", dataset})
		}))
	}

	remotes := pull.NewRemoteStore(filepath.Join(t.TempDir(), "remotes.json"))
	remotes.AllowLoopback = true
	_, err := remotes.AddRemote(models.RemoteConfig{Name: "cloud", URL: "http://127.0.0.1:1"})
	require.NoError(t, err)

	s := newTestPullServer(t, "admin-secret")
	s.governancePolicyPath = filepath.Join(t.TempDir(), "governance_policy.json")
	s.SetPullService(&PullService{StreamRunner: stub, PoolName: target, LocalEnv: env, Remotes: remotes, Syncer: pull.NewSyncer(remotes, stub, env, target)})
	router := s.newRouter()

	call := func(path, contentType, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Verification-Token", "admin-secret")
		req.Header.Set("Content-Type", contentType)
		req.Header.Set(pull.HeaderArch, "arm64")
		req.Header.Set(pull.HeaderPGMajor, "18")
		req.Header.Set(pull.HeaderGlibcVersion, "2.39")
		req.Header.Set(pull.HeaderCollationVersion, "2.39")
		req.Header.Set(pull.HeaderSnapshotName, "laptop_pool/dataset_1@agent_01")
		router.ServeHTTP(rec, req)

		return rec
	}

	const (
		stream      = "application/octet-stream"
		receivePath = "/pull/receive?branch=main&target_dataset=" + target
	)

	resumeToken, err := pull.EncodeResumeToken(pull.ResumeTokenInfo{ToName: "laptop_pool/dataset_1@agent_01", ToGUID: "402"})
	require.NoError(t, err)

	resumedPath := receivePath + "&resume_token=" + resumeToken
	resumedPlan := `{"branch":"main","target_dataset":"` + target + `","resume_token":"` + resumeToken +
		`","arch":"arm64","pg_major":18,"glibc_version":"2.39","collation_version":"2.39"}`

	done := make(chan *httptest.ResponseRecorder, 1)

	go func() { done <- call(receivePath, stream, "FIRST-STREAM") }()

	select {
	case <-started:
	case <-time.After(timeout):
		require.FailNow(t, "the first receive did not start")
	}

	pending, _ := snaps.state(target)
	require.Equal(t, "1", pending)

	refused := []struct {
		name, path, contentType, body string
	}{
		{name: "push receive", path: receivePath, contentType: stream, body: "SECOND-STREAM"},
		{name: "push receive under v5", path: "/api/v5" + receivePath, contentType: stream, body: "SECOND-STREAM"},
		{name: "resumed push receive", path: resumedPath, contentType: stream, body: "SECOND-STREAM"},
		{name: "resumed push receive under v5", path: "/api/v5" + resumedPath, contentType: stream, body: "SECOND-STREAM"},
		{name: "resumed push plan", path: "/pull/push-plan", contentType: "application/json", body: resumedPlan},
		{name: "resumed push plan under v5", path: "/api/v5/pull/push-plan", contentType: "application/json", body: resumedPlan},
		{name: "abort-receive", path: "/pull/abort-receive", contentType: "application/json", body: `{"target_dataset":"` + target + `"}`},
		{name: "abort-receive of the default target", path: "/pull/abort-receive"},
		{name: "abort-receive under v5", path: "/api/v5/pull/abort-receive", contentType: "application/json", body: `{}`},
		{name: "pull", path: "/pull/sync", contentType: "application/json", body: `{"remote":"cloud","branch":"main"}`},
		{name: "pull under v5", path: "/api/v5/pull/sync", contentType: "application/json", body: `{"remote":"cloud","branch":"main"}`},
	}

	for _, tc := range refused {
		rec := call(tc.path, tc.contentType, tc.body)
		require.Equal(t, http.StatusLocked, rec.Code, tc.name+": "+rec.Body.String())

		failure := readPullFailure(t, rec.Body.Bytes())
		assert.Equal(t, models.PullCodeReceiveInProgress, failure.code, tc.name)
		assert.Equal(t, "receive in progress on "+target+": held by "+pull.LockHolderPushReceive, failure.message, tc.name)

		pending, received := snaps.state(target)
		assert.Equal(t, "1", pending, tc.name)
		assert.Empty(t, received, tc.name)
		assert.Zero(t, abortsOf(target), tc.name)
	}

	plan := call("/pull/push-plan", "application/json", `{"branch":"main","target_dataset":"`+target+`","arch":"arm64","pg_major":18,"glibc_version":"2.39","collation_version":"2.39"}`)
	require.Equal(t, http.StatusOK, plan.Code, "a dry run is not refused: "+plan.Body.String())

	abortOther := call("/pull/abort-receive", "application/json", `{"target_dataset":"`+other+`"}`)
	require.Equal(t, http.StatusOK, abortOther.Code, "another target is not refused: "+abortOther.Body.String())
	assert.Equal(t, 1, abortsOf(other))

	letGo()

	select {
	case rec := <-done:
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	case <-time.After(timeout):
		require.FailNow(t, "the first receive did not finish")
	}

	pending, received := snaps.state(target)
	assert.Empty(t, pending)
	assert.Equal(t, []string{mid.Name, head.Name}, received)

	abort := call("/pull/abort-receive", "application/json", `{"target_dataset":"`+target+`"}`)
	require.Equal(t, http.StatusOK, abort.Code, "the target is free again: "+abort.Body.String())
}

func TestPullRoutes_PullAndAbortHoldTheTarget(t *testing.T) {
	const (
		target      = "held_pool/dataset_1"
		timeout     = 10 * time.Second
		stream      = "application/octet-stream"
		jsonType    = "application/json"
		receivePath = "/pull/receive?branch=main&target_dataset=" + target
		abortBody   = `{"target_dataset":"` + target + `"}`
	)

	env := pull.LocalEnv{Arch: "arm64", PGMajor: 18, PGMinor: 1, GlibcVersion: "2.39", CollationVersion: "2.39", ZFSFeatures: []string{"lz4_compress"}}
	base := pull.LocalSnapshot{GUID: "601", Name: target + "@snap_01"}
	head := pull.LocalSnapshot{GUID: "602", Name: target + "@snap_02"}

	manifest := models.SnapshotManifest{
		GUID: head.GUID, SnapshotName: "cloud_pool/dataset_1@snap_02", Branch: "main", Arch: "arm64", PGMajor: 18, PGMinor: 1,
		GlibcVersion: "2.39", CollationVersion: "2.39", ZFSFeatures: []string{"lz4_compress"},
		AvailableSnapshots: []models.SnapshotEntry{
			{GUID: base.GUID, SnapshotName: "cloud_pool/dataset_1@snap_01"}, {GUID: head.GUID, SnapshotName: "cloud_pool/dataset_1@snap_02"},
		},
	}

	resumeToken, err := pull.EncodeResumeToken(pull.ResumeTokenInfo{ToName: "laptop_pool/dataset_1@snap_02", ToGUID: head.GUID})
	require.NoError(t, err)

	type request struct{ name, path, contentType, body string }

	pullTarget := request{name: "pull", path: "/pull/sync", contentType: jsonType, body: `{"remote":"cloud","branch":"main"}`}
	abortTarget := request{name: "abort-receive", path: "/pull/abort-receive", contentType: jsonType, body: abortBody}
	pushReceive := request{name: "push receive", path: receivePath, contentType: stream, body: "SECOND-STREAM"}
	resumedPush := pushReceive
	resumedPush.name, resumedPush.path = "resumed push receive", receivePath+"&resume_token="+resumeToken

	// where names the point at which the holder is kept waiting.
	const (
		inReceive  = "zfs receive"
		inManifest = "manifest"
		inAbort    = "zfs receive -A"
	)

	testCases := []struct {
		name     string
		holder   request
		where    string
		label    string
		pending  string
		refused  []request
		received []string
	}{
		{name: "a pull inside zfs receive", holder: pullTarget, where: inReceive, label: pull.LockHolderPull, pending: "1",
			refused: []request{pushReceive, resumedPush, pullTarget, abortTarget}, received: []string{head.Name}},
		{name: "a pull waiting for the manifest", holder: pullTarget, where: inManifest, label: pull.LockHolderPull,
			refused: []request{pushReceive, resumedPush, pullTarget, abortTarget}, received: []string{head.Name}},
		{name: "an abort-receive inside zfs receive -A", holder: abortTarget, where: inAbort, label: pull.LockHolderAbortReceive,
			refused: []request{pullTarget, pushReceive, resumedPush}},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			started, resume := make(chan struct{}, 1), make(chan struct{})

			var (
				held       atomic.Bool
				resumeOnce sync.Once
			)

			// hold keeps the first request that reaches where waiting until the test lets it go.
			hold := func(at string) {
				if at == tc.where && held.CompareAndSwap(false, true) {
					started <- struct{}{}

					<-resume
				}
			}

			remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !strings.HasPrefix(r.URL.Path, "/pull/manifest/") {
					_, _ = io.WriteString(w, "PULL-STREAM")
					return
				}

				hold(inManifest)

				_ = json.NewEncoder(w).Encode(manifest)
			}))
			t.Cleanup(remote.Close)

			letGo := func() { resumeOnce.Do(func() { close(resume) }) }
			t.Cleanup(letGo)

			snaps := &fakeSnapshots{rows: []pull.LocalSnapshot{base}, arriving: [][]pull.LocalSnapshot{{head}}}

			stub := &stubStreamRunner{
				handler: snaps.wrap(func(_ context.Context, _ string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
					if args[0] != "receive" {
						return &runners.StreamResult{}, nil
					}

					if slices.Contains(args, "-A") {
						hold(inAbort)

						return &runners.StreamResult{}, nil
					}

					hold(inReceive)

					data, err := io.ReadAll(opts.Stdin)

					return &runners.StreamResult{BytesIn: int64(len(data))}, err
				}),
			}

			receivesOf := func() int {
				stub.mu.Lock()
				defer stub.mu.Unlock()

				return len(slices.DeleteFunc(slices.Clone(stub.calls), func(call []string) bool { return call[1] != "receive" }))
			}

			remotes := pull.NewRemoteStore(filepath.Join(t.TempDir(), "remotes.json"))
			remotes.AllowLoopback = true
			_, err := remotes.AddRemote(models.RemoteConfig{Name: "cloud", URL: remote.URL})
			require.NoError(t, err)

			s := newTestPullServer(t, "admin-secret")
			s.governancePolicyPath = filepath.Join(t.TempDir(), "governance_policy.json")
			s.SetPullService(&PullService{
				StreamRunner: stub, PoolName: target, LocalEnv: env, Remotes: remotes, Syncer: pull.NewSyncer(remotes, stub, env, target),
			})
			router := s.newRouter()

			call := func(req request) *httptest.ResponseRecorder {
				rec := httptest.NewRecorder()
				httpReq := httptest.NewRequest(http.MethodPost, req.path, strings.NewReader(req.body))
				httpReq.Header.Set("Verification-Token", "admin-secret")
				httpReq.Header.Set("Content-Type", req.contentType)
				httpReq.Header.Set(pull.HeaderArch, "arm64")
				httpReq.Header.Set(pull.HeaderPGMajor, "18")
				httpReq.Header.Set(pull.HeaderGlibcVersion, "2.39")
				httpReq.Header.Set(pull.HeaderCollationVersion, "2.39")
				httpReq.Header.Set(pull.HeaderSnapshotName, "laptop_pool/dataset_1@snap_02")
				router.ServeHTTP(rec, httpReq)

				return rec
			}

			done := make(chan *httptest.ResponseRecorder, 1)

			go func() { done <- call(tc.holder) }()

			select {
			case <-started:
			case <-time.After(timeout):
				require.FailNow(t, "the holder did not reach "+tc.where)
			}

			receives := receivesOf()

			for _, req := range tc.refused {
				rec := call(req)
				require.Equal(t, http.StatusLocked, rec.Code, req.name+": "+rec.Body.String())

				failure := readPullFailure(t, rec.Body.Bytes())
				assert.Equal(t, models.PullCodeReceiveInProgress, failure.code, req.name)
				assert.Equal(t, "receive in progress on "+target+": held by "+tc.label, failure.message, req.name)

				pending, received := snaps.state(target)
				assert.Equal(t, tc.pending, pending, req.name)
				assert.Empty(t, received, req.name)
				assert.Equal(t, receives, receivesOf(), req.name)
			}

			letGo()

			select {
			case rec := <-done:
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			case <-time.After(timeout):
				require.FailNow(t, "the holder did not finish")
			}

			pending, received := snaps.state(target)
			assert.Empty(t, pending)
			assert.Equal(t, tc.received, received)

			release, err := pull.LockReceive(target, pull.LockHolderPull)
			require.NoError(t, err, "the target is free again")
			release()
		})
	}
}

func TestPullRoutes_PushReportsRemoteReceiveOutcome(t *testing.T) {
	const target = "outcome_pool/dataset_1"

	env := pull.LocalEnv{Arch: "arm64", PGMajor: 18, PGMinor: 1, GlibcVersion: "2.39", CollationVersion: "2.39", ZFSFeatures: []string{"lz4_compress"}}

	manifest := models.SnapshotManifest{
		GUID: "9002", SnapshotName: "local_pool/dataset_1@snap_02", Branch: "agent-work", DataStateAt: "20261126160000",
		Arch: "arm64", PGMajor: 18, PGMinor: 1, GlibcVersion: "2.39", CollationVersion: "2.39", ZFSFeatures: []string{"lz4_compress"},
		AvailableSnapshots: []models.SnapshotEntry{{GUID: "9002", SnapshotName: "local_pool/dataset_1@snap_02", Creation: 1700000200}},
	}

	// pushTo sends a push of the local engine to the remote at remoteURL through the given route.
	pushTo := func(t *testing.T, remoteURL, path, resumeToken string) *httptest.ResponseRecorder {
		t.Helper()

		remotes := pull.NewRemoteStore(filepath.Join(t.TempDir(), "remotes.json"))
		remotes.AllowLoopback = true
		t.Setenv("DBLAB_REMOTE_OUTCOME_TOKEN", "cloud-secret")
		_, err := remotes.AddRemote(models.RemoteConfig{Name: "cloud", URL: remoteURL, TokenEnv: "DBLAB_REMOTE_OUTCOME_TOKEN"})
		require.NoError(t, err)

		localStub := &stubStreamRunner{
			handler: func(_ context.Context, _ string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
				if args[0] != "send" {
					return &runners.StreamResult{}, nil
				}

				n, err := io.WriteString(opts.Stdout, "ZFS-STREAM")

				return &runners.StreamResult{BytesOut: int64(n)}, err
			},
		}

		local := newTestPullServer(t, "local-secret")
		local.governancePolicyPath = filepath.Join(t.TempDir(), "local_gov.json")
		local.SetPullService(&PullService{
			StreamRunner: localStub, Remotes: remotes, Syncer: pull.NewSyncer(remotes, localStub, env, "local_pool/dataset_1"), LocalEnv: env,
			PoolName:         "local_pool/dataset_1",
			ManifestProvider: func(context.Context, string) (models.SnapshotManifest, error) { return manifest, nil },
		})

		body, err := json.Marshal(models.PushRequest{Remote: "cloud", Branch: "agent-work", TargetDataset: target, ResumeToken: resumeToken})
		require.NoError(t, err)

		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
		req.Header.Set("Verification-Token", "local-secret")
		req.Header.Set("Content-Type", "application/json")
		local.newRouter().ServeHTTP(rec, req)

		return rec
	}

	routes := []string{"/pull/push", "/api/v5/pull/push"}

	t.Run("a resumed stream that ended before the head is reported with the delivered snapshot", func(t *testing.T) {
		ended := models.PushReceiveError{
			Code:    models.PullCodeResumeEndedBeforeHead,
			Message: pull.ErrResumeEndedBeforeHead.Error() + ": received " + target + "@mid_01 into " + target + "; push again to send the rest",
			Branch:  "agent-work", Dataset: target, Snapshot: target + "@mid_01", BytesReceived: 10,
		}

		remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/pull/push-plan" {
				_ = json.NewEncoder(w).Encode(models.PushReceiveResult{Branch: "agent-work", Dataset: target, DryRun: true, Compatible: true})
				return
			}

			_, _ = io.Copy(io.Discard, r.Body)

			w.WriteHeader(http.StatusBadGateway)
			_ = json.NewEncoder(w).Encode(ended)
		}))
		defer remote.Close()

		for _, path := range routes {
			rec := pushTo(t, remote.URL, path, "")
			require.Equal(t, http.StatusBadGateway, rec.Code, path+": "+rec.Body.String())

			failure := readPullFailure(t, rec.Body.Bytes())
			assert.Equal(t, models.PullCodeResumeEndedBeforeHead, failure.code, path)
			assert.Equal(t, ended.Message, failure.message, path)
			assert.Equal(t, ended.Snapshot, failure.remoteSnapshot, path)
			assert.NotContains(t, rec.Body.String(), "resume_token", path)
		}
	})

	t.Run("a remote target with a receive in flight is reported as such", func(t *testing.T) {
		remoteStub := &stubStreamRunner{}

		remoteSrv := newTestPullServer(t, "cloud-secret")
		remoteSrv.governancePolicyPath = filepath.Join(t.TempDir(), "remote_gov.json")
		remoteSrv.SetPullService(&PullService{StreamRunner: remoteStub, PoolName: target, LocalEnv: env})

		remote := httptest.NewServer(remoteSrv.newRouter())
		defer remote.Close()

		resumeToken, err := pull.EncodeResumeToken(pull.ResumeTokenInfo{ToName: manifest.SnapshotName, ToGUID: manifest.GUID})
		require.NoError(t, err)

		release, err := pull.LockReceive(target, pull.LockHolderPushReceive)
		require.NoError(t, err)

		defer release()

		for _, path := range routes {
			for _, token := range []string{"", resumeToken} {
				rec := pushTo(t, remote.URL, path, token)
				require.Equal(t, http.StatusLocked, rec.Code, path+": "+rec.Body.String())

				failure := readPullFailure(t, rec.Body.Bytes())
				assert.Equal(t, models.PullCodeReceiveInProgress, failure.code, path)
				assert.Equal(t, "receive in progress on "+target+": held by "+pull.LockHolderPushReceive, failure.message, path)
			}
		}

		remoteStub.mu.Lock()
		defer remoteStub.mu.Unlock()

		assert.False(t, slices.ContainsFunc(remoteStub.calls, func(call []string) bool { return call[1] == "receive" || call[1] == "set" }))
	})
}

func TestPullServer_DefaultTargetDatasetAndConfigWiring(t *testing.T) {
	t.Run("omitted target_dataset defaults to <pool>/received when HasSnapshotJobs is true", func(t *testing.T) {
		s := newTestPullServer(t, "secret")
		s.Retrieval = &retrieval.Retrieval{}
		s.Retrieval.Reload(context.Background(), &retrievalConfig.Config{Jobs: []string{"logicalSnapshot"}}, global.Config{})
		s.SetPullService(&PullService{
			StreamRunner: &stubStreamRunner{},
			PoolName:     "cloud_pool/dataset_1",
			LocalEnv:     pull.LocalEnv{Arch: "arm64", PGMajor: 18, GlibcVersion: "2.39", CollationVersion: "2.39"},
		})

		router := s.newRouter()
		planBody, err := json.Marshal(models.PushPlanRequest{
			Branch:           "feature",
			Arch:             "arm64",
			PGMajor:          18,
			GlibcVersion:     "2.39",
			CollationVersion: "2.39",
		})
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodPost, "/pull/push-plan", bytes.NewReader(planBody))
		req.Header.Set("Verification-Token", "secret")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		var res models.PushReceiveResult
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &res))
		assert.Equal(t, "cloud_pool/dataset_1/received", res.Dataset)
	})

	t.Run("getPullService wires provisioner useSudo and live-reloads pull config flags", func(t *testing.T) {
		prov, err := provision.New(
			context.Background(),
			&provision.Config{
				UseSudo:  true,
				PortPool: provision.PortPool{From: 6000, To: 6010},
			},
			&resources.DB{},
			nil,
			nil,
			"",
			"",
			"",
		)
		require.NoError(t, err)

		s := &Server{
			provisioner: prov,
			Config: &srvCfg.Config{
				Pull: srvCfg.Pull{
					AllowPrivateRemotes: true,
					AllowLoopback:       true,
					GlibcVersion:        "2.39",
				},
			},
		}

		svc := s.getPullService()
		require.NotNil(t, svc)
		require.NotNil(t, svc.Remotes)
		require.NotNil(t, svc.Syncer)
		assert.True(t, svc.Remotes.Policy().AllowPrivateRemotes)
		assert.True(t, svc.Remotes.Policy().AllowLoopback)
		assert.True(t, svc.Syncer.Policy().AllowPrivateRemotes)
		assert.True(t, svc.Syncer.Policy().AllowLoopback)
		assert.Equal(t, "2.39", s.resolvePushServerEnv(context.Background(), svc, "cloud_pool/dataset_1").GlibcVersion)

		localRunner, ok := svc.StreamRunner.(*runners.LocalStreamRunner)
		require.True(t, ok)
		assert.True(t, localRunner.UseSudo, "useSudo must reflect provisioner.Config().UseSudo")

		// Live reload disabling AllowPrivateRemotes/AllowLoopback and changing GlibcVersion
		// must take effect immediately on the already-created PullService without restart.
		s.Reload(srvCfg.Config{
			Pull: srvCfg.Pull{
				AllowPrivateRemotes: false,
				AllowLoopback:       false,
				GlibcVersion:        "2.36",
			},
		})
		assert.False(t, svc.Remotes.Policy().AllowPrivateRemotes)
		assert.False(t, svc.Remotes.Policy().AllowLoopback)
		assert.False(t, svc.Syncer.Policy().AllowPrivateRemotes)
		assert.False(t, svc.Syncer.Policy().AllowLoopback)
		assert.Equal(t, "2.36", s.resolvePushServerEnv(context.Background(), svc, "cloud_pool/dataset_1").GlibcVersion)

		_, addErr := svc.Remotes.AddRemote(models.RemoteConfig{
			Name: "tailscale-peer",
			URL:  "https://100.64.1.2:2345",
		})
		require.Error(t, addErr, "private remote must be blocked immediately after Reload disables allowPrivateRemotes")
	})

	t.Run("getPullStream rejects cross-dataset base_guid unless it matches target origin", func(t *testing.T) {
		s := newTestPullServer(t, "secret")
		stub := &stubStreamRunner{}
		s.SetPullService(&PullService{
			StreamRunner: stub,
			PoolName:     "cloud_pool/dataset_1",
			ManifestProvider: func(_ context.Context, branch string) (models.SnapshotManifest, error) {
				return models.SnapshotManifest{
					GUID:             "9002",
					SnapshotName:     "cloud_pool/dataset_1/branch/feat@snap_02",
					Branch:           branch,
					Arch:             "arm64",
					PGMajor:          18,
					GlibcVersion:     "2.39",
					CollationVersion: "2.39",
					AvailableSnapshots: []models.SnapshotEntry{
						{GUID: "9001", SnapshotName: "cloud_pool/dataset_1@snap_01"},
						{GUID: "9002", SnapshotName: "cloud_pool/dataset_1/branch/feat@snap_02"},
					},
				}, nil
			},
		})

		req := httptest.NewRequest(http.MethodGet, "/pull/stream?branch=feat&base_guid=9001", nil)
		req.Header.Set("Verification-Token", "secret")
		req.Header.Set(pull.HeaderPGMajor, "18")
		req.Header.Set(pull.HeaderGlibcVersion, "2.39")
		rec := httptest.NewRecorder()
		s.newRouter().ServeHTTP(rec, req)

		require.Equal(t, http.StatusBadRequest, rec.Code)
		assert.Contains(t, rec.Body.String(), "different ZFS datasets")

		// When the target dataset's ZFS origin matches base_guid, incremental send succeeds.
		s.SetPullService(&PullService{
			StreamRunner: stub,
			PoolName:     "cloud_pool/dataset_1",
			ManifestProvider: func(_ context.Context, branch string) (models.SnapshotManifest, error) {
				return models.SnapshotManifest{
					GUID:             "9002",
					SnapshotName:     "cloud_pool/dataset_1/branch/feat@snap_02",
					OriginSnapshot:   "cloud_pool/dataset_1@snap_01",
					Branch:           branch,
					Arch:             "arm64",
					PGMajor:          18,
					GlibcVersion:     "2.39",
					CollationVersion: "2.39",
					AvailableSnapshots: []models.SnapshotEntry{
						{GUID: "9001", SnapshotName: "cloud_pool/dataset_1@snap_01"},
						{GUID: "9002", SnapshotName: "cloud_pool/dataset_1/branch/feat@snap_02"},
					},
				}, nil
			},
		})

		stub.calls = nil
		reqOrigin := httptest.NewRequest(http.MethodGet, "/pull/stream?branch=feat&base_guid=9001", nil)
		reqOrigin.Header.Set("Verification-Token", "secret")
		reqOrigin.Header.Set(pull.HeaderPGMajor, "18")
		reqOrigin.Header.Set(pull.HeaderGlibcVersion, "2.39")
		recOrigin := httptest.NewRecorder()
		s.newRouter().ServeHTTP(recOrigin, reqOrigin)

		require.Equal(t, http.StatusOK, recOrigin.Code, recOrigin.Body.String())
		require.Len(t, stub.calls, 1)
		assert.Equal(t, []string{"zfs", "send", "-c", "-I", "cloud_pool/dataset_1@snap_01", "cloud_pool/dataset_1/branch/feat@snap_02"}, stub.calls[0])
	})
}
