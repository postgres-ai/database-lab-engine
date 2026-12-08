/*
2026 © Postgres.ai
*/

package joe

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/client/dblabapi/types"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

type fakeCloneProvider struct {
	mu         sync.RWMutex
	clones     map[string]*models.Clone
	resetCalls []resetCall
	resetErr   error
}

type resetCall struct {
	cloneID string
	opts    types.ResetCloneRequest
}

func newFakeCloneProvider(clones ...*models.Clone) *fakeCloneProvider {
	m := make(map[string]*models.Clone, len(clones))
	for _, c := range clones {
		m[c.ID] = c
	}

	return &fakeCloneProvider{clones: m}
}

func (f *fakeCloneProvider) GetClone(id string) (*models.Clone, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()

	c, ok := f.clones[id]
	if !ok {
		return nil, errors.New("clone not found")
	}

	cp := *c

	return &cp, nil
}

func (f *fakeCloneProvider) setStatus(id string, code models.StatusCode) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.clones[id].Status = models.Status{Code: code}
}

func (f *fakeCloneProvider) ResetClone(cloneID string, opts types.ResetCloneRequest) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	if _, ok := f.clones[cloneID]; !ok {
		return models.New(models.ErrCodeNotFound, "clone not found")
	}

	f.resetCalls = append(f.resetCalls, resetCall{cloneID: cloneID, opts: opts})

	return f.resetErr
}

type recordedExplainCall struct {
	cloneID string
	input   ExplainQueryInput
}

type recordedExecCall struct {
	cloneID string
	input   ExecQueryInput
}

type fakeExecutor struct {
	mu           sync.Mutex
	explainCalls []recordedExplainCall
	execCalls    []recordedExecCall
	explainFn    func(clone *models.Clone, input ExplainQueryInput) (string, error)
	execFn       func(clone *models.Clone, input ExecQueryInput) (ExecQueryResult, error)
}

func (e *fakeExecutor) QueryExplain(_ context.Context, clone *models.Clone, input ExplainQueryInput) (string, error) {
	e.mu.Lock()
	e.explainCalls = append(e.explainCalls, recordedExplainCall{cloneID: clone.ID, input: input})
	fn := e.explainFn
	e.mu.Unlock()

	if fn != nil {
		return fn(clone, input)
	}

	return sampleAnalyzeJSON, nil
}

func (e *fakeExecutor) ExecQuery(_ context.Context, clone *models.Clone, input ExecQueryInput) (ExecQueryResult, error) {
	e.mu.Lock()
	e.execCalls = append(e.execCalls, recordedExecCall{cloneID: clone.ID, input: input})
	fn := e.execFn
	e.mu.Unlock()

	if fn != nil {
		return fn(clone, input)
	}

	return ExecQueryResult{
		CommandTag:   "CREATE INDEX",
		RowsAffected: 0,
		Duration:     15 * time.Millisecond,
	}, nil
}

