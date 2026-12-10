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
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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
			"dle:masked_only":        "true",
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

		for _, c := range stub.calls {
			require.GreaterOrEqual(t, len(c), 2)
			assert.Equal(t, "zfs", c[0])
			assert.Contains(t, []string{"list", "get"}, c[1], "dry run may only invoke read-only zfs list/get, got: %v", c)
		}
	})

	t.Run("streams body directly into zfs receive -s -u and applies sanitized dle properties", func(t *testing.T) {
		var receivedBytes []byte
		var setCalls []string

		snaps := &fakeSnapshots{
			rows:     []LocalSnapshot{{GUID: "500", Name: "cloud_pool/dataset_1@agent_00"}},
			arriving: [][]LocalSnapshot{{{GUID: "501", Name: "cloud_pool/dataset_1@agent_01"}}},
		}

		stub := &stubReceiveRunner{
			handler: snaps.wrap(func(_ context.Context, _ string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
				if len(args) >= 1 && args[0] == "receive" {
					data, err := io.ReadAll(opts.Stdin)
					receivedBytes = data
					return &runners.StreamResult{BytesIn: int64(len(data))}, err
				}
				if isZFSGet(args, "dle:branch,dle:received") {
					_, _ = io.WriteString(opts.Stdout,
						zfsGetRow("cloud_pool/dataset_1@agent_00", "dle:branch", "agent-work")+
							zfsGetRow("cloud_pool/dataset_1@agent_00", "dle:received", "true"))
					return &runners.StreamResult{}, nil
				}
				if len(args) >= 3 && args[0] == "set" {
					setCalls = append(setCalls, args[1]+"@"+args[2])
				}
				return &runners.StreamResult{}, nil
			}),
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

		// foreign dle:parent and sender masking provenance keys must not be applied via zfs set.
		joinedSets := strings.Join(setCalls, "\n")
		assert.Contains(t, joinedSets, "dle:message=agent-processed-50gb")
		assert.Contains(t, joinedSets, "dle:branch=agent-work")
		assert.NotContains(t, joinedSets, "evil_pool/foreign")
		assert.NotContains(t, joinedSets, "dle:masked_only")
		assert.NotContains(t, joinedSets, "dle:masking_policy_sha")
		assert.Equal(t, []string{"cloud_pool/dataset_1@agent_01"}, snaps.received)

		for _, call := range stub.calls {
			if len(call) >= 2 && call[0] == "zfs" && call[1] == "set" {
				joined := strings.Join(call, " ")
				assert.NotContains(t, joined, "dle:masked_only")
				assert.NotContains(t, joined, "dle:masking_policy_sha")
			}
		}
	})

	t.Run("marks every snapshot the stream added as received", func(t *testing.T) {
		const target = "cloud_pool/dataset_1"

		midToken, err := EncodeResumeToken(ResumeTokenInfo{ToName: "laptop_pool/dataset_1@mid_01", ToGUID: "401"})
		require.NoError(t, err)

		mid1 := LocalSnapshot{GUID: "401", Name: target + "@mid_01"}
		mid2 := LocalSnapshot{GUID: "402", Name: target + "@mid_02"}
		odd := LocalSnapshot{GUID: "404", Name: target + "@mid%04"}
		head := LocalSnapshot{GUID: "403", Name: target + "@agent_01"}
		commit := LocalSnapshot{GUID: "301", Name: target + "/branch/main/clone1/r0@commit_01"}
		sameGUID := LocalSnapshot{GUID: mid1.GUID, Name: target + "/branch/main/clone1/r0@mid_01"}

		testCases := []struct {
			name         string
			snapshotName string
			resumeToken  string
			snaps        *fakeSnapshots
			markErr      string
			receiveErr   bool
			cancel       bool
			received     []string
			pending      string
			snapshot     string
			headProps    bool
			errContains  string
		}{
			{name: "incremental stream with two intermediates", snapshotName: validManifest.SnapshotName,
				snaps:    &fakeSnapshots{rows: []LocalSnapshot{commit}, arriving: [][]LocalSnapshot{{mid1, mid2, head}}},
				received: []string{mid1.Name, mid2.Name, head.Name}, snapshot: head.Name, headProps: true},
			{name: "push without a snapshot name",
				snaps:    &fakeSnapshots{rows: []LocalSnapshot{commit}, arriving: [][]LocalSnapshot{{mid1, head}}},
				received: []string{mid1.Name, head.Name}},
			{name: "a snapshot with a name the engine would not choose is marked", snapshotName: validManifest.SnapshotName,
				snaps:    &fakeSnapshots{arriving: [][]LocalSnapshot{{odd, head}}},
				received: []string{odd.Name, head.Name}, snapshot: head.Name, headProps: true},
			{name: "a snapshot whose guid exists below the target is marked", snapshotName: validManifest.SnapshotName,
				snaps:    &fakeSnapshots{rows: []LocalSnapshot{sameGUID}, arriving: [][]LocalSnapshot{{mid1, head}}},
				received: []string{mid1.Name, head.Name}, snapshot: head.Name, headProps: true},
			{name: "everything a receive into a new dataset creates is marked", snapshotName: validManifest.SnapshotName,
				snaps:    &fakeSnapshots{absent: true, arriving: [][]LocalSnapshot{{mid1, head}}},
				received: []string{mid1.Name, head.Name}, snapshot: head.Name, headProps: true},
			{name: "the marking does not stop with the request", snapshotName: validManifest.SnapshotName, cancel: true, receiveErr: true,
				snaps:    &fakeSnapshots{interrupted: []LocalSnapshot{mid1}},
				received: []string{mid1.Name}, errContains: "zfs receive failed"},
			{name: "resume that ends before the pushed head", snapshotName: validManifest.SnapshotName, resumeToken: midToken,
				snaps:    &fakeSnapshots{rows: []LocalSnapshot{commit}, arriving: [][]LocalSnapshot{{mid1}}},
				received: []string{mid1.Name}, snapshot: mid1.Name, errContains: ErrResumeEndedBeforeHead.Error()},
			{name: "a snapshot that cannot be marked fails the receive after the others are marked", snapshotName: validManifest.SnapshotName,
				snaps:   &fakeSnapshots{rows: []LocalSnapshot{commit}, arriving: [][]LocalSnapshot{{mid1, mid2, head}}},
				markErr: mid2.Name, received: []string{mid1.Name, head.Name}, pending: "0",
				errContains: "failed to mark received snapshot " + mid2.Name},
			{name: "the snapshots a failed receive completed are marked", snapshotName: validManifest.SnapshotName, receiveErr: true,
				snaps:    &fakeSnapshots{rows: []LocalSnapshot{commit}, interrupted: []LocalSnapshot{mid1}},
				received: []string{mid1.Name}, errContains: "zfs receive failed"},
			{name: "a failed receive whose snapshot cannot be marked keeps the receive pending", snapshotName: validManifest.SnapshotName,
				snaps:      &fakeSnapshots{interrupted: []LocalSnapshot{mid1}},
				receiveErr: true, markErr: mid1.Name, pending: "0", errContains: "failed to mark received snapshot " + mid1.Name},
			{name: "a stream that does not bring the named snapshot fails the receive", snapshotName: validManifest.SnapshotName,
				snaps:    &fakeSnapshots{rows: []LocalSnapshot{commit}, arriving: [][]LocalSnapshot{{mid1}}},
				received: []string{mid1.Name}, errContains: "did not add snapshot " + head.Name},
			{name: "a stream that adds nothing fails the receive", snapshotName: validManifest.SnapshotName,
				snaps: &fakeSnapshots{rows: []LocalSnapshot{commit}}, errContains: "added no snapshot"},
		}

		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				snaps := tc.snaps
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()

				var headSets []string

				stub := &stubReceiveRunner{
					handler: snaps.wrap(func(ctx context.Context, _ string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
						if isZFSGet(args, "receive_resume_token") {
							_, _ = io.WriteString(opts.Stdout, zfsGetRow(zfsTarget(args), "receive_resume_token", tc.resumeToken))
						}

						if args[0] == "receive" && tc.cancel {
							cancel()
						}

						if args[0] == "receive" && tc.receiveErr {
							return &runners.StreamResult{Stderr: "checksum mismatch"}, errors.New("exit status 1")
						}

						if args[0] == "set" && tc.markErr != "" && zfsTarget(args) == tc.markErr {
							return &runners.StreamResult{Stderr: "permission denied"}, errors.New("exit status 1")
						}

						if marking := args[0] == "set" && args[1] == ReceivedPropKey+"=true"; (marking || args[0] == "inherit") && ctx.Err() != nil {
							return &runners.StreamResult{}, ctx.Err()
						}

						if args[0] == "set" && strings.HasPrefix(args[1], "dle:message=") {
							headSets = append(headSets, zfsTarget(args))
						}

						return &runners.StreamResult{}, nil
					}),
				}

				manifest := validManifest
				manifest.SnapshotName = tc.snapshotName

				res, err := ReceiveStream(ctx, stub, strings.NewReader("stream"), ReceiveOptions{
					Branch:        "agent-work",
					TargetDataset: target,
					ResumeToken:   tc.resumeToken,
					Manifest:      manifest,
					ServerEnv:     serverEnv,
				})

				assert.Equal(t, tc.received, snaps.received)
				assert.Equal(t, tc.pending, snaps.pendingOf(target))
				assert.Empty(t, res.ResumeToken, "a receive that ran leaves no token of the request behind")

				if tc.errContains != "" {
					require.ErrorContains(t, err, tc.errContains)
					assert.Equal(t, tc.snapshot, res.Snapshot)
					assert.Empty(t, headSets)

					return
				}

				require.NoError(t, err)
				assert.Equal(t, tc.snapshot, res.Snapshot)

				if !tc.headProps {
					assert.Empty(t, headSets)
					assert.Zero(t, res.PropertiesApplied)

					return
				}

				assert.Equal(t, []string{tc.snapshot}, headSets)
			})
		}
	})

	t.Run("a receive finishes the marking an earlier one left before it starts", func(t *testing.T) {
		const target = "cloud_pool/dataset_1"

		old := LocalSnapshot{GUID: "400", Name: target + "@agent_00"}
		left := LocalSnapshot{GUID: "401", Name: target + "@mid_01"}
		head := LocalSnapshot{GUID: "403", Name: target + "@agent_01"}

		testCases := []struct {
			name        string
			markErr     string
			received    []string
			pending     string
			receives    int
			errContains string
		}{
			{name: "the earlier snapshots are marked and the receive runs", received: []string{left.Name, head.Name}, receives: 1},
			{name: "the receive does not start while the earlier snapshots cannot be marked", markErr: left.Name, pending: "1",
				errContains: "failed to finish marking the snapshots received into " + target},
		}

		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				snaps := &fakeSnapshots{rows: []LocalSnapshot{old, left}, arriving: [][]LocalSnapshot{{head}}, pending: map[string]string{target: "1"}}
				receives := 0

				stub := &stubReceiveRunner{
					handler: snaps.wrap(func(_ context.Context, _ string, args []string, _ runners.StreamOptions) (*runners.StreamResult, error) {
						if args[0] == "set" && tc.markErr != "" && zfsTarget(args) == tc.markErr {
							return &runners.StreamResult{Stderr: "permission denied"}, errors.New("exit status 1")
						}

						if args[0] == "receive" {
							receives++
						}

						return &runners.StreamResult{}, nil
					}),
				}

				_, err := ReceiveStream(context.Background(), stub, strings.NewReader("stream"), ReceiveOptions{
					Branch: "agent-work", TargetDataset: target, Manifest: validManifest, ServerEnv: serverEnv,
				})

				assert.Equal(t, tc.received, snaps.received)
				assert.Equal(t, tc.pending, snaps.pendingOf(target))
				assert.Equal(t, tc.receives, receives)

				if tc.errContains != "" {
					require.ErrorContains(t, err, tc.errContains)
					return
				}

				require.NoError(t, err)
			})
		}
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
		snaps := &fakeSnapshots{arriving: [][]LocalSnapshot{{{GUID: "77777", Name: "cloud_pool/branch/main@snap1"}}}}

		stub := &stubReceiveRunner{
			handler: snaps.wrap(func(_ context.Context, _ string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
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
			}),
		}

		manifest := validManifest
		manifest.SnapshotName = "laptop_pool/branch/main@snap1"

		res, err := ReceiveStream(context.Background(), stub, strings.NewReader("RESUMED-DELTA"), ReceiveOptions{
			Branch:        "main",
			TargetDataset: "cloud_pool/branch/main",
			ResumeToken:   crossPoolTok,
			Manifest:      manifest,
			ServerEnv:     serverEnv,
		})
		require.NoError(t, err)
		assert.True(t, res.Resumed)
		assert.Equal(t, "RESUMED-DELTA", receivedPayload)
		assert.Equal(t, "cloud_pool/branch/main@snap1", res.Snapshot)
		assert.Equal(t, []string{"cloud_pool/branch/main@snap1"}, snaps.received)
	})

	t.Run("reports resume token when interrupted stream fails", func(t *testing.T) {
		resumableTok, err := EncodeResumeToken(ResumeTokenInfo{
			ToName: "cloud_pool/dataset_1@agent_01",
			ToGUID: "999",
		})
		require.NoError(t, err)

		token := "-"
		stub := &stubReceiveRunner{
			handler: func(_ context.Context, _ string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
				if len(args) >= 1 && args[0] == "receive" {
					token = resumableTok
					return &runners.StreamResult{BytesIn: 128}, errors.New("connection reset")
				}
				if isZFSGet(args, "receive_resume_token") {
					_, _ = io.WriteString(opts.Stdout, zfsGetRow(zfsTarget(args), "receive_resume_token", token))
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

	t.Run("force without resume token aborts stale partial receive before streaming", func(t *testing.T) {
		staleTok, err := EncodeResumeToken(ResumeTokenInfo{
			ToName: "cloud_pool/dataset_1@old_snap",
			ToGUID: "555",
		})
		require.NoError(t, err)

		var callOrder []string

		snaps := &fakeSnapshots{arriving: [][]LocalSnapshot{{{GUID: "501", Name: "cloud_pool/dataset_1@agent_01"}}}}

		stub := &stubReceiveRunner{
			handler: snaps.wrap(func(_ context.Context, _ string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
				if isZFSGet(args, "receive_resume_token") {
					_, _ = io.WriteString(opts.Stdout, zfsGetRow(zfsTarget(args), "receive_resume_token", staleTok))
					return &runners.StreamResult{}, nil
				}

				if len(args) >= 2 && args[0] == "receive" && args[1] == "-A" {
					callOrder = append(callOrder, "abort")
					return &runners.StreamResult{}, nil
				}

				if len(args) >= 1 && args[0] == "receive" {
					callOrder = append(callOrder, "receive")
					data, readErr := io.ReadAll(opts.Stdin)
					return &runners.StreamResult{BytesIn: int64(len(data))}, readErr
				}

				return &runners.StreamResult{}, nil
			}),
		}

		res, err := ReceiveStream(context.Background(), stub, strings.NewReader("FRESH-STREAM"), ReceiveOptions{
			Branch:        "agent-work",
			TargetDataset: "cloud_pool/dataset_1",
			Force:         true,
			Manifest:      validManifest,
			ServerEnv:     serverEnv,
		})
		require.NoError(t, err)
		require.NotNil(t, res)
		assert.Equal(t, []string{"abort", "receive"}, callOrder)
	})

	t.Run("force dry-run never runs receive -A", func(t *testing.T) {
		var sawAbort bool

		stub := &stubReceiveRunner{
			handler: func(_ context.Context, _ string, args []string, _ runners.StreamOptions) (*runners.StreamResult, error) {
				if len(args) >= 2 && args[0] == "receive" && args[1] == "-A" {
					sawAbort = true
				}

				return &runners.StreamResult{}, nil
			},
		}

		res, err := ReceiveStream(context.Background(), stub, nil, ReceiveOptions{
			Branch:        "agent-work",
			TargetDataset: "cloud_pool/dataset_1",
			Force:         true,
			DryRun:        true,
			Manifest:      validManifest,
			ServerEnv:     serverEnv,
		})
		require.NoError(t, err)
		require.NotNil(t, res)
		assert.False(t, sawAbort)
	})
}

func TestReceiveWindow(t *testing.T) {
	const target = "cloud_pool/dataset_1"

	first := LocalSnapshot{GUID: "1", Name: target + "@snap_01"}
	below := LocalSnapshot{GUID: "2", Name: target + "/branch/main/clone1/r0@commit_01"}
	second := LocalSnapshot{GUID: "3", Name: target + "@snap_02"}

	passThrough := func(context.Context, string, []string, runners.StreamOptions) (*runners.StreamResult, error) {
		return &runners.StreamResult{}, nil
	}

	testCases := []struct {
		name    string
		snaps   *fakeSnapshots
		baseTXG uint64
		pending string
	}{
		{name: "the newest snapshot of the target itself is the base", snaps: &fakeSnapshots{rows: []LocalSnapshot{first, second, below}},
			baseTXG: 2, pending: "2"},
		{name: "a target without snapshots starts at zero", snaps: &fakeSnapshots{rows: []LocalSnapshot{below}}, baseTXG: 0, pending: "0"},
		{name: "the value of an unfinished receive is kept",
			snaps:   &fakeSnapshots{rows: []LocalSnapshot{first, second}, pending: map[string]string{target: "1"}},
			baseTXG: 1, pending: "1"},
		{name: "a target that does not exist carries no property", snaps: &fakeSnapshots{absent: true}},
		{name: "a value inherited from a parent is not adopted",
			snaps:   &fakeSnapshots{rows: []LocalSnapshot{first, second}, inherited: map[string]string{target: "0"}},
			baseTXG: 2, pending: "2"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			stub := &stubReceiveRunner{handler: tc.snaps.wrap(passThrough)}

			window, err := openReceiveWindow(context.Background(), stub, target)
			require.NoError(t, err)
			assert.Equal(t, tc.baseTXG, window.baseTXG)
			assert.Equal(t, tc.pending, tc.snaps.pendingOf(target))
			assert.Equal(t, []string{"zfs", "list", "-H", "-p", "-d", "1", "-t", "snapshot", "-o", "name,createtxg", target}, stub.calls[0])
		})
	}

	t.Run("a value inherited from a parent is not a marking to finish", func(t *testing.T) {
		snaps := &fakeSnapshots{rows: []LocalSnapshot{first, second}, inherited: map[string]string{target: "0"}}

		require.NoError(t, CompletePendingReceive(context.Background(), &stubReceiveRunner{handler: snaps.wrap(passThrough)}, target))
		assert.Empty(t, snaps.received)
		assert.Empty(t, snaps.pendingOf(target))
	})

	t.Run("a target the receive created carries the value while its snapshots are not all marked", func(t *testing.T) {
		snaps := &fakeSnapshots{absent: true, arriving: [][]LocalSnapshot{{first, second}}}

		stub := &stubReceiveRunner{
			handler: snaps.wrap(func(_ context.Context, _ string, args []string, _ runners.StreamOptions) (*runners.StreamResult, error) {
				if args[0] == "set" && zfsTarget(args) == second.Name {
					return &runners.StreamResult{Stderr: "permission denied"}, errors.New("exit status 1")
				}

				return &runners.StreamResult{}, nil
			}),
		}

		window, err := openReceiveWindow(context.Background(), stub, target)
		require.NoError(t, err)
		require.False(t, window.pending)

		snaps.receive()

		added, err := window.close(context.Background(), stub)
		require.ErrorContains(t, err, second.Name)
		assert.Equal(t, []string{first.Name}, added)
		assert.Equal(t, "0", snaps.pendingOf(target))
	})

	t.Run("a snapshot of another dataset in the listing is not marked", func(t *testing.T) {
		var marked []string

		stub := &stubReceiveRunner{
			handler: func(_ context.Context, _ string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
				if isZFSList(args, "snapshot") {
					_, _ = io.WriteString(opts.Stdout, first.Name+"\t5\n"+below.Name+"\t6\n"+second.Name+"\t7\n")
				}

				if args[0] == "set" {
					marked = append(marked, zfsTarget(args))
				}

				return &runners.StreamResult{}, nil
			},
		}

		added, err := receiveWindow{target: target, baseTXG: 4, pending: true}.close(context.Background(), stub)
		require.NoError(t, err)
		assert.Equal(t, []string{first.Name, second.Name}, added)
		assert.Equal(t, added, marked)
	})

	t.Run("a snapshot whose createtxg cannot be read fails the marking", func(t *testing.T) {
		stub := &stubReceiveRunner{
			handler: func(_ context.Context, _ string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
				if isZFSList(args, "snapshot") {
					_, _ = io.WriteString(opts.Stdout, first.Name+"\t-\n")
				}

				return &runners.StreamResult{}, nil
			},
		}

		_, err := receiveWindow{target: target, pending: true}.close(context.Background(), stub)
		require.ErrorContains(t, err, first.Name)
	})
}

// heldReceive answers zfs for snaps and keeps the first receive open: started gets a value when it begins,
// and it returns once resume is closed.
func heldReceive(snaps *fakeSnapshots) (runner *fakeStreamRunner, started chan struct{}, resume chan struct{}) {
	started, resume = make(chan struct{}, 1), make(chan struct{})

	var held atomic.Bool

	runner = &fakeStreamRunner{}
	runner.handler = snaps.wrap(func(_ context.Context, _ string, args []string, _ runners.StreamOptions) (*runners.StreamResult, error) {
		if args[0] == "receive" && held.CompareAndSwap(false, true) {
			started <- struct{}{}

			<-resume
		}

		return &runners.StreamResult{}, nil
	})

	return runner, started, resume
}

func TestReceiveLock(t *testing.T) {
	const (
		target  = "lock_pool/dataset_1"
		child   = target + "/child"
		timeout = 10 * time.Second
	)

	base := LocalSnapshot{GUID: "9001", Name: target + "@snap_20261126_01"}
	mid := LocalSnapshot{GUID: "9101", Name: target + "@mid_01"}
	head := LocalSnapshot{GUID: "9002", Name: target + "@snap_20261126_02"}

	store := NewRemoteStore(filepath.Join(t.TempDir(), "remotes.json"))
	store.AllowLoopback = true
	_, err := store.AddRemote(models.RemoteConfig{Name: "cloud", URL: "http://127.0.0.1:1"})
	require.NoError(t, err)

	resumeToken, err := EncodeResumeToken(ResumeTokenInfo{ToName: "cloud_pool/dataset_1@snap_20261126_02", ToGUID: "9002"})
	require.NoError(t, err)

	receiveBranch := func(runner runners.StreamRunner, dataset, branch string, dryRun bool, token string) error {
		_, err := ReceiveStream(context.Background(), runner, strings.NewReader("STREAM"), ReceiveOptions{
			Branch: branch, TargetDataset: dataset, DryRun: dryRun, ResumeToken: token,
			Manifest: baseCompatibleManifest(), ServerEnv: baseCompatibleEnv(),
		})

		return err
	}

	receiveWith := func(runner runners.StreamRunner, dataset string, dryRun bool, token string) error {
		return receiveBranch(runner, dataset, "main", dryRun, token)
	}

	receiveInto := func(runner runners.StreamRunner, dataset string, dryRun bool) error {
		return receiveWith(runner, dataset, dryRun, "")
	}

	pullInto := func(runner runners.StreamRunner, dataset string) error {
		req := models.PullRequest{Remote: "cloud", Branch: "main", TargetDataset: dataset}
		_, err := NewSyncer(store, runner, baseCompatibleEnv(), target).Pull(context.Background(), req, nil)

		return err
	}

	requireUnlocked := func(t *testing.T, dataset string) {
		t.Helper()

		release, err := LockReceive(dataset, LockHolderPull)
		require.NoError(t, err)
		release()
	}

	t.Run("a target with a receive in flight refuses another request and keeps its pending value", func(t *testing.T) {
		snaps := &fakeSnapshots{rows: []LocalSnapshot{base}, arriving: [][]LocalSnapshot{{mid, head}}}
		runner, started, resume := heldReceive(snaps)

		var resumed bool

		letGo := func() {
			if !resumed {
				close(resume)
			}

			resumed = true
		}
		t.Cleanup(letGo)

		done := make(chan error, 1)

		go func() { done <- receiveInto(runner, target, false) }()

		select {
		case <-started:
		case <-time.After(timeout):
			require.FailNow(t, "the first receive did not start")
		}

		require.Equal(t, "1", snaps.pendingOf(target))

		refused := []struct {
			name    string
			request func() error
		}{
			{name: "push receive", request: func() error { return receiveInto(runner, target, false) }},
			{name: "push receive with spaces around the target", request: func() error { return receiveInto(runner, " "+target+" ", false) }},
			{name: "resumed push receive", request: func() error { return receiveWith(runner, target, false, resumeToken) }},
			{name: "dry run with a resume token", request: func() error { return receiveWith(runner, target, true, resumeToken) }},
			{name: "pull", request: func() error { return pullInto(runner, target) }},
			{name: "pull with spaces around the target", request: func() error { return pullInto(runner, " "+target+" ") }},
			{name: "lock", request: func() error { _, err := LockReceive(target, LockHolderAbortReceive); return err }},
			{name: "lock with spaces around the target", request: func() error {
				_, err := LockReceive(" "+target+" ", LockHolderPull)
				return err
			}},
		}

		for _, tc := range refused {
			err := tc.request()
			require.ErrorIs(t, err, ErrReceiveInProgress, tc.name)
			require.EqualError(t, err, "receive in progress on "+target+": held by "+LockHolderPushReceive, tc.name)
			assert.Equal(t, "1", snaps.pendingOf(target), tc.name)
			assert.Empty(t, snaps.received, tc.name)
		}

		require.NoError(t, receiveInto(runner, target, true), "a dry run reads nothing a receive changes")

		childSnaps := &fakeSnapshots{arriving: [][]LocalSnapshot{{{GUID: "9002", Name: child + "@snap_20261126_02"}}}}
		childRunner := &stubReceiveRunner{handler: childSnaps.wrap(func(context.Context, string, []string, runners.StreamOptions) (*runners.StreamResult, error) {
			return &runners.StreamResult{}, nil
		})}

		assert.ErrorIs(t, receiveInto(childRunner, child, false), ErrReceiveInProgress,
			"the same branch cannot be received into two datasets")
		require.NoError(t, receiveBranch(childRunner, child, "other", false, ""),
			"a different dataset can receive a different branch")
		assert.Equal(t, []string{child + "@snap_20261126_02"}, childSnaps.received)

		letGo()

		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(timeout):
			require.FailNow(t, "the first receive did not finish")
		}

		assert.Equal(t, []string{mid.Name, head.Name}, snaps.received)
		assert.Empty(t, snaps.pendingOf(target))
		requireUnlocked(t, target)
	})

	failOn := func(command string, fail func() error) *stubReceiveRunner {
		snaps := &fakeSnapshots{rows: []LocalSnapshot{base}}

		return &stubReceiveRunner{handler: snaps.wrap(func(_ context.Context, _ string, args []string, _ runners.StreamOptions) (*runners.StreamResult, error) {
			if args[0] == command {
				return &runners.StreamResult{Stderr: "permission denied"}, fail()
			}

			return &runners.StreamResult{}, nil
		})}
	}

	failed := func() error { return errors.New("exit status 1") }
	panicked := func() error { panic("zfs runner failed") }

	released := []struct {
		name    string
		request func() error
		panics  bool
	}{
		{name: "push receive that fails", request: func() error { return receiveInto(failOn("receive", failed), target, false) }},
		{name: "push receive that panics", request: func() error { return receiveInto(failOn("receive", panicked), target, false) }, panics: true},
		{name: "pull whose remote does not answer", request: func() error { return pullInto(failOn("receive", failed), target) }},
		{name: "pull that panics", request: func() error { return pullInto(failOn("list", panicked), target) }, panics: true},
	}

	for _, tc := range released {
		t.Run("the lock is released after a "+tc.name, func(t *testing.T) {
			if tc.panics {
				require.Panics(t, func() { _ = tc.request() })
				requireUnlocked(t, target)

				return
			}

			err := tc.request()
			require.Error(t, err)
			require.NotErrorIs(t, err, ErrReceiveInProgress)
			requireUnlocked(t, target)
		})
	}
}

func TestReceiveStream_LinksHistoryClearsPoolHeadsAndListsRemoteSnapshots(t *testing.T) {
	serverEnv := LocalEnv{Arch: "arm64", PGMajor: 18, GlibcVersion: "2.39", CollationVersion: "2.39"}
	manifest := models.SnapshotManifest{
		GUID:             "502",
		SnapshotName:     "laptop_pool/dataset_1@snap_02",
		Branch:           "feature",
		DataStateAt:      "20261209000000",
		Arch:             "arm64",
		PGMajor:          18,
		GlibcVersion:     "2.39",
		CollationVersion: "2.39",
	}

	t.Run("dry run returns existing remote snapshots on target dataset", func(t *testing.T) {
		snaps := &fakeSnapshots{
			rows: []LocalSnapshot{
				{GUID: "501", Name: "cloud_pool/received@snap_01", Creation: 1700000100},
				{GUID: "599", Name: "cloud_pool/received/child@snap_child", Creation: 1700000200},
			},
		}
		stub := &stubReceiveRunner{handler: snaps.wrap(func(_ context.Context, _ string, _ []string, _ runners.StreamOptions) (*runners.StreamResult, error) {
			return &runners.StreamResult{}, nil
		})}

		res, err := ReceiveStream(context.Background(), stub, nil, ReceiveOptions{
			Branch:        "feature",
			TargetDataset: "cloud_pool/received",
			DryRun:        true,
			Manifest:      manifest,
			ServerEnv:     serverEnv,
		})
		require.NoError(t, err)
		require.Len(t, res.RemoteSnapshots, 1)
		assert.Equal(t, "501", res.RemoteSnapshots[0].GUID)
		assert.Equal(t, "cloud_pool/received@snap_01", res.RemoteSnapshots[0].SnapshotName)
	})

	t.Run("refuses receive when an unreceived local snapshot owns the target branch name", func(t *testing.T) {
		var sawReceive, sawSet bool

		snaps := &fakeSnapshots{
			rows: []LocalSnapshot{
				{GUID: "500", Name: "cloud_pool/dataset_1@local_main"},
			},
			arriving: [][]LocalSnapshot{{{GUID: "502", Name: "cloud_pool/received@snap_02"}}},
		}

		stub := &stubReceiveRunner{
			handler: snaps.wrap(func(_ context.Context, _ string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
				switch {
				case len(args) >= 1 && args[0] == "receive":
					sawReceive = true
				case len(args) >= 1 && args[0] == "set":
					sawSet = true
				case isZFSGet(args, "dle:branch,dle:received"):
					// Local snapshot owns "feature" without dle:received=true.
					_, _ = io.WriteString(opts.Stdout,
						zfsGetRow("cloud_pool/dataset_1@local_main", "dle:branch", "main,feature")+
							zfsGetRow("cloud_pool/dataset_1@local_main", "dle:received", "-"))
					return &runners.StreamResult{}, nil
				}

				return &runners.StreamResult{}, nil
			}),
		}

		_, err := ReceiveStream(context.Background(), stub, strings.NewReader("PAYLOAD"), ReceiveOptions{
			Branch:        "feature",
			TargetDataset: "cloud_pool/received",
			Manifest:      manifest,
			ServerEnv:     serverEnv,
		})
		require.ErrorIs(t, err, ErrBranchOwnedLocally)
		assert.False(t, sawReceive, "must refuse before starting zfs receive")
		assert.False(t, sawSet, "must never mutate local branch properties")
	})

	t.Run("refuses to establish another head for a received branch in a second dataset", func(t *testing.T) {
		stub := &stubReceiveRunner{
			handler: func(_ context.Context, _ string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
				if isZFSGet(args, "dle:branch,dle:received") {
					_, _ = io.WriteString(opts.Stdout,
						zfsGetRow("cloud_pool/received@existing", "dle:branch", "feature")+
							zfsGetRow("cloud_pool/received@existing", "dle:received", "true"))
				}

				return &runners.StreamResult{}, nil
			},
		}

		_, err := ReceiveStream(context.Background(), stub, nil, ReceiveOptions{
			Branch:        "feature",
			TargetDataset: "cloud_pool/another_target",
			Manifest:      manifest,
			ServerEnv:     serverEnv,
			DryRun:        true,
		})
		require.ErrorIs(t, err, ErrBranchOwnedLocally)
	})

	t.Run("push receive links parent/child, clears only received heads inside targetDataset, and reads heads after stream", func(t *testing.T) {
		var (
			setCalls     []string
			streamDone   bool
			clearQueries []string
		)

		snaps := &fakeSnapshots{
			rows: []LocalSnapshot{
				{GUID: "501", Name: "cloud_pool/received@snap_01"},
				{GUID: "500", Name: "cloud_pool/other_received@other_snap"},
			},
			arriving: [][]LocalSnapshot{{{GUID: "502", Name: "cloud_pool/received@snap_02"}}},
		}

		stub := &stubReceiveRunner{
			handler: snaps.wrap(func(_ context.Context, _ string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
				switch {
				case len(args) >= 1 && args[0] == "receive":
					data, err := io.ReadAll(opts.Stdin)
					streamDone = true
					return &runners.StreamResult{BytesIn: int64(len(data))}, err
				case isZFSGet(args, "dle:branch,dle:received"):
					target := zfsTarget(args)
					if streamDone {
						clearQueries = append(clearQueries, target)
					}

					// Before stream finishes, pretend cloud_pool/received@deleted_during_stream existed;
					// after stream finishes it was concurrently deleted, leaving only snap_01 + other_received.
					rows := zfsGetRow("cloud_pool/received@snap_01", "dle:branch", "feature") +
						zfsGetRow("cloud_pool/received@snap_01", "dle:received", "true") +
						zfsGetRow("cloud_pool/other_received@other_snap", "dle:branch", "main,feature") +
						zfsGetRow("cloud_pool/other_received@other_snap", "dle:received", "true")
					if !streamDone {
						rows += zfsGetRow("cloud_pool/received@deleted_during_stream", "dle:branch", "feature") +
							zfsGetRow("cloud_pool/received@deleted_during_stream", "dle:received", "true")
					}

					_, _ = io.WriteString(opts.Stdout, rows)
					return &runners.StreamResult{}, nil
				case isZFSGet(args, "dle:child"):
					_, _ = io.WriteString(opts.Stdout, zfsGetRow("cloud_pool/received@snap_01", "dle:child", "-"))
					return &runners.StreamResult{}, nil
				case len(args) >= 3 && args[0] == "set":
					setCalls = append(setCalls, args[1]+" "+args[2])
				}

				return &runners.StreamResult{}, nil
			}),
		}

		res, err := ReceiveStream(context.Background(), stub, strings.NewReader("PAYLOAD"), ReceiveOptions{
			Branch:        "feature",
			TargetDataset: "cloud_pool/received",
			Manifest:      manifest,
			ServerEnv:     serverEnv,
		})
		require.NoError(t, err)
		assert.Equal(t, "cloud_pool/received@snap_02", res.Snapshot)

		assert.Contains(t, setCalls, "dle:parent=cloud_pool/received@snap_01 cloud_pool/received@snap_02")
		assert.Contains(t, setCalls, "dle:child=cloud_pool/received@snap_02 cloud_pool/received@snap_01")
		assert.Contains(t, setCalls, "dle:branch=- cloud_pool/received@snap_01")
		assert.NotContains(t, strings.Join(setCalls, "\n"), "cloud_pool/other_received@other_snap",
			"must never clear branch heads outside targetDataset")
		assert.NotContains(t, strings.Join(setCalls, "\n"), "deleted_during_stream",
			"must read fresh branch heads right before clearing so concurrently deleted heads are not touched")
		require.NotEmpty(t, clearQueries)
		for _, qTarget := range clearQueries {
			assert.Equal(t, "cloud_pool/received", qTarget, "post-stream branch head queries must stay scoped to targetDataset")
		}
	})
}
