/*
2026 © Postgres.ai
*/

package joe

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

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

	return c, nil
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
	query   string
}

type fakeExecutor struct {
	mu           sync.Mutex
	explainCalls []recordedExplainCall
	execCalls    []recordedExecCall
	explainFn    func(clone *models.Clone, input ExplainQueryInput) (string, error)
	execFn       func(clone *models.Clone, query string) (ExecQueryResult, error)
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

func (e *fakeExecutor) ExecQuery(_ context.Context, clone *models.Clone, query string) (ExecQueryResult, error) {
	e.mu.Lock()
	e.execCalls = append(e.execCalls, recordedExecCall{cloneID: clone.ID, query: query})
	fn := e.execFn
	e.mu.Unlock()

	if fn != nil {
		return fn(clone, query)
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

	// Spawn multiple concurrent sessions and run explains concurrently to verify race safety.
	const workers = 10

	var wg sync.WaitGroup

	sessionIDs := make([]string, workers)

	wg.Add(workers)

	for i := 0; i < workers; i++ {
		go func(idx int) {
			defer wg.Done()

			sess, err := svc.CreateSession(CreateSessionRequest{
				User:    fmt.Sprintf("user-%d@example.com", idx%2),
				Name:    fmt.Sprintf("exp-%d", idx),
				CloneID: "clone-a",
			})
			require.NoError(t, err)
			assert.Equal(t, "main", sess.Branch)
			sessionIDs[idx] = sess.ID

			_, err = svc.Explain(context.Background(), ExplainRequest{
				SessionID: sess.ID,
				Query:     fmt.Sprintf("select * from orders where user_id = %d", idx),
			})
			require.NoError(t, err)
		}(i)
	}

	wg.Wait()

	allSessions := svc.ListSessions("")
	assert.Len(t, allSessions, workers)
	assert.Len(t, svc.ListSessions("user-0@example.com"), workers/2)

	// Switch target clone on the first session and verify branch auto-updates and subsequent explain uses clone-b.
	targetID := sessionIDs[0]
	newClone := "clone-b"
	newName := "exp-switched"
	updated, err := svc.UpdateSession(targetID, UpdateSessionRequest{
		CloneID: &newClone,
		Name:    &newName,
	})
	require.NoError(t, err)
	assert.Equal(t, "clone-b", updated.CloneID)
	assert.Equal(t, "feat-idx", updated.Branch)
	assert.Equal(t, "exp-switched", updated.Name)
	assert.Equal(t, 1, updated.HistoryCount)

	expResp, err := svc.Explain(context.Background(), ExplainRequest{
		SessionID: targetID,
		Query:     "select * from orders where user_id = 42",
	})
	require.NoError(t, err)
	assert.Equal(t, "clone-b", expResp.CloneID)

	got, err := svc.GetSession(targetID)
	require.NoError(t, err)
	assert.Equal(t, 2, got.HistoryCount)

	// Switching to a nonexistent clone returns 404.
	missingClone := "does-not-exist"
	_, err = svc.UpdateSession(targetID, UpdateSessionRequest{CloneID: &missingClone})
	require.Error(t, err)

	var modelErr *models.Error
	require.ErrorAs(t, err, &modelErr)
	assert.Equal(t, models.ErrCodeNotFound, modelErr.Code)

	// Delete session and confirm 404 on subsequent lookup.
	require.NoError(t, svc.DeleteSession(targetID))
	_, err = svc.GetSession(targetID)
	require.ErrorAs(t, err, &modelErr)
	assert.Equal(t, models.ErrCodeNotFound, modelErr.Code)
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
	sess, err := svc.CreateSession(CreateSessionRequest{CloneID: "clone-rls", User: "nik@postgres.ai"})
	require.NoError(t, err)

	walOn := true
	settingsOn := true
	costsOff := false
	timingOn := true

	resp, err := svc.Explain(context.Background(), ExplainRequest{
		SessionID:            sess.ID,
		Query:                "select id from docs where org_id = 'acme'",
		Costs:                &costsOff,
		Timing:               &timingOn,
		WAL:                  &walOn,
		Settings:             &settingsOn,
		Passes:               2,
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

	// Verify exact SQL and JWT claims setup statements passed to executor.
	require.Len(t, exec.explainCalls, 2)
	for _, call := range exec.explainCalls {
		assert.Equal(t, "clone-rls", call.cloneID)
		assert.Equal(t, "explain (analyze, buffers, costs false, timing true, wal, settings, format json) select id from docs where org_id = 'acme'", call.input.SQL)
		require.Len(t, call.input.SetupStatements, 1)
		assert.Equal(t, `set local request.jwt.claims = '{"sub":"user-123","role":"authenticated","note":"o''brien"}'`, call.input.SetupStatements[0])
	}

	// Invalid JWT claims JSON rejected with 400.
	_, err = svc.Explain(context.Background(), ExplainRequest{
		SessionID:            sess.ID,
		Query:                "select 1",
		ImpersonateJWTClaims: json.RawMessage(`[1,2,3]`),
	})
	require.Error(t, err)

	var modelErr *models.Error
	require.ErrorAs(t, err, &modelErr)
	assert.Equal(t, models.ErrCodeBadRequest, modelErr.Code)

	// Too many passes rejected with 400.
	_, err = svc.Explain(context.Background(), ExplainRequest{
		SessionID: sess.ID,
		Query:     "select 1",
		Passes:    maxExplainPasses + 1,
	})
	require.ErrorAs(t, err, &modelErr)
	assert.Equal(t, models.ErrCodeBadRequest, modelErr.Code)
}

func TestEmbeddedJoePlanExecResetAndHistory(t *testing.T) {
	cloning := newFakeCloneProvider(
		&models.Clone{ID: "clone-1", Branch: "main"},
		&models.Clone{ID: "clone-2", Branch: "dev"},
	)
	exec := &fakeExecutor{
		execFn: func(_ *models.Clone, query string) (ExecQueryResult, error) {
			return ExecQueryResult{
				CommandTag:   "ANALYZE",
				RowsAffected: 3,
				Duration:     25 * time.Millisecond,
			}, nil
		},
	}

	svc := NewService(cloning, exec)
	sess1, err := svc.CreateSession(CreateSessionRequest{CloneID: "clone-1", Name: "s1"})
	require.NoError(t, err)

	// 1. Plan (no analyze).
	planResp, err := svc.Plan(context.Background(), PlanRequest{
		SessionID: sess1.ID,
		Query:     "select * from orders where user_id = 10",
	})
	require.NoError(t, err)
	assert.Equal(t, "clone-1", planResp.CloneID)
	assert.NotEmpty(t, planResp.Fingerprint)
	assert.Contains(t, planResp.PlanText, "Index Scan")
	require.Len(t, exec.explainCalls, 1)
	assert.Equal(t, "explain (format json) select * from orders where user_id = 10", exec.explainCalls[0].input.SQL)

	// 2. Exec DDL/DML.
	execResp, err := svc.Exec(context.Background(), ExecRequest{
		SessionID: sess1.ID,
		Query:     "analyze orders",
	})
	require.NoError(t, err)
	assert.Equal(t, "ok", execResp.Status)
	assert.Equal(t, "ANALYZE", execResp.CommandTag)
	assert.Equal(t, int64(3), execResp.RowsAffected)
	assert.InDelta(t, 25.0, execResp.DurationMS, 0.1)

	// 3. Explain same query shape on clone-2 to verify fingerprint grouping across clones.
	expResp, err := svc.Explain(context.Background(), ExplainRequest{
		CloneID: "clone-2",
		Query:   "SELECT * FROM orders WHERE user_id = 999",
	})
	require.NoError(t, err)
	assert.Equal(t, planResp.Fingerprint, expResp.Fingerprint)

	// 4. Reset target clone via session.
	resetResp, err := svc.Reset(ResetRequest{
		SessionID: sess1.ID,
		Latest:    true,
	})
	require.NoError(t, err)
	assert.Equal(t, "resetting", resetResp.Status)
	assert.Equal(t, "clone-1", resetResp.CloneID)
	require.Len(t, cloning.resetCalls, 1)
	assert.True(t, cloning.resetCalls[0].opts.Latest)

	// Reject latest + snapshot_id together.
	_, err = svc.Reset(ResetRequest{SessionID: sess1.ID, Latest: true, SnapshotID: "snap-1"})
	require.Error(t, err)

	// 5. History filtering.
	allHist := svc.History(HistoryFilter{})
	assert.Equal(t, 4, allHist.Total)
	assert.Equal(t, CommandReset, allHist.Entries[0].Command, "history must be ordered newest-first")

	byFP := svc.History(HistoryFilter{Fingerprint: planResp.Fingerprint})
	assert.Equal(t, 2, byFP.Total)

	bySess := svc.History(HistoryFilter{SessionID: sess1.ID, Limit: 2})
	assert.Equal(t, 3, bySess.Total)
	assert.Len(t, bySess.Entries, 2)

	byClone := svc.History(HistoryFilter{CloneID: "clone-2"})
	assert.Equal(t, 1, byClone.Total)
	assert.Equal(t, CommandExplain, byClone.Entries[0].Command)
}