func TestEmbeddedJoeConcurrentSessionsAndCloneSwitching(t *testing.T) {
	cloning := newFakeCloneProvider(
		&models.Clone{ID: "clone-a", Branch: "main"},
		&models.Clone{ID: "clone-b", Branch: "feat-idx"},
	)
	exec := &fakeExecutor{}
	svc := NewService(cloning, exec)
	ctx := context.Background()

	// Spawn multiple concurrent sessions and run explains concurrently to verify race safety.
	const workers = 10

	var wg sync.WaitGroup

	sessionIDs := make([]string, workers)

	wg.Add(workers)

	for i := 0; i < workers; i++ {
		go func(idx int) {
			defer wg.Done()

			sess, err := svc.CreateSession(ctx, CreateSessionRequest{
				User:    fmt.Sprintf("user-%d@example.com", idx%2),
				Name:    fmt.Sprintf("exp-%d", idx),
				CloneID: "clone-a",
			})
			require.NoError(t, err)
			assert.Equal(t, "main", sess.Branch)
			sessionIDs[idx] = sess.ID

			_, err = svc.Explain(ctx, ExplainRequest{
				SessionID: sess.ID,
				Query:     fmt.Sprintf("select * from orders where user_id = %d", idx),
			})
			require.NoError(t, err)
		}(i)
	}

	wg.Wait()

	allSessions := svc.ListSessions(ctx, "")
	assert.Len(t, allSessions, workers)
	assert.Len(t, svc.ListSessions(ctx, "user-0@example.com"), workers/2)

	// Switch target clone on the first session and verify branch auto-updates and subsequent explain uses clone-b.
	targetID := sessionIDs[0]
	newClone := "clone-b"
	newName := "exp-switched"
	updated, err := svc.UpdateSession(ctx, targetID, UpdateSessionRequest{
		CloneID: &newClone,
		Name:    &newName,
	})
	require.NoError(t, err)
	assert.Equal(t, "clone-b", updated.CloneID)
	assert.Equal(t, "feat-idx", updated.Branch)
	assert.Equal(t, "exp-switched", updated.Name)
	assert.Equal(t, 1, updated.HistoryCount)

	expResp, err := svc.Explain(ctx, ExplainRequest{
		SessionID: targetID,
		Query:     "select * from orders where user_id = 42",
	})
	require.NoError(t, err)
	assert.Equal(t, "clone-b", expResp.CloneID)

	got, err := svc.GetSession(ctx, targetID)
	require.NoError(t, err)
	assert.Equal(t, 2, got.HistoryCount)

	// Switching to a nonexistent clone returns 404.
	missingClone := "does-not-exist"
	_, err = svc.UpdateSession(ctx, targetID, UpdateSessionRequest{CloneID: &missingClone})
	require.Error(t, err)

	var modelErr *models.Error
	require.ErrorAs(t, err, &modelErr)
	assert.Equal(t, models.ErrCodeNotFound, modelErr.Code)

	// Delete session and confirm 404 on subsequent lookup.
	require.NoError(t, svc.DeleteSession(ctx, targetID))
	_, err = svc.GetSession(ctx, targetID)
	require.ErrorAs(t, err, &modelErr)
	assert.Equal(t, models.ErrCodeNotFound, modelErr.Code)
}

func TestEmbeddedJoeAtomicPatchValidation(t *testing.T) {
	cloning := newFakeCloneProvider(
		&models.Clone{ID: "clone-a", Branch: "main"},
		&models.Clone{ID: "clone-b", Branch: "feat-b"},
	)
	svc := NewService(cloning, &fakeExecutor{})
	ctx := context.Background()

	sess, err := svc.CreateSession(ctx, CreateSessionRequest{
		CloneID: "clone-a",
		Name:    "original-name",
	})
	require.NoError(t, err)

	// PATCH with valid clone_id AND invalid empty name must fail atomically without mutating clone_id/branch.
	newClone := "clone-b"
	emptyName := "   "
	_, err = svc.UpdateSession(ctx, sess.ID, UpdateSessionRequest{
		CloneID: &newClone,
		Name:    &emptyName,
	})
	require.Error(t, err)

	var modelErr *models.Error
	require.ErrorAs(t, err, &modelErr)
	assert.Equal(t, models.ErrCodeBadRequest, modelErr.Code)

	afterEmptyName, err := svc.GetSession(ctx, sess.ID)
	require.NoError(t, err)
	assert.Equal(t, "clone-a", afterEmptyName.CloneID)
	assert.Equal(t, "main", afterEmptyName.Branch)
	assert.Equal(t, "original-name", afterEmptyName.Name)

	// PATCH with valid clone_id AND invalid empty branch must fail atomically.
	emptyBranch := ""
	_, err = svc.UpdateSession(ctx, sess.ID, UpdateSessionRequest{
		CloneID: &newClone,
		Branch:  &emptyBranch,
	})
	require.ErrorAs(t, err, &modelErr)
	assert.Equal(t, models.ErrCodeBadRequest, modelErr.Code)

	// PATCH with valid name AND invalid branch characters must fail atomically.
	newName := "updated-name"
	badBranch := "bad branch!"
	_, err = svc.UpdateSession(ctx, sess.ID, UpdateSessionRequest{
		Name:   &newName,
		Branch: &badBranch,
	})
	require.ErrorAs(t, err, &modelErr)
	assert.Equal(t, models.ErrCodeBadRequest, modelErr.Code)

	// PATCH with valid name AND nonexistent clone_id must fail atomically.
	missingClone := "nope"
	_, err = svc.UpdateSession(ctx, sess.ID, UpdateSessionRequest{
		Name:    &newName,
		CloneID: &missingClone,
	})
	require.ErrorAs(t, err, &modelErr)
	assert.Equal(t, models.ErrCodeNotFound, modelErr.Code)

	unchanged, err := svc.GetSession(ctx, sess.ID)
	require.NoError(t, err)
	assert.Equal(t, "clone-a", unchanged.CloneID)
	assert.Equal(t, "main", unchanged.Branch)
	assert.Equal(t, "original-name", unchanged.Name)
}

