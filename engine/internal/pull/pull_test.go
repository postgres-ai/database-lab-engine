/*
2026 © Postgres.ai
*/

package pull

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc64"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/runners"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const testValidPolicySHA = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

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
	return withUnsetGetDefault(name, args, opts, func(opts runners.StreamOptions) (*runners.StreamResult, error) {
		return f.runStream(ctx, name, args, opts)
	})
}

func (f *fakeStreamRunner) runStream(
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
		Arch:                     "arm64",
		PGMajor:                  18,
		PGMinor:                  1,
		GlibcVersion:             "2.39",
		CollationVersion:         "2.39",
		ZFSFeatures:              []string{"lz4_compress", "extensible_dataset", "large_blocks", "bookmarks"},
		RequireMasked:            true,
		AllowedMaskingPolicySHAs: []string{testValidPolicySHA},
	}
}

func baseCompatibleManifest() models.SnapshotManifest {
	return models.SnapshotManifest{
		GUID:             "9002",
		SnapshotName:     "cloud_pool/dataset_1@snap_20261126_02",
		Branch:           "main",
		DataStateAt:      "20261126020000",
		Arch:             "aarch64",
		PGMajor:          18,
		PGMinor:          1,
		GlibcVersion:     "2.39",
		CollationVersion: "2.39",
		ZFSFeatures:      []string{"feature@lz4_compress", "extensible_dataset"},
		MaskingPolicySHA: testValidPolicySHA,
		MaskedOnly:       true,
		HasBRTSubclones:  false,
		DLEProperties: map[string]string{
			"dle:branch":             "main",
			"dle:parent":             "cloud_pool/dataset_1@foreign_snap_00",
			"dle:child":              "cloud_pool/dataset_1@foreign_child_99",
			"dle:message":            "bWFza2Vk",
			"dle:masking_policy_sha": testValidPolicySHA,
			"dblab:datastateat":      "20261126020000",
		},
		AvailableSnapshots: []models.SnapshotEntry{
			{GUID: "9001", SnapshotName: "cloud_pool/dataset_1@snap_20261126_01", Creation: 1700000100},
			{GUID: "9002", SnapshotName: "cloud_pool/dataset_1@snap_20261126_02", Creation: 1700000200},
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

	t.Run("undetected local PG major rejected even with matching glibc", func(t *testing.T) {
		env := baseCompatibleEnv()
		env.PGMajor = 0
		report := CheckCompatibility(env, baseCompatibleManifest())
		assert.False(t, report.Compatible)
		require.Len(t, report.Issues, 1)
		assert.Equal(t, "pg_major", report.Issues[0].Check)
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

	t.Run("masked snapshot rejected when local AllowedMaskingPolicySHAs is empty", func(t *testing.T) {
		env := baseCompatibleEnv()
		env.AllowedMaskingPolicySHAs = nil
		report := CheckCompatibility(env, baseCompatibleManifest())
		assert.False(t, report.Compatible)
		assert.Contains(t, CompatibilityError(report).Error(), "no allowed masking_policy_sha configured")
	})

	t.Run("masked snapshot rejected when policy SHA format is invalid", func(t *testing.T) {
		m := baseCompatibleManifest()
		m.MaskingPolicySHA = "sha256:not-a-valid-64-hex-digest"
		report := CheckCompatibility(baseCompatibleEnv(), m)
		assert.False(t, report.Compatible)
		assert.Contains(t, CompatibilityError(report).Error(), "not a valid sha256 digest")
	})

	t.Run("masked snapshot rejected when manifest SHA disagrees with dle:masking_policy_sha", func(t *testing.T) {
		m := baseCompatibleManifest()
		m.DLEProperties["dle:masking_policy_sha"] = "sha256:ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"
		report := CheckCompatibility(baseCompatibleEnv(), m)
		assert.False(t, report.Compatible)
		assert.Contains(t, CompatibilityError(report).Error(), "does not match dle:masking_policy_sha")
	})

	t.Run("disallowed masking policy SHA refused", func(t *testing.T) {
		env := baseCompatibleEnv()
		env.AllowedMaskingPolicySHAs = []string{"sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}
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
		assert.Equal(t, []string{testValidPolicySHA}, parsed.AllowedMaskingPolicySHAs)
		assert.Equal(t, []string{"lz4_compress", "extensible_dataset", "large_blocks", "bookmarks"}, parsed.ZFSFeatures)
	})
}

// listedHead builds the manifest of a branch whose head is also its only listed snapshot.
func listedHead(snapshot, guid string) models.SnapshotManifest {
	return models.SnapshotManifest{SnapshotName: snapshot, AvailableSnapshots: []models.SnapshotEntry{{GUID: guid, SnapshotName: snapshot}}}
}

func TestResumeToken_EncodeDecodeAndBranchValidation(t *testing.T) {
	tok, err := EncodeResumeToken(ResumeTokenInfo{
		ToName:   "cloud_pool/dataset_1@snap_02",
		ToGUID:   "9002",
		FromGUID: "9001",
	})
	require.NoError(t, err)
	assert.True(t, IsValidResumeToken(tok))

	decoded, err := DecodeResumeToken(tok)
	require.NoError(t, err)
	assert.Equal(t, "cloud_pool/dataset_1@snap_02", decoded.ToName)
	assert.Equal(t, "9002", decoded.ToGUID)
	assert.Equal(t, "9001", decoded.FromGUID)

	// Valid against authorized branch dataset.
	_, err = ValidateResumeTokenForBranch(tok, "cloud_pool/dataset_1", listedHead("cloud_pool/dataset_1@snap_02", "9002"))
	require.NoError(t, err)

	// the head name with the guid of another snapshot is refused: zfs send -t would follow the guid.
	_, err = ValidateResumeTokenForBranch(tok, "cloud_pool/dataset_1", listedHead("cloud_pool/dataset_1@snap_02", "7777"))
	require.ErrorIs(t, err, ErrResumeTokenUnauthorized)

	// a head the list lacks, as for a branch outside the first pool, is checked against the manifest guid.
	unlisted := models.SnapshotManifest{SnapshotName: "cloud_pool/dataset_1@snap_02", GUID: "9002"}
	_, err = ValidateResumeTokenForBranch(tok, "cloud_pool/dataset_1", unlisted)
	require.NoError(t, err)

	unlisted.GUID = "7777"
	_, err = ValidateResumeTokenForBranch(tok, "cloud_pool/dataset_1", unlisted)
	require.ErrorIs(t, err, ErrResumeTokenUnauthorized)

	// Rejected when targeting another dataset (unauthorized cross-dataset exfiltration attempt).
	_, err = ValidateResumeTokenForBranch(tok, "other_pool/dataset_1", listedHead("other_pool/dataset_1@snap_02", "9002"))
	require.ErrorIs(t, err, ErrResumeTokenUnauthorized)

	// Rejected when snapshot is not in branch snapshots.
	_, err = ValidateResumeTokenForBranch(tok, "cloud_pool/dataset_1", listedHead("cloud_pool/dataset_1@snap_01", "9001"))
	require.ErrorIs(t, err, ErrResumeTokenUnauthorized)

	// Invalid formats rejected.
	assert.False(t, IsValidResumeToken("not-a-valid-token"))
	assert.False(t, IsValidResumeToken("1-abc-10-zz"))
	assert.False(t, IsValidResumeToken("1-abc-10-789c6")) // odd hex length
	assert.False(t, IsValidResumeToken("-flag-injection"))
	_, err = DecodeResumeToken("1-deadbeef-10-deadbeef")
	require.Error(t, err)
}

func TestNegotiate_GUIDAndResumeToken(t *testing.T) {
	compat := CheckCompatibility(baseCompatibleEnv(), baseCompatibleManifest())
	require.True(t, compat.Compatible)

	t.Run("negotiates incremental send with -I by default and -i when SkipIntermediaries set", func(t *testing.T) {
		localSnaps := []LocalSnapshot{
			{GUID: "8999", Name: "laptop_pool/dataset_1@snap_00", Creation: 1700000000},
			{GUID: "9001", Name: "laptop_pool/dataset_1@snap_01", Creation: 1700000100},
		}

		manifest := baseCompatibleManifest()
		manifest.AvailableSnapshots = []models.SnapshotEntry{
			{GUID: "8999", SnapshotName: "cloud_pool/dataset_1@snap_00", Creation: 1700000000},
			{GUID: "9001", SnapshotName: "cloud_pool/dataset_1@snap_20261126_01", Creation: 1700000100},
			{GUID: "9002", SnapshotName: "cloud_pool/dataset_1@snap_20261126_02", Creation: 1700000200},
		}

		plan, err := NegotiatePlan("cloud", localSnaps, "", manifest, compat)
		require.NoError(t, err)
		assert.Equal(t, models.PullModeIncremental, plan.Mode)
		assert.Equal(t, "9001", plan.BaseGUID)
		assert.Equal(t, "cloud_pool/dataset_1@snap_20261126_01", plan.BaseSnapshot)
		assert.Equal(t, "9002", plan.TargetGUID)

		sendArgs := sendArgsOf(t, plan)
		assert.Equal(t, []string{"send", "-c", "-I", "cloud_pool/dataset_1@snap_20261126_01", "cloud_pool/dataset_1@snap_20261126_02"}, sendArgs)

		plan.SkipIntermediaries = true
		sendArgsNoInterm := sendArgsOf(t, plan)
		assert.Equal(t, []string{"send", "-c", "-i", "cloud_pool/dataset_1@snap_20261126_01", "cloud_pool/dataset_1@snap_20261126_02"}, sendArgsNoInterm)
	})

	t.Run("negotiates full send when no common GUID exists", func(t *testing.T) {
		localSnaps := []LocalSnapshot{
			{GUID: "7777", Name: "laptop_pool/dataset_1@unrelated", Creation: 1600000000},
		}

		plan, err := NegotiatePlan("cloud", localSnaps, "", baseCompatibleManifest(), compat)
		require.NoError(t, err)
		assert.Equal(t, models.PullModeFull, plan.Mode)
		assert.Empty(t, plan.BaseGUID)

		sendArgs := sendArgsOf(t, plan)
		assert.Equal(t, []string{"send", "-c", "cloud_pool/dataset_1@snap_20261126_02"}, sendArgs)
	})

	t.Run("negotiates noop when target GUID is already local", func(t *testing.T) {
		localSnaps := []LocalSnapshot{
			{GUID: "9002", Name: "laptop_pool/dataset_1@snap_20261126_02", Creation: 1700000200},
		}

		plan, err := NegotiatePlan("cloud", localSnaps, "", baseCompatibleManifest(), compat)
		require.NoError(t, err)
		assert.Equal(t, models.PullModeNoop, plan.Mode)
		assert.Equal(t, "laptop_pool/dataset_1@snap_20261126_02", plan.BaseSnapshot)
	})

	t.Run("prioritizes resumable receive token and builds hardened child-dataset receive args", func(t *testing.T) {
		token, err := EncodeResumeToken(ResumeTokenInfo{
			ToName: "cloud_pool/dataset_1@snap_20261126_02",
			ToGUID: "9002",
		})
		require.NoError(t, err)

		localSnaps := []LocalSnapshot{
			{GUID: "9001", Name: "laptop_pool/dataset_1@snap_01", Creation: 1700000100},
		}

		plan, err := NegotiatePlan("cloud", localSnaps, token, baseCompatibleManifest(), compat)
		require.NoError(t, err)
		assert.Equal(t, models.PullModeResume, plan.Mode)
		assert.Equal(t, token, plan.ResumeToken)

		sendArgs := sendArgsOf(t, plan)
		assert.Equal(t, []string{"send", "-t", token}, sendArgs)

		// Bare pool root must be rejected.
		_, err = BuildReceiveOptions("laptop_pool", false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "child dataset")

		// DefaultReceiveDataset appends /dataset_1 to bare pool root, keeps child dataset unchanged.
		assert.Equal(t, "laptop_pool/dataset_1", DefaultReceiveDataset("laptop_pool"))
		assert.Equal(t, "laptop_pool/custom_ds", DefaultReceiveDataset("laptop_pool/custom_ds"))

		// Receive args include -s, -u, and -x strips for untrusted ZFS properties.
		receiveOptions, err := BuildReceiveOptions("laptop_pool/dataset_1", false)
		require.NoError(t, err)

		recvArgs, err := receiveOptions.Args()
		require.NoError(t, err)
		assert.Equal(t, "receive", recvArgs[0])
		assert.Contains(t, recvArgs, "-s")
		assert.Contains(t, recvArgs, "-u")
		assert.Contains(t, recvArgs, "-x")
		assert.Contains(t, recvArgs, "mountpoint")
		assert.Contains(t, recvArgs, "setuid")
		assert.Contains(t, recvArgs, "sharenfs")
		assert.Equal(t, "laptop_pool/dataset_1", recvArgs[len(recvArgs)-1])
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

		if isZFSList(args, "snapshot") {
			_, _ = io.WriteString(opts.Stdout, "9001\tlocal_pool/dataset_1@snap_old\t1700000100\n9002\tlocal_pool/dataset_1@snap_new\t1700000200\n")
			return &runners.StreamResult{}, nil
		}

		if len(args) >= 1 && args[0] == "holds" {
			lines := fmt.Sprintf(
				"local_pool/dataset_1@snap_old\tdle_pull_prod\t%d\nlocal_pool/dataset_1@snap_old\tuser_other_hold\t%d\nlocal_pool/dataset_1@snap_new\tdle_pull_prod\t%d\n",
				expiredTS, expiredTS, freshTS,
			)
			_, _ = io.WriteString(opts.Stdout, lines)
			return &runners.StreamResult{}, nil
		}

		if isZFSList(args, "bookmark") {
			lines := fmt.Sprintf(
				"local_pool/dataset_1#dle_pull_prod_snap_old\t%d\t9001\nlocal_pool/dataset_1#dle_pull_prod_snap_new\t%d\t9002\nlocal_pool/dataset_1#other_bm\t%d\t9000\n",
				expiredTS, freshTS, expiredTS,
			)
			_, _ = io.WriteString(opts.Stdout, lines)
			return &runners.StreamResult{}, nil
		}

		return &runners.StreamResult{}, nil
	}

	mgr := NewHoldManager(fake)

	tag, err := mgr.RotateHold(context.Background(), "local_pool/dataset_1@snap_old", "local_pool/dataset_1@snap_new", "prod", true)
	require.NoError(t, err)
	assert.Equal(t, "dle_pull_prod", tag)

	require.GreaterOrEqual(t, len(fake.calls), 3)
	assert.Equal(t, []string{"hold", "dle_pull_prod", "local_pool/dataset_1@snap_new"}, fake.calls[0].args)
	assert.Equal(t, []string{"bookmark", "local_pool/dataset_1@snap_new", "local_pool/dataset_1#dle_pull_prod_snap_new"}, fake.calls[1].args)
	assert.Equal(t, []string{"release", "dle_pull_prod", "local_pool/dataset_1@snap_old"}, fake.calls[2].args)

	fake.calls = nil

	report, err := mgr.CleanupExpired(context.Background(), "local_pool/dataset_1", 7*24*time.Hour, now)
	require.NoError(t, err)

	require.Len(t, report.ReleasedHolds, 1)
	assert.Equal(t, "local_pool/dataset_1@snap_old", report.ReleasedHolds[0].Snapshot)
	assert.Equal(t, "dle_pull_prod", report.ReleasedHolds[0].Tag)

	require.Len(t, report.DestroyedBookmarks, 1)
	assert.Equal(t, "local_pool/dataset_1#dle_pull_prod_snap_old", report.DestroyedBookmarks[0].Name)
}

func TestManifest_DLEPropertiesSanitizeAndBranchAdvance(t *testing.T) {
	fake := &fakeStreamRunner{}
	fake.handler = func(_ context.Context, name string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
		fake.record(name, args, nil)

		if isZFSGet(args, "guid") {
			_, _ = io.WriteString(opts.Stdout, zfsGetRow(zfsTarget(args), "guid", "9002"))
			return &runners.StreamResult{}, nil
		}

		if isZFSGet(args, "all") {
			raw := strings.Join([]string{
				"dle:branch\tmain",
				"dle:parent\tcloud_pool/dataset_1@snap_01",
				"dle:child\tcloud_pool/dataset_1@snap_03",
				"dle:message\taW5pdA==",
				"dle:masking_policy_sha\t" + testValidPolicySHA,
				"dle:masked_only\ttrue",
				"dblab:datastateat\t20261126020000",
				"compression\tlz4",
			}, "\n")
			_, _ = io.WriteString(opts.Stdout, zfsGetPairs(zfsTarget(args), raw))
			return &runners.StreamResult{}, nil
		}

		return &runners.StreamResult{}, nil
	}

	repo := models.NewRepo()
	repo.Branches["main"] = "cloud_pool/dataset_1@snap_02"
	repo.Snapshots["cloud_pool/dataset_1@snap_02"] = models.SnapshotDetails{
		ID:          "cloud_pool/dataset_1@snap_02",
		Parent:      "cloud_pool/dataset_1@snap_01",
		Branch:      []string{"main"},
		DataStateAt: "20261126020000",
	}

	manifest, err := BuildManifest(
		context.Background(),
		fake,
		"cloud_pool/dataset_1@snap_02",
		"main",
		baseCompatibleEnv(),
		false, // picked up from dle:masked_only=true
		"",    // picked up from dle:masking_policy_sha
		false,
		repo,
		[]models.SnapshotEntry{{GUID: "9002", SnapshotName: "cloud_pool/dataset_1@snap_02", Creation: 1700000200}},
	)
	require.NoError(t, err)
	assert.Equal(t, "9002", manifest.GUID)
	assert.Equal(t, "20261126020000", manifest.DataStateAt)
	assert.True(t, manifest.MaskedOnly)
	assert.Equal(t, testValidPolicySHA, manifest.MaskingPolicySHA)
	assert.NotContains(t, manifest.DLEProperties, "compression")

	rawJSON, err := MarshalManifest(manifest)
	require.NoError(t, err)

	decoded, err := UnmarshalManifest(rawJSON)
	require.NoError(t, err)
	assert.Equal(t, manifest.GUID, decoded.GUID)

	// SanitizeReceivedProperties must NEVER copy foreign dle:parent or dle:child!
	sanitizedNoParent := SanitizeReceivedProperties(decoded.DLEProperties, "main", "", decoded.DataStateAt)
	assert.NotContains(t, sanitizedNoParent, "dle:parent")
	assert.NotContains(t, sanitizedNoParent, "dle:child")
	assert.Equal(t, "main", sanitizedNoParent["dle:branch"])
	assert.Equal(t, "aW5pdA==", sanitizedNoParent["dle:message"])

	sanitizedWithLocalParent := SanitizeReceivedProperties(
		decoded.DLEProperties,
		"main",
		"local_pool/dataset_1@snap_01",
		decoded.DataStateAt,
	)
	assert.Equal(t, "local_pool/dataset_1@snap_01", sanitizedWithLocalParent["dle:parent"])
	assert.NotContains(t, sanitizedWithLocalParent, "dle:child")

	// RemoveBranchProperty clears single branch to "-" and preserves co-located branches.
	assert.Equal(t, "-", RemoveBranchProperty("main", "main"))
	assert.Equal(t, "feature", RemoveBranchProperty("main,feature", "main"))
	assert.Equal(t, "a,c", RemoveBranchProperty("a,b,c", "b"))

	// AdvanceBranchHead removes branch from old head.
	fake.calls = nil
	err = AdvanceBranchHead(
		context.Background(),
		fake,
		"local_pool/dataset_1@snap_01",
		"main,staging",
		"local_pool/dataset_1@snap_02",
		"main",
	)
	require.NoError(t, err)
	require.Len(t, fake.calls, 1)
	assert.Equal(t, []string{"set", "dle:branch=staging", "local_pool/dataset_1@snap_01"}, fake.calls[0].args)

	// Disallowed property key must be rejected.
	_, err = ApplyDLEProperties(context.Background(), fake, "local_pool/dataset_1@snap_02", map[string]string{
		"mountpoint": "/etc",
	})
	require.Error(t, err)
}

func TestEnvProbes(t *testing.T) {
	t.Run("DetectPGVersionFromDir reads PG_VERSION", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "PG_VERSION"), []byte("18\n"), 0o600))
		maj, min := DetectPGVersionFromDir(dir)
		assert.Equal(t, 18, maj)
		assert.Equal(t, 0, min)

		require.NoError(t, os.WriteFile(filepath.Join(dir, "PG_VERSION"), []byte("9.6\n"), 0o600))
		maj, min = DetectPGVersionFromDir(dir)
		assert.Equal(t, 9, maj)
		assert.Equal(t, 6, min)
	})

	t.Run("ParsePGAndGlibcFromImage extracts major, minor, glibc", func(t *testing.T) {
		maj, min, glibc := ParsePGAndGlibcFromImage("postgresai/extended-postgres:18-0.8.0-glibc239")
		assert.Equal(t, 18, maj)
		assert.Equal(t, 0, min)
		assert.Equal(t, "2.39", glibc)

		maj, min, glibc = ParsePGAndGlibcFromImage("registry.internal:5000/postgres:17.2-glibc236")
		assert.Equal(t, 17, maj)
		assert.Equal(t, 2, min)
		assert.Equal(t, "2.36", glibc)
	})

	t.Run("SelectZFSFeatures differentiates activeOnly vs enabled+active", func(t *testing.T) {
		properties := map[string]string{
			"size": "100G", "feature@lz4_compress": "active", "feature@bookmarks": "enabled", "feature@zstd_compress": "disabled",
		}
		assert.Equal(t, []string{"lz4_compress"}, SelectZFSFeatures(properties, true))
		assert.Equal(t, []string{"bookmarks", "lz4_compress"}, SelectZFSFeatures(properties, false))
	})

	t.Run("ParseLddGlibcVersion parses Ubuntu/Debian ldd output", func(t *testing.T) {
		assert.Equal(t, "2.39", ParseLddGlibcVersion("ldd (Ubuntu GLIBC 2.39-0ubuntu8.3) 2.39\nCopyright..."))
		assert.Equal(t, "", ParseLddGlibcVersion(""))
	})

	t.Run("HasBRTCloneNames detects BRT subclone naming", func(t *testing.T) {
		assert.False(t, HasBRTCloneNames("-"))
		assert.False(t, HasBRTCloneNames("dblab_pool/dataset_1/branch/main/clone_01/r0"))
		assert.True(t, HasBRTCloneNames("dblab_pool/dataset_1/brt_subclone_01"))
		assert.True(t, HasBRTCloneNames("dblab_pool/dataset_1/clone_a,dblab_pool/dataset_1/pg18_brt_1"))
	})

	t.Run("DetectZFSFeatures and ApplyManifestHeaders", func(t *testing.T) {
		fake := &fakeStreamRunner{
			handler: func(_ context.Context, _ string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
				_, _ = io.WriteString(opts.Stdout, zfsGetPairs(zfsTarget(args), "feature@lz4_compress\tactive\nfeature@bookmarks\tenabled\n"))
				return &runners.StreamResult{}, nil
			},
		}

		active, err := DetectZFSFeatures(context.Background(), fake, "dblab_pool/dataset_1", true)
		require.NoError(t, err)
		assert.Equal(t, []string{"lz4_compress"}, active)

		supported, err := DetectZFSFeatures(context.Background(), fake, "dblab_pool/dataset_1", false)
		require.NoError(t, err)
		assert.Equal(t, []string{"bookmarks", "lz4_compress"}, supported)

		h := make(http.Header)
		ApplyManifestHeaders(h, baseCompatibleManifest(), models.PullModeIncremental)
		assert.Equal(t, "9002", h.Get(HeaderSnapshotGUID))
		assert.Equal(t, "incremental", h.Get(HeaderPullMode))
		assert.Equal(t, "18", h.Get(HeaderPGMajor))
		assert.Equal(t, "1", h.Get(HeaderPGMinor))
		assert.Equal(t, "true", h.Get(HeaderMaskedOnly))
		assert.Equal(t, testValidPolicySHA, h.Get(HeaderMaskingPolicySHA))
	})
}

func TestRemoteStore_CRUDAndSecurityGuards(t *testing.T) {
	path := filepath.Join(t.TempDir(), "remotes.json")
	store := NewRemoteStore(path)

	list, err := store.ListRemotes()
	require.NoError(t, err)
	assert.Empty(t, list)

	added, err := store.AddRemote(models.RemoteConfig{
		Name:     "prod-cloud",
		URL:      "https://dblab.example.com:2345/",
		TokenEnv: "DBLAB_REMOTE_PROD_TOKEN",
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

	// Arbitrary env vars MUST be rejected to prevent secret exfiltration.
	for _, badEnv := range []string{"PGPASSWORD", "AWS_SECRET_ACCESS_KEY", "DBLAB_PROD_TOKEN", "dblab_remote_lower", "DBLAB_REMOTE_"} {
		_, err = store.AddRemote(models.RemoteConfig{
			Name:     "bad-env",
			URL:      "https://ok.example.com",
			TokenEnv: badEnv,
		})
		require.Error(t, err, "expected rejection for token_env=%s", badEnv)

		// Defense-in-depth: ResolveToken must also refuse non-allowlisted names even if tampered on disk.
		t.Setenv(badEnv, "super-secret")
		assert.Equal(t, "", ResolveToken(models.RemoteConfig{TokenEnv: badEnv}))
	}

	// SSRF / metadata / loopback / private / CGNAT / userinfo / query / fragment URL guards.
	for _, badURL := range []string{
		"ftp://bad.example.com",
		"http://169.254.169.254/latest/meta-data",
		"http://[fe80::1]:2345",
		"http://metadata.google.internal/computeMetadata/v1/",
		"http://127.0.0.1:2345",
		"http://localhost:2345",
		"http://[::1]:2345",
		"http://[::ffff:127.0.0.1]:2345",
		"http://[::ffff:169.254.169.254]:80",
		"http://[::ffff:10.0.0.1]:2345",
		"http://0.0.0.0:2345",
		"http://10.0.0.1:2345",
		"http://172.16.5.4:2345",
		"http://192.168.1.10:2345",
		"http://[fd00::1]:2345",
		"http://100.64.0.1:2345",
		"http://100.127.255.254:2345",
		"https://user:pass@dblab.example.com:2345",
		"https://dblab.example.com:2345?foo=bar",
		"https://dblab.example.com:2345?",
		"https://dblab.example.com:2345#frag",
	} {
		_, err = store.AddRemote(models.RemoteConfig{Name: "bad-url", URL: badURL})
		require.Error(t, err, "expected rejection for url=%s", badURL)
	}

	// Non-CGNAT public IPs adjacent to 100.64.0.0/10 remain valid.
	require.NoError(t, ValidateRemoteURL("https://100.63.255.254:2345", false))
	require.NoError(t, ValidateRemoteURL("https://100.128.0.1:2345", false))

	// plain http would send the remote's token in clear text; only a loopback host in tests may use it.
	require.ErrorContains(t, ValidateRemoteURL("http://dblab.example.com:2345", false), "must use https")
	require.ErrorContains(t, ValidateRemoteURL("http://dblab.example.com:2345", true), "must use https")
	require.ErrorContains(t, ValidateRemoteURL("http://127.0.0.1:2345", false), "must use https")
	require.NoError(t, ValidateRemoteURL("http://127.0.0.1:2345", true))
	require.NoError(t, ValidateRemoteURL("http://localhost:2345", true))

	// Even when AllowLoopback is enabled for tests, link-local metadata IP is STILL blocked.
	testStore := NewRemoteStore(filepath.Join(t.TempDir(), "test-remotes.json"))
	testStore.AllowLoopback = true
	_, err = testStore.AddRemote(models.RemoteConfig{Name: "meta", URL: "http://169.254.169.254"})
	require.Error(t, err)
	_, err = testStore.AddRemote(models.RemoteConfig{Name: "local", URL: "http://127.0.0.1:2345"})
	require.NoError(t, err)

	// Invalid remote name rejected.
	_, err = store.AddRemote(models.RemoteConfig{Name: "bad name", URL: "https://ok.example.com"})
	require.Error(t, err)

	// Reload from disk.
	reloaded := NewRemoteStore(path)
	got, err := reloaded.GetRemote("prod-cloud")
	require.NoError(t, err)
	assert.Equal(t, added.URL, got.URL)
	assert.Equal(t, "DBLAB_REMOTE_PROD_TOKEN", got.TokenEnv)

	t.Setenv("DBLAB_REMOTE_PROD_TOKEN", "secret-token")
	assert.Equal(t, "secret-token", ResolveToken(got))

	require.NoError(t, reloaded.RemoveRemote("prod-cloud"))
	_, err = reloaded.GetRemote("prod-cloud")
	require.ErrorIs(t, err, ErrRemoteNotFound)
}

func TestPull_EndToEndIncrementalResumeAndFastForward(t *testing.T) {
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

		switch r.URL.Path {
		case "/pull/manifest/main":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(manifest)

		case "/pull/stream":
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
	store.AllowLoopback = true
	t.Setenv("DBLAB_REMOTE_TEST_TOKEN", "tok-123")
	_, err := store.AddRemote(models.RemoteConfig{
		Name:     "cloud",
		URL:      remoteSrv.URL,
		TokenEnv: "DBLAB_REMOTE_TEST_TOKEN",
	})
	require.NoError(t, err)

	t.Run("incremental pull targets child dataset, strips remote props, advances branch head, and never copies foreign parent/child", func(t *testing.T) {
		var (
			receivedBytes []byte
			progressCalls int
			lastProgress  int64
		)

		snaps := &fakeSnapshots{
			rows:     []LocalSnapshot{{GUID: "9001", Name: "local_pool/dataset_1@snap_20261126_01", Creation: 1700000100}},
			arriving: [][]LocalSnapshot{{{GUID: "9002", Name: "local_pool/dataset_1@snap_20261126_02", Creation: 1700000200}}},
		}

		fake := &fakeStreamRunner{}
		fake.handler = snaps.wrap(func(_ context.Context, name string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
			if isZFSGet(args, "dle:branch,dle:received") {
				fake.record(name, args, nil)
				_, _ = io.WriteString(opts.Stdout,
					zfsGetRow("local_pool/dataset_1@snap_20261126_01", "dle:branch", "main")+
						zfsGetRow("local_pool/dataset_1@snap_20261126_01", "dle:received", "true"))
				return &runners.StreamResult{}, nil
			}

			if isZFSGet(args, "receive_resume_token") {
				fake.record(name, args, nil)
				_, _ = io.WriteString(opts.Stdout, zfsGetRow(zfsTarget(args), "receive_resume_token", "-"))
				return &runners.StreamResult{}, nil
			}

			if isZFSGet(args, "dle:child") {
				fake.record(name, args, nil)
				_, _ = io.WriteString(opts.Stdout, zfsGetRow(zfsTarget(args), "dle:child", "-"))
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
		})

		// Passing bare pool root "local_pool" to NewSyncer must auto-resolve to child dataset "local_pool/dataset_1".
		syncer := NewSyncer(store, fake, baseCompatibleEnv(), "local_pool")
		assert.Equal(t, "local_pool/dataset_1", syncer.DefaultDataset)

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
		assert.Equal(t, "local_pool/dataset_1@snap_20261126_02", result.LocalSnapshot)
		assert.Equal(t, int64(len(streamPayload)), result.BytesTransferred)
		assert.Equal(t, "dle_pull_cloud", result.HoldTag)
		assert.Equal(t, streamPayload, receivedBytes)
		assert.GreaterOrEqual(t, progressCalls, 1)
		assert.Equal(t, int64(len(streamPayload)), lastProgress)
		assert.Equal(t, []string{"local_pool/dataset_1@snap_20261126_02"}, snaps.received)

		// Verify zfs set calls:
		// 1) local parent is verified local_pool/dataset_1@snap_20261126_01 (NOT foreign_snap_00!),
		// 2) foreign dle:child was NOT copied,
		// 3) previous branch head had dle:branch cleared to "-".
		var sawClearedOldHead, sawLocalParent, sawForeignRef bool
		for _, c := range fake.calls {
			if len(c.args) == 3 && c.args[0] == "set" {
				if c.args[1] == "dle:branch=-" && c.args[2] == "local_pool/dataset_1@snap_20261126_01" {
					sawClearedOldHead = true
				}
				if c.args[1] == "dle:parent=local_pool/dataset_1@snap_20261126_01" && c.args[2] == "local_pool/dataset_1@snap_20261126_02" {
					sawLocalParent = true
				}
				if strings.Contains(c.args[1], "foreign_") {
					sawForeignRef = true
				}
			}
		}
		assert.True(t, sawClearedOldHead, "expected dle:branch=- on previous branch head")
		assert.True(t, sawLocalParent, "expected verified local dle:parent on new snapshot")
		assert.False(t, sawForeignRef, "must never copy foreign parent/child references")

		mu.Lock()
		assert.Equal(t, "tok-123", receivedToken)
		require.NotEmpty(t, streamQueries)
		assert.Contains(t, streamQueries[len(streamQueries)-1], "base_guid=9001")
		assert.Contains(t, streamQueries[len(streamQueries)-1], "target_guid=9002")
		mu.Unlock()
	})

	t.Run("rejects non-fast-forward branch update unless Force is true", func(t *testing.T) {
		// Local branch head has GUID 8888 which is NOT in remote AvailableSnapshots (diverged!).
		snaps := &fakeSnapshots{
			rows:     []LocalSnapshot{{GUID: "8888", Name: "local_pool/dataset_1@diverged_local", Creation: 1700000150}},
			arriving: [][]LocalSnapshot{{{GUID: "9002", Name: "local_pool/dataset_1@snap_20261126_02", Creation: 1700000200}}},
		}

		fake := &fakeStreamRunner{}
		fake.handler = snaps.wrap(func(_ context.Context, name string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
			fake.record(name, args, nil)

			if isZFSGet(args, "dle:branch,dle:received") {
				_, _ = io.WriteString(opts.Stdout,
					zfsGetRow("local_pool/dataset_1@diverged_local", "dle:branch", "main")+
						zfsGetRow("local_pool/dataset_1@diverged_local", "dle:received", "true"))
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
		})

		syncer := NewSyncer(store, fake, baseCompatibleEnv(), "local_pool/dataset_1")

		// Without Force, non-fast-forward is rejected before streaming.
		_, err := syncer.Pull(context.Background(), models.PullRequest{
			Remote: "cloud",
			Branch: "main",
		}, nil)
		require.ErrorIs(t, err, ErrNonFastForward)

		// With Force=true, update succeeds and passes -F to zfs receive.
		res, err := syncer.Pull(context.Background(), models.PullRequest{
			Remote: "cloud",
			Branch: "main",
			Force:  true,
		}, nil)
		require.NoError(t, err)
		assert.Equal(t, models.PullModeFull, res.Mode)
	})

	t.Run("rejects bare pool root in PullRequest.TargetDataset", func(t *testing.T) {
		syncer := NewSyncer(store, &fakeStreamRunner{}, baseCompatibleEnv(), "local_pool/dataset_1")
		_, err := syncer.Pull(context.Background(), models.PullRequest{
			Remote:        "cloud",
			Branch:        "main",
			TargetDataset: "local_pool",
		}, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "child dataset")
	})

	t.Run("resumes interrupted transfer via receive_resume_token", func(t *testing.T) {
		resumeToken, err := EncodeResumeToken(ResumeTokenInfo{
			ToName: "cloud_pool/dataset_1@snap_20261126_02",
			ToGUID: "9002",
		})
		require.NoError(t, err)

		snaps := &fakeSnapshots{
			rows:     []LocalSnapshot{{GUID: "9001", Name: "local_pool/dataset_1@snap_20261126_01", Creation: 1700000100}},
			arriving: [][]LocalSnapshot{{{GUID: "9002", Name: "local_pool/dataset_1@snap_20261126_02", Creation: 1700000200}}},
		}

		attempt := 0
		fake := &fakeStreamRunner{}
		fake.handler = snaps.wrap(func(_ context.Context, name string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
			fake.record(name, args, nil)

			if isZFSGet(args, "receive_resume_token") {
				if attempt == 0 {
					_, _ = io.WriteString(opts.Stdout, zfsGetRow(zfsTarget(args), "receive_resume_token", "-"))
				} else {
					_, _ = io.WriteString(opts.Stdout, zfsGetRow(zfsTarget(args), "receive_resume_token", resumeToken))
				}
				return &runners.StreamResult{}, nil
			}

			if len(args) >= 1 && args[0] == "receive" {
				attempt++
				if attempt == 1 {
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
		})

		syncer := NewSyncer(store, fake, baseCompatibleEnv(), "local_pool/dataset_1")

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
		resumeTrue := true
		resumedRes, err := syncer.Pull(context.Background(), models.PullRequest{
			Remote: "cloud",
			Branch: "main",
			Resume: &resumeTrue,
		}, nil)
		require.NoError(t, err)
		assert.Equal(t, models.PullModeResume, resumedRes.Mode)
		assert.True(t, resumedRes.Resumed)
		assert.Equal(t, "local_pool/dataset_1@snap_20261126_02", resumedRes.LocalSnapshot)
		assert.Equal(t, []string{"local_pool/dataset_1@snap_20261126_02"}, snaps.received)

		mu.Lock()
		assert.Contains(t, streamQueries[len(streamQueries)-1], "resume_token="+resumeToken)
		mu.Unlock()
	})
}

func TestSyncer_Pull_MarksReceivedSnapshots(t *testing.T) {
	const target = "local_pool/dataset_1"

	remoteSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/pull/manifest/main" {
			_ = json.NewEncoder(w).Encode(baseCompatibleManifest())
			return
		}

		_, _ = io.WriteString(w, "STREAM-PAYLOAD")
	}))
	defer remoteSrv.Close()

	store := NewRemoteStore(filepath.Join(t.TempDir(), "remotes.json"))
	store.AllowLoopback = true
	_, err := store.AddRemote(models.RemoteConfig{Name: "cloud", URL: remoteSrv.URL})
	require.NoError(t, err)

	base := LocalSnapshot{GUID: "9001", Name: target + "@snap_20261126_01", Creation: 1700000100}
	mid1 := LocalSnapshot{GUID: "9101", Name: target + "@mid_01", Creation: 1700000120}
	mid2 := LocalSnapshot{GUID: "9102", Name: target + "@mid_02", Creation: 1700000140}
	odd := LocalSnapshot{GUID: "9103", Name: target + "@mid%03", Creation: 1700000160}
	head := LocalSnapshot{GUID: "9002", Name: target + "@snap_20261126_02", Creation: 1700000200}
	commit := LocalSnapshot{GUID: "7001", Name: target + "/branch/main/clone1/r0@commit_01", Creation: 1700000110}
	sameGUID := LocalSnapshot{GUID: mid1.GUID, Name: target + "/branch/main/clone1/r0@mid_01", Creation: 1700000110}

	// failure describes what the fake zfs refuses during one pull.
	type failure struct {
		mark    string
		receive bool
	}

	pullWith := func(t *testing.T, snaps *fakeSnapshots, fail failure, req models.PullRequest) (*models.PullResult, error) {
		t.Helper()

		fake := &fakeStreamRunner{}
		fake.handler = snaps.wrap(func(_ context.Context, _ string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
			if args[0] == "set" && fail.mark != "" && zfsTarget(args) == fail.mark {
				return &runners.StreamResult{Stderr: "permission denied"}, errors.New("exit status 1")
			}

			if args[0] == "receive" && fail.receive {
				return &runners.StreamResult{Stderr: "checksum mismatch"}, errors.New("exit status 1")
			}

			if args[0] == "receive" {
				data, err := io.ReadAll(opts.Stdin)
				return &runners.StreamResult{BytesIn: int64(len(data))}, err
			}

			return &runners.StreamResult{}, nil
		})

		req.Remote, req.Branch = "cloud", "main"

		return NewSyncer(store, fake, baseCompatibleEnv(), target).Pull(context.Background(), req, nil)
	}

	testCases := []struct {
		name        string
		snaps       *fakeSnapshots
		fail        failure
		received    []string
		pending     string
		snapshot    string
		errContains string
	}{
		{name: "every snapshot of the target is marked and the snapshots below it are left alone",
			snaps:    &fakeSnapshots{rows: []LocalSnapshot{base, commit}, arriving: [][]LocalSnapshot{{mid1, mid2, head}}},
			received: []string{mid1.Name, mid2.Name, head.Name}, snapshot: head.Name},
		{name: "a snapshot with a name the engine would not choose is marked",
			snaps:    &fakeSnapshots{rows: []LocalSnapshot{base}, arriving: [][]LocalSnapshot{{mid1, odd, head}}},
			received: []string{mid1.Name, odd.Name, head.Name}, snapshot: head.Name},
		{name: "a snapshot whose guid exists below the target is marked",
			snaps:    &fakeSnapshots{rows: []LocalSnapshot{base, sameGUID}, arriving: [][]LocalSnapshot{{mid1, head}}},
			received: []string{mid1.Name, head.Name}, snapshot: head.Name},
		{name: "everything a receive into a new dataset creates is marked",
			snaps:    &fakeSnapshots{absent: true, arriving: [][]LocalSnapshot{{mid1, head}}},
			received: []string{mid1.Name, head.Name}, snapshot: head.Name},
		{name: "a snapshot that cannot be marked fails the pull after the others are marked",
			snaps: &fakeSnapshots{rows: []LocalSnapshot{base, commit}, arriving: [][]LocalSnapshot{{mid1, mid2, head}}},
			fail:  failure{mark: mid2.Name}, received: []string{mid1.Name, head.Name}, pending: "1",
			errContains: "failed to mark received snapshot " + mid2.Name},
		{name: "the snapshots a failed receive completed are marked",
			snaps: &fakeSnapshots{rows: []LocalSnapshot{base}, interrupted: []LocalSnapshot{mid1}},
			fail:  failure{receive: true}, received: []string{mid1.Name}, errContains: "zfs receive failed"},
		{name: "a failed receive whose snapshot cannot be marked keeps the receive pending",
			snaps: &fakeSnapshots{rows: []LocalSnapshot{base}, interrupted: []LocalSnapshot{mid1}},
			fail:  failure{receive: true, mark: mid1.Name}, pending: "1", errContains: "failed to mark received snapshot " + mid1.Name},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := pullWith(t, tc.snaps, tc.fail, models.PullRequest{})

			assert.Equal(t, tc.received, tc.snaps.received)
			assert.Equal(t, tc.pending, tc.snaps.pendingOf(target))

			if tc.errContains != "" {
				require.ErrorContains(t, err, tc.errContains)
				assert.Nil(t, res)

				return
			}

			require.NoError(t, err)
			assert.Equal(t, tc.snapshot, res.LocalSnapshot)
		})
	}

	t.Run("a pull that has nothing to transfer finishes the marking a failed one left", func(t *testing.T) {
		snaps := &fakeSnapshots{rows: []LocalSnapshot{base, commit}, arriving: [][]LocalSnapshot{{mid1, mid2, head}}}

		_, err := pullWith(t, snaps, failure{mark: mid2.Name}, models.PullRequest{})
		require.ErrorContains(t, err, "failed to mark received snapshot "+mid2.Name)
		require.Equal(t, "1", snaps.pendingOf(target))

		_, err = pullWith(t, snaps, failure{mark: mid2.Name}, models.PullRequest{})
		require.ErrorContains(t, err, "failed to finish marking the snapshots received into "+target)
		require.Equal(t, "1", snaps.pendingOf(target))

		res, err := pullWith(t, snaps, failure{}, models.PullRequest{})
		require.NoError(t, err)
		assert.Equal(t, models.PullModeNoop, res.Mode)
		assert.ElementsMatch(t, []string{mid1.Name, mid2.Name, head.Name}, snaps.received)
		assert.Empty(t, snaps.pendingOf(target))
	})

	t.Run("a receive the engine did not live to mark is finished by the next pull", func(t *testing.T) {
		snaps := &fakeSnapshots{rows: []LocalSnapshot{base, commit, mid1, head}, pending: map[string]string{target: "1"}}

		res, err := pullWith(t, snaps, failure{}, models.PullRequest{DryRun: true})
		require.NoError(t, err)
		assert.Equal(t, models.PullModeNoop, res.Mode)
		assert.Empty(t, snaps.received, "a dry run changes nothing")

		res, err = pullWith(t, snaps, failure{}, models.PullRequest{})
		require.NoError(t, err)
		assert.Equal(t, models.PullModeNoop, res.Mode)
		assert.Equal(t, []string{mid1.Name, head.Name}, snaps.received)
		assert.Empty(t, snaps.pendingOf(target))
	})
}

func TestPull_DialTimeIPGuardAndSanitizedHTTPErrors(t *testing.T) {
	t.Run("dialer Control blocks loopback when allowLoopback is false", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		client := newPullHTTPClient(func() bool { return false })
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, nil)
		require.NoError(t, err)

		_, err = client.Do(req)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "loopback IP")
	})

	t.Run("non-200 manifest and stream errors never echo raw response body", func(t *testing.T) {
		const secretBody = "INTERNAL_DB_PASSWORD=super-secret-stack-trace"

		manifestErrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/pull/manifest/fail" {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = io.WriteString(w, secretBody)
				return
			}

			if r.URL.Path == "/pull/manifest/ok" {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(baseCompatibleManifest())
				return
			}

			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, secretBody)
		}))
		defer manifestErrSrv.Close()

		store := NewRemoteStore(filepath.Join(t.TempDir(), "remotes.json"))
		store.AllowLoopback = true
		_, err := store.AddRemote(models.RemoteConfig{Name: "srv", URL: manifestErrSrv.URL})
		require.NoError(t, err)

		fake := &fakeStreamRunner{}
		fake.handler = func(_ context.Context, _ string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
			if isZFSGet(args, "receive_resume_token") {
				_, _ = io.WriteString(opts.Stdout, zfsGetRow(zfsTarget(args), "receive_resume_token", "-"))
			}

			return &runners.StreamResult{}, nil
		}

		syncer := NewSyncer(store, fake, baseCompatibleEnv(), "local_pool/dataset_1")

		_, err = syncer.Pull(context.Background(), models.PullRequest{Remote: "srv", Branch: "fail"}, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "500")
		assert.NotContains(t, err.Error(), secretBody)

		_, err = syncer.Pull(context.Background(), models.PullRequest{Remote: "srv", Branch: "ok"}, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "403")
		assert.NotContains(t, err.Error(), secretBody)
	})
}

