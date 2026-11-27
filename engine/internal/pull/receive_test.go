/*
2026 © Postgres.ai
*/

package pull

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/runners"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const testReceivePolicySHA = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

type stubReceiveRunner struct {
	calls   [][]string
	handler func(ctx context.Context, name string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error)
}

func (r *stubReceiveRunner) RunStream(
	ctx context.Context,
	name string,
	args []string,
	opts runners.StreamOptions,
) (*runners.StreamResult, error) {
	return withUnsetGetDefault(name, args, opts, func(opts runners.StreamOptions) (*runners.StreamResult, error) {
		return r.runStream(ctx, name, args, opts)
	})
}

func (r *stubReceiveRunner) runStream(
	ctx context.Context,
	name string,
	args []string,
	opts runners.StreamOptions,
) (*runners.StreamResult, error) {
	r.calls = append(r.calls, append([]string{name}, args...))
	if r.handler != nil {
		return r.handler(ctx, name, args, opts)
	}

	return &runners.StreamResult{}, nil
}

func TestManifestFromHeaders(t *testing.T) {
	h := http.Header{}
	h.Set(HeaderArch, "aarch64")
	h.Set(HeaderPGMajor, "18")
	h.Set(HeaderPGMinor, "2")
	h.Set(HeaderGlibcVersion, "2.39")
	h.Set(HeaderCollationVersion, "2.39")
	h.Set(HeaderZFSFeatures, "lz4_compress,feature@bookmarks")
	h.Set(HeaderMaskedOnly, "true")
	h.Set(HeaderMaskingPolicySHA, testReceivePolicySHA)
	h.Set(HeaderSnapshotName, "local_pool/dataset_1@agent_snap_01")
	h.Set(HeaderDataStateAt, "20261126120000")
	h.Set(HeaderDLEProperties, `{"dle:message":"agent-processed"}`)

	m, err := ManifestFromHeaders(h, "feature-agent")
	require.NoError(t, err)
	assert.Equal(t, "feature-agent", m.Branch)
	assert.Equal(t, "arm64", m.Arch)
	assert.Equal(t, 18, m.PGMajor)
	assert.Equal(t, 2, m.PGMinor)
	assert.Equal(t, []string{"lz4_compress", "bookmarks"}, m.ZFSFeatures)
	assert.True(t, m.MaskedOnly)
	assert.Equal(t, testReceivePolicySHA, m.MaskingPolicySHA)
	assert.Equal(t, "agent-processed", m.DLEProperties["dle:message"])
	assert.Equal(t, "true", m.DLEProperties["dle:masked_only"])
	assert.Equal(t, "20261126120000", m.DLEProperties["dblab:datastateat"])

	// Disallowed ZFS property in X-DLE-Properties must be rejected.
	bad := http.Header{}
	bad.Set(HeaderDLEProperties, `{"mountpoint":"/etc"}`)
	_, err = ManifestFromHeaders(bad, "main")
	require.Error(t, err)
}