func TestEmbeddedJoeCallerOwnershipAndCloneIsolation(t *testing.T) {
	cloning := newFakeCloneProvider(
		&models.Clone{ID: "clone-shared", Branch: "main"},
		&models.Clone{ID: "clone-alice", Branch: "main", DB: models.Database{OwnerUser: "alice@example.com"}},
	)
	svc := NewService(cloning, &fakeExecutor{})

	aliceCtx := WithCaller(context.Background(), "alice@example.com")
	bobCtx := WithCaller(context.Background(), "bob@example.com")

	// Spoofed req.User is ignored when caller is authenticated.
	aliceSess, err := svc.CreateSession(aliceCtx, CreateSessionRequest{
		User:    "spoofed@example.com",
		CloneID: "clone-alice",
		Name:    "alice-session",
	})
	require.NoError(t, err)
	assert.Equal(t, "alice@example.com", aliceSess.User)

	// Alice runs an explain.
	_, err = svc.Explain(aliceCtx, ExplainRequest{
		SessionID: aliceSess.ID,
		Query:     "select * from secrets where id = 1",
	})
	require.NoError(t, err)

	var modelErr *models.Error

	newName := "hijacked"
	sessionOps := []struct {
		name string
		call func(ctx context.Context) error
	}{
		{name: "get", call: func(ctx context.Context) error { _, err := svc.GetSession(ctx, aliceSess.ID); return err }},
		{name: "patch", call: func(ctx context.Context) error {
			_, err := svc.UpdateSession(ctx, aliceSess.ID, UpdateSessionRequest{Name: &newName})
			return err
		}},
		{name: "explain", call: func(ctx context.Context) error {
			_, err := svc.Explain(ctx, ExplainRequest{SessionID: aliceSess.ID, Query: "select 1"})
			return err
		}},
		{name: "plan", call: func(ctx context.Context) error {
			_, err := svc.Plan(ctx, PlanRequest{SessionID: aliceSess.ID, Query: "select 1"})
			return err
		}},
		{name: "exec", call: func(ctx context.Context) error {
			_, err := svc.Exec(ctx, ExecRequest{SessionID: aliceSess.ID, Query: "analyze"})
			return err
		}},
		{name: "reset", call: func(ctx context.Context) error {
			_, err := svc.Reset(ctx, ResetRequest{SessionID: aliceSess.ID})
			return err
		}},
		{name: "history", call: func(ctx context.Context) error {
			_, err := svc.History(ctx, HistoryFilter{SessionID: aliceSess.ID})
			return err
		}},
		{name: "delete", call: func(ctx context.Context) error { return svc.DeleteSession(ctx, aliceSess.ID) }},
	}

	for _, op := range sessionOps {
		t.Run("another caller is forbidden to "+op.name, func(t *testing.T) {
			require.ErrorAs(t, op.call(bobCtx), &modelErr)
			assert.Equal(t, models.ErrCodeForbidden, modelErr.Code)
		})
	}

	// Bob listing sessions (even passing alice as user filter) sees 0 sessions.
	assert.Empty(t, svc.ListSessions(bobCtx, "alice@example.com"))

	// Bob listing unfiltered history sees 0 entries.
	bobHist, err := svc.History(bobCtx, HistoryFilter{})
	require.NoError(t, err)
	assert.Equal(t, 0, bobHist.Total)

	// access to a clone is decided by the authorizer the engine installs, on every resolved clone.
	svc.SetCloneAuthorizer(func(ctx context.Context, clone *models.Clone) error {
		if caller, _ := CallerFromContext(ctx); caller == clone.DB.OwnerUser {
			return nil
		}

		return models.New(models.ErrCodeForbidden, "access denied")
	})

	_, err = svc.CreateSession(bobCtx, CreateSessionRequest{CloneID: "clone-alice"})
	require.ErrorAs(t, err, &modelErr)
	assert.Equal(t, models.ErrCodeForbidden, modelErr.Code)

	_, err = svc.Explain(context.Background(), ExplainRequest{CloneID: "clone-alice", Query: "select 1"})
	require.ErrorAs(t, err, &modelErr)
	assert.Equal(t, models.ErrCodeForbidden, modelErr.Code)

	// Alice sees her own session and history.
	assert.Len(t, svc.ListSessions(aliceCtx, ""), 1)
	aliceHist, err := svc.History(aliceCtx, HistoryFilter{})
	require.NoError(t, err)
	assert.Equal(t, 1, aliceHist.Total)
}