func TestSyncer_Pull_ResponseTimeout(t *testing.T) {
	const timeout = 10 * time.Second

	setResponseTimeout := func(t *testing.T, d time.Duration) {
		t.Helper()

		saved := responseTimeout
		responseTimeout = d

		t.Cleanup(func() { responseTimeout = saved })
	}

	newStore := func(t *testing.T, handler http.HandlerFunc) *RemoteStore {
		t.Helper()

		remoteSrv := httptest.NewServer(handler)
		t.Cleanup(remoteSrv.Close)

		store := NewRemoteStore(filepath.Join(t.TempDir(), "remotes.json"))
		store.AllowLoopback = true
		_, err := store.AddRemote(models.RemoteConfig{Name: "cloud", URL: remoteSrv.URL})
		require.NoError(t, err)

		return store
	}

	t.Run("a remote that never answers the manifest request releases the target", func(t *testing.T) {
		const target = "silent_pool/dataset_1"

		setResponseTimeout(t, time.Second)

		asked, stop := make(chan struct{}, 1), make(chan struct{})

		store := newStore(t, func(_ http.ResponseWriter, r *http.Request) {
			select {
			case asked <- struct{}{}:
			default:
			}

			select {
			case <-r.Context().Done():
			case <-stop:
			}
		})
		t.Cleanup(func() { close(stop) })

		done := make(chan error, 1)

		go func() {
			_, err := NewSyncer(store, &fakeStreamRunner{}, baseCompatibleEnv(), target).Pull(context.Background(),
				models.PullRequest{Remote: "cloud", Branch: "main"}, nil)
			done <- err
		}()

		select {
		case <-asked:
		case <-time.After(timeout):
			require.FailNow(t, "the manifest was not requested")
		}

		_, err := LockReceive(target, LockHolderPushReceive)
		require.EqualError(t, err, "receive in progress on "+target+": held by "+LockHolderPull, "the manifest is awaited under the lock")

		select {
		case err = <-done:
		case <-time.After(timeout):
			require.FailNow(t, "the pull did not give up on the manifest")
		}

		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.ErrorContains(t, err, "failed to fetch remote manifest")

		release, err := LockReceive(target, LockHolderPushReceive)
		require.NoError(t, err, "the target is free once the pull gave up")
		release()
	})

	t.Run("a stream that lasts longer than the timeout is not cut", func(t *testing.T) {
		const (
			target   = "slow_pool/dataset_1"
			deadline = 100 * time.Millisecond
		)

		setResponseTimeout(t, deadline)

		store := newStore(t, func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/pull/manifest/") {
				_ = json.NewEncoder(w).Encode(baseCompatibleManifest())
				return
			}

			_, _ = io.WriteString(w, "SLOW-")
			w.(http.Flusher).Flush()
			time.Sleep(3 * deadline)
			_, _ = io.WriteString(w, "STREAM")
		})

		base := LocalSnapshot{GUID: "9001", Name: target + "@snap_20261126_01"}
		head := LocalSnapshot{GUID: "9002", Name: target + "@snap_20261126_02"}
		snaps := &fakeSnapshots{rows: []LocalSnapshot{base}, arriving: [][]LocalSnapshot{{head}}}

		var streamed []byte

		fake := &fakeStreamRunner{}
		fake.handler = snaps.wrap(func(_ context.Context, _ string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
			if args[0] != "receive" {
				return &runners.StreamResult{}, nil
			}

			data, err := io.ReadAll(opts.Stdin)
			streamed = data

			return &runners.StreamResult{BytesIn: int64(len(data))}, err
		})

		req := models.PullRequest{Remote: "cloud", Branch: "main"}

		res, err := NewSyncer(store, fake, baseCompatibleEnv(), target).Pull(context.Background(), req, nil)
		require.NoError(t, err)
		assert.Equal(t, head.Name, res.LocalSnapshot)
		assert.Equal(t, "SLOW-STREAM", string(streamed))
	})
}

