/*
2026 © Postgres.ai
*/

package governance

import (
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

// Exit codes reported with a policy decision. ExitCodePolicyDenied is what CLI and agent
// callers exit with when governance blocks the operation.
const (
	ExitCodeAllowed      = 0
	ExitCodePolicyDenied = 4
)

// Rules a decision can be denied by.
const (
	RuleMaskedForAgents        = "requireMaskedForAgents"
	RuleMaskedForPull          = "requireMaskedForPull"
	RuleNetworkIsolationForPII = "require_network_isolation_for_pii"
	RuleClonesPerUser          = "maxClonesPerUser"
	RuleClonesPerAgent         = "maxClonesPerAgent"
	RuleStoragePerUser         = "maxStorageBytesPerUser"
)

const maskingSHALength = 64

// Action is the operation a policy decision is made for.
type Action string

// Actions governed by the policy.
const (
	ActionClone Action = "clone"
	ActionPull  Action = "pull"
)

// Actor identifies who asks for the operation. A non-empty Agent marks an AI agent acting for User.
type Actor struct {
	User  string `json:"user,omitempty"`
	Agent string `json:"agent,omitempty"`
}

// IsAgent reports whether the actor is an agent.
func (a Actor) IsAgent() bool {
	return a.Agent != ""
}

// CloneUsage is the governance view of an existing clone.
type CloneUsage struct {
	CloneID        string
	Owner          string
	Agent          string
	StorageBytes   uint64
	LastActivity   time.Time
	MaxIdleMinutes uint
	Protected      bool
}

// Request is a policy check for one operation.
type Request struct {
	Actor                 Actor
	Action                Action
	Provenance            *models.Provenance
	RequestedStorageBytes uint64
}

// Decision is the outcome of a policy check.
type Decision struct {
	Allowed  bool   `json:"allowed"`
	ExitCode int    `json:"exit_code"`
	Rule     string `json:"rule,omitempty"`
	Reason   string `json:"reason,omitempty"`
}

func allow() Decision {
	return Decision{Allowed: true, ExitCode: ExitCodeAllowed}
}

func deny(rule, reason string) Decision {
	return Decision{Allowed: false, ExitCode: ExitCodePolicyDenied, Rule: rule, Reason: reason}
}

// Evaluate checks the request against the policy and current usage. Masking guardrails are checked
// first because they protect data, then clone counts, then storage.
func Evaluate(policy models.QuotaPolicy, req Request, usage []CloneUsage) Decision {
	if d := checkMasking(policy, req); !d.Allowed {
		return d
	}

	if req.Action == ActionPull {
		return allow()
	}

	if d := checkCounts(policy, req.Actor, usage); !d.Allowed {
		return d
	}

	return checkStorage(policy, req, usage)
}

func checkMasking(policy models.QuotaPolicy, req Request) Decision {
	rule := ""

	switch {
	case req.Action == ActionPull && policy.RequireMaskedForPull:
		rule = RuleMaskedForPull
	case req.Actor.IsAgent() && policy.RequireMaskedForAgents:
		rule = RuleMaskedForAgents
	default:
		return allow()
	}

	if ok, reason := maskedSnapshot(policy, req.Provenance); !ok {
		return deny(rule, reason+"; use a masked snapshot or ask an admin to relax "+rule)
	}

	return allow()
}

// CheckPreviewIsolation enforces require_network_isolation_for_pii for preview stacks.
// When RequireNetworkIsolationForPII is enabled and the source/branch data is unmasked,
// preview environments must enable zero-egress PII network isolation.
func CheckPreviewIsolation(policy models.QuotaPolicy, isUnmasked bool, piiIsolated bool) Decision {
	if !policy.RequireNetworkIsolationForPII || !isUnmasked || piiIsolated {
		return allow()
	}

	return deny(
		RuleNetworkIsolationForPII,
		"unmasked preview environments require zero-egress PII network isolation; "+
			"set piiIsolated=true (or networkIsolation=\"pii_isolated\") or use a masked snapshot",
	)
}

// IsMaskedProvenance reports whether provenance proves the data is masked under policy.
func IsMaskedProvenance(policy models.QuotaPolicy, p *models.Provenance) bool {
	ok, _ := maskedSnapshot(policy, p)

	return ok
}

// maskedSnapshot reports whether provenance proves the data is masked by an allowed policy.
func maskedSnapshot(policy models.QuotaPolicy, p *models.Provenance) (bool, string) {
	if p == nil {
		return false, "snapshot provenance is unknown, so masking cannot be proven"
	}

	if !p.Masked {
		return false, fmt.Sprintf("snapshot %s is not masked", p.SnapshotID)
	}

	if len(policy.AllowedMaskingSHAs) == 0 {
		return true, ""
	}

	sha := strings.ToLower(p.MaskingPolicySHA)
	for _, allowed := range policy.AllowedMaskingSHAs {
		if strings.ToLower(allowed) == sha {
			return true, ""
		}
	}

	return false, fmt.Sprintf(
		"snapshot %s is masked by policy %q, which is not in allowedMaskingShas",
		p.SnapshotID, p.MaskingPolicySHA,
	)
}

func checkCounts(policy models.QuotaPolicy, actor Actor, usage []CloneUsage) Decision {
	userClones, agentClones := 0, 0

	for _, u := range usage {
		if actor.User != "" && u.Owner == actor.User {
			userClones++
		}

		if actor.IsAgent() && u.Agent == actor.Agent {
			agentClones++
		}
	}

	if actor.IsAgent() && policy.MaxClonesPerAgent > 0 && agentClones >= policy.MaxClonesPerAgent {
		return deny(RuleClonesPerAgent, fmt.Sprintf(
			"agent %q already has %d of %d allowed clones; destroy one first",
			actor.Agent, agentClones, policy.MaxClonesPerAgent,
		))
	}

	if actor.User != "" && policy.MaxClonesPerUser > 0 && userClones >= policy.MaxClonesPerUser {
		return deny(RuleClonesPerUser, fmt.Sprintf(
			"user %q already has %d of %d allowed clones; destroy one first",
			actor.User, userClones, policy.MaxClonesPerUser,
		))
	}

	return allow()
}

func checkStorage(policy models.QuotaPolicy, req Request, usage []CloneUsage) Decision {
	if req.Actor.User == "" || policy.MaxStorageBytesPerUser == 0 {
		return allow()
	}

	var used uint64

	for _, u := range usage {
		if u.Owner == req.Actor.User {
			used += u.StorageBytes
		}
	}

	if used+req.RequestedStorageBytes > policy.MaxStorageBytesPerUser {
		return deny(RuleStoragePerUser, fmt.Sprintf(
			"user %q would use %d bytes, over the %d byte quota; destroy clones to free space",
			req.Actor.User, used+req.RequestedStorageBytes, policy.MaxStorageBytesPerUser,
		))
	}

	return allow()
}

// SelectExpired returns ids of clones idle longer than the default TTL, sorted. Protected clones and
// clones with their own maxIdleMinutes are left to the regular idle checker.
func SelectExpired(policy models.QuotaPolicy, usage []CloneUsage, now time.Time) []string {
	if policy.DefaultIdleTTLMinutes == 0 {
		return nil
	}

	ttl := time.Duration(policy.DefaultIdleTTLMinutes) * time.Minute
	expired := make([]string, 0)

	for _, u := range usage {
		if u.Protected || u.MaxIdleMinutes > 0 || u.LastActivity.IsZero() {
			continue
		}

		if now.Sub(u.LastActivity) >= ttl {
			expired = append(expired, u.CloneID)
		}
	}

	sort.Strings(expired)

	return expired
}

// ValidatePolicy checks policy limits and normalizes masking policy hashes to lowercase.
func ValidatePolicy(policy models.QuotaPolicy) (models.QuotaPolicy, error) {
	if policy.MaxClonesPerUser < 0 || policy.MaxClonesPerAgent < 0 {
		return policy, fmt.Errorf("clone limits must not be negative")
	}

	shas := make([]string, 0, len(policy.AllowedMaskingSHAs))

	for _, sha := range policy.AllowedMaskingSHAs {
		normalized := strings.ToLower(strings.TrimSpace(sha))

		if _, err := hex.DecodeString(normalized); err != nil || len(normalized) != maskingSHALength {
			return policy, fmt.Errorf("allowed masking sha %q must be a %d-character sha256 hex digest", sha, maskingSHALength)
		}

		shas = append(shas, normalized)
	}

	policy.AllowedMaskingSHAs = shas

	return policy, nil
}

// PolicyStore holds the active quota policy.
type PolicyStore struct {
	mu     sync.RWMutex
	policy models.QuotaPolicy
}

// NewPolicyStore creates a store with the given initial policy.
func NewPolicyStore(policy models.QuotaPolicy) *PolicyStore {
	return &PolicyStore{policy: policy}
}

// Get returns a copy of the active policy.
func (s *PolicyStore) Get() models.QuotaPolicy {
	s.mu.RLock()
	defer s.mu.RUnlock()

	p := s.policy
	p.AllowedMaskingSHAs = append([]string(nil), s.policy.AllowedMaskingSHAs...)

	return p
}

// Set validates and replaces the active policy.
func (s *PolicyStore) Set(policy models.QuotaPolicy) (models.QuotaPolicy, error) {
	validated, err := ValidatePolicy(policy)
	if err != nil {
		return models.QuotaPolicy{}, err
	}

	s.mu.Lock()
	s.policy = validated
	s.mu.Unlock()

	return s.Get(), nil
}

// CheckPreviewIsolation evaluates the active policy's preview network isolation requirement.
func (s *PolicyStore) CheckPreviewIsolation(isUnmasked bool, piiIsolated bool) Decision {
	return CheckPreviewIsolation(s.Get(), isUnmasked, piiIsolated)
}