func TestEmbeddedJoeCallerlessContextActsAsAdminOnSessions(t *testing.T) {
	svc := NewService(newFakeCloneProvider(&models.Clone{ID: "clone-1", Branch: "main"}), &fakeExecutor{})
	admin := context.Background()

	sess, err := svc.CreateSession(WithCaller(admin, "alice@example.com"), CreateSessionRequest{CloneID: "clone-1"})
	require.NoError(t, err)

	got, err := svc.GetSession(admin, sess.ID)
	require.NoError(t, err)
	assert.Equal(t, "alice@example.com", got.User)

	newName := "renamed-by-admin"
	updated, err := svc.UpdateSession(admin, sess.ID, UpdateSessionRequest{Name: &newName})
	require.NoError(t, err)
	assert.Equal(t, newName, updated.Name)

	_, err = svc.Explain(admin, ExplainRequest{SessionID: sess.ID, Query: "select 1"})
	require.NoError(t, err)

	hist, err := svc.History(admin, HistoryFilter{SessionID: sess.ID})
	require.NoError(t, err)
	assert.Equal(t, 1, hist.Total)
	assert.Len(t, svc.ListSessions(admin, ""), 1)

	require.NoError(t, svc.DeleteSession(admin, sess.ID))
	assert.Empty(t, svc.ListSessions(admin, ""))
}

func TestEmbeddedJoeCapsForSessionsAndHistoryRingBuffer(t *testing.T) {
	cloning := newFakeCloneProvider(&models.Clone{ID: "clone-1", Branch: "main"})
	svc := NewService(cloning, &fakeExecutor{})
	svc.maxSessions = 5
	svc.maxHistory = 5

	baseTime := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)
	tick := 0
	svc.nowFn = func() time.Time {
		tick++
		return baseTime.Add(time.Duration(tick) * time.Second)
	}

	ctx := context.Background()

	// Create 7 sessions; only the 5 newest remain.
	createdIDs := make([]string, 0, 7)
	for i := 0; i < 7; i++ {
		sess, err := svc.CreateSession(ctx, CreateSessionRequest{
			User:    "alice@example.com",
			CloneID: "clone-1",
			Name:    fmt.Sprintf("s-%d", i),
		})
		require.NoError(t, err)
		createdIDs = append(createdIDs, sess.ID)
	}

	assert.Len(t, svc.ListSessions(ctx, ""), 5)

	_, err := svc.GetSession(ctx, createdIDs[0])
	require.Error(t, err, "oldest session should have been evicted")
	_, err = svc.GetSession(ctx, createdIDs[6])
	require.NoError(t, err, "newest session should remain")

	// Record 12 explains; ring buffer caps at 5 and preserves newest-first order.
	for i := 0; i < 12; i++ {
		_, err := svc.Explain(ctx, ExplainRequest{
			CloneID: "clone-1",
			Query:   fmt.Sprintf("select %d as n", i),
		})
		require.NoError(t, err)
	}

	hist, err := svc.History(ctx, HistoryFilter{Limit: 100})
	require.NoError(t, err)
	assert.Equal(t, 5, hist.Total)
	require.Len(t, hist.Entries, 5)
	assert.Equal(t, "select 11 as n", hist.Entries[0].Query)
	assert.Equal(t, "select 7 as n", hist.Entries[4].Query)
	assert.Len(t, svc.historyBuf, 5, "ring buffer backing slice must stay capped")
}