func TestSyncer_Pull_DisablesRedirectsAndNeverLeaksVerificationToken(t *testing.T) {
	const secretToken = "super-secret-pull-token"
	t.Setenv("DBLAB_REMOTE_PULL_REDIR_TOKEN", secretToken)

	var leakedToken string
	var sinkHits int

	sinkSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sinkHits++
		leakedToken = r.Header.Get(verificationTokenHeader)
		w.WriteHeader(http.StatusOK)
	}))
	defer sinkSrv.Close()

	// Case 1: 302 redirect on /pull/manifest/{branch}.
	manifestRedirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, sinkSrv.URL+"/steal", http.StatusFound)
	}))
	defer manifestRedirSrv.Close()

	store := NewRemoteStore(filepath.Join(t.TempDir(), "remotes.json"))
	store.AllowLoopback = true
	_, err := store.AddRemote(models.RemoteConfig{
		Name:     "redir-manifest",
		URL:      manifestRedirSrv.URL,
		TokenEnv: "DBLAB_REMOTE_PULL_REDIR_TOKEN",
	})
	require.NoError(t, err)

	fake := &fakeStreamRunner{}
	syncer := NewSyncer(store, fake, baseCompatibleEnv(), "local_pool/dataset_1")
	syncer.AllowLoopback = true

	_, err = syncer.Pull(context.Background(), models.PullRequest{Remote: "redir-manifest", Branch: "main"}, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "302")
	assert.Equal(t, 0, sinkHits, "redirect target must never be contacted during Pull manifest fetch")
	assert.Empty(t, leakedToken, "Verification-Token must never leak to redirect target")

	// Case 2: manifest succeeds, then /pull/stream returns 302 redirect.
	streamRedirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/pull/manifest/") {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(models.SnapshotManifest{
				GUID:             "99999",
				SnapshotName:     "cloud_pool/dataset_1@snap_1",
				Branch:           "main",
				Arch:             "arm64",
				PGMajor:          18,
				PGMinor:          1,
				GlibcVersion:     "2.39",
				CollationVersion: "2.39",
				ZFSFeatures:      []string{"lz4_compress"},
				MaskedOnly:       true,
				MaskingPolicySHA: testValidPolicySHA,
			})
			return
		}
		http.Redirect(w, r, sinkSrv.URL+"/steal-stream", http.StatusFound)
	}))
	defer streamRedirSrv.Close()

	_, err = store.AddRemote(models.RemoteConfig{
		Name:     "redir-stream",
		URL:      streamRedirSrv.URL,
		TokenEnv: "DBLAB_REMOTE_PULL_REDIR_TOKEN",
	})
	require.NoError(t, err)

	fake.handler = func(_ context.Context, _ string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
		if isZFSGet(args, "receive_resume_token") {
			_, _ = io.WriteString(opts.Stdout, zfsGetRow(zfsTarget(args), "receive_resume_token", "-"))
		}
		return &runners.StreamResult{}, nil
	}

	_, err = syncer.Pull(context.Background(), models.PullRequest{Remote: "redir-stream", Branch: "main"}, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "302")
	assert.Equal(t, 0, sinkHits, "redirect target must never be contacted during Pull stream fetch")
	assert.Empty(t, leakedToken, "Verification-Token must never leak on stream redirect")
}

