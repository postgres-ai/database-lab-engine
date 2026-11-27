/*
2026 © Postgres.ai
*/

package governance

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/runners"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const (
	shaA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	shaB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

type fakeProps struct {
	set  map[string]string
	fail error
}

func (f *fakeProps) SetProperty(property, value, target string) error {
	if f.fail != nil {
		return f.fail
	}

	f.set[target+":"+property] = value

	return nil
}

type recordedCall struct {
	name string
	args []string
}

func fixedNow() time.Time { return time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC) }

func newTestStamper(props PropertyStore) *Stamper {
	s := NewStamper(props)
	s.now = fixedNow

	return s
}

func TestProvenance_StampWritesZFSProperties(t *testing.T) {
	props := &fakeProps{set: map[string]string{}}
	s := newTestStamper(props)
	dsa := models.NewLocalTime(fixedNow().Add(-90 * time.Second))

	p, err := s.Stamp(KindSnapshot, "pool@snap1", "pool@snap1", models.Provenance{
		SourceDataStateAt: dsa,
		Masked:            true,
		MaskingPolicySHA:  shaA,
		PGVersion:         "18",
		GlibcVersion:      "2.36",
		SnapshotID:        "pool@snap1",
	})
	require.NoError(t, err)

	assert.Equal(t, int64(90), p.LagSeconds)
	assert.Equal(t, fixedNow(), p.CreatedAt.Time)
	assert.Equal(t, shaA, props.set["pool@snap1:"+PropMaskingPolicySHA])
	assert.Equal(t, "18", props.set["pool@snap1:"+PropPGVersion])
	assert.Equal(t, "2.36", props.set["pool@snap1:"+PropGlibcVersion])
	assert.Equal(t, "true", props.set["pool@snap1:"+PropMasked])
	assert.Equal(t, "90", props.set["pool@snap1:"+PropLagSeconds])
	assert.Equal(t, "2026-11-25T11:58:30Z", props.set["pool@snap1:"+PropDataStateAt])
	assert.NotContains(t, props.set, "pool@snap1:"+PropParentBranch)
}

func TestProvenance_StampIsImmutable(t *testing.T) {
	s := newTestStamper(nil)

	first, err := s.Stamp(KindSnapshot, "snap1", "", models.Provenance{PGVersion: "17"})
	require.NoError(t, err)

	second, err := s.Stamp(KindSnapshot, "snap1", "", models.Provenance{PGVersion: "18", Masked: true})
	require.ErrorIs(t, err, ErrAlreadyStamped)
	assert.Equal(t, first, second)

	got, ok := s.Get(KindSnapshot, "snap1")
	require.True(t, ok)
	assert.Equal(t, "17", got.PGVersion)
	assert.False(t, got.Masked)
}

func TestProvenance_KindsAreSeparate(t *testing.T) {
	s := newTestStamper(nil)

	_, err := s.Stamp(KindSnapshot, "x", "", models.Provenance{PGVersion: "17"})
	require.NoError(t, err)

	_, ok := s.Get(KindClone, "x")
	assert.False(t, ok)
}

func TestProvenance_FailedZFSWriteIsNotRecorded(t *testing.T) {
	props := &fakeProps{set: map[string]string{}, fail: errors.New("zfs down")}
	s := newTestStamper(props)

	_, err := s.Stamp(KindClone, "c1", "pool/branch/main/c1/r0", models.Provenance{})
	require.ErrorContains(t, err, "zfs down")

	_, ok := s.Get(KindClone, "c1")
	assert.False(t, ok)
}

func TestProvenance_EmptyIDIsRejected(t *testing.T) {
	_, err := newTestStamper(nil).Stamp(KindClone, "", "", models.Provenance{})
	require.Error(t, err)
}

func TestProvenance_InheritKeepsOriginAndSetsParentBranch(t *testing.T) {
	props := &fakeProps{set: map[string]string{}}
	s := newTestStamper(props)

	parent, err := s.Stamp(
		KindSnapshot, "snap1", "",
		models.Provenance{Masked: true, MaskingPolicySHA: shaA, SnapshotID: "snap1"},
	)
	require.NoError(t, err)

	child, err := s.Inherit(KindBranch, "dev", "pool/branch/dev", parent, "main")
	require.NoError(t, err)

	assert.Equal(t, "snap1", child.SnapshotID)
	assert.True(t, child.Masked)
	assert.Equal(t, "main", child.ParentBranch)
	assert.Equal(t, "main", props.set["pool/branch/dev:"+PropParentBranch])
	assert.Equal(t, "snap1", props.set["pool/branch/dev:"+PropSnapshotID])
}

