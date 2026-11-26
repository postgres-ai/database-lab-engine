/*
2026 © Postgres.ai
*/

package joe

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/rs/xid"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/client/dblabapi/types"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const (
	defaultMaxHistory    = 10000
	defaultHistoryLimit  = 50
	maxHistoryLimit      = 500
	maxExplainPasses     = 10
	defaultSessionUser   = "anonymous"
	statusOK             = "ok"
	microsPerMillisecond = 1000.0
	defaultPlanOptsCap   = 4
)

// Service implements embedded Joe multi-session management, explain/plan/exec/reset execution,
// JSON-to-text formatting, and normalized plan history tracking.
type Service struct {
	mu         sync.RWMutex
	sessions   map[string]*Session
	history    []HistoryEntry
	cloning    CloneProvider
	executor   QueryExecutor
	nowFn      func() time.Time
	maxHistory int
}

// NewService creates a new embedded Joe service. If executor is nil, a pgx/v5 executor backed
// by cloning is used.
func NewService(cloning CloneProvider, executor QueryExecutor) *Service {
	if isNilInterface(cloning) {
		cloning = nil
	}

	if isNilInterface(executor) {
		executor = NewPGXExecutor(cloning)
	}

	return &Service{
		sessions:   make(map[string]*Session),
		history:    make([]HistoryEntry, 0),
		cloning:    cloning,
		executor:   executor,
		nowFn:      func() time.Time { return time.Now().UTC() },
		maxHistory: defaultMaxHistory,
	}
}

func isNilInterface(v any) bool {
	if v == nil {
		return true
	}

	rv := reflect.ValueOf(v)

	switch rv.Kind() {
	case reflect.Ptr, reflect.Interface, reflect.Slice, reflect.Map, reflect.Func, reflect.Chan:
		return rv.IsNil()
	default:
		return false
	}
}

// CreateSession opens a new Joe experimentation session bound to a clone.
func (s *Service) CreateSession(req CreateSessionRequest) (*Session, error) {
	cloneID := strings.TrimSpace(req.CloneID)
	branch := strings.TrimSpace(req.Branch)

	if cloneID == "" {
		return nil, models.New(models.ErrCodeBadRequest, "clone_id is required")
	}

	if s.cloning != nil {
		clone, err := s.resolveClone(cloneID)
		if err != nil {
			return nil, err
		}

		if branch == "" && clone != nil {
			branch = clone.Branch
		}
	}

	user := strings.TrimSpace(req.User)
	if user == "" {
		user = defaultSessionUser
	}

	now := s.nowFn()
	id := "joe-" + xid.New().String()

	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = id
	}

	sess := &Session{
		ID:           id,
		User:         user,
		Name:         name,
		CloneID:      cloneID,
		Branch:       branch,
		CreatedAt:    now,
		LastActiveAt: now,
		HistoryCount: 0,
	}

	s.mu.Lock()
	s.sessions[id] = sess
	cp := *sess
	s.mu.Unlock()

	return &cp, nil
}

// ListSessions returns active sessions, optionally filtered by user, ordered by last_active_at desc.
func (s *Service) ListSessions(userFilter string) []*Session {
	userFilter = strings.TrimSpace(userFilter)

	s.mu.RLock()
	result := make([]*Session, 0, len(s.sessions))

	for _, sess := range s.sessions {
		if userFilter != "" && sess.User != userFilter {
			continue
		}

		cp := *sess
		result = append(result, &cp)
	}
	s.mu.RUnlock()

	sort.Slice(result, func(i, j int) bool {
		if result[i].LastActiveAt.Equal(result[j].LastActiveAt) {
			return result[i].ID > result[j].ID
		}

		return result[i].LastActiveAt.After(result[j].LastActiveAt)
	})

	return result
}

// GetSession returns a single session by ID.
func (s *Service) GetSession(id string) (*Session, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, models.New(models.ErrCodeBadRequest, "session id is required")
	}

	s.mu.RLock()
	sess, ok := s.sessions[id]
	if !ok {
		s.mu.RUnlock()
		return nil, models.New(models.ErrCodeNotFound, fmt.Sprintf("joe session %q not found", id))
	}

	cp := *sess
	s.mu.RUnlock()

	return &cp, nil
}

