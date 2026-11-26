/*
2026 © Postgres.ai
*/

package pull

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/runners"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

type recordedCall struct {
	name  string
	args  []string
	stdin []byte
}

type fakeStreamRunner struct {
	mu      sync.Mutex
	calls   []recordedCall
	handler func(ctx context.Context, name string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error)
}

func (f *fakeStreamRunner) RunStream(
	ctx context.Context,
	name string,
	args []string,
	opts runners.StreamOptions,
) (*runners.StreamResult, error) {
	if f.handler != nil {
		return f.handler(ctx, name, args, opts)
	}

	var inData []byte
	if opts.Stdin != nil {
		var err error
		inData, err = io.ReadAll(opts.Stdin)
		if err != nil {
			return nil, err
		}
		if opts.OnProgress != nil && len(inData) > 0 {
			opts.OnProgress(int64(len(inData)))
		}
	}

	f.mu.Lock()
	f.calls = append(f.calls, recordedCall{
		name:  name,
		args:  append([]string(nil), args...),
		stdin: inData,
	})
	f.mu.Unlock()

	return &runners.StreamResult{BytesIn: int64(len(inData))}, nil
}

func (f *fakeStreamRunner) record(name string, args []string, stdin []byte) {
	f.mu.Lock()
	f.calls = append(f.calls, recordedCall{
		name:  name,
		args:  append([]string(nil), args...),
		stdin: stdin,
	})
	f.mu.Unlock()
}

func baseCompatibleEnv() LocalEnv {
	return LocalEnv{
		Arch:             "arm64",
		PGMajor:          18,
		PGMinor:          1,
		GlibcVersion:     "2.39",
		CollationVersion: "2.39",
		ZFSFeatures:      []string{"lz4_compress", "extensible_dataset", "large_blocks", "bookmarks"},
		RequireMasked:    true,
	}
}

func baseCompatibleManifest() models.SnapshotManifest {
	return models.SnapshotManifest{
		GUID:             "9002",
		SnapshotName:     "cloud_pool@snap_20261126_02",
		Branch:           "main",
		DataStateAt:      "20261126020000",
		Arch:             "aarch64",
		PGMajor:          18,
		PGMinor:          1,
		GlibcVersion:     "2.39",
		CollationVersion: "2.39",
		ZFSFeatures:      []string{"feature@lz4_compress", "extensible_dataset"},
		MaskingPolicySHA: "sha256:abc123def456",
		MaskedOnly:       true,
		HasBRTSubclones:  false,
		DLEProperties: map[string]string{
			"dle:branch":        "main",
			"dle:parent":        "cloud_pool@snap_20261126_01",
			"dle:message":       "bWFza2Vk",
			"dblab:datastateat": "20261126020000",
		},
		AvailableSnapshots: []models.SnapshotEntry{
			{GUID: "9001", SnapshotName: "cloud_pool@snap_20261126_01", Creation: 1700000100},
			{GUID: "9002", SnapshotName: "cloud_pool@snap_20261126_02", Creation: 1700000200},
		},
	}
}