func TestProvenance_LagSeconds(t *testing.T) {
	now := fixedNow()

	assert.Equal(t, int64(0), LagSeconds(time.Time{}, now))
	assert.Equal(t, int64(0), LagSeconds(now.Add(time.Minute), now))
	assert.Equal(t, int64(3600), LagSeconds(now.Add(-time.Hour), now))
}

func TestProvenance_ZFSPropertiesDirectArgv(t *testing.T) {
	var calls []recordedCall

	z := NewZFSPropertiesWithRunner(streamRunnerFunc(func(name string, args []string) error {
		calls = append(calls, recordedCall{name: name, args: args})
		return nil
	}))

	require.NoError(t, z.SetProperty(PropPGVersion, "18", "pool@snap1"))
	require.NoError(t, z.SetProperty(PropDataStateAt, "2026-11-25T11:58:30Z", "dblab_pool/dataset_1@snap1"))
	require.Len(t, calls, 2)
	assert.Equal(t, "zfs", calls[0].name)
	assert.Equal(t, []string{"set", "dle:pg_version=18", "pool@snap1"}, calls[0].args)
	assert.Equal(t, []string{"set", "dle:provenance_data_state_at=2026-11-25T11:58:30Z", "dblab_pool/dataset_1@snap1"}, calls[1].args)
}

// streamRunnerFunc runs a command without a shell by calling the function with its argument vector.
type streamRunnerFunc func(name string, args []string) error

func (f streamRunnerFunc) RunStream(_ context.Context, name string, args []string, _ runners.StreamOptions) (*runners.StreamResult, error) {
	return &runners.StreamResult{}, f(name, args)
}

func TestProvenance_ZFSPropertiesRejectsInjection(t *testing.T) {
	var calls int

	z := NewZFSPropertiesWithRunner(streamRunnerFunc(func(string, []string) error {
		calls++
		return nil
	}))

	badValues := []string{
		"$(id)",
		"`id`",
		`18"; rm -rf /`,
		"18;id",
		"18|cat /etc/passwd",
		"18&id",
		"18\nrm -rf /",
		"18'quote",
		"",
	}
	for _, v := range badValues {
		require.Error(t, z.SetProperty(PropPGVersion, v, "pool@snap1"), "value %q", v)
	}

	badProps := []string{"no_colon", "dle:pg;id", "dle:pg$(id)", ""}
	for _, p := range badProps {
		require.Error(t, z.SetProperty(p, "18", "pool@snap1"), "property %q", p)
	}

	badTargets := []string{"pool@snap;id", "$(whoami)", "-o", "pool@snap\nfoo", "pool name", ""}
	for _, tgt := range badTargets {
		require.Error(t, z.SetProperty(PropPGVersion, "18", tgt), "target %q", tgt)
	}

	assert.Zero(t, calls, "command executor must never be invoked for rejected inputs")
}

