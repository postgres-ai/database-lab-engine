/*
2026 © Postgres.ai
*/

package srv

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/internal/governance"
	"gitlab.com/postgres-ai/database-lab/v3/internal/platform"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/pool"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/resources"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/runners"
	"gitlab.com/postgres-ai/database-lab/v3/internal/pull"
	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval"
	srvCfg "gitlab.com/postgres-ai/database-lab/v3/internal/srv/config"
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
	poolObj  *resources.Pool
	branches map[string]string
	repo     *models.Repo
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
				_, _ = io.WriteString(opts.Stdout, "9001\tdblab_pool/dataset_1@snap_01\t1700000100\n9002\tdblab_pool/dataset_1@snap_02\t1700000200\n")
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
	assert.True(t, manifest.MaskedOnly)
	assert.Equal(t, testPullPolicySHA, manifest.MaskingPolicySHA)
	assert.False(t, manifest.HasBRTSubclones)
	assert.Len(t, manifest.AvailableSnapshots, 2)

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

	localStub := &stubStreamRunner{
		handler: func(_ context.Context, _ string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
			if isZFSList(args, "snapshot") {
				_, _ = io.WriteString(opts.Stdout, "9001\tlocal_pool/dataset_1@snap_01\t1700000100\n")
				return &runners.StreamResult{}, nil
			}
			if isZFSGet(args, "dle:branch") {
				_, _ = io.WriteString(opts.Stdout, zfsGetRow("local_pool/dataset_1@snap_01", "dle:branch", "main"))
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
		},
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
		assert.Empty(t, stub.calls)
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

		stub := &stubStreamRunner{
			handler: func(_ context.Context, _ string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
				if len(args) >= 1 && args[0] == "receive" {
					data, err := io.ReadAll(opts.Stdin)
					receivedPayload = string(data)
					return &runners.StreamResult{BytesIn: int64(len(data))}, err
				}
				if isZFSGet(args, "dle:branch") {
					_, _ = io.WriteString(opts.Stdout, zfsGetRow("cloud_pool/dataset_1@snap_prev", "dle:branch", "agent-feature"))
					return &runners.StreamResult{}, nil
				}
				if len(args) >= 3 && args[0] == "set" {
					appliedSets = append(appliedSets, args[1]+" "+args[2])
				}
				return &runners.StreamResult{}, nil
			},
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
		assert.Empty(t, stub.calls)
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

		stub := &stubStreamRunner{
			handler: func(_ context.Context, _ string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
				if len(args) >= 1 && args[0] == "receive" {
					return &runners.StreamResult{BytesIn: 4096}, io.ErrUnexpectedEOF
				}
				if isZFSGet(args, "receive_resume_token") {
					_, _ = io.WriteString(opts.Stdout, zfsGetRow(zfsTarget(args), "receive_resume_token", resumableTok))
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
	})

	t.Run("POST /api/v5/pull/receive accepts application/octet-stream without 415", func(t *testing.T) {
		var receivedPayload string
		stub := &stubStreamRunner{
			handler: func(_ context.Context, _ string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
				if len(args) >= 1 && args[0] == "receive" {
					data, err := io.ReadAll(opts.Stdin)
					receivedPayload = string(data)
					return &runners.StreamResult{BytesIn: int64(len(data))}, err
				}
				return &runners.StreamResult{}, nil
			},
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
	remoteStub := &stubStreamRunner{
		handler: func(_ context.Context, _ string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
			if len(args) >= 1 && args[0] == "receive" {
				data, err := io.ReadAll(opts.Stdin)
				remoteReceived = string(data)
				return &runners.StreamResult{BytesIn: int64(len(data))}, err
			}
			if isZFSGet(args, "dle:branch") {
				_, _ = io.WriteString(opts.Stdout, zfsGetRow("cloud_pool/dataset_1@snap_01", "dle:branch", "agent-work"))
				return &runners.StreamResult{}, nil
			}
			if len(args) >= 3 && args[0] == "set" {
				remoteAppliedSets = append(remoteAppliedSets, args[1]+" "+args[2])
			}
			return &runners.StreamResult{}, nil
		},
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
		assert.Empty(t, remoteStub.calls, "dry_run must not invoke zfs receive")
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

		stub := &stubStreamRunner{
			handler: func(_ context.Context, _ string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
				if isZFSGet(args, "receive_resume_token") {
					_, _ = io.WriteString(opts.Stdout, zfsGetRow(zfsTarget(args), "receive_resume_token", crossPoolTok))
					return &runners.StreamResult{}, nil
				}
				if len(args) >= 1 && args[0] == "receive" {
					data, readErr := io.ReadAll(opts.Stdin)
					return &runners.StreamResult{BytesIn: int64(len(data))}, readErr
				}
				return &runners.StreamResult{}, nil
			},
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
				Arch:                     "arm64",
				PGMajor:                  18,
				PGMinor:                  1,
				GlibcVersion:             "2.39",
				CollationVersion:         "2.39",
				ZFSFeatures:              []string{"lz4_compress"},
				RequireMasked:            true,
				AllowedMaskingPolicySHAs: []string{bareSHA},
			},
		})
		router := s.newRouter()

		rec := httptest.NewRecorder()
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

		router.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		var recvRes models.PushReceiveResult
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &recvRes))
		assert.True(t, recvRes.Resumed)
		assert.Equal(t, "cloud_pool/branch/main@snap1", recvRes.Snapshot)

		// Verify governance provenance was stamped for the received snapshot.
		prov, ok := s.getGovernance().stamper.Get(governance.KindSnapshot, "cloud_pool/branch/main@snap1")
		require.True(t, ok, "governance provenance must be stamped after ReceiveStream succeeds")
		assert.True(t, prov.Masked)
		assert.Equal(t, bareSHA, prov.MaskingPolicySHA)
		assert.Equal(t, "main", prov.ParentBranch)
		assert.Equal(t, "18.1", prov.PGVersion)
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

// withUnsetGetDefault runs a fake command and, like zfs, answers a "zfs get" of one dataset with
// a row per property even when nothing is set: a get the fake left unanswered reads as unset.
func withUnsetGetDefault(
	name string,
	args []string,
	opts runners.StreamOptions,
	run func(runners.StreamOptions) (*runners.StreamResult, error),
) (*runners.StreamResult, error) {
	if name != "zfs" || len(args) < 3 || args[0] != "get" || slices.Contains(args, "-r") || opts.Stdout == nil {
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

		stub := &stubStreamRunner{
			handler: func(_ context.Context, _ string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
				if len(args) >= 1 && args[0] == "receive" {
					data, readErr := io.ReadAll(opts.Stdin)
					return &runners.StreamResult{BytesIn: int64(len(data))}, readErr
				}

				return &runners.StreamResult{}, nil
			},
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

		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		return rec
	}

	t.Run("a forced receive is refused while retrieval writes to the pool", func(t *testing.T) {
		for _, status := range []models.RetrievalStatus{models.Refreshing, models.Snapshotting, models.Renewed} {
			s, stub, router := newServer(t)
			s.Retrieval.State.SetStatus(status)

			rec := receive(router, "target_dataset=cloud_pool/branch/main&force=true", []byte("stream"))
			require.Equal(t, http.StatusBadRequest, rec.Code, "%s: %s", status, rec.Body.String())
			assert.Contains(t, rec.Body.String(), "refusing a forced receive")
			assert.Zero(t, receivesOf(stub), status)
		}
	})

	t.Run("the same receive without force goes through", func(t *testing.T) {
		s, stub, router := newServer(t)
		s.Retrieval.State.SetStatus(models.Refreshing)

		rec := receive(router, "target_dataset=cloud_pool/branch/main", []byte("stream"))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Equal(t, 1, receivesOf(stub))
	})

	t.Run("a forced receive goes through when nothing writes to the pool", func(t *testing.T) {
		s, stub, router := newServer(t)
		s.Retrieval.State.SetStatus(models.Finished)

		rec := receive(router, "target_dataset=cloud_pool/branch/main&force=true", []byte("stream"))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Equal(t, 1, receivesOf(stub))
	})

	t.Run("a forced dry run is not refused", func(t *testing.T) {
		s, _, router := newServer(t)
		s.Retrieval.State.SetStatus(models.Refreshing)

		rec := receive(router, "target_dataset=cloud_pool/branch/main&force=true&dry_run=true", nil)
		assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	})

	t.Run("a replication stream is refused before zfs receive runs", func(t *testing.T) {
		_, stub, router := newServer(t)

		// the begin record of a send stream: magic at byte 8, version info at byte 16 with the
		// compound header type in its two low bits.
		header := make([]byte, 24)
		binary.LittleEndian.PutUint64(header[8:], 0x2F5bacbac)
		binary.LittleEndian.PutUint64(header[16:], 0x2)

		rec := receive(router, "target_dataset=cloud_pool/branch/main&force=true", append(header, "payload"...))
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "replication streams")
		assert.NotContains(t, rec.Body.String(), "resume")
		assert.Zero(t, receivesOf(stub))
	})
}
