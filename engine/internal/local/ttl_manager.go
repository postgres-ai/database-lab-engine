/*
2026 © Postgres.ai
*/

package local

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	defaultMaxParallelClones = 16
	defaultAgentIdleTTL      = 30 * time.Minute
	defaultMaxAgentIdleTTL   = 24 * time.Hour
	defaultSweepInterval     = time.Minute
	defaultClonePrefix       = "agent"
	maxSanitizedSegmentLen   = 24
	baseCloneLabelCount      = 4

	// LabelManaged marks clones managed by the local multi-agent TTL manager.
	LabelManaged = "dblab.local/managed"
	// LabelAgent identifies the coding agent that owns the clone.
	LabelAgent = "dblab.local/agent"
	// LabelTask identifies the task or session inside an agent.
	LabelTask = "dblab.local/task"
	// LabelSnapshot identifies the shared local snapshot the clone branched from.
	LabelSnapshot = "dblab.local/snapshot"
)

var (
	// ErrMaxParallelClones indicates the local concurrency limit has been reached.
	ErrMaxParallelClones = errors.New("maximum parallel agent clones reached")
	// ErrCloneNotFound indicates the requested clone ID is not tracked.
	ErrCloneNotFound = errors.New("managed clone not found")
	// ErrInvalidAgentID indicates an empty or unsanitizable agent identifier.
	ErrInvalidAgentID = errors.New("agent id is required")

	nonSlugChars = regexp.MustCompile(`[^a-z0-9-]+`)
	multiHyphen  = regexp.MustCompile(`-{2,}`)
)

// CloneBackend abstracts engine clone creation, deletion, and liveness checks.
type CloneBackend interface {
	CreateClone(ctx context.Context, clone ManagedClone) error
	DestroyClone(ctx context.Context, cloneID string) error
	CloneActive(ctx context.Context, cloneID string) (bool, error)
}

// AgentClonePolicy governs isolation naming, concurrency caps, and idle TTL cleanup.
type AgentClonePolicy struct {
	MaxParallelClones int
	DefaultIdleTTL    time.Duration
	MaxIdleTTL        time.Duration
	SweepInterval     time.Duration
	ClonePrefix       string
	DefaultSnapshotID string
}

// AgentCloneRequest describes a single agent's request for an isolated clone.
type AgentCloneRequest struct {
	AgentID    string
	TaskID     string
	SnapshotID string
	IdleTTL    time.Duration
	Protected  bool
	Labels     map[string]string
}

// ManagedClone holds runtime metadata for an agent-scoped local clone.
type ManagedClone struct {
	CloneID        string
	AgentID        string
	TaskID         string
	SnapshotID     string
	Labels         map[string]string
	CreatedAt      time.Time
	LastActivityAt time.Time
	IdleTTL        time.Duration
	Protected      bool
}

// SweepReport summarizes one idle TTL cleanup pass.
type SweepReport struct {
	Destroyed        []string
	ActiveSkipped    []string
	ProtectedSkipped []string
	Errors           map[string]error
	SweptAt          time.Time
}

// AgentCloneManager coordinates parallel coding agents sharing one local snapshot
// while enforcing per-agent isolation labels, concurrency caps, and idle TTL cleanup.
type AgentCloneManager struct {
	policy  AgentClonePolicy
	backend CloneBackend
	now     func() time.Time

	mu       sync.Mutex
	clones   map[string]*ManagedClone
	inFlight int
	seq      uint64
}

// NewAgentCloneManager builds a manager with safe defaults for unset policy fields.
func NewAgentCloneManager(policy AgentClonePolicy, backend CloneBackend, now func() time.Time) *AgentCloneManager {
	policy = normalizeAgentClonePolicy(policy)

	if now == nil {
		now = time.Now
	}

	return &AgentCloneManager{
		policy:  policy,
		backend: backend,
		now:     now,
		clones:  make(map[string]*ManagedClone),
	}
}

func normalizeAgentClonePolicy(policy AgentClonePolicy) AgentClonePolicy {
	if policy.MaxParallelClones <= 0 {
		policy.MaxParallelClones = defaultMaxParallelClones
	}

	if policy.DefaultIdleTTL <= 0 {
		policy.DefaultIdleTTL = defaultAgentIdleTTL
	}

	if policy.MaxIdleTTL <= 0 {
		policy.MaxIdleTTL = defaultMaxAgentIdleTTL
	}

	if policy.DefaultIdleTTL > policy.MaxIdleTTL {
		policy.DefaultIdleTTL = policy.MaxIdleTTL
	}

	if policy.SweepInterval <= 0 {
		policy.SweepInterval = defaultSweepInterval
	}

	if policy.ClonePrefix == "" {
		policy.ClonePrefix = defaultClonePrefix
	}

	return policy
}