func TestQuota_Evaluate(t *testing.T) {
	masked := &models.Provenance{SnapshotID: "s1", Masked: true, MaskingPolicySHA: shaA}
	unmasked := &models.Provenance{SnapshotID: "s1"}
	otherSHA := &models.Provenance{SnapshotID: "s1", Masked: true, MaskingPolicySHA: shaB}
	usage := []CloneUsage{
		{CloneID: "c1", Owner: "ann@acme.io", StorageBytes: 100},
		{CloneID: "c2", Owner: "ann@acme.io", Agent: "claude", StorageBytes: 200},
		{CloneID: "c3", Owner: "bob@acme.io", StorageBytes: 50},
	}
	ann := Actor{User: "ann@acme.io"}
	annAgent := Actor{User: "ann@acme.io", Agent: "claude"}

	tests := []struct {
		name   string
		policy models.QuotaPolicy
		req    Request
		rule   string
	}{
		{
			name: "empty policy allows",
			req:  Request{Actor: annAgent, Action: ActionClone, Provenance: unmasked},
		},
		{
			name:   "agent on unmasked snapshot is denied",
			policy: models.QuotaPolicy{RequireMaskedForAgents: true},
			req:    Request{Actor: annAgent, Action: ActionClone, Provenance: unmasked},
			rule:   RuleMaskedForAgents,
		},
		{
			name:   "agent with unknown provenance is denied",
			policy: models.QuotaPolicy{RequireMaskedForAgents: true},
			req:    Request{Actor: annAgent, Action: ActionClone},
			rule:   RuleMaskedForAgents,
		},
		{
			name:   "agent on masked snapshot is allowed",
			policy: models.QuotaPolicy{RequireMaskedForAgents: true},
			req:    Request{Actor: annAgent, Action: ActionClone, Provenance: masked},
		},
		{
			name:   "human on unmasked snapshot is allowed",
			policy: models.QuotaPolicy{RequireMaskedForAgents: true},
			req:    Request{Actor: ann, Action: ActionClone, Provenance: unmasked},
		},
		{
			name:   "pull of unmasked snapshot is denied",
			policy: models.QuotaPolicy{RequireMaskedForPull: true},
			req:    Request{Actor: ann, Action: ActionPull, Provenance: unmasked},
			rule:   RuleMaskedForPull,
		},
		{
			name:   "pull ignores clone quotas",
			policy: models.QuotaPolicy{MaxClonesPerUser: 1},
			req:    Request{Actor: ann, Action: ActionPull},
		},
		{
			name:   "masking sha outside the allow list is denied",
			policy: models.QuotaPolicy{RequireMaskedForAgents: true, AllowedMaskingSHAs: []string{shaA}},
			req:    Request{Actor: annAgent, Action: ActionClone, Provenance: otherSHA},
			rule:   RuleMaskedForAgents,
		},
		{
			name:   "masking sha in the allow list is allowed",
			policy: models.QuotaPolicy{RequireMaskedForAgents: true, AllowedMaskingSHAs: []string{strings.ToUpper(shaA)}},
			req:    Request{Actor: annAgent, Action: ActionClone, Provenance: masked},
		},
		{
			name:   "user clone quota reached",
			policy: models.QuotaPolicy{MaxClonesPerUser: 2},
			req:    Request{Actor: ann, Action: ActionClone},
			rule:   RuleClonesPerUser,
		},
		{
			name:   "user clone quota not reached",
			policy: models.QuotaPolicy{MaxClonesPerUser: 3},
			req:    Request{Actor: ann, Action: ActionClone},
		},
		{
			name:   "agent clone quota reached",
			policy: models.QuotaPolicy{MaxClonesPerAgent: 1},
			req:    Request{Actor: annAgent, Action: ActionClone},
			rule:   RuleClonesPerAgent,
		},
		{
			name:   "other agent is not counted",
			policy: models.QuotaPolicy{MaxClonesPerAgent: 1},
			req:    Request{Actor: Actor{User: "bob@acme.io", Agent: "codex"}, Action: ActionClone},
		},
		{
			name:   "storage quota exceeded",
			policy: models.QuotaPolicy{MaxStorageBytesPerUser: 350},
			req:    Request{Actor: ann, Action: ActionClone, RequestedStorageBytes: 51},
			rule:   RuleStoragePerUser,
		},
		{
			name:   "storage quota exactly met",
			policy: models.QuotaPolicy{MaxStorageBytesPerUser: 350},
			req:    Request{Actor: ann, Action: ActionClone, RequestedStorageBytes: 50},
		},
		{
			name:   "anonymous actor skips user quotas",
			policy: models.QuotaPolicy{MaxClonesPerUser: 1, MaxStorageBytesPerUser: 1},
			req:    Request{Action: ActionClone},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d := Evaluate(tc.policy, tc.req, usage)

			if tc.rule == "" {
				assert.True(t, d.Allowed, d.Reason)
				assert.Equal(t, ExitCodeAllowed, d.ExitCode)

				return
			}

			assert.False(t, d.Allowed)
			assert.Equal(t, ExitCodePolicyDenied, d.ExitCode)
			assert.Equal(t, tc.rule, d.Rule)
			assert.NotEmpty(t, d.Reason)
		})
	}
}

func TestQuota_MaskingCheckedBeforeCounts(t *testing.T) {
	policy := models.QuotaPolicy{RequireMaskedForAgents: true, MaxClonesPerAgent: 1}
	usage := []CloneUsage{{CloneID: "c1", Agent: "claude"}}

	d := Evaluate(policy, Request{Actor: Actor{Agent: "claude"}, Action: ActionClone}, usage)
	assert.Equal(t, RuleMaskedForAgents, d.Rule)
	assert.Contains(t, d.Reason, "provenance is unknown")
}