// UpdateSession switches a session's target clone_id, branch, or name.
func (s *Service) UpdateSession(id string, req UpdateSessionRequest) (*Session, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, models.New(models.ErrCodeBadRequest, "session id is required")
	}

	if req.CloneID == nil && req.Branch == nil && req.Name == nil {
		return nil, models.New(models.ErrCodeBadRequest, "at least one of clone_id, branch, or name must be specified")
	}

	var resolvedClone *models.Clone

	if req.CloneID != nil {
		trimmedClone := strings.TrimSpace(*req.CloneID)
		if trimmedClone == "" {
			return nil, models.New(models.ErrCodeBadRequest, "clone_id cannot be empty")
		}

		if s.cloning != nil {
			var err error
			resolvedClone, err = s.resolveClone(trimmedClone)
			if err != nil {
				return nil, err
			}
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	sess, ok := s.sessions[id]
	if !ok {
		return nil, models.New(models.ErrCodeNotFound, fmt.Sprintf("joe session %q not found", id))
	}

	if req.CloneID != nil {
		sess.CloneID = strings.TrimSpace(*req.CloneID)
		if req.Branch == nil && resolvedClone != nil && resolvedClone.Branch != "" {
			sess.Branch = resolvedClone.Branch
		}
	}

	if req.Branch != nil {
		sess.Branch = strings.TrimSpace(*req.Branch)
	}

	if req.Name != nil {
		name := strings.TrimSpace(*req.Name)
		if name == "" {
			return nil, models.New(models.ErrCodeBadRequest, "name cannot be empty")
		}

		sess.Name = name
	}

	sess.LastActiveAt = s.nowFn()
	cp := *sess

	return &cp, nil
}

// DeleteSession removes a Joe session.
func (s *Service) DeleteSession(id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return models.New(models.ErrCodeBadRequest, "session id is required")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if _, ok := s.sessions[id]; !ok {
		return models.New(models.ErrCodeNotFound, fmt.Sprintf("joe session %q not found", id))
	}

	delete(s.sessions, id)

	return nil
}

// Explain runs explain (analyze, ...) against the target clone for one or more passes (e.g., cold/warm).
func (s *Service) Explain(ctx context.Context, req ExplainRequest) (*ExplainResponse, error) {
	query := strings.TrimSpace(req.Query)
	if query == "" {
		return nil, models.New(models.ErrCodeBadRequest, "query is required")
	}

	passes := req.Passes
	if passes == 0 {
		passes = 1
	}

	if passes < 1 || passes > maxExplainPasses {
		return nil, models.New(models.ErrCodeBadRequest, fmt.Sprintf("passes must be between 1 and %d", maxExplainPasses))
	}

	sessionID, clone, err := s.resolveTarget(req.SessionID, req.CloneID)
	if err != nil {
		return nil, err
	}

	setupStmts, err := buildSetupStatements(req.ImpersonateJWTClaims)
	if err != nil {
		return nil, err
	}

	explainSQL := BuildExplainSQL(req, query)
	fingerprint := FingerprintQuery(query)

	passResults := make([]ExplainPass, 0, passes)

	var (
		lastFormatted *FormatResponse
		lastRawJSON   json.RawMessage
		lastExecuted  time.Time
	)

	for i := 1; i <= passes; i++ {
		rawOut, err := s.executor.QueryExplain(ctx, clone, ExplainQueryInput{
			SQL:             explainSQL,
			SetupStatements: setupStmts,
			Pass:            i,
		})
		if err != nil {
			return nil, err
		}

		formatted, err := FormatPlanJSON([]byte(rawOut))
		if err != nil {
			return nil, err
		}

		now := s.nowFn()
		rawBytes := json.RawMessage(strings.TrimSpace(rawOut))

		passResults = append(passResults, ExplainPass{
			Pass:       i,
			Label:      passLabel(i, passes),
			PlanJSON:   rawBytes,
			PlanText:   formatted.PlanText,
			Summary:    formatted.Summary,
			ExecutedAt: now,
		})

		lastFormatted = formatted
		lastRawJSON = rawBytes
		lastExecuted = now
	}

	summaryCopy := lastFormatted.Summary

	s.recordHistory(HistoryEntry{
		SessionID:   sessionID,
		CloneID:     clone.ID,
		Command:     CommandExplain,
		Fingerprint: fingerprint,
		Query:       query,
		Summary:     &summaryCopy,
		PlanText:    lastFormatted.PlanText,
		Status:      statusOK,
		DurationMS:  lastFormatted.Summary.ExecutionTimeMS,
		Passes:      passes,
		ExecutedAt:  lastExecuted,
	})

	return &ExplainResponse{
		SessionID:   sessionID,
		CloneID:     clone.ID,
		Fingerprint: fingerprint,
		Query:       query,
		PlanJSON:    lastRawJSON,
		PlanText:    lastFormatted.PlanText,
		StatsText:   lastFormatted.StatsText,
		Summary:     lastFormatted.Summary,
		Tree:        lastFormatted.Tree,
		Passes:      passResults,
		ExecutedAt:  lastExecuted,
	}, nil
}

// Plan runs explain (format json) without executing the query.
func (s *Service) Plan(ctx context.Context, req PlanRequest) (*PlanResponse, error) {
	query := strings.TrimSpace(req.Query)
	if query == "" {
		return nil, models.New(models.ErrCodeBadRequest, "query is required")
	}

	sessionID, clone, err := s.resolveTarget(req.SessionID, req.CloneID)
	if err != nil {
		return nil, err
	}

	setupStmts, err := buildSetupStatements(req.ImpersonateJWTClaims)
	if err != nil {
		return nil, err
	}

	planSQL := BuildPlanSQL(req, query)

	rawOut, err := s.executor.QueryExplain(ctx, clone, ExplainQueryInput{
		SQL:             planSQL,
		SetupStatements: setupStmts,
		Pass:            1,
	})
	if err != nil {
		return nil, err
	}

	formatted, err := FormatPlanJSON([]byte(rawOut))
	if err != nil {
		return nil, err
	}

	fingerprint := FingerprintQuery(query)
	now := s.nowFn()
	summaryCopy := formatted.Summary

	s.recordHistory(HistoryEntry{
		SessionID:   sessionID,
		CloneID:     clone.ID,
		Command:     CommandPlan,
		Fingerprint: fingerprint,
		Query:       query,
		Summary:     &summaryCopy,
		PlanText:    formatted.PlanText,
		Status:      statusOK,
		ExecutedAt:  now,
	})

	return &PlanResponse{
		SessionID:   sessionID,
		CloneID:     clone.ID,
		Fingerprint: fingerprint,
		Query:       query,
		PlanJSON:    json.RawMessage(strings.TrimSpace(rawOut)),
		PlanText:    formatted.PlanText,
		Summary:     formatted.Summary,
		Tree:        formatted.Tree,
		ExecutedAt:  now,
	}, nil
}

// Exec executes a DDL/DML statement on the target clone.
func (s *Service) Exec(ctx context.Context, req ExecRequest) (*ExecResponse, error) {
	query := strings.TrimSpace(req.Query)
	if query == "" {
		return nil, models.New(models.ErrCodeBadRequest, "query is required")
	}

	sessionID, clone, err := s.resolveTarget(req.SessionID, req.CloneID)
	if err != nil {
		return nil, err
	}

	res, err := s.executor.ExecQuery(ctx, clone, query)
	if err != nil {
		return nil, err
	}

	now := s.nowFn()
	durationMS := float64(res.Duration.Microseconds()) / microsPerMillisecond

	s.recordHistory(HistoryEntry{
		SessionID:    sessionID,
		CloneID:      clone.ID,
		Command:      CommandExec,
		Fingerprint:  FingerprintQuery(query),
		Query:        query,
		Status:       statusOK,
		DurationMS:   durationMS,
		RowsAffected: res.RowsAffected,
		ExecutedAt:   now,
	})

	return &ExecResponse{
		SessionID:    sessionID,
		CloneID:      clone.ID,
		Query:        query,
		Status:       statusOK,
		CommandTag:   res.CommandTag,
		DurationMS:   durationMS,
		RowsAffected: res.RowsAffected,
		ExecutedAt:   now,
	}, nil
}

// Reset resets the session's target clone via DBLab's cloning service.
func (s *Service) Reset(req ResetRequest) (*ResetResponse, error) {
	if req.Latest && strings.TrimSpace(req.SnapshotID) != "" {
		return nil, models.New(models.ErrCodeBadRequest, "parameters latest and snapshot_id must not be specified together")
	}

	sessionID, clone, err := s.resolveTarget(req.SessionID, req.CloneID)
	if err != nil {
		return nil, err
	}

	if s.cloning == nil {
		return nil, models.New(models.ErrCodeInternal, "cloning service is not configured")
	}

	snapshotID := strings.TrimSpace(req.SnapshotID)
	if err := s.cloning.ResetClone(clone.ID, types.ResetCloneRequest{
		SnapshotID: snapshotID,
		Latest:     req.Latest,
	}); err != nil {
		return nil, err
	}

	now := s.nowFn()

	s.recordHistory(HistoryEntry{
		SessionID:  sessionID,
		CloneID:    clone.ID,
		Command:    CommandReset,
		Status:     "resetting",
		ExecutedAt: now,
	})

	return &ResetResponse{
		SessionID:  sessionID,
		CloneID:    clone.ID,
		Status:     "resetting",
		SnapshotID: snapshotID,
		Latest:     req.Latest,
		ExecutedAt: now,
	}, nil
}

// Format converts raw Postgres explain JSON into formatted text, summary metrics, and buffers-first tree.
func (s *Service) Format(rawJSON []byte) (*FormatResponse, error) {
	return FormatPlanJSON(rawJSON)
}

// History returns normalized plan and command history ordered newest-first.
func (s *Service) History(filter HistoryFilter) HistoryResponse {
	limit := filter.Limit
	if limit <= 0 {
		limit = defaultHistoryLimit
	}

	if limit > maxHistoryLimit {
		limit = maxHistoryLimit
	}

	sessionID := strings.TrimSpace(filter.SessionID)
	cloneID := strings.TrimSpace(filter.CloneID)
	fingerprint := strings.TrimSpace(filter.Fingerprint)
	command := strings.TrimSpace(filter.Command)

	s.mu.RLock()
	matched := make([]HistoryEntry, 0)

	for i := len(s.history) - 1; i >= 0; i-- {
		entry := s.history[i]
		if sessionID != "" && entry.SessionID != sessionID {
			continue
		}

		if cloneID != "" && entry.CloneID != cloneID {
			continue
		}

		if fingerprint != "" && entry.Fingerprint != fingerprint {
			continue
		}

		if command != "" && entry.Command != command {
			continue
		}

		matched = append(matched, entry)
	}
	s.mu.RUnlock()

	total := len(matched)
	if len(matched) > limit {
		matched = matched[:limit]
	}

	return HistoryResponse{
		Entries: matched,
		Total:   total,
	}
}

// BuildExplainSQL constructs a lowercase PostgreSQL explain statement for ExplainRequest.
func BuildExplainSQL(req ExplainRequest, query string) string {
	opts := []string{"analyze"}

	if boolOrDefault(req.Buffers, true) {
		opts = append(opts, "buffers")
	}

	if req.Costs != nil {
		opts = append(opts, fmt.Sprintf("costs %t", *req.Costs))
	}

	if req.Timing != nil {
		opts = append(opts, fmt.Sprintf("timing %t", *req.Timing))
	}

	if boolOrDefault(req.Verbose, false) {
		opts = append(opts, "verbose")
	}

	if boolOrDefault(req.WAL, false) {
		opts = append(opts, "wal")
	}

	if boolOrDefault(req.Settings, false) {
		opts = append(opts, "settings")
	}

	opts = append(opts, "format json")

	return fmt.Sprintf("explain (%s) %s", strings.Join(opts, ", "), strings.TrimSpace(query))
}

// BuildPlanSQL constructs a lowercase PostgreSQL explain statement without analyze.
func BuildPlanSQL(req PlanRequest, query string) string {
	opts := make([]string, 0, defaultPlanOptsCap)

	if req.Costs != nil {
		opts = append(opts, fmt.Sprintf("costs %t", *req.Costs))
	}

	if boolOrDefault(req.Verbose, false) {
		opts = append(opts, "verbose")
	}

	if boolOrDefault(req.Settings, false) {
		opts = append(opts, "settings")
	}

	opts = append(opts, "format json")

	return fmt.Sprintf("explain (%s) %s", strings.Join(opts, ", "), strings.TrimSpace(query))
}

// BuildJWTClaimsStatement builds a safe PostgreSQL `set local request.jwt.claims = '...'`
// statement for Supabase RLS impersonation testing.
func BuildJWTClaimsStatement(rawClaims json.RawMessage) (string, error) {
	trimmed := bytes.TrimSpace(rawClaims)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", nil
	}

	if !json.Valid(trimmed) {
		return "", models.New(models.ErrCodeBadRequest, "impersonate_jwt_claims must be valid JSON")
	}

	// Support both raw JSON object and JSON-encoded string containing a JSON object.
	if trimmed[0] == '"' {
		var inner string
		if err := json.Unmarshal(trimmed, &inner); err != nil {
			return "", models.New(models.ErrCodeBadRequest, "invalid impersonate_jwt_claims string")
		}

		trimmed = bytes.TrimSpace([]byte(inner))
		if len(trimmed) == 0 || !json.Valid(trimmed) {
			return "", models.New(models.ErrCodeBadRequest, "impersonate_jwt_claims string must contain valid JSON")
		}
	}

	if trimmed[0] != '{' {
		return "", models.New(models.ErrCodeBadRequest, "impersonate_jwt_claims must be a JSON object")
	}

	var compacted bytes.Buffer
	if err := json.Compact(&compacted, trimmed); err != nil {
		return "", models.New(models.ErrCodeBadRequest, fmt.Sprintf("failed to compact impersonate_jwt_claims: %v", err))
	}

	escaped := strings.ReplaceAll(compacted.String(), "'", "''")

	return fmt.Sprintf("set local request.jwt.claims = '%s'", escaped), nil
}