// Acquire reserves a concurrency slot, assigns an isolated clone ID and labels,
// and creates the clone on the backend.
func (m *AgentCloneManager) Acquire(ctx context.Context, req AgentCloneRequest) (ManagedClone, error) {
	if m.backend == nil {
		return ManagedClone{}, errors.New("clone backend is required")
	}

	agentSlug := sanitizeSlug(req.AgentID)
	if agentSlug == "" {
		return ManagedClone{}, ErrInvalidAgentID
	}

	taskSlug := sanitizeSlug(req.TaskID)
	snapshotID := req.SnapshotID

	if snapshotID == "" {
		snapshotID = m.policy.DefaultSnapshotID
	}

	idleTTL := m.resolveIdleTTL(req.IdleTTL)

	m.mu.Lock()

	if len(m.clones)+m.inFlight >= m.policy.MaxParallelClones {
		m.mu.Unlock()

		return ManagedClone{}, fmt.Errorf("%w (limit %d)", ErrMaxParallelClones, m.policy.MaxParallelClones)
	}

	m.inFlight++
	m.seq++
	seq := m.seq
	createdAt := m.now()
	m.mu.Unlock()

	cloneID := buildCloneID(m.policy.ClonePrefix, agentSlug, taskSlug, seq)
	labels := buildCloneLabels(req.Labels, req.AgentID, req.TaskID, snapshotID)

	clone := ManagedClone{
		CloneID:        cloneID,
		AgentID:        req.AgentID,
		TaskID:         req.TaskID,
		SnapshotID:     snapshotID,
		Labels:         labels,
		CreatedAt:      createdAt,
		LastActivityAt: createdAt,
		IdleTTL:        idleTTL,
		Protected:      req.Protected,
	}

	if err := m.backend.CreateClone(ctx, clone); err != nil {
		m.mu.Lock()
		m.inFlight--
		m.mu.Unlock()

		return ManagedClone{}, fmt.Errorf("failed to create clone %s for agent %s: %w", cloneID, req.AgentID, err)
	}

	stored := cloneCopy(clone)

	m.mu.Lock()
	m.inFlight--
	m.clones[cloneID] = &stored
	m.mu.Unlock()

	return cloneCopy(clone), nil
}

// Track registers an existing backend clone so SweepIdle can evaluate its idle TTL.
func (m *AgentCloneManager) Track(clone ManagedClone) {
	if clone.CloneID == "" {
		return
	}

	now := m.now()

	if clone.CreatedAt.IsZero() {
		clone.CreatedAt = now
	}

	if clone.LastActivityAt.IsZero() {
		clone.LastActivityAt = clone.CreatedAt
	}

	clone.IdleTTL = m.resolveIdleTTL(clone.IdleTTL)
	stored := cloneCopy(clone)

	m.mu.Lock()
	m.clones[clone.CloneID] = &stored
	m.mu.Unlock()
}

// Touch refreshes the last-activity timestamp of a tracked clone to extend its idle TTL.
func (m *AgentCloneManager) Touch(cloneID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	entry, ok := m.clones[cloneID]
	if !ok {
		return fmt.Errorf("%w: %s", ErrCloneNotFound, cloneID)
	}

	entry.LastActivityAt = m.now()

	return nil
}

// Release destroys a tracked clone and frees its concurrency slot.
func (m *AgentCloneManager) Release(ctx context.Context, cloneID string) error {
	m.mu.Lock()

	if _, ok := m.clones[cloneID]; !ok {
		m.mu.Unlock()

		return fmt.Errorf("%w: %s", ErrCloneNotFound, cloneID)
	}

	m.mu.Unlock()

	if err := m.backend.DestroyClone(ctx, cloneID); err != nil {
		return fmt.Errorf("failed to destroy clone %s: %w", cloneID, err)
	}

	m.mu.Lock()
	delete(m.clones, cloneID)
	m.mu.Unlock()

	return nil
}