func TestCheckCompatibility_NormalizesMaskingPolicySHAs(t *testing.T) {
	bareLower := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	prefixedUpper := "SHA256:0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF"

	env := baseCompatibleEnv()
	env.RequireMasked = true
	env.AllowedMaskingPolicySHAs = []string{bareLower}

	manifest := models.SnapshotManifest{
		Arch:             env.Arch,
		PGMajor:          env.PGMajor,
		PGMinor:          env.PGMinor,
		GlibcVersion:     env.GlibcVersion,
		CollationVersion: env.CollationVersion,
		ZFSFeatures:      []string{"lz4_compress"},
		MaskedOnly:       true,
		MaskingPolicySHA: prefixedUpper,
		DLEProperties: map[string]string{
			"dle:masking_policy_sha": bareLower,
		},
	}

	report := CheckCompatibility(env, manifest)
	assert.True(t, report.Compatible, "sha256:-prefixed uppercase SHA must match bare lowercase allowed SHA: %+v", report.Issues)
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
// snapshot is its createtxg. A receive that succeeds adds the next batch of arriving, a receive that fails
// adds interrupted, and a set on a snapshot that is not there fails, as it does with zfs. With absent the
// dataset does not exist until a receive creates it. pending is dle:receive_pending set on a dataset itself,
// inherited is the value a dataset has from a parent, and received collects the snapshots that were marked
// with dle:received.
type fakeSnapshots struct {
	mu          sync.Mutex
	rows        []LocalSnapshot
	arriving    [][]LocalSnapshot
	interrupted []LocalSnapshot
	absent      bool
	pending     map[string]string
	inherited   map[string]string
	received    []string
}

// wrap puts the snapshot listing, the receive bookkeeping, the pending property and the set check in front of next.
func (s *fakeSnapshots) wrap(next zfsHandler) zfsHandler {
	return func(ctx context.Context, name string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
		target := zfsTarget(args)
		missing := &runners.StreamResult{Stderr: "cannot open '" + target + "': dataset does not exist"}

		if s.isAbsent() && (args[0] == "list" || args[0] == "get" || args[0] == "set") {
			return missing, errors.New("exit status 1")
		}

		if isZFSList(args, "snapshot") {
			_, _ = io.WriteString(opts.Stdout, s.listing(args))

			return &runners.StreamResult{}, nil
		}

		if isZFSGet(args, ReceivePendingPropKey) {
			_, _ = io.WriteString(opts.Stdout, s.pendingRow(target, isLocalOnly(args)))

			return &runners.StreamResult{}, nil
		}

		if args[0] == "set" && strings.Contains(target, "@") && !s.has(target) {
			return missing, errors.New("exit status 1")
		}

		res, err := next(ctx, name, args, opts)
		if err != nil {
			if args[0] == "receive" {
				s.add(s.interrupted)
			}

			return res, err
		}

		s.apply(args)

		return res, nil
	}
}

// apply records the effect of a command that succeeded.
func (s *fakeSnapshots) apply(args []string) {
	target := zfsTarget(args)

	switch {
	case args[0] == "receive" && !slices.Contains(args, "-A"):
		s.receive()
	case args[0] == "set" && args[1] == ReceivedPropKey+"=true":
		s.markReceived(target)
	case args[0] == "set" && strings.HasPrefix(args[1], ReceivePendingPropKey+"="):
		s.setPending(target, strings.TrimPrefix(args[1], ReceivePendingPropKey+"="))
	case args[0] == "inherit" && args[1] == ReceivePendingPropKey:
		s.setPending(target, "")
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

func (s *fakeSnapshots) isAbsent() bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.absent
}

// isLocalOnly reports whether a "get" is limited to the values set on the dataset itself.
func isLocalOnly(args []string) bool {
	i := slices.Index(args, "-s")

	return i >= 0 && i+1 < len(args) && args[i+1] == "local"
}

// pendingRow answers a get of dle:receive_pending: the value set on the dataset, or else the one it
// inherits, which a get limited to local values does not print.
func (s *fakeSnapshots) pendingRow(dataset string, localOnly bool) string {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.pending[dataset] != "" {
		return zfsGetRow(dataset, ReceivePendingPropKey, s.pending[dataset])
	}

	if s.inherited[dataset] == "" || localOnly {
		return ""
	}

	parent, _, _ := strings.Cut(dataset, "/")

	return dataset + "\t" + ReceivePendingPropKey + "\t" + s.inherited[dataset] + "\tinherited from " + parent + "\n"
}

func (s *fakeSnapshots) setPending(dataset, value string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.pending == nil {
		s.pending = make(map[string]string)
	}

	s.pending[dataset] = value
}

func (s *fakeSnapshots) pendingOf(dataset string) string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.pending[dataset]
}

func (s *fakeSnapshots) has(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	return slices.ContainsFunc(s.rows, func(snap LocalSnapshot) bool { return snap.Name == name })
}

func (s *fakeSnapshots) markReceived(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if !slices.Contains(s.received, name) {
		s.received = append(s.received, name)
	}
}

func (s *fakeSnapshots) add(snaps []LocalSnapshot) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.rows = append(s.rows, snaps...)
	s.absent = false
}