func TestCompat_AllChecks(t *testing.T) {
	t.Run("compatible manifest passes with normalized arch and features", func(t *testing.T) {
		report := CheckCompatibility(baseCompatibleEnv(), baseCompatibleManifest())
		assert.True(t, report.Compatible)
		assert.Empty(t, report.Issues)
		assert.NoError(t, CompatibilityError(report))
	})

	t.Run("PG minor mismatch produces warning only", func(t *testing.T) {
		m := baseCompatibleManifest()
		m.PGMinor = 3
		report := CheckCompatibility(baseCompatibleEnv(), m)
		assert.True(t, report.Compatible)
		require.Len(t, report.Issues, 1)
		assert.Equal(t, "pg_minor", report.Issues[0].Check)
		assert.Equal(t, severityWarning, report.Issues[0].Severity)
	})

	t.Run("arch mismatch rejected", func(t *testing.T) {
		m := baseCompatibleManifest()
		m.Arch = "x86_64"
		report := CheckCompatibility(baseCompatibleEnv(), m)
		assert.False(t, report.Compatible)
		require.Error(t, CompatibilityError(report))
		assert.Contains(t, CompatibilityError(report).Error(), "arch")
	})

	t.Run("PG major mismatch rejected", func(t *testing.T) {
		m := baseCompatibleManifest()
		m.PGMajor = 17
		report := CheckCompatibility(baseCompatibleEnv(), m)
		assert.False(t, report.Compatible)
		assert.Contains(t, CompatibilityError(report).Error(), "pg_major")
	})

	t.Run("glibc mismatch rejected", func(t *testing.T) {
		m := baseCompatibleManifest()
		m.GlibcVersion = "2.36"
		report := CheckCompatibility(baseCompatibleEnv(), m)
		assert.False(t, report.Compatible)
		assert.Contains(t, CompatibilityError(report).Error(), "glibc_version")
	})

	t.Run("collation mismatch rejected", func(t *testing.T) {
		m := baseCompatibleManifest()
		m.CollationVersion = "2.36"
		report := CheckCompatibility(baseCompatibleEnv(), m)
		assert.False(t, report.Compatible)
		assert.Contains(t, CompatibilityError(report).Error(), "collation_version")
	})

	t.Run("missing ZFS feature flag rejected", func(t *testing.T) {
		m := baseCompatibleManifest()
		m.ZFSFeatures = []string{"lz4_compress", "zstd_compress", "block_cloning"}
		report := CheckCompatibility(baseCompatibleEnv(), m)
		assert.False(t, report.Compatible)
		assert.Contains(t, CompatibilityError(report).Error(), "zstd_compress")
		assert.Contains(t, CompatibilityError(report).Error(), "block_cloning")
	})

	t.Run("unmasked snapshot refused when policy requires masked-only", func(t *testing.T) {
		m := baseCompatibleManifest()
		m.MaskedOnly = false
		report := CheckCompatibility(baseCompatibleEnv(), m)
		assert.False(t, report.Compatible)
		assert.Contains(t, CompatibilityError(report).Error(), "masking_provenance")
	})

	t.Run("masked snapshot without policy SHA refused when masked-only required", func(t *testing.T) {
		m := baseCompatibleManifest()
		m.MaskingPolicySHA = ""
		report := CheckCompatibility(baseCompatibleEnv(), m)
		assert.False(t, report.Compatible)
		assert.Contains(t, CompatibilityError(report).Error(), "masking_policy_sha")
	})

	t.Run("disallowed masking policy SHA refused", func(t *testing.T) {
		env := baseCompatibleEnv()
		env.AllowedMaskingPolicySHAs = []string{"sha256:expected"}
		report := CheckCompatibility(env, baseCompatibleManifest())
		assert.False(t, report.Compatible)
		assert.Contains(t, CompatibilityError(report).Error(), "masking_provenance")
	})

	t.Run("uncollapsed PG18 BRT subclones rejected", func(t *testing.T) {
		m := baseCompatibleManifest()
		m.HasBRTSubclones = true
		report := CheckCompatibility(baseCompatibleEnv(), m)
		assert.False(t, report.Compatible)
		assert.Contains(t, CompatibilityError(report).Error(), "brt_subclones")
	})

	t.Run("HTTP header round-trip preserves LocalEnv", func(t *testing.T) {
		h := make(http.Header)
		ApplyEnvHeaders(h, baseCompatibleEnv())

		parsed, err := LocalEnvFromHeaders(h)
		require.NoError(t, err)
		assert.Equal(t, "arm64", parsed.Arch)
		assert.Equal(t, 18, parsed.PGMajor)
		assert.Equal(t, 1, parsed.PGMinor)
		assert.Equal(t, "2.39", parsed.GlibcVersion)
		assert.Equal(t, "2.39", parsed.CollationVersion)
		assert.True(t, parsed.RequireMasked)
		assert.Equal(t, []string{"lz4_compress", "extensible_dataset", "large_blocks", "bookmarks"}, parsed.ZFSFeatures)
	})
}