// List returns tracked clones sorted by CloneID, optionally filtered by agentID.
func (m *AgentCloneManager) List(agentID string) []ManagedClone {
	m.mu.Lock()
	defer m.mu.Unlock()

	result := make([]ManagedClone, 0, len(m.clones))

	for _, entry := range m.clones {
		if agentID != "" && entry.AgentID != agentID {
			continue
		}

		result = append(result, cloneCopy(*entry))
	}

	sort.Slice(result, func(i, j int) bool {
		return result[i].CloneID < result[j].CloneID
	})

	return result
}

// SweepIdle inspects all tracked clones and destroys those that exceeded their IdleTTL
// and report no active sessions.
func (m *AgentCloneManager) SweepIdle(ctx context.Context) SweepReport {
	now := m.now()
	report := SweepReport{
		Errors:  make(map[string]error),
		SweptAt: now,
	}

	candidates := m.expiredCandidates(now, &report)

	for _, cand := range candidates {
		active, err := m.backend.CloneActive(ctx, cand.CloneID)
		if err != nil {
			report.Errors[cand.CloneID] = fmt.Errorf("failed to check activity for %s: %w", cand.CloneID, err)

			continue
		}

		if active {
			_ = m.Touch(cand.CloneID)
			report.ActiveSkipped = append(report.ActiveSkipped, cand.CloneID)

			continue
		}

		if err := m.backend.DestroyClone(ctx, cand.CloneID); err != nil {
			report.Errors[cand.CloneID] = fmt.Errorf("failed to destroy idle clone %s: %w", cand.CloneID, err)

			continue
		}

		m.mu.Lock()
		delete(m.clones, cand.CloneID)
		m.mu.Unlock()

		report.Destroyed = append(report.Destroyed, cand.CloneID)
	}

	sort.Strings(report.Destroyed)
	sort.Strings(report.ActiveSkipped)
	sort.Strings(report.ProtectedSkipped)

	return report
}

// RunSweeper periodically runs SweepIdle until ctx is canceled.
func (m *AgentCloneManager) RunSweeper(ctx context.Context) error {
	ticker := time.NewTicker(m.policy.SweepInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			m.SweepIdle(ctx)
		}
	}
}

func (m *AgentCloneManager) expiredCandidates(now time.Time, report *SweepReport) []ManagedClone {
	m.mu.Lock()
	defer m.mu.Unlock()

	var candidates []ManagedClone

	for _, entry := range m.clones {
		if now.Sub(entry.LastActivityAt) < entry.IdleTTL {
			continue
		}

		if entry.Protected {
			report.ProtectedSkipped = append(report.ProtectedSkipped, entry.CloneID)

			continue
		}

		candidates = append(candidates, cloneCopy(*entry))
	}

	sort.Slice(candidates, func(i, j int) bool {
		return candidates[i].CloneID < candidates[j].CloneID
	})

	return candidates
}

func (m *AgentCloneManager) resolveIdleTTL(requested time.Duration) time.Duration {
	if requested <= 0 {
		return m.policy.DefaultIdleTTL
	}

	if requested > m.policy.MaxIdleTTL {
		return m.policy.MaxIdleTTL
	}

	return requested
}

func buildCloneID(prefix, agentSlug, taskSlug string, seq uint64) string {
	parts := []string{sanitizeSlug(prefix), agentSlug}
	if taskSlug != "" {
		parts = append(parts, taskSlug)
	}

	parts = append(parts, fmt.Sprintf("%d", seq))

	return strings.Join(parts, "-")
}

func buildCloneLabels(extra map[string]string, agentID, taskID, snapshotID string) map[string]string {
	labels := make(map[string]string, len(extra)+baseCloneLabelCount)

	maps.Copy(labels, extra)

	labels[LabelManaged] = "true"
	labels[LabelAgent] = agentID

	if taskID != "" {
		labels[LabelTask] = taskID
	}

	if snapshotID != "" {
		labels[LabelSnapshot] = snapshotID
	}

	return labels
}

func sanitizeSlug(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = nonSlugChars.ReplaceAllString(s, "-")
	s = multiHyphen.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-")

	if len(s) > maxSanitizedSegmentLen {
		s = strings.TrimRight(s[:maxSanitizedSegmentLen], "-")
	}

	return s
}

func cloneCopy(src ManagedClone) ManagedClone {
	dst := src
	if src.Labels != nil {
		dst.Labels = make(map[string]string, len(src.Labels))
		maps.Copy(dst.Labels, src.Labels)
	}

	return dst
}