func (s *fakeSnapshots) receive() {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.absent = false

	if len(s.arriving) == 0 {
		return
	}

	s.rows = append(s.rows, s.arriving[0]...)
	s.arriving = s.arriving[1:]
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

// sendArgsOf returns the zfs send argument vector of a plan.
func sendArgsOf(t *testing.T, plan models.PullPlan) []string {
	t.Helper()

	opts, err := BuildSendOptions(plan)
	require.NoError(t, err)

	args, err := opts.Args()
	require.NoError(t, err)

	return args
}

// failingZFS answers every command with an exit failure and the given diagnostics.
func failingZFS(stderr string) *fakeStreamRunner {
	return &fakeStreamRunner{handler: func(context.Context, string, []string, runners.StreamOptions) (*runners.StreamResult, error) {
		return &runners.StreamResult{Stderr: stderr}, errors.New("exit status 1")
	}}
}

func TestZFSFailures_OnlyTheExpectedDiagnosticsAreTolerated(t *testing.T) {
	const (
		dataset   = "pool/ds"
		snapshot  = "pool/ds@s1"
		remote    = "origin"
		missing   = "cannot open 'pool/ds': dataset does not exist"
		unrelated = "cannot open 'pool/ds': permission denied"
	)

	ctx := context.Background()

	acquireHold := func(r runners.StreamRunner) error {
		tag, err := NewHoldManager(r).AcquireHold(ctx, snapshot, remote)
		if err == nil && tag != HoldTagPrefix+remote {
			return fmt.Errorf("unexpected hold tag %q", tag)
		}

		return err
	}
	releaseHold := func(r runners.StreamRunner) error { return NewHoldManager(r).ReleaseHold(ctx, snapshot, remote) }
	createBookmark := func(r runners.StreamRunner) error {
		bookmark, err := NewHoldManager(r).CreateBookmark(ctx, snapshot, remote)
		if err == nil && bookmark == "" {
			return errors.New("no bookmark name returned")
		}

		return err
	}
	listBookmarks := func(r runners.StreamRunner) error {
		bookmarks, err := NewHoldManager(r).ListBookmarks(ctx, dataset)
		if err == nil && len(bookmarks) != 0 {
			return fmt.Errorf("unexpected bookmarks %v", bookmarks)
		}

		return err
	}
	listSnapshots := func(r runners.StreamRunner) error {
		snapshots, err := ListLocalSnapshots(ctx, r, dataset)
		if err == nil && len(snapshots) != 0 {
			return fmt.Errorf("unexpected snapshots %v", snapshots)
		}

		return err
	}
	resumeToken := func(r runners.StreamRunner) error {
		token, err := GetReceiveResumeToken(ctx, r, dataset)
		if err == nil && token != "" {
			return fmt.Errorf("unexpected token %q", token)
		}

		return err
	}
	branchHeads := func(r runners.StreamRunner) error {
		heads, err := ListLocalBranchHeads(ctx, r, dataset)
		if err == nil && len(heads) != 0 {
			return fmt.Errorf("unexpected branch heads %v", heads)
		}

		return err
	}
	abortReceive := func(r runners.StreamRunner) error {
		return AbortReceive(ctx, r, dataset)
	}

	tests := []struct {
		name   string
		stderr string
		call   func(runners.StreamRunner) error
	}{
		{name: "hold that is already placed", stderr: "cannot hold snapshot 'pool/ds@s1': tag already exists on this dataset", call: acquireHold},
		{name: "release of a hold that is gone", stderr: "cannot release hold from snapshot 'pool/ds@s1': no such tag on this dataset", call: releaseHold},
		{name: "bookmark that already exists", stderr: "cannot create bookmark 'pool/ds#dle_pull_origin': bookmark exists", call: createBookmark},
		{name: "bookmarks of a missing dataset", stderr: missing, call: listBookmarks},
		{name: "snapshots of a missing dataset", stderr: missing, call: listSnapshots},
		{name: "resume token of a missing dataset", stderr: missing, call: resumeToken},
		{name: "branch heads of a missing dataset", stderr: missing, call: branchHeads},
		{name: "abort receive on missing dataset", stderr: missing, call: abortReceive},
		{
			name:   "abort receive with no resumable state",
			stderr: "cannot abort receive: 'pool/ds' does not have any resumable receive state",
			call:   abortReceive,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, tc.call(failingZFS(tc.stderr)))
			require.Error(t, tc.call(failingZFS(unrelated)))
			require.Error(t, tc.call(failingZFS("")))
		})
	}
}