func TestNegotiate_GUIDAndResumeToken(t *testing.T) {
	compat := CheckCompatibility(baseCompatibleEnv(), baseCompatibleManifest())
	require.True(t, compat.Compatible)

	t.Run("negotiates incremental send across different pool names by portable GUID", func(t *testing.T) {
		localSnaps := []LocalSnapshot{
			{GUID: "8999", Name: "laptop_pool@snap_00", Creation: 1700000000},
			{GUID: "9001", Name: "laptop_pool@snap_01", Creation: 1700000100},
		}

		manifest := baseCompatibleManifest()
		manifest.AvailableSnapshots = []models.SnapshotEntry{
			{GUID: "8999", SnapshotName: "cloud_pool@snap_00", Creation: 1700000000},
			{GUID: "9001", SnapshotName: "cloud_pool@snap_20261126_01", Creation: 1700000100},
			{GUID: "9002", SnapshotName: "cloud_pool@snap_20261126_02", Creation: 1700000200},
		}

		plan, err := NegotiatePlan("cloud", localSnaps, "", manifest, compat)
		require.NoError(t, err)
		assert.Equal(t, models.PullModeIncremental, plan.Mode)
		assert.Equal(t, "9001", plan.BaseGUID)
		assert.Equal(t, "cloud_pool@snap_20261126_01", plan.BaseSnapshot)
		assert.Equal(t, "9002", plan.TargetGUID)

		sendArgs, err := BuildSendArgs(plan)
		require.NoError(t, err)
		assert.Equal(t, []string{"send", "-c", "-i", "cloud_pool@snap_20261126_01", "cloud_pool@snap_20261126_02"}, sendArgs)
	})

	t.Run("negotiates full send when no common GUID exists", func(t *testing.T) {
		localSnaps := []LocalSnapshot{
			{GUID: "7777", Name: "laptop_pool@unrelated", Creation: 1600000000},
		}

		plan, err := NegotiatePlan("cloud", localSnaps, "", baseCompatibleManifest(), compat)
		require.NoError(t, err)
		assert.Equal(t, models.PullModeFull, plan.Mode)
		assert.Empty(t, plan.BaseGUID)

		sendArgs, err := BuildSendArgs(plan)
		require.NoError(t, err)
		assert.Equal(t, []string{"send", "-c", "cloud_pool@snap_20261126_02"}, sendArgs)
	})

	t.Run("negotiates noop when target GUID is already local", func(t *testing.T) {
		localSnaps := []LocalSnapshot{
			{GUID: "9002", Name: "laptop_pool@snap_20261126_02", Creation: 1700000200},
		}

		plan, err := NegotiatePlan("cloud", localSnaps, "", baseCompatibleManifest(), compat)
		require.NoError(t, err)
		assert.Equal(t, models.PullModeNoop, plan.Mode)
		assert.Equal(t, "laptop_pool@snap_20261126_02", plan.BaseSnapshot)
	})

	t.Run("prioritizes resumable receive token over incremental and full", func(t *testing.T) {
		token := "1-c6454242b-130-789c636010600002"
		localSnaps := []LocalSnapshot{
			{GUID: "9001", Name: "laptop_pool@snap_01", Creation: 1700000100},
		}

		plan, err := NegotiatePlan("cloud", localSnaps, token, baseCompatibleManifest(), compat)
		require.NoError(t, err)
		assert.Equal(t, models.PullModeResume, plan.Mode)
		assert.Equal(t, token, plan.ResumeToken)

		sendArgs, err := BuildSendArgs(plan)
		require.NoError(t, err)
		assert.Equal(t, []string{"send", "-t", token}, sendArgs)

		recvArgs, err := BuildReceiveArgs("laptop_pool", false)
		require.NoError(t, err)
		assert.Equal(t, []string{"receive", "-s", "laptop_pool"}, recvArgs)
	})

	t.Run("blocks negotiation when compatibility report failed", func(t *testing.T) {
		m := baseCompatibleManifest()
		m.PGMajor = 16
		badCompat := CheckCompatibility(baseCompatibleEnv(), m)

		_, err := NegotiatePlan("cloud", nil, "", m, badCompat)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "pg_major")
	})
}