func TestReceiveStream(t *testing.T) {
	serverEnv := LocalEnv{
		Arch:                     "arm64",
		PGMajor:                  18,
		PGMinor:                  1,
		GlibcVersion:             "2.39",
		CollationVersion:         "2.39",
		ZFSFeatures:              []string{"lz4_compress", "bookmarks"},
		RequireMasked:            true,
		AllowedMaskingPolicySHAs: []string{testReceivePolicySHA},
	}

	validManifest := models.SnapshotManifest{
		SnapshotName:     "laptop_pool/dataset_1@agent_01",
		Branch:           "agent-work",
		DataStateAt:      "20261126120000",
		Arch:             "arm64",
		PGMajor:          18,
		PGMinor:          1,
		GlibcVersion:     "2.39",
		CollationVersion: "2.39",
		ZFSFeatures:      []string{"lz4_compress"},
		MaskedOnly:       true,
		MaskingPolicySHA: testReceivePolicySHA,
		DLEProperties: map[string]string{
			"dle:message":            "agent-processed-50gb",
			"dle:parent":             "evil_pool/foreign@snap_0",
			"dle:masking_policy_sha": testReceivePolicySHA,
		},
	}

	t.Run("dry run validates compatibility without invoking zfs receive", func(t *testing.T) {
		stub := &stubReceiveRunner{}
		res, err := ReceiveStream(context.Background(), stub, nil, ReceiveOptions{
			Branch:        "agent-work",
			TargetDataset: "cloud_pool/dataset_1",
			DryRun:        true,
			Manifest:      validManifest,
			ServerEnv:     serverEnv,
		})
		require.NoError(t, err)
		assert.True(t, res.DryRun)
		assert.True(t, res.Compatible)
		assert.Equal(t, "agent-work", res.Branch)
		assert.Equal(t, "cloud_pool/dataset_1", res.Dataset)
		assert.Empty(t, stub.calls)
	})

	t.Run("streams body directly into zfs receive -s -u and applies sanitized dle properties", func(t *testing.T) {
		var receivedBytes []byte
		var setCalls []string

		stub := &stubReceiveRunner{
			handler: func(_ context.Context, _ string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
				if len(args) >= 1 && args[0] == "receive" {
					data, err := io.ReadAll(opts.Stdin)
					receivedBytes = data
					return &runners.StreamResult{BytesIn: int64(len(data))}, err
				}
				if isZFSGet(args, "dle:branch") {
					_, _ = io.WriteString(opts.Stdout, zfsGetRow("cloud_pool/dataset_1@agent_00", "dle:branch", "agent-work"))
					return &runners.StreamResult{}, nil
				}
				if len(args) >= 3 && args[0] == "set" {
					setCalls = append(setCalls, args[1]+"@"+args[2])
				}
				return &runners.StreamResult{}, nil
			},
		}

		payload := "STREAMED-ZFS-PUSH-PAYLOAD"
		res, err := ReceiveStream(context.Background(), stub, strings.NewReader(payload), ReceiveOptions{
			Branch:        "agent-work",
			TargetDataset: "cloud_pool/dataset_1",
			Manifest:      validManifest,
			ServerEnv:     serverEnv,
		})
		require.NoError(t, err)
		assert.Equal(t, payload, string(receivedBytes))
		assert.Equal(t, int64(len(payload)), res.BytesReceived)
		assert.True(t, res.Compatible)
		assert.False(t, res.DryRun)
		assert.Equal(t, "cloud_pool/dataset_1@agent_01", res.Snapshot)
		assert.Greater(t, res.PropertiesApplied, 0)

		// Verify zfs receive ran with -s -u and stripped untrusted properties (-x mountpoint ...).
		var recvCall []string
		for _, c := range stub.calls {
			if len(c) > 1 && c[1] == "receive" {
				recvCall = c
				break
			}
		}
		require.NotEmpty(t, recvCall)
		assert.Equal(t, []string{"zfs", "receive", "-s", "-u"}, recvCall[:4])
		assert.Contains(t, recvCall, "-x")
		assert.Contains(t, recvCall, "mountpoint")
		assert.Equal(t, "cloud_pool/dataset_1", recvCall[len(recvCall)-1])

		// Foreign dle:parent must NOT be copied, while dle:message and dle:branch are applied.
		joinedSets := strings.Join(setCalls, "\n")
		assert.Contains(t, joinedSets, "dle:message=agent-processed-50gb")
		assert.Contains(t, joinedSets, "dle:branch=agent-work")
		assert.NotContains(t, joinedSets, "evil_pool/foreign")
	})

	t.Run("rejects unauthorized resume token not matching receiver pending token before zfs receive", func(t *testing.T) {
		evilTok, err := EncodeResumeToken(ResumeTokenInfo{
			ToName: "other_pool/dataset_1@snap_1",
			ToGUID: "1234",
		})
		require.NoError(t, err)

		stub := &stubReceiveRunner{}
		_, err = ReceiveStream(context.Background(), stub, bytes.NewBufferString("x"), ReceiveOptions{
			Branch:        "agent-work",
			TargetDataset: "cloud_pool/dataset_1",
			ResumeToken:   evilTok,
			Manifest:      validManifest,
			ServerEnv:     serverEnv,
		})
		require.ErrorIs(t, err, ErrResumeTokenUnauthorized)
		for _, c := range stub.calls {
			assert.NotEqual(t, "receive", c[1], "zfs receive must not run for unauthorized resume token")
		}
	})

	t.Run("resumes cross-pool push when token matches receiver pending receive_resume_token", func(t *testing.T) {
		// OpenZFS encodes sender's source dataset ("laptop_pool/branch/main@snap1") in toname,
		// while the receiver stores it on "cloud_pool/branch/main".
		crossPoolTok, err := EncodeResumeToken(ResumeTokenInfo{
			ToName: "laptop_pool/branch/main@snap1",
			ToGUID: "77777",
		})
		require.NoError(t, err)

		var receivedPayload string
		stub := &stubReceiveRunner{
			handler: func(_ context.Context, _ string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
				if isZFSGet(args, "receive_resume_token") {
					assert.Equal(t, "cloud_pool/branch/main", zfsTarget(args))
					_, _ = io.WriteString(opts.Stdout, zfsGetRow(zfsTarget(args), "receive_resume_token", crossPoolTok))
					return &runners.StreamResult{}, nil
				}
				if len(args) >= 1 && args[0] == "receive" {
					data, readErr := io.ReadAll(opts.Stdin)
					receivedPayload = string(data)
					return &runners.StreamResult{BytesIn: int64(len(data))}, readErr
				}
				return &runners.StreamResult{}, nil
			},
		}

		res, err := ReceiveStream(context.Background(), stub, strings.NewReader("RESUMED-DELTA"), ReceiveOptions{
			Branch:        "main",
			TargetDataset: "cloud_pool/branch/main",
			ResumeToken:   crossPoolTok,
			Manifest:      validManifest,
			ServerEnv:     serverEnv,
		})
		require.NoError(t, err)
		assert.True(t, res.Resumed)
		assert.Equal(t, "RESUMED-DELTA", receivedPayload)
		assert.Equal(t, "cloud_pool/branch/main@agent_01", res.Snapshot)
	})

	t.Run("reports resume token when interrupted stream fails", func(t *testing.T) {
		resumableTok, err := EncodeResumeToken(ResumeTokenInfo{
			ToName: "cloud_pool/dataset_1@agent_01",
			ToGUID: "999",
		})
		require.NoError(t, err)

		stub := &stubReceiveRunner{
			handler: func(_ context.Context, _ string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
				if len(args) >= 1 && args[0] == "receive" {
					return &runners.StreamResult{BytesIn: 128}, errors.New("connection reset")
				}
				if isZFSGet(args, "receive_resume_token") {
					_, _ = io.WriteString(opts.Stdout, zfsGetRow(zfsTarget(args), "receive_resume_token", resumableTok))
					return &runners.StreamResult{}, nil
				}
				return &runners.StreamResult{}, nil
			},
		}

		res, err := ReceiveStream(context.Background(), stub, bytes.NewBufferString("partial"), ReceiveOptions{
			Branch:        "agent-work",
			TargetDataset: "cloud_pool/dataset_1",
			Manifest:      validManifest,
			ServerEnv:     serverEnv,
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "resumable with receive_resume_token")
		require.NotNil(t, res)
		assert.Equal(t, int64(128), res.BytesReceived)
		assert.Equal(t, resumableTok, res.ResumeToken)
	})
}