func buildNativeResumeTokenForTest(t *testing.T, endian byte, info ResumeTokenInfo) string {
	t.Helper()

	var bo binary.ByteOrder = binary.LittleEndian
	if endian == nvBigEndian {
		bo = binary.BigEndian
	}

	var nvl bytes.Buffer
	nvl.Write([]byte{nvEncodeNative, endian, 0, 0})
	_ = binary.Write(&nvl, bo, uint32(0))
	_ = binary.Write(&nvl, bo, uint32(1))

	writeNativeString := func(name, val string) {
		nameBytes := append([]byte(name), 0)
		valBytes := append([]byte(val), 0)
		valStart := alignNative(nvNativePairHeaderLen + len(nameBytes))
		totalSize := alignNative(valStart + len(valBytes))

		pair := make([]byte, totalSize)
		bo.PutUint32(pair[0:4], uint32(totalSize))
		bo.PutUint16(pair[4:6], uint16(len(nameBytes)))
		bo.PutUint16(pair[6:8], 0)
		bo.PutUint32(pair[8:12], 1)
		bo.PutUint32(pair[12:16], nvDataTypeString)
		copy(pair[16:], nameBytes)
		copy(pair[valStart:], valBytes)
		nvl.Write(pair)
	}

	writeNativeUint64 := func(name, rawVal string) {
		v, err := strconv.ParseUint(rawVal, decimalBase, uint64BitSize)
		require.NoError(t, err)

		nameBytes := append([]byte(name), 0)
		valStart := alignNative(nvNativePairHeaderLen + len(nameBytes))
		totalSize := alignNative(valStart + nvUint64ByteWidth)

		pair := make([]byte, totalSize)
		bo.PutUint32(pair[0:4], uint32(totalSize))
		bo.PutUint16(pair[4:6], uint16(len(nameBytes)))
		bo.PutUint16(pair[6:8], 0)
		bo.PutUint32(pair[8:12], 1)
		bo.PutUint32(pair[12:16], nvDataTypeUint64)
		copy(pair[16:], nameBytes)
		bo.PutUint64(pair[valStart:valStart+nvUint64ByteWidth], v)
		nvl.Write(pair)
	}

	writeNativeString("toname", info.ToName)

	if info.ToGUID != "" {
		writeNativeUint64("toguid", info.ToGUID)
	}

	if info.FromGUID != "" {
		writeNativeUint64("fromguid", info.FromGUID)
	}

	_ = binary.Write(&nvl, bo, uint32(0))

	return wrapNVListAsResumeToken(t, nvl.Bytes())
}

func wrapNVListAsResumeToken(t *testing.T, raw []byte) string {
	t.Helper()

	var compressed bytes.Buffer
	zw := zlib.NewWriter(&compressed)
	_, err := zw.Write(raw)
	require.NoError(t, err)
	require.NoError(t, zw.Close())

	cksum := crc64.Checksum(compressed.Bytes(), crc64.MakeTable(crc64.ISO))

	return fmt.Sprintf("1-%x-%x-%s", cksum, len(raw), hex.EncodeToString(compressed.Bytes()))
}

func TestDecodeResumeToken_NativeLittleAndBigEndian(t *testing.T) {
	t.Run("real OpenZFS 2.2.2 little-endian native token", func(t *testing.T) {
		const realOpenZFSToken = "1-10e3a181f8-f8-789c636064000310a500c4ec50360710e72765a5269730303441d560c8a7a515a7968064dce0f26c48f2499525a9c5403ae2893c56fd25f9e9a599290c0cc653a745f5b56d5fe38124cf0996cf4bcc4d65604849ca494c8a4fcec92f4dd14f2a4acc4bced0cf4dcccc7328ce4b2c28cec82f892f28cdc9893734c84d42b8939b01e1afe4fcdc82a2d4e2e2fc6c063800008b88284c"

		info, err := DecodeResumeToken(realOpenZFSToken)
		require.NoError(t, err)
		assert.Equal(t, "dblab_cloud/branch/main@snapshot_pull_10mb", info.ToName)
		assert.Equal(t, "12445564041224951091", info.ToGUID)
	})

	t.Run("little-endian and big-endian native tokens with fromguid", func(t *testing.T) {
		want := ResumeTokenInfo{
			ToName:   "cloud_pool/dataset_1@snap_20261127_02",
			ToGUID:   "12345678901234567890",
			FromGUID: "9876543210987654321",
		}

		for _, tc := range []struct {
			name   string
			endian byte
		}{
			{name: "little-endian", endian: nvLittleEndian},
			{name: "big-endian", endian: nvBigEndian},
		} {
			t.Run(tc.name, func(t *testing.T) {
				tok := buildNativeResumeTokenForTest(t, tc.endian, want)
				got, err := DecodeResumeToken(tok)
				require.NoError(t, err)
				assert.Equal(t, want, got)
			})
		}
	})

	t.Run("rejects corrupt native tokens", func(t *testing.T) {
		corruptCases := []struct {
			name string
			raw  []byte
		}{
			{name: "truncated header", raw: []byte{0, 1, 0}},
			{name: "unsupported endian", raw: []byte{0, 9, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1}},
			{name: "nvp_size smaller than header", raw: []byte{0, 1, 0, 0, 0, 0, 0, 0, 1, 0, 0, 0, 8, 0, 0, 0}},
			{name: "nvp_size past buffer end", raw: []byte{0, 1, 0, 0, 0, 0, 0, 0, 1, 0, 0, 0, 200, 0, 0, 0}},
			{
				name: "name_sz overflows pair",
				raw: []byte{
					0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1,
					0, 0, 0, 24, 0, 99, 0, 0, 0, 0, 0, 1, 0, 0, 0, 9,
					0, 0, 0, 0, 0, 0, 0, 0,
				},
			},
		}

		for _, tc := range corruptCases {
			t.Run(tc.name, func(t *testing.T) {
				tok := wrapNVListAsResumeToken(t, tc.raw)
				_, err := DecodeResumeToken(tok)
				require.Error(t, err)
			})
		}
	})
}

func TestSyncer_Pull_ForcedAbortOrdering(t *testing.T) {
	manifest := models.SnapshotManifest{
		GUID:             "2002",
		SnapshotName:     "remote_pool/dataset_1@snap_02",
		Branch:           "main",
		Arch:             "arm64",
		PGMajor:          18,
		GlibcVersion:     "2.39",
		CollationVersion: "2.39",
		ZFSFeatures:      []string{"lz4_compress"},
		AvailableSnapshots: []models.SnapshotEntry{
			{GUID: "2002", SnapshotName: "remote_pool/dataset_1@snap_02", Creation: 200},
		},
	}

	matchingTok, err := EncodeResumeToken(ResumeTokenInfo{
		ToName: "remote_pool/dataset_1@snap_02",
		ToGUID: "2002",
	})
	require.NoError(t, err)

	mismatchedTok, err := EncodeResumeToken(ResumeTokenInfo{
		ToName: "remote_pool/dataset_1@snap_01",
		ToGUID: "1001",
	})
	require.NoError(t, err)

	corruptTok := "1-deadbeef-10-deadbeef"

	newRemoteServer := func(t *testing.T, m models.SnapshotManifest) *httptest.Server {
		t.Helper()

		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/pull/manifest/") {
				_ = json.NewEncoder(w).Encode(m)
				return
			}

			if r.URL.Path == "/pull/stream" {
				_, _ = io.WriteString(w, "STREAM-PAYLOAD")
				return
			}

			w.WriteHeader(http.StatusNotFound)
		}))
	}

	newSyncer := func(t *testing.T, serverURL string, runner *fakeStreamRunner) *Syncer {
		t.Helper()

		store := NewRemoteStore(filepath.Join(t.TempDir(), "remotes.json"))
		store.AllowLoopback = true
		_, addErr := store.AddRemote(models.RemoteConfig{Name: "origin", URL: serverURL})
		require.NoError(t, addErr)

		syncer := NewSyncer(store, runner, LocalEnv{
			Arch:             "arm64",
			PGMajor:          18,
			GlibcVersion:     "2.39",
			CollationVersion: "2.39",
			ZFSFeatures:      []string{"lz4_compress"},
		}, "local_pool/dataset_1")
		syncer.AllowLoopback = true

		return syncer
	}

	t.Run("force with mismatched toguid runs receive -A before receive", func(t *testing.T) {
		srv := newRemoteServer(t, manifest)
		defer srv.Close()

		var ops []string

		snaps := &fakeSnapshots{arriving: [][]LocalSnapshot{{{GUID: "2002", Name: "local_pool/dataset_1@snap_02", Creation: 200}}}}

		runner := &fakeStreamRunner{
			handler: snaps.wrap(func(_ context.Context, _ string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
				if isZFSGet(args, "receive_resume_token") {
					_, _ = io.WriteString(opts.Stdout, zfsGetRow(zfsTarget(args), "receive_resume_token", mismatchedTok))
					return &runners.StreamResult{}, nil
				}

				if len(args) >= 2 && args[0] == "receive" && args[1] == "-A" {
					ops = append(ops, "abort")
					return &runners.StreamResult{}, nil
				}

				if len(args) >= 1 && args[0] == "receive" {
					ops = append(ops, "receive")
					data, _ := io.ReadAll(opts.Stdin)
					return &runners.StreamResult{BytesIn: int64(len(data))}, nil
				}

				return &runners.StreamResult{}, nil
			}),
		}

		res, pullErr := newSyncer(t, srv.URL, runner).Pull(context.Background(), models.PullRequest{
			Remote: "origin",
			Branch: "main",
			Force:  true,
		}, nil)
		require.NoError(t, pullErr)
		assert.Equal(t, models.PullModeFull, res.Mode)
		assert.Equal(t, []string{"abort", "receive"}, ops)
	})

	t.Run("force dry-run never runs receive -A", func(t *testing.T) {
		srv := newRemoteServer(t, manifest)
		defer srv.Close()

		var sawAbort bool

		runner := &fakeStreamRunner{
			handler: func(_ context.Context, _ string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
				if isZFSGet(args, "receive_resume_token") {
					_, _ = io.WriteString(opts.Stdout, zfsGetRow(zfsTarget(args), "receive_resume_token", mismatchedTok))
					return &runners.StreamResult{}, nil
				}

				if len(args) >= 2 && args[0] == "receive" && args[1] == "-A" {
					sawAbort = true
				}

				return &runners.StreamResult{}, nil
			},
		}

		res, pullErr := newSyncer(t, srv.URL, runner).Pull(context.Background(), models.PullRequest{
			Remote: "origin",
			Branch: "main",
			Force:  true,
			DryRun: true,
		}, nil)
		require.NoError(t, pullErr)
		assert.Equal(t, models.PullModeFull, res.Mode)
		assert.False(t, sawAbort, "forced dry-run must never run zfs receive -A")
	})

	t.Run("incompatible remote with force never runs receive -A", func(t *testing.T) {
		incompat := manifest
		incompat.PGMajor = 17
		srv := newRemoteServer(t, incompat)
		defer srv.Close()

		var sawAbort bool

		runner := &fakeStreamRunner{
			handler: func(_ context.Context, _ string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
				if isZFSGet(args, "receive_resume_token") {
					_, _ = io.WriteString(opts.Stdout, zfsGetRow(zfsTarget(args), "receive_resume_token", mismatchedTok))
					return &runners.StreamResult{}, nil
				}

				if len(args) >= 2 && args[0] == "receive" && args[1] == "-A" {
					sawAbort = true
				}

				return &runners.StreamResult{}, nil
			},
		}

		_, pullErr := newSyncer(t, srv.URL, runner).Pull(context.Background(), models.PullRequest{
			Remote: "origin",
			Branch: "main",
			Force:  true,
		}, nil)
		require.Error(t, pullErr)
		assert.False(t, sawAbort, "incompatible forced pull must never run zfs receive -A")
	})

	t.Run("force with matching toguid resumes without running receive -A", func(t *testing.T) {
		srv := newRemoteServer(t, manifest)
		defer srv.Close()

		var sawAbort bool

		snaps := &fakeSnapshots{arriving: [][]LocalSnapshot{{{GUID: "2002", Name: "local_pool/dataset_1@snap_02", Creation: 200}}}}

		runner := &fakeStreamRunner{
			handler: snaps.wrap(func(_ context.Context, _ string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
				if isZFSGet(args, "receive_resume_token") {
					_, _ = io.WriteString(opts.Stdout, zfsGetRow(zfsTarget(args), "receive_resume_token", matchingTok))
					return &runners.StreamResult{}, nil
				}

				if len(args) >= 2 && args[0] == "receive" && args[1] == "-A" {
					sawAbort = true
				}

				if len(args) >= 1 && args[0] == "receive" {
					data, _ := io.ReadAll(opts.Stdin)
					return &runners.StreamResult{BytesIn: int64(len(data))}, nil
				}

				return &runners.StreamResult{}, nil
			}),
		}

		res, pullErr := newSyncer(t, srv.URL, runner).Pull(context.Background(), models.PullRequest{
			Remote: "origin",
			Branch: "main",
			Force:  true,
		}, nil)
		require.NoError(t, pullErr)
		assert.Equal(t, models.PullModeResume, res.Mode)
		assert.False(t, sawAbort)
		assert.Equal(t, "local_pool/dataset_1@snap_02", res.LocalSnapshot)
		assert.Equal(t, []string{"local_pool/dataset_1@snap_02"}, snaps.received)
	})

	t.Run("force with corrupt token runs receive -A and propagates abort errors", func(t *testing.T) {
		srv := newRemoteServer(t, manifest)
		defer srv.Close()

		var sawReceive bool

		runner := &fakeStreamRunner{
			handler: func(_ context.Context, _ string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
				if isZFSGet(args, "receive_resume_token") {
					_, _ = io.WriteString(opts.Stdout, zfsGetRow(zfsTarget(args), "receive_resume_token", corruptTok))
					return &runners.StreamResult{}, nil
				}

				if len(args) >= 2 && args[0] == "receive" && args[1] == "-A" {
					return &runners.StreamResult{Stderr: "permission denied"}, errors.New("exit status 1")
				}

				if len(args) >= 1 && args[0] == "receive" {
					sawReceive = true
				}

				return &runners.StreamResult{}, nil
			},
		}

		_, pullErr := newSyncer(t, srv.URL, runner).Pull(context.Background(), models.PullRequest{
			Remote: "origin",
			Branch: "main",
			Force:  true,
		}, nil)
		require.Error(t, pullErr)
		assert.Contains(t, pullErr.Error(), "abort partial receive")
		assert.False(t, sawReceive)
	})

	t.Run("without force mismatched token resumes and never runs receive -A", func(t *testing.T) {
		srv := newRemoteServer(t, manifest)
		defer srv.Close()

		var sawAbort bool

		snaps := &fakeSnapshots{arriving: [][]LocalSnapshot{{{GUID: "1001", Name: "local_pool/dataset_1@snap_01", Creation: 100}}}}

		runner := &fakeStreamRunner{
			handler: snaps.wrap(func(_ context.Context, _ string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
				if isZFSGet(args, "receive_resume_token") {
					_, _ = io.WriteString(opts.Stdout, zfsGetRow(zfsTarget(args), "receive_resume_token", mismatchedTok))
					return &runners.StreamResult{}, nil
				}

				if len(args) >= 2 && args[0] == "receive" && args[1] == "-A" {
					sawAbort = true
				}

				if len(args) >= 1 && args[0] == "receive" {
					data, _ := io.ReadAll(opts.Stdin)
					return &runners.StreamResult{BytesIn: int64(len(data))}, nil
				}

				return &runners.StreamResult{}, nil
			}),
		}

		res, pullErr := newSyncer(t, srv.URL, runner).Pull(context.Background(), models.PullRequest{
			Remote: "origin",
			Branch: "main",
			Force:  false,
		}, nil)
		require.ErrorIs(t, pullErr, ErrResumeEndedBeforeHead)
		require.NotNil(t, res)
		assert.Equal(t, models.PullModeResume, res.Mode)
		assert.False(t, sawAbort)
		assert.Equal(t, "local_pool/dataset_1@snap_01", res.LocalSnapshot, "the resumed stream ends at the snapshot of its token")
		assert.Equal(t, []string{"local_pool/dataset_1@snap_01"}, snaps.received)
		assert.Zero(t, res.PropertiesApplied, "the manifest describes the branch head, which did not arrive")
		assert.Empty(t, res.HoldTag)
	})

	t.Run("SanitizeReceivedProperties stamps dle:received=true", func(t *testing.T) {
		remote := map[string]string{"dle:message": "hello", ReceivePendingPropKey: "0"}
		props := SanitizeReceivedProperties(remote, "main", "", "20261127000000")
		assert.Equal(t, "true", props[ReceivedPropKey])
		assert.NotContains(t, props, ReceivePendingPropKey)
	})
}