func TestHold_LifecycleAndTTLExpiry(t *testing.T) {
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	expiredTS := now.Add(-10 * 24 * time.Hour).Unix()
	freshTS := now.Add(-2 * time.Hour).Unix()

	fake := &fakeStreamRunner{}
	fake.handler = func(_ context.Context, name string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
		fake.record(name, args, nil)

		if len(args) >= 4 && args[0] == "list" && args[4] == "snapshot" {
			_, _ = io.WriteString(opts.Stdout, "9001\tlocal_pool@snap_old\t1700000100\n9002\tlocal_pool@snap_new\t1700000200\n")
			return &runners.StreamResult{}, nil
		}

		if len(args) >= 1 && args[0] == "holds" {
			lines := fmt.Sprintf(
				"local_pool@snap_old\tdle_pull_prod\t%d\nlocal_pool@snap_old\tuser_other_hold\t%d\nlocal_pool@snap_new\tdle_pull_prod\t%d\n",
				expiredTS, expiredTS, freshTS,
			)
			_, _ = io.WriteString(opts.Stdout, lines)
			return &runners.StreamResult{}, nil
		}

		if len(args) >= 5 && args[0] == "list" && args[4] == "bookmark" {
			lines := fmt.Sprintf(
				"local_pool#dle_pull_prod_snap_old\t%d\t9001\nlocal_pool#dle_pull_prod_snap_new\t%d\t9002\nlocal_pool#other_bm\t%d\t9000\n",
				expiredTS, freshTS, expiredTS,
			)
			_, _ = io.WriteString(opts.Stdout, lines)
			return &runners.StreamResult{}, nil
		}

		return &runners.StreamResult{}, nil
	}

	mgr := NewHoldManager(fake)

	tag, err := mgr.RotateHold(context.Background(), "local_pool@snap_old", "local_pool@snap_new", "prod", true)
	require.NoError(t, err)
	assert.Equal(t, "dle_pull_prod", tag)

	// Verify acquire happened before release and bookmark was created.
	require.GreaterOrEqual(t, len(fake.calls), 3)
	assert.Equal(t, []string{"hold", "dle_pull_prod", "local_pool@snap_new"}, fake.calls[0].args)
	assert.Equal(t, []string{"bookmark", "local_pool@snap_new", "local_pool#dle_pull_prod_snap_new"}, fake.calls[1].args)
	assert.Equal(t, []string{"release", "dle_pull_prod", "local_pool@snap_old"}, fake.calls[2].args)

	fake.calls = nil

	report, err := mgr.CleanupExpired(context.Background(), "local_pool", 7*24*time.Hour, now)
	require.NoError(t, err)

	// Only expired dle_pull_* holds and bookmarks should be cleaned up; fresh and non-pull entries stay untouched.
	require.Len(t, report.ReleasedHolds, 1)
	assert.Equal(t, "local_pool@snap_old", report.ReleasedHolds[0].Snapshot)
	assert.Equal(t, "dle_pull_prod", report.ReleasedHolds[0].Tag)

	require.Len(t, report.DestroyedBookmarks, 1)
	assert.Equal(t, "local_pool#dle_pull_prod_snap_old", report.DestroyedBookmarks[0].Name)
}