func TestEmbeddedJoeExplainMultiPassAndJWTImpersonation(t *testing.T) {
	cloning := newFakeCloneProvider(&models.Clone{ID: "clone-rls", Branch: "main"})

	coldJSON := `[{"Plan":{"Node Type":"Index Scan","Index Name":"idx_docs_org","Relation Name":"docs","Actual Total Time":12.5,"Actual Rows":5,"Actual Loops":1,"Shared Hit Blocks":10,"Shared Read Blocks":90},"Planning Time":0.4,"Execution Time":12.8}]`
	warmJSON := `[{"Plan":{"Node Type":"Index Scan","Index Name":"idx_docs_org","Relation Name":"docs","Actual Total Time":0.9,"Actual Rows":5,"Actual Loops":1,"Shared Hit Blocks":100,"Shared Read Blocks":0},"Planning Time":0.2,"Execution Time":1.0}]`

	exec := &fakeExecutor{
		explainFn: func(_ *models.Clone, input ExplainQueryInput) (string, error) {
			if input.Pass == 1 {
				return coldJSON, nil
			}

			return warmJSON, nil
		},
	}

	svc := NewService(cloning, exec)
	ctx := context.Background()
	sess, err := svc.CreateSession(ctx, CreateSessionRequest{CloneID: "clone-rls", User: "nik@postgres.ai"})
	require.NoError(t, err)

	walOn := true
	settingsOn := true
	costsOff := false
	timingOn := true
	verboseOn := true

	resp, err := svc.Explain(ctx, ExplainRequest{
		SessionID:            sess.ID,
		Query:                "select id from docs where org_id = 'acme'",
		Costs:                &costsOff,
		Timing:               &timingOn,
		Verbose:              &verboseOn,
		WAL:                  &walOn,
		Settings:             &settingsOn,
		Passes:               2,
		Username:             "app_reader",
		ImpersonateJWTClaims: json.RawMessage(`{"sub":"user-123","role":"authenticated","note":"o'brien"}`),
	})
	require.NoError(t, err)

	// Verify 2 passes recorded with cold -> warm transition.
	require.Len(t, resp.Passes, 2)
	assert.Equal(t, 1, resp.Passes[0].Pass)
	assert.Equal(t, "cold", resp.Passes[0].Label)
	assert.Equal(t, uint64(90), resp.Passes[0].Summary.SharedReadBlocks)

	assert.Equal(t, 2, resp.Passes[1].Pass)
	assert.Equal(t, "warm", resp.Passes[1].Label)
	assert.Equal(t, uint64(100), resp.Passes[1].Summary.SharedHitBlocks)
	assert.Equal(t, uint64(0), resp.Passes[1].Summary.SharedReadBlocks)

	// Top-level summary reflects the final (warm) pass.
	assert.Equal(t, uint64(100), resp.Summary.SharedHitBlocks)
	assert.InDelta(t, 1.0, resp.Summary.ExecutionTimeMS, 0.001)

	// Verify exact SQL and RLS role + JWT claims setup statements passed to executor in exact order.
	require.Len(t, exec.explainCalls, 2)
	for _, call := range exec.explainCalls {
		assert.Equal(t, "clone-rls", call.cloneID)
		assert.Equal(t, "app_reader", call.input.Username)
		assert.Equal(t, "explain (analyze, buffers, costs false, timing true, verbose, wal, settings, format json) select id from docs where org_id = 'acme'", call.input.SQL)
		require.Len(t, call.input.SetupStatements, 2)
		assert.Equal(t, "set local role authenticated", call.input.SetupStatements[0])
		assert.Equal(t, `set local request.jwt.claims = '{"sub":"user-123","role":"authenticated","note":"o''brien"}'`, call.input.SetupStatements[1])
	}

	// Invalid JWT claims JSON rejected with 400.
	_, err = svc.Explain(ctx, ExplainRequest{
		SessionID:            sess.ID,
		Query:                "select 1",
		ImpersonateJWTClaims: json.RawMessage(`[1,2,3]`),
	})
	require.Error(t, err)

	var modelErr *models.Error
	require.ErrorAs(t, err, &modelErr)
	assert.Equal(t, models.ErrCodeBadRequest, modelErr.Code)

	// Too many passes rejected with 400.
	_, err = svc.Explain(ctx, ExplainRequest{
		SessionID: sess.ID,
		Query:     "select 1",
		Passes:    maxExplainPasses + 1,
	})
	require.ErrorAs(t, err, &modelErr)
	assert.Equal(t, models.ErrCodeBadRequest, modelErr.Code)
}