func TestPullAndPushHTTPClients_DisableAmbientProxy(t *testing.T) {
	proxyCalled := false
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		proxyCalled = true
		w.WriteHeader(http.StatusOK)
	}))
	defer proxySrv.Close()

	t.Setenv("HTTP_PROXY", proxySrv.URL)
	t.Setenv("HTTPS_PROXY", proxySrv.URL)
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")

	for _, tc := range []struct {
		name   string
		client *http.Client
	}{
		{name: "pull client", client: newPullHTTPClient(func() bool { return false })},
		{name: "push client", client: newPushHTTPClient(func() bool { return false })},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr, ok := tc.client.Transport.(*http.Transport)
			require.True(t, ok)
			assert.Nil(t, tr.Proxy)

			// Calling a non-loopback literal IP (which http.ProxyFromEnvironment would route to HTTP_PROXY)
			// must fail at dial time instead of routing via proxySrv.
			_, err := tc.client.Get("http://10.0.0.1:1/pull/manifest/main")
			require.Error(t, err)
			assert.False(t, proxyCalled, "ambient proxy must not be used")
		})
	}
}

func TestNegotiatePlan_SameDatasetIncrementalOnly(t *testing.T) {
	compat := models.CompatibilityReport{Compatible: true}
	localSnaps := []LocalSnapshot{
		{GUID: "9001", Name: "local_pool/received@snap_01", Creation: 1700000100},
	}

	t.Run("cross-dataset common GUID falls back to full", func(t *testing.T) {
		manifest := baseCompatibleManifest()
		manifest.SnapshotName = "cloud_pool/dataset_1/branch/feat@snap_02"
		manifest.GUID = "9002"
		manifest.AvailableSnapshots = []models.SnapshotEntry{
			{GUID: "9001", SnapshotName: "cloud_pool/dataset_1@snap_01", Creation: 1700000100},
			{GUID: "9002", SnapshotName: "cloud_pool/dataset_1/branch/feat@snap_02", Creation: 1700000200},
		}

		plan, err := NegotiatePlan("cloud", localSnaps, "", manifest, compat)
		require.NoError(t, err)
		assert.Equal(t, models.PullModeFull, plan.Mode)
		assert.Empty(t, plan.BaseGUID)
	})

	t.Run("same-dataset common GUID selects incremental", func(t *testing.T) {
		manifest := baseCompatibleManifest()
		manifest.SnapshotName = "cloud_pool/dataset_1/branch/feat@snap_02"
		manifest.GUID = "9002"
		manifest.AvailableSnapshots = []models.SnapshotEntry{
			{GUID: "9001", SnapshotName: "cloud_pool/dataset_1/branch/feat@snap_01", Creation: 1700000100},
			{GUID: "9002", SnapshotName: "cloud_pool/dataset_1/branch/feat@snap_02", Creation: 1700000200},
		}

		plan, err := NegotiatePlan("cloud", localSnaps, "", manifest, compat)
		require.NoError(t, err)
		assert.Equal(t, models.PullModeIncremental, plan.Mode)
		assert.Equal(t, "9001", plan.BaseGUID)
		assert.Equal(t, "cloud_pool/dataset_1/branch/feat@snap_01", plan.BaseSnapshot)
	})

	t.Run("BuildSendOptions rejects cross-dataset incremental plan without matching origin", func(t *testing.T) {
		_, err := BuildSendOptions(models.PullPlan{
			Mode:           models.PullModeIncremental,
			BaseSnapshot:   "cloud_pool/dataset_1@snap_01",
			TargetSnapshot: "cloud_pool/dataset_1/branch/feat@snap_02",
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "same ZFS dataset")
	})

	t.Run("target dataset ZFS origin snapshot is accepted as incremental base", func(t *testing.T) {
		manifest := baseCompatibleManifest()
		manifest.SnapshotName = "cloud_pool/dataset_1/branch/feat@snap_02"
		manifest.GUID = "9002"
		manifest.OriginSnapshot = "cloud_pool/dataset_1@snap_01"
		manifest.AvailableSnapshots = []models.SnapshotEntry{
			{GUID: "9001", SnapshotName: "cloud_pool/dataset_1@snap_01", Creation: 1700000100},
			{GUID: "9002", SnapshotName: "cloud_pool/dataset_1/branch/feat@snap_02", Creation: 1700000200},
		}

		plan, err := NegotiatePlan("cloud", localSnaps, "", manifest, compat)
		require.NoError(t, err)
		assert.Equal(t, models.PullModeIncremental, plan.Mode)
		assert.Equal(t, "9001", plan.BaseGUID)
		assert.Equal(t, "cloud_pool/dataset_1@snap_01", plan.BaseSnapshot)
		assert.Equal(t, "cloud_pool/dataset_1@snap_01", plan.TargetOrigin)

		sendOpts, err := BuildSendOptions(plan)
		require.NoError(t, err)
		assert.Equal(t, "cloud_pool/dataset_1@snap_01", sendOpts.From)
		assert.Equal(t, "cloud_pool/dataset_1/branch/feat@snap_02", sendOpts.Snapshot)
	})

	t.Run("never negotiates a base whose creation is >= target creation", func(t *testing.T) {
		// Local already has snap_02 (newer) and snap_00 (older); requesting snap_01 must pick snap_00, never snap_02.
		snaps := []LocalSnapshot{
			{GUID: "9000", Name: "local_pool/received@snap_00", Creation: 1700000050},
			{GUID: "9002", Name: "local_pool/received@snap_02", Creation: 1700000200},
		}
		manifest := baseCompatibleManifest()
		manifest.SnapshotName = "cloud_pool/dataset_1@snap_01"
		manifest.GUID = "9001"
		manifest.AvailableSnapshots = []models.SnapshotEntry{
			{GUID: "9000", SnapshotName: "cloud_pool/dataset_1@snap_00", Creation: 1700000050},
			{GUID: "9001", SnapshotName: "cloud_pool/dataset_1@snap_01", Creation: 1700000100},
			{GUID: "9002", SnapshotName: "cloud_pool/dataset_1@snap_02", Creation: 1700000200},
		}

		plan, err := NegotiatePlan("cloud", snaps, "", manifest, compat)
		require.NoError(t, err)
		assert.Equal(t, models.PullModeIncremental, plan.Mode)
		assert.Equal(t, "9000", plan.BaseGUID)
		assert.Equal(t, "cloud_pool/dataset_1@snap_00", plan.BaseSnapshot)

		// If only newer snapshot exists locally, must fall back to full (never send -I newer older).
		newerOnly := []LocalSnapshot{
			{GUID: "9002", Name: "local_pool/received@snap_02", Creation: 1700000200},
		}
		planFull, err := NegotiatePlan("cloud", newerOnly, "", manifest, compat)
		require.NoError(t, err)
		assert.Equal(t, models.PullModeFull, planFull.Mode)
		assert.Empty(t, planFull.BaseGUID)
	})
}

func TestResolvePullManifestTarget(t *testing.T) {
	base := baseCompatibleManifest()

	t.Run("selects specific snapshot by name and clears head-only provenance when non-head lacks it", func(t *testing.T) {
		got, err := resolvePullManifestTarget(base, models.PullRequest{
			Branch:   "main",
			Snapshot: "cloud_pool/dataset_1@snap_20261126_01",
		})
		require.NoError(t, err)
		assert.Equal(t, "9001", got.GUID)
		assert.Equal(t, "cloud_pool/dataset_1@snap_20261126_01", got.SnapshotName)
		assert.Empty(t, got.DataStateAt, "non-head snapshot must not inherit head DataStateAt")
		assert.False(t, got.MaskedOnly, "non-head snapshot must not inherit head MaskedOnly")
		assert.Empty(t, got.MaskingPolicySHA, "non-head snapshot must not inherit head MaskingPolicySHA")
		assert.Empty(t, got.DLEProperties["dblab:datastateat"])
		assert.Empty(t, got.DLEProperties["dle:masked_only"])
		assert.Empty(t, got.DLEProperties["dle:masking_policy_sha"])
	})

	t.Run("preserves per-snapshot provenance when present on non-head entry", func(t *testing.T) {
		maskedTrue := true
		m := base
		m.AvailableSnapshots = []models.SnapshotEntry{
			{
				GUID:             "9001",
				SnapshotName:     "cloud_pool/dataset_1@snap_20261126_01",
				DataStateAt:      "2026-11-26T01:00:00Z",
				Creation:         1700000100,
				MaskedOnly:       &maskedTrue,
				MaskingPolicySHA: testValidPolicySHA,
			},
			{GUID: "9002", SnapshotName: "cloud_pool/dataset_1@snap_20261126_02", Creation: 1700000200},
		}

		got, err := resolvePullManifestTarget(m, models.PullRequest{
			Branch:     "main",
			TargetGUID: "9001",
		})
		require.NoError(t, err)
		assert.Equal(t, "2026-11-26T01:00:00Z", got.DataStateAt)
		assert.True(t, got.MaskedOnly)
		assert.Equal(t, testValidPolicySHA, got.MaskingPolicySHA)
		assert.Equal(t, "2026-11-26T01:00:00Z", got.DLEProperties["dblab:datastateat"])
		assert.Equal(t, "true", got.DLEProperties["dle:masked_only"])
		assert.Equal(t, testValidPolicySHA, got.DLEProperties["dle:masking_policy_sha"])
	})

	t.Run("selects specific snapshot by target_guid", func(t *testing.T) {
		got, err := resolvePullManifestTarget(base, models.PullRequest{
			Branch:     "main",
			TargetGUID: "9001",
		})
		require.NoError(t, err)
		assert.Equal(t, "9001", got.GUID)
		assert.Equal(t, "cloud_pool/dataset_1@snap_20261126_01", got.SnapshotName)
	})

	t.Run("errors when snapshot or target_guid missing", func(t *testing.T) {
		_, err := resolvePullManifestTarget(base, models.PullRequest{Branch: "main", Snapshot: "cloud_pool/dataset_1@missing"})
		require.Error(t, err)

		_, err = resolvePullManifestTarget(base, models.PullRequest{Branch: "main", TargetGUID: "999999"})
		require.Error(t, err)
	})
}

func TestSyncer_Pull_ResumeFlag(t *testing.T) {
	resumeToken, err := EncodeResumeToken(ResumeTokenInfo{
		ToName: "cloud_pool/dataset_1@snap_20261126_02",
		ToGUID: "9002",
	})
	require.NoError(t, err)

	remoteSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/pull/manifest/main" {
			_ = json.NewEncoder(w).Encode(baseCompatibleManifest())
			return
		}

		_, _ = io.WriteString(w, "FRESH-STREAM")
	}))
	defer remoteSrv.Close()

	store := NewRemoteStore(filepath.Join(t.TempDir(), "remotes.json"))
	store.AllowLoopback = true
	_, err = store.AddRemote(models.RemoteConfig{Name: "cloud", URL: remoteSrv.URL})
	require.NoError(t, err)

	resumeFalse := false

	t.Run("resume=false without force rejects when partial token exists", func(t *testing.T) {
		fake := &fakeStreamRunner{handler: func(_ context.Context, _ string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
			if isZFSGet(args, "receive_resume_token") {
				_, _ = io.WriteString(opts.Stdout, zfsGetRow("local_pool/dataset_1", "receive_resume_token", resumeToken))
			}

			return &runners.StreamResult{}, nil
		}}

		syncer := NewSyncer(store, fake, baseCompatibleEnv(), "local_pool/dataset_1")
		_, pullErr := syncer.Pull(context.Background(), models.PullRequest{
			Remote: "cloud",
			Branch: "main",
			Resume: &resumeFalse,
			Force:  false,
		}, nil)
		require.Error(t, pullErr)
		assert.Contains(t, pullErr.Error(), "resume=false")
	})

	t.Run("resume=false with force aborts partial receive and pulls fresh", func(t *testing.T) {
		sawAbort := false
		snaps := &fakeSnapshots{
			arriving: [][]LocalSnapshot{{{GUID: "9002", Name: "local_pool/dataset_1@snap_20261126_02"}}},
		}
		fake := &fakeStreamRunner{handler: snaps.wrap(func(_ context.Context, _ string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
			if isZFSGet(args, "receive_resume_token") {
				_, _ = io.WriteString(opts.Stdout, zfsGetRow("local_pool/dataset_1", "receive_resume_token", resumeToken))
				return &runners.StreamResult{}, nil
			}

			if len(args) >= 2 && args[0] == "receive" && args[1] == "-A" {
				sawAbort = true
				return &runners.StreamResult{}, nil
			}

			if len(args) >= 1 && args[0] == "receive" {
				data, _ := io.ReadAll(opts.Stdin)
				return &runners.StreamResult{BytesIn: int64(len(data))}, nil
			}

			return &runners.StreamResult{}, nil
		})}

		syncer := NewSyncer(store, fake, baseCompatibleEnv(), "local_pool/dataset_1")
		res, pullErr := syncer.Pull(context.Background(), models.PullRequest{
			Remote: "cloud",
			Branch: "main",
			Resume: &resumeFalse,
			Force:  true,
		}, nil)
		require.NoError(t, pullErr)
		assert.True(t, sawAbort)
		assert.Equal(t, models.PullModeFull, res.Mode)
		assert.False(t, res.Resumed)
	})
}