func buildSetupStatements(jwtClaims json.RawMessage) ([]string, error) {
	stmt, err := BuildJWTClaimsStatement(jwtClaims)
	if err != nil {
		return nil, err
	}

	if stmt == "" {
		return nil, nil
	}

	return []string{stmt}, nil
}

func (s *Service) resolveTarget(sessionID, cloneID string) (string, *models.Clone, error) {
	sessionID = strings.TrimSpace(sessionID)
	cloneID = strings.TrimSpace(cloneID)

	if sessionID != "" {
		sess, err := s.GetSession(sessionID)
		if err != nil {
			return "", nil, err
		}

		if cloneID == "" {
			cloneID = sess.CloneID
		}
	}

	if cloneID == "" {
		return "", nil, models.New(models.ErrCodeBadRequest, "clone_id or session_id is required")
	}

	clone, err := s.resolveClone(cloneID)
	if err != nil {
		return "", nil, err
	}

	return sessionID, clone, nil
}

func (s *Service) resolveClone(cloneID string) (*models.Clone, error) {
	if s.cloning == nil {
		return &models.Clone{ID: cloneID}, nil
	}

	clone, err := s.cloning.GetClone(cloneID)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "not found") {
			return nil, models.New(models.ErrCodeNotFound, fmt.Sprintf("clone %q not found", cloneID))
		}

		return nil, err
	}

	return clone, nil
}

func (s *Service) recordHistory(entry HistoryEntry) {
	entry.ID = "jh-" + xid.New().String()

	s.mu.Lock()
	defer s.mu.Unlock()

	s.history = append(s.history, entry)
	if len(s.history) > s.maxHistory {
		s.history = s.history[len(s.history)-s.maxHistory:]
	}

	if entry.SessionID != "" {
		if sess, ok := s.sessions[entry.SessionID]; ok {
			sess.HistoryCount++
			sess.LastActiveAt = entry.ExecutedAt
		}
	}
}

func boolOrDefault(val *bool, fallback bool) bool {
	if val == nil {
		return fallback
	}

	return *val
}

func passLabel(pass, total int) string {
	if total <= 1 {
		return "single"
	}

	if pass == 1 {
		return "cold"
	}

	return "warm"
}