func TestEmbeddedJoePlanExecResetHistoryAndPGErrorClassification(t *testing.T) {
	cloning := newFakeCloneProvider(
		&models.Clone{ID: "clone-1", Branch: "main"},
		&models.Clone{ID: "clone-2", Branch: "dev"},
	)
	exec := &fakeExecutor{
		execFn: func(_ *models.Clone, input ExecQueryInput) (ExecQueryResult, error) {
			if input.SQL == "bad sql" {
				return ExecQueryResult{}, &pgconn.PgError{
					Code:    "42601",
					Message: `syntax error at or near "bad"`,
				}
			}

			return ExecQueryResult{
				CommandTag:   "ANALYZE",
				RowsAffected: 3,
				Duration:     25 * time.Millisecond,
			}, nil
		},
	}

	svc := NewService(cloning, exec)
	ctx := context.Background()
	sess1, err := svc.CreateSession(ctx, CreateSessionRequest{CloneID: "clone-1", Name: "s1"})
	require.NoError(t, err)

	costsOn := true
	verboseOn := true
	settingsOn := true

	// 1. Plan (no analyze) with custom role and JWT claims.
	planResp, err := svc.Plan(ctx, PlanRequest{
		SessionID:            sess1.ID,
		Query:                "select * from orders where user_id = 10",
		Costs:                &costsOn,
		Verbose:              &verboseOn,
		Settings:             &settingsOn,
		Role:                 "anon",
		ImpersonateJWTClaims: json.RawMessage(`{"sub":"u1"}`),
	})
	require.NoError(t, err)
	assert.Equal(t, "clone-1", planResp.CloneID)
	assert.NotEmpty(t, planResp.Fingerprint)
	assert.Contains(t, planResp.PlanText, "Index Scan")
	require.Len(t, exec.explainCalls, 1)
	assert.Equal(t, "explain (costs true, verbose, settings, format json) select * from orders where user_id = 10", exec.explainCalls[0].input.SQL)
	assert.Equal(t, []string{"set local role anon", `set local request.jwt.claims = '{"sub":"u1"}'`}, exec.explainCalls[0].input.SetupStatements)

	// 2. Exec DDL/DML with explicit role & username.
	execResp, err := svc.Exec(ctx, ExecRequest{
		SessionID: sess1.ID,
		Query:     "analyze orders",
		Role:      "app_owner",
		Username:  "app_user",
	})
	require.NoError(t, err)
	assert.Equal(t, "ok", execResp.Status)
	assert.Equal(t, "ANALYZE", execResp.CommandTag)
	assert.Equal(t, int64(3), execResp.RowsAffected)
	assert.InDelta(t, 25.0, execResp.DurationMS, 0.1)
	require.Len(t, exec.execCalls, 1)
	assert.Equal(t, "app_owner", exec.execCalls[0].input.Role)
	assert.Equal(t, "app_user", exec.execCalls[0].input.Username)

	// 2b. User SQL syntax error maps to BAD_REQUEST (400), not 500.
	_, err = svc.Exec(ctx, ExecRequest{SessionID: sess1.ID, Query: "bad sql"})
	require.Error(t, err)

	var modelErr *models.Error
	require.ErrorAs(t, err, &modelErr)
	assert.Equal(t, models.ErrCodeBadRequest, modelErr.Code)

	// 3. Explain same query shape (with no spaces around =) on clone-2 to verify fingerprint grouping.
	expResp, err := svc.Explain(ctx, ExplainRequest{
		CloneID: "clone-2",
		Query:   "SELECT * FROM orders WHERE user_id=999",
	})
	require.NoError(t, err)
	assert.Equal(t, planResp.Fingerprint, expResp.Fingerprint)

	// 4. Reset target clone via session.
	resetResp, err := svc.Reset(ctx, ResetRequest{
		SessionID: sess1.ID,
		Latest:    true,
	})
	require.NoError(t, err)
	assert.Equal(t, "resetting", resetResp.Status)
	assert.Equal(t, "clone-1", resetResp.CloneID)
	require.Len(t, cloning.resetCalls, 1)
	assert.True(t, cloning.resetCalls[0].opts.Latest)

	// Reject latest + snapshot_id together.
	_, err = svc.Reset(ctx, ResetRequest{SessionID: sess1.ID, Latest: true, SnapshotID: "snap-1"})
	require.Error(t, err)

	// 5. History filtering.
	allHist, err := svc.History(ctx, HistoryFilter{})
	require.NoError(t, err)
	assert.Equal(t, 4, allHist.Total)
	assert.Equal(t, CommandReset, allHist.Entries[0].Command, "history must be ordered newest-first")

	byFP, err := svc.History(ctx, HistoryFilter{Fingerprint: planResp.Fingerprint})
	require.NoError(t, err)
	assert.Equal(t, 2, byFP.Total)

	bySess, err := svc.History(ctx, HistoryFilter{SessionID: sess1.ID, Limit: 2})
	require.NoError(t, err)
	assert.Equal(t, 3, bySess.Total)
	assert.Len(t, bySess.Entries, 2)

	byClone, err := svc.History(ctx, HistoryFilter{CloneID: "clone-2", Command: CommandExplain})
	require.NoError(t, err)
	assert.Equal(t, 1, byClone.Total)
	assert.Equal(t, CommandExplain, byClone.Entries[0].Command)

	// 6. Format direct method.
	fmtResp, err := svc.Format([]byte(sampleAnalyzeJSON))
	require.NoError(t, err)
	assert.Contains(t, fmtResp.PlanText, "Limit")
}