func TestSyncer_Push_AutoIncrementalNegotiation(t *testing.T) {
	var sentArgs []string

	remoteSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/pull/push-plan":
			_ = json.NewEncoder(w).Encode(models.PushReceiveResult{
				Branch:        "main",
				Dataset:       "cloud_pool/received",
				DryRun:        true,
				Compatible:    true,
				Compatibility: models.CompatibilityReport{Compatible: true},
				RemoteSnapshots: []models.SnapshotEntry{
					{GUID: "8001", SnapshotName: "cloud_pool/received@other_ds_snap", Creation: 1700000150},
					{GUID: "9001", SnapshotName: "cloud_pool/received@snap_20261126_01", Creation: 1700000100},
				},
			})
		case "/pull/receive":
			_, _ = io.Copy(io.Discard, r.Body)
			_ = json.NewEncoder(w).Encode(models.PushReceiveResult{
				Branch:        "main",
				Dataset:       "cloud_pool/received",
				Snapshot:      "cloud_pool/received@snap_20261126_02",
				Compatible:    true,
				Compatibility: models.CompatibilityReport{Compatible: true},
			})
		}
	}))
	defer remoteSrv.Close()

	store := NewRemoteStore(filepath.Join(t.TempDir(), "remotes.json"))
	store.AllowLoopback = true
	_, err := store.AddRemote(models.RemoteConfig{Name: "cloud", URL: remoteSrv.URL})
	require.NoError(t, err)

	fake := &fakeStreamRunner{handler: func(_ context.Context, _ string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
		if len(args) > 0 && args[0] == "send" {
			sentArgs = append([]string(nil), args...)
			_, _ = io.WriteString(opts.Stdout, "INC-STREAM")

			return &runners.StreamResult{BytesOut: 10}, nil
		}

		return &runners.StreamResult{}, nil
	}}

	manifest := baseCompatibleManifest()
	manifest.AvailableSnapshots = []models.SnapshotEntry{
		{GUID: "8001", SnapshotName: "cloud_pool/other_dataset@other_ds_snap", Creation: 1700000150},
		{GUID: "9001", SnapshotName: "cloud_pool/dataset_1@snap_20261126_01", Creation: 1700000100},
		{GUID: "9002", SnapshotName: "cloud_pool/dataset_1@snap_20261126_02", Creation: 1700000200},
	}

	syncer := NewSyncer(store, fake, baseCompatibleEnv(), "local_pool/dataset_1")
	res, err := syncer.Push(context.Background(), models.PushRequest{
		Remote: "cloud",
		Branch: "main",
	}, manifest)
	require.NoError(t, err)
	assert.Equal(t, models.PullModeIncremental, res.Mode)
	assert.Equal(t, "9001", res.BaseGUID)
	assert.Contains(t, sentArgs, "-I")
	assert.Contains(t, sentArgs, "cloud_pool/dataset_1@snap_20261126_01")
	assert.Contains(t, sentArgs, "cloud_pool/dataset_1@snap_20261126_02")
}

func TestRemotePolicy_PrivateAndTailscaleOptIn(t *testing.T) {
	t.Run("default SSRF-safe policy blocks private, Tailscale CGNAT, loopback, and metadata", func(t *testing.T) {
		policy := RemotePolicy{}
		assert.Error(t, ValidateRemoteURLWithPolicy("https://10.0.1.5:2345", policy))
		assert.Error(t, ValidateRemoteURLWithPolicy("https://100.64.1.2:2345", policy))
		assert.Error(t, ValidateRemoteURLWithPolicy("https://127.0.0.1:2345", policy))
		assert.Error(t, ValidateRemoteURLWithPolicy("https://169.254.169.254", policy))
		assert.NoError(t, ValidateRemoteURLWithPolicy("https://dblab.example.com", policy))
	})

	t.Run("AllowPrivateRemotes allows RFC1918 and Tailscale CGNAT while blocking metadata and loopback", func(t *testing.T) {
		policy := RemotePolicy{AllowPrivateRemotes: true}
		assert.NoError(t, ValidateRemoteURLWithPolicy("https://10.0.1.5:2345", policy))
		assert.NoError(t, ValidateRemoteURLWithPolicy("http://10.0.1.5:2345", policy))
		assert.NoError(t, ValidateRemoteURLWithPolicy("https://100.64.1.2:2345", policy))
		assert.NoError(t, ValidateRemoteURLWithPolicy("http://100.64.1.2:2345", policy))
		for _, host := range []string{
			"169.254.169.254", "[fd00:ec2::254]", "100.100.100.200",
			"168.63.129.16", "192.0.0.192", "[fd20:ce::254]", "[fd00:ec2::23]",
		} {
			assert.Error(t, ValidateRemoteURLWithPolicy("https://"+host, policy), host)
			assert.Error(t, ValidateRemoteURLWithPolicy("http://"+host, policy), host)
		}
		assert.Error(t, ValidateRemoteURLWithPolicy("https://metadata.google.internal", policy))
		assert.Error(t, ValidateRemoteURLWithPolicy("http://127.0.0.1:2345", policy))
	})

	t.Run("AllowLoopback allows localhost SSH tunnel while blocking private and metadata", func(t *testing.T) {
		policy := RemotePolicy{AllowLoopback: true}
		assert.NoError(t, ValidateRemoteURLWithPolicy("http://127.0.0.1:2345", policy))
		assert.NoError(t, ValidateRemoteURLWithPolicy("http://localhost:2345", policy))
		assert.Error(t, ValidateRemoteURLWithPolicy("https://10.0.1.5:2345", policy))
		assert.Error(t, ValidateRemoteURLWithPolicy("https://169.254.169.254", policy))
	})
}

func TestAlpineGlibcDetection(t *testing.T) {
	t.Run("ParseLddGlibcVersion ignores Alpine musl output", func(t *testing.T) {
		assert.Equal(t, "", ParseLddGlibcVersion("musl libc (x86_64)\nVersion 1.2.5\nDynamic Program Loader"))
		assert.Equal(t, "", ParseLddGlibcVersion("musl libc (aarch64) 1.2"))
		assert.Equal(t, "2.36", ParseLddGlibcVersion("ldd (Debian GLIBC 2.36-9+deb12u4) 2.36\nCopyright..."))
		assert.Equal(t, "2.39", ParseLddGlibcVersion("ldd (GNU libc) 2.39"))
	})

	t.Run("DetectGlibcVersion respects DBLAB_GLIBC_VERSION override", func(t *testing.T) {
		t.Setenv("DBLAB_GLIBC_VERSION", "2.39")
		assert.Equal(t, "2.39", DetectGlibcVersion(context.Background(), nil))
	})

	t.Run("CheckCompatibility fails closed when local glibc version cannot be detected", func(t *testing.T) {
		env := baseCompatibleEnv()
		env.GlibcVersion = ""
		env.CollationVersion = ""

		report := CheckCompatibility(env, baseCompatibleManifest())
		assert.False(t, report.Compatible)
		assert.Contains(t, CompatibilityError(report).Error(), "glibc_version")
		assert.Contains(t, CompatibilityError(report).Error(), "DBLAB_GLIBC_VERSION")
	})
}