func TestManifest_DLEPropertiesAndRepoRoundTrip(t *testing.T) {
	fake := &fakeStreamRunner{}
	fake.handler = func(_ context.Context, name string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
		fake.record(name, args, nil)

		if len(args) >= 6 && args[0] == "get" && args[5] == "guid" {
			_, _ = io.WriteString(opts.Stdout, "9002\n")
			return &runners.StreamResult{}, nil
		}

		if len(args) >= 7 && args[0] == "get" && args[6] == "all" {
			raw := strings.Join([]string{
				"dle:branch\tmain",
				"dle:parent\tcloud_pool@snap_01",
				"dle:child\t-",
				"dle:message\taW5pdA==",
				"dblab:datastateat\t20261126020000",
				"compression\tlz4",
			}, "\n")
			_, _ = io.WriteString(opts.Stdout, raw)
			return &runners.StreamResult{}, nil
		}

		return &runners.StreamResult{}, nil
	}

	repo := models.NewRepo()
	repo.Branches["main"] = "cloud_pool@snap_02"
	repo.Snapshots["cloud_pool@snap_02"] = models.SnapshotDetails{
		ID:          "cloud_pool@snap_02",
		Parent:      "cloud_pool@snap_01",
		Branch:      []string{"main"},
		DataStateAt: "20261126020000",
	}

	manifest, err := BuildManifest(
		context.Background(),
		fake,
		"cloud_pool@snap_02",
		"main",
		baseCompatibleEnv(),
		true,
		"sha256:abc123",
		false,
		repo,
		[]models.SnapshotEntry{{GUID: "9002", SnapshotName: "cloud_pool@snap_02", Creation: 1700000200}},
	)
	require.NoError(t, err)
	assert.Equal(t, "9002", manifest.GUID)
	assert.Equal(t, "20261126020000", manifest.DataStateAt)
	assert.NotContains(t, manifest.DLEProperties, "compression")
	assert.NotContains(t, manifest.DLEProperties, "dle:child")

	rawJSON, err := MarshalManifest(manifest)
	require.NoError(t, err)

	decoded, err := UnmarshalManifest(rawJSON)
	require.NoError(t, err)
	assert.Equal(t, manifest.GUID, decoded.GUID)
	assert.Equal(t, manifest.DLEProperties, decoded.DLEProperties)
	require.NotNil(t, decoded.RepoMetadata)
	assert.Equal(t, "cloud_pool@snap_02", decoded.RepoMetadata.Branches["main"])

	rewritten := RewritePoolReferences(decoded.DLEProperties, "cloud_pool", "local_pool")
	assert.Equal(t, "local_pool@snap_01", rewritten["dle:parent"])

	fake.calls = nil
	applied, err := ApplyDLEProperties(context.Background(), fake, "local_pool@snap_02", rewritten)
	require.NoError(t, err)
	assert.Equal(t, 4, applied)

	// Sorted deterministic order of zfs set commands.
	assert.Equal(t, []string{"set", "dblab:datastateat=20261126020000", "local_pool@snap_02"}, fake.calls[0].args)
	assert.Equal(t, []string{"set", "dle:branch=main", "local_pool@snap_02"}, fake.calls[1].args)
	assert.Equal(t, []string{"set", "dle:message=aW5pdA==", "local_pool@snap_02"}, fake.calls[2].args)
	assert.Equal(t, []string{"set", "dle:parent=local_pool@snap_01", "local_pool@snap_02"}, fake.calls[3].args)

	// Disallowed property key must be rejected.
	_, err = ApplyDLEProperties(context.Background(), fake, "local_pool@snap_02", map[string]string{
		"mountpoint": "/etc",
	})
	require.Error(t, err)
}

