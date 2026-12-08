/*
2026 © Postgres.ai
*/

package joe

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"time"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/client/dblabapi/types"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const (
	maxExplainPasses     = 10
	statusOK             = "ok"
	statusResetting      = "resetting"
	microsPerMillisecond = 1000.0
)

// Service implements embedded Joe multi-session management, explain/plan/exec/reset execution,
// JSON-to-text formatting, and normalized plan history tracking.
type Service struct {
	mu              sync.RWMutex
	sessions        map[string]*Session
	historyBuf      []HistoryEntry
	historyHead     int
	historyCount    int
	historyBytes    int
	cloning         CloneProvider
	executor        QueryExecutor
	nowFn           func() time.Time
	maxHistory      int
	maxHistoryBytes int
	maxSessions     int
	maxUserSessions int
	authorizeClone  CloneAuthorizer
	storePath       string
	sessionClones   map[string]struct{}
	// discarding marks the session clones being discarded; a mark turns true once the discarder has
	// started the destruction.
	discarding   map[string]bool
	discardClone CloneDiscarder
	// storeErr is set when RestoreSessions could not take over the sessions file. The service then keeps
	// sessions in memory and creates no session clone, since it could not record one.
	storeErr error
}

// CloneAuthorizer decides whether the caller bound to ctx may use clone. The engine owns access
// control, so the service only asks; a nil authorizer allows every clone.
type CloneAuthorizer func(ctx context.Context, clone *models.Clone) error

// SetCloneAuthorizer installs the access check applied to every clone the service resolves.
func (s *Service) SetCloneAuthorizer(authorize CloneAuthorizer) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.authorizeClone = authorize
}

func (s *Service) cloneAuthorizer() CloneAuthorizer {
	s.mu.RLock()
	defer s.mu.RUnlock()

	return s.authorizeClone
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
		sessions:        make(map[string]*Session),
		sessionClones:   make(map[string]struct{}),
		discarding:      make(map[string]bool),
		historyBuf:      make([]HistoryEntry, 0),
		cloning:         cloning,
		executor:        executor,
		nowFn:           func() time.Time { return time.Now().UTC() },
		maxHistory:      defaultMaxHistory,
		maxHistoryBytes: defaultMaxHistoryBytes,
		maxSessions:     defaultMaxSessions,
		maxUserSessions: defaultMaxUserSessions,
	}
}

// SetSessionLimits sets the most sessions the service holds and the most sessions one user holds; a
// value of zero or less keeps the default. A lower limit removes no session: the next session a user
// opens at the limit replaces one of that user's own.
func (s *Service) SetSessionLimits(maxSessions, maxUserSessions int) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.maxSessions = limitOrDefault(maxSessions, defaultMaxSessions)
	s.maxUserSessions = limitOrDefault(maxUserSessions, defaultMaxUserSessions)
}

func limitOrDefault(limit, fallback int) int {
	if limit <= 0 {
		return fallback
	}

	return limit
}

func isNilInterface(v any) bool {
	if v == nil {
		return true
	}

	rv := reflect.ValueOf(v)

	switch rv.Kind() {
	case reflect.Pointer, reflect.Interface, reflect.Slice, reflect.Map, reflect.Func, reflect.Chan:
		return rv.IsNil()
	default:
		return false
	}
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

	validUsername, err := ValidateRoleIdentifier(req.Username)
	if err != nil {
		return nil, err
	}

	setupStmts, err := BuildSetupStatements(req.Role, req.ImpersonateJWTClaims)
	if err != nil {
		return nil, err
	}

	sessionID, ownerUser, clone, err := s.resolveTarget(ctx, req.SessionID, req.CloneID)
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
			Role:            strings.TrimSpace(req.Role),
			Username:        validUsername,
		})
		if err != nil {
			return nil, ClassifyPGError(err)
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
		User:        ownerUser,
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

	validUsername, err := ValidateRoleIdentifier(req.Username)
	if err != nil {
		return nil, err
	}

	setupStmts, err := BuildSetupStatements(req.Role, req.ImpersonateJWTClaims)
	if err != nil {
		return nil, err
	}

	sessionID, ownerUser, clone, err := s.resolveTarget(ctx, req.SessionID, req.CloneID)
	if err != nil {
		return nil, err
	}

	planSQL := BuildPlanSQL(req, query)

	rawOut, err := s.executor.QueryExplain(ctx, clone, ExplainQueryInput{
		SQL:             planSQL,
		SetupStatements: setupStmts,
		Pass:            1,
		Role:            strings.TrimSpace(req.Role),
		Username:        validUsername,
	})
	if err != nil {
		return nil, ClassifyPGError(err)
	}

	formatted, err := FormatPlanJSON([]byte(rawOut))
	if err != nil {
		return nil, err
	}

	fingerprint := FingerprintQuery(query)
	now := s.nowFn()
	summaryCopy := formatted.Summary

	s.recordHistory(HistoryEntry{
		User:        ownerUser,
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

	validRole, err := ValidateRoleIdentifier(req.Role)
	if err != nil {
		return nil, err
	}

	validUsername, err := ValidateRoleIdentifier(req.Username)
	if err != nil {
		return nil, err
	}

	sessionID, ownerUser, clone, err := s.resolveTarget(ctx, req.SessionID, req.CloneID)
	if err != nil {
		return nil, err
	}

	res, err := s.executor.ExecQuery(ctx, clone, ExecQueryInput{
		SQL:      query,
		Role:     validRole,
		Username: validUsername,
	})
	if err != nil {
		return nil, ClassifyPGError(err)
	}

	now := s.nowFn()
	durationMS := float64(res.Duration.Microseconds()) / microsPerMillisecond

	s.recordHistory(HistoryEntry{
		User:         ownerUser,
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
func (s *Service) Reset(ctx context.Context, req ResetRequest) (*ResetResponse, error) {
	if req.Latest && strings.TrimSpace(req.SnapshotID) != "" {
		return nil, models.New(models.ErrCodeBadRequest, "parameters latest and snapshot_id must not be specified together")
	}

	sessionID, ownerUser, clone, err := s.resolveTarget(ctx, req.SessionID, req.CloneID)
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
		User:       ownerUser,
		SessionID:  sessionID,
		CloneID:    clone.ID,
		Command:    CommandReset,
		Status:     statusResetting,
		ExecutedAt: now,
	})

	return &ResetResponse{
		SessionID:  sessionID,
		CloneID:    clone.ID,
		Status:     statusResetting,
		SnapshotID: snapshotID,
		Latest:     req.Latest,
		ExecutedAt: now,
	}, nil
}

// Format converts raw Postgres explain JSON into formatted text, summary metrics, and buffers-first tree.
func (s *Service) Format(rawJSON []byte) (*FormatResponse, error) {
	return FormatPlanJSON(rawJSON)
}