func TestEmbeddedJoeHistoryFieldTruncationAndByteCap(t *testing.T) {
	cloning := newFakeCloneProvider(&models.Clone{ID: "clone-1", Branch: "main"})
	svc := NewService(cloning, &fakeExecutor{})
	assert.Equal(t, 16*1024*1024, svc.maxHistoryBytes, "default history ring cap must be 16 MiB")

	ctx := context.Background()

	// Oversized Query and PlanText (including multibyte UTF-8 characters) must be truncated to 16 KiB with marker.
	hugeQuery := "SELECT '" + strings.Repeat("é", 20*1024) + "'"
	hugePlan := strings.Repeat("Index Scan on big_table\n", 2000)

	svc.recordHistory(HistoryEntry{
		CloneID:  "clone-1",
		Command:  CommandExplain,
		Query:    hugeQuery,
		PlanText: hugePlan,
	})

	hist, err := svc.History(ctx, HistoryFilter{Limit: 10})
	require.NoError(t, err)
	require.Len(t, hist.Entries, 1)

	got := hist.Entries[0]
	assert.LessOrEqual(t, len(got.Query), maxHistoryFieldBytes)
	assert.True(t, strings.HasSuffix(got.Query, historyTruncatedMarker))
	assert.True(t, utf8.ValidString(got.Query), "truncated query must remain valid UTF-8")

	assert.LessOrEqual(t, len(got.PlanText), maxHistoryFieldBytes)
	assert.True(t, strings.HasSuffix(got.PlanText, historyTruncatedMarker))
	assert.True(t, utf8.ValidString(got.PlanText), "truncated plan text must remain valid UTF-8")

	// Byte cap evicts oldest entries well before maxHistory count cap is reached.
	bounded := NewService(cloning, &fakeExecutor{})
	bounded.maxHistory = 2000
	bounded.maxHistoryBytes = 64 * 1024 // 64 KiB budget

	for i := 0; i < 20; i++ {
		bounded.recordHistory(HistoryEntry{
			CloneID:  "clone-1",
			Command:  CommandExplain,
			Query:    fmt.Sprintf("query-%02d-%s", i, strings.Repeat("a", 8*1024)),
			PlanText: strings.Repeat("p", 8*1024),
		})
		assert.LessOrEqual(t, bounded.historyBytes, bounded.maxHistoryBytes)
	}

	bHist, err := bounded.History(ctx, HistoryFilter{Limit: 100})
	require.NoError(t, err)
	assert.Less(t, bHist.Total, 20, "byte cap must have evicted older large entries")
	require.NotEmpty(t, bHist.Entries)
	assert.True(t, strings.HasPrefix(bHist.Entries[0].Query, "query-19-"), "newest entry must be retained first")

	// Adding small entries after byte-cap eviction preserves exact newest-first ordering across ring wrap.
	for i := 0; i < 5; i++ {
		bounded.recordHistory(HistoryEntry{
			CloneID: "clone-1",
			Command: CommandExec,
			Query:   fmt.Sprintf("small-%d", i),
		})
	}

	afterSmall, err := bounded.History(ctx, HistoryFilter{Limit: 10})
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(afterSmall.Entries), 6)
	assert.Equal(t, "small-4", afterSmall.Entries[0].Query)
	assert.Equal(t, "small-0", afterSmall.Entries[4].Query)
	assert.True(t, strings.HasPrefix(afterSmall.Entries[5].Query, "query-19-"))
}