func TestRemoteStore_CRUDAndPersistence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "remotes.json")
	store := NewRemoteStore(path)

	list, err := store.ListRemotes()
	require.NoError(t, err)
	assert.Empty(t, list)

	added, err := store.AddRemote(models.RemoteConfig{
		Name:     "prod-cloud",
		URL:      "https://dblab.example.com:2345/",
		TokenEnv: "DBLAB_PROD_TOKEN",
	})
	require.NoError(t, err)
	assert.Equal(t, "https://dblab.example.com:2345", added.URL)
	assert.False(t, added.AddedAt.IsZero())

	// Duplicate rejected.
	_, err = store.AddRemote(models.RemoteConfig{
		Name: "prod-cloud",
		URL:  "https://other.example.com",
	})
	require.ErrorIs(t, err, ErrRemoteExists)

	// Invalid inputs rejected.
	_, err = store.AddRemote(models.RemoteConfig{Name: "bad name", URL: "https://ok.example.com"})
	require.Error(t, err)
	_, err = store.AddRemote(models.RemoteConfig{Name: "ok", URL: "ftp://bad.example.com"})
	require.Error(t, err)

	// Reload from disk.
	reloaded := NewRemoteStore(path)
	got, err := reloaded.GetRemote("prod-cloud")
	require.NoError(t, err)
	assert.Equal(t, added.URL, got.URL)
	assert.Equal(t, "DBLAB_PROD_TOKEN", got.TokenEnv)

	t.Setenv("DBLAB_PROD_TOKEN", "secret-token")
	assert.Equal(t, "secret-token", ResolveToken(got))

	require.NoError(t, reloaded.RemoveRemote("prod-cloud"))
	_, err = reloaded.GetRemote("prod-cloud")
	require.ErrorIs(t, err, ErrRemoteNotFound)
}