func TestQuota_SelectExpired(t *testing.T) {
	now := fixedNow()
	usage := []CloneUsage{
		{CloneID: "old", LastActivity: now.Add(-2 * time.Hour)},
		{CloneID: "exact", LastActivity: now.Add(-time.Hour)},
		{CloneID: "fresh", LastActivity: now.Add(-10 * time.Minute)},
		{CloneID: "protected", LastActivity: now.Add(-5 * time.Hour), Protected: true},
		{CloneID: "own-ttl", LastActivity: now.Add(-5 * time.Hour), MaxIdleMinutes: 600},
		{CloneID: "no-activity"},
		{CloneID: "also-old", LastActivity: now.Add(-3 * time.Hour)},
	}

	got := SelectExpired(models.QuotaPolicy{DefaultIdleTTLMinutes: 60}, usage, now)
	assert.Equal(t, []string{"also-old", "exact", "old"}, got)
	assert.Empty(t, SelectExpired(models.QuotaPolicy{}, usage, now))
}

func TestQuota_PolicyStore(t *testing.T) {
	store := NewPolicyStore(models.QuotaPolicy{})

	got, err := store.Set(models.QuotaPolicy{
		MaxClonesPerUser:   3,
		AllowedMaskingSHAs: []string{" " + strings.ToUpper(shaA) + " "},
	})
	require.NoError(t, err)
	assert.Equal(t, []string{shaA}, got.AllowedMaskingSHAs)

	got.AllowedMaskingSHAs[0] = "mutated"
	assert.Equal(t, shaA, store.Get().AllowedMaskingSHAs[0])

	_, err = store.Set(models.QuotaPolicy{MaxClonesPerUser: -1})
	require.Error(t, err)

	_, err = store.Set(models.QuotaPolicy{AllowedMaskingSHAs: []string{"not-a-sha"}})
	require.ErrorContains(t, err, "sha256 hex digest")
	assert.Equal(t, 3, store.Get().MaxClonesPerUser)
}

func TestQuota_CheckPreviewIsolation(t *testing.T) {
	tests := []struct {
		name        string
		policy      models.QuotaPolicy
		isUnmasked  bool
		piiIsolated bool
		wantAllowed bool
	}{
		{
			name:        "policy disabled allows unmasked non-isolated preview",
			policy:      models.QuotaPolicy{RequireNetworkIsolationForPII: false},
			isUnmasked:  true,
			piiIsolated: false,
			wantAllowed: true,
		},
		{
			name:        "policy enabled denies unmasked non-isolated preview",
			policy:      models.QuotaPolicy{RequireNetworkIsolationForPII: true},
			isUnmasked:  true,
			piiIsolated: false,
			wantAllowed: false,
		},
		{
			name:        "policy enabled allows unmasked isolated preview",
			policy:      models.QuotaPolicy{RequireNetworkIsolationForPII: true},
			isUnmasked:  true,
			piiIsolated: true,
			wantAllowed: true,
		},
		{
			name:        "policy enabled allows masked non-isolated preview",
			policy:      models.QuotaPolicy{RequireNetworkIsolationForPII: true},
			isUnmasked:  false,
			piiIsolated: false,
			wantAllowed: true,
		},
		{
			name:        "policy enabled allows masked isolated preview",
			policy:      models.QuotaPolicy{RequireNetworkIsolationForPII: true},
			isUnmasked:  false,
			piiIsolated: true,
			wantAllowed: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d := CheckPreviewIsolation(tc.policy, tc.isUnmasked, tc.piiIsolated)
			assert.Equal(t, tc.wantAllowed, d.Allowed)

			if tc.wantAllowed {
				assert.Equal(t, ExitCodeAllowed, d.ExitCode)
				assert.Empty(t, d.Rule)
			} else {
				assert.Equal(t, ExitCodePolicyDenied, d.ExitCode)
				assert.Equal(t, RuleNetworkIsolationForPII, d.Rule)
				assert.NotEmpty(t, d.Reason)
			}

			store := NewPolicyStore(tc.policy)
			assert.Equal(t, d, store.CheckPreviewIsolation(tc.isUnmasked, tc.piiIsolated))
		})
	}
}