func TestPull_EndToEndIncrementalAndResume(t *testing.T) {
	streamPayload := bytes.Repeat([]byte("ZFS-COMPRESSED-INCREMENTAL-STREAM-"), 512)
	manifest := baseCompatibleManifest()

	var (
		mu             sync.Mutex
		streamQueries  []string
		receivedToken  string
		streamHitCount int
	)

	remoteSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		receivedToken = r.Header.Get("Verification-Token")
		mu.Unlock()

		switch {
		case r.URL.Path == "/pull/manifest/main":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(manifest)

		case r.URL.Path == "/pull/stream":
			mu.Lock()
			streamQueries = append(streamQueries, r.URL.RawQuery)
			streamHitCount++
			mu.Unlock()
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(streamPayload)

		default:
			http.NotFound(w, r)
		}
	}))
	defer remoteSrv.Close()

	store := NewRemoteStore(filepath.Join(t.TempDir(), "remotes.json"))
	t.Setenv("TEST_PULL_TOKEN", "tok-123")
	_, err := store.AddRemote(models.RemoteConfig{
		Name:     "cloud",
		URL:      remoteSrv.URL,
		TokenEnv: "TEST_PULL_TOKEN",
	})
	require.NoError(t, err)

	t.Run("incremental pull streams into zfs receive -s, reapplies dle props, and rotates holds", func(t *testing.T) {
		var (
			receivedBytes []byte
			progressCalls int
			lastProgress  int64
		)

		fake := &fakeStreamRunner{}
		fake.handler = func(_ context.Context, name string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
			if len(args) >= 5 && args[0] == "list" && args[4] == "snapshot" {
				fake.record(name, args, nil)
				_, _ = io.WriteString(opts.Stdout, "9001\tlocal_pool@snap_20261126_01\t1700000100\n")
				return &runners.StreamResult{}, nil
			}

			if len(args) >= 5 && args[0] == "get" && args[4] == "receive_resume_token" {
				fake.record(name, args, nil)
				_, _ = io.WriteString(opts.Stdout, "-\n")
				return &runners.StreamResult{}, nil
			}

			if len(args) >= 1 && args[0] == "receive" {
				data, err := io.ReadAll(opts.Stdin)
				if err != nil {
					return nil, err
				}
				receivedBytes = data
				if opts.OnProgress != nil {
					opts.OnProgress(int64(len(data)))
				}
				fake.record(name, args, data)
				return &runners.StreamResult{BytesIn: int64(len(data))}, nil
			}

			fake.record(name, args, nil)
			return &runners.StreamResult{}, nil
		}

		syncer := NewSyncer(store, fake, baseCompatibleEnv(), "local_pool")
		result, err := syncer.Pull(context.Background(), models.PullRequest{
			Remote: "cloud",
			Branch: "main",
		}, func(n int64) {
			progressCalls++
			lastProgress = n
		})
		require.NoError(t, err)

		assert.Equal(t, models.PullModeIncremental, result.Mode)
		assert.Equal(t, "9001", result.BaseGUID)
		assert.Equal(t, "9002", result.TargetGUID)
		assert.Equal(t, "local_pool@snap_20261126_02", result.LocalSnapshot)
		assert.Equal(t, int64(len(streamPayload)), result.BytesTransferred)
		assert.Equal(t, 4, result.PropertiesApplied)
		assert.Equal(t, "dle_pull_cloud", result.HoldTag)
		assert.Equal(t, streamPayload, receivedBytes)
		assert.GreaterOrEqual(t, progressCalls, 1)
		assert.Equal(t, int64(len(streamPayload)), lastProgress)

		mu.Lock()
		assert.Equal(t, "tok-123", receivedToken)
		require.NotEmpty(t, streamQueries)
		assert.Contains(t, streamQueries[len(streamQueries)-1], "base_guid=9001")
		assert.Contains(t, streamQueries[len(streamQueries)-1], "target_guid=9002")
		mu.Unlock()
	})

	t.Run("resumes interrupted transfer via receive_resume_token", func(t *testing.T) {
		resumeToken := "1-c6454242b-130-789c636010600002"
		attempt := 0

		fake := &fakeStreamRunner{}
		fake.handler = func(_ context.Context, name string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
			fake.record(name, args, nil)

			if len(args) >= 5 && args[0] == "list" && args[4] == "snapshot" {
				_, _ = io.WriteString(opts.Stdout, "9001\tlocal_pool@snap_20261126_01\t1700000100\n")
				return &runners.StreamResult{}, nil
			}

			if len(args) >= 5 && args[0] == "get" && args[4] == "receive_resume_token" {
				if attempt == 0 {
					_, _ = io.WriteString(opts.Stdout, "-\n")
				} else {
					_, _ = io.WriteString(opts.Stdout, resumeToken+"\n")
				}
				return &runners.StreamResult{}, nil
			}

			if len(args) >= 1 && args[0] == "receive" {
				attempt++
				if attempt == 1 {
					// Simulate mid-stream interruption after reading part of the stream.
					buf := make([]byte, 512)
					n, _ := opts.Stdin.Read(buf)
					return &runners.StreamResult{BytesIn: int64(n)}, errors.New("connection reset by peer")
				}

				data, err := io.ReadAll(opts.Stdin)
				if err != nil {
					return nil, err
				}
				return &runners.StreamResult{BytesIn: int64(len(data))}, nil
			}

			return &runners.StreamResult{}, nil
		}

		syncer := NewSyncer(store, fake, baseCompatibleEnv(), "local_pool")

		// First attempt fails mid-stream and reports resumability.
		partialRes, err := syncer.Pull(context.Background(), models.PullRequest{
			Remote: "cloud",
			Branch: "main",
		}, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "resumable with receive_resume_token")
		require.NotNil(t, partialRes)
		assert.Greater(t, partialRes.BytesTransferred, int64(0))

		// Second attempt picks up receive_resume_token and completes.
		resumedRes, err := syncer.Pull(context.Background(), models.PullRequest{
			Remote: "cloud",
			Branch: "main",
			Resume: true,
		}, nil)
		require.NoError(t, err)
		assert.Equal(t, models.PullModeResume, resumedRes.Mode)
		assert.True(t, resumedRes.Resumed)

		mu.Lock()
		assert.Contains(t, streamQueries[len(streamQueries)-1], "resume_token="+resumeToken)
		mu.Unlock()
	})
}
