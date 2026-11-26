package srv

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/mux"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/thinclones/zfs"
	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/mw"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const testCheckpointToken = "secret"

type fakeCheckpointService struct {
	calls      []string
	createReq  models.CheckpointCreateRequest
	err        error
	cancelable bool
}

func (f *fakeCheckpointService) CreateCheckpoint(_ context.Context, cloneID string, req models.CheckpointCreateRequest) (*models.Checkpoint, error) {
	f.calls = append(f.calls, "create:"+cloneID)
	f.createReq = req

	if f.err != nil {
		return nil, f.err
	}

	return &models.Checkpoint{Name: req.Name, CloneID: cloneID, DurationMs: 12}, nil
}

func (f *fakeCheckpointService) ListCheckpoints(_ context.Context, cloneID string) ([]models.Checkpoint, error) {
	f.calls = append(f.calls, "list:"+cloneID)

	if f.err != nil {
		return nil, f.err
	}

	return []models.Checkpoint{{Name: "a", CloneID: cloneID}, {Name: "b", CloneID: cloneID}}, nil
}

func (f *fakeCheckpointService) RewindCheckpoint(ctx context.Context, cloneID, name string) (*models.CheckpointRewindResponse, error) {
	f.calls = append(f.calls, "rewind:"+cloneID+":"+name)
	f.cancelable = ctx.Done() != nil

	if f.err != nil {
		return nil, f.err
	}

	return &models.CheckpointRewindResponse{CloneID: cloneID, Checkpoint: models.Checkpoint{Name: name}, RewindDurationMs: 420,
		DSN: "host=h port=6001 user=u dbname=d", Host: "h", Port: "6001", Status: models.Status{Code: models.StatusOK}}, nil
}

func (f *fakeCheckpointService) DeleteCheckpoint(_ context.Context, cloneID, name string) error {
	f.calls = append(f.calls, "delete:"+cloneID+":"+name)
	return f.err
}

func newCheckpointRouter(svc checkpointService, observed bool) *mux.Router {
	r := mux.NewRouter()
	h := checkpointHandlers{svc: svc, isObserved: func(string) bool { return observed }}
	h.register(r, mw.NewAuth(func() string { return testCheckpointToken }, nil))

	return r
}

func serveCheckpoint(t *testing.T, r *mux.Router, method, target, body string, auth bool) *httptest.ResponseRecorder {
	t.Helper()

	req := httptest.NewRequest(method, target, strings.NewReader(body))
	if auth {
		req.Header.Set(mw.VerificationTokenHeader, testCheckpointToken)
	}

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	return rec
}

func TestCheckpointRoutes(t *testing.T) {
	tests := []struct {
		name     string
		method   string
		target   string
		body     string
		wantCode int
		wantCall string
	}{
		{name: "create", method: http.MethodPost, target: "/clone/c1/checkpoint", body: `{"name":"cp1","message":"m","auto":true}`,
			wantCode: http.StatusCreated, wantCall: "create:c1"},
		{name: "list", method: http.MethodGet, target: "/clone/c1/checkpoints", wantCode: http.StatusOK, wantCall: "list:c1"},
		{name: "list singular alias", method: http.MethodGet, target: "/clone/c1/checkpoint", wantCode: http.StatusOK, wantCall: "list:c1"},
		{name: "rewind", method: http.MethodPost, target: "/clone/c1/checkpoint/cp1/rewind", wantCode: http.StatusOK, wantCall: "rewind:c1:cp1"},
		{name: "delete", method: http.MethodDelete, target: "/clone/c1/checkpoint/cp1", wantCode: http.StatusNoContent, wantCall: "delete:c1:cp1"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := &fakeCheckpointService{}

			rec := serveCheckpoint(t, newCheckpointRouter(svc, false), tt.method, tt.target, tt.body, true)
			assert.Equal(t, tt.wantCode, rec.Code, rec.Body.String())
			assert.Equal(t, []string{tt.wantCall}, svc.calls)
		})
	}
}

func TestCheckpointRoutesRequireAuth(t *testing.T) {
	svc := &fakeCheckpointService{}
	r := newCheckpointRouter(svc, false)

	for _, req := range []struct {
		method string
		target string
		body   string
	}{
		{method: http.MethodPost, target: "/clone/c1/checkpoint", body: `{"name":"x"}`},
		{method: http.MethodGet, target: "/clone/c1/checkpoints"},
		{method: http.MethodGet, target: "/clone/c1/checkpoint"},
		{method: http.MethodPost, target: "/clone/c1/checkpoint/cp1/rewind"},
		{method: http.MethodDelete, target: "/clone/c1/checkpoint/cp1"},
	} {
		rec := serveCheckpoint(t, r, req.method, req.target, req.body, false)
		assert.Equal(t, http.StatusUnauthorized, rec.Code)
	}

	assert.Empty(t, svc.calls)
}

func TestCheckpointCreateDecodesRequest(t *testing.T) {
	svc := &fakeCheckpointService{}

	rec := serveCheckpoint(t, newCheckpointRouter(svc, false), http.MethodPost, "/clone/c1/checkpoint", `{"name":"cp1","message":"hi","auto":true}`, true)
	require.Equal(t, http.StatusCreated, rec.Code)
	assert.Equal(t, models.CheckpointCreateRequest{Name: "cp1", Message: "hi", Auto: true}, svc.createReq)

	var cp models.Checkpoint
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &cp))
	assert.Equal(t, "cp1", cp.Name)
	assert.Equal(t, int64(12), cp.DurationMs)
}

func TestCheckpointCreateRejectsBadBody(t *testing.T) {
	svc := &fakeCheckpointService{}

	rec := serveCheckpoint(t, newCheckpointRouter(svc, false), http.MethodPost, "/clone/c1/checkpoint", `{"name":`, true)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Empty(t, svc.calls)
}

func TestCheckpointErrorCodes(t *testing.T) {
	tests := []struct {
		name     string
		err      error
		wantCode int
	}{
		{name: "invalid name", err: zfs.ErrInvalidCheckpointName, wantCode: http.StatusBadRequest},
		{name: "not found", err: fmt.Errorf("failed: %w", zfs.ErrCheckpointNotFound), wantCode: http.StatusNotFound},
		{name: "clone not found", err: models.New(models.ErrCodeNotFound, "clone not found"), wantCode: http.StatusNotFound},
		{name: "rewind blocked", err: zfs.ErrRewindBlocked, wantCode: http.StatusBadRequest},
		{name: "rewind pg major mismatch", err: zfs.ErrRewindPGMajorMismatch, wantCode: http.StatusBadRequest},
		{name: "internal", err: fmt.Errorf("zfs exploded"), wantCode: http.StatusInternalServerError},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := &fakeCheckpointService{err: tt.err}

			rec := serveCheckpoint(t, newCheckpointRouter(svc, false), http.MethodPost, "/clone/c1/checkpoint/cp1/rewind", "", true)
			assert.Equal(t, tt.wantCode, rec.Code, rec.Body.String())
		})
	}
}

func TestRewindCheckpointResponse(t *testing.T) {
	svc := &fakeCheckpointService{}

	rec := serveCheckpoint(t, newCheckpointRouter(svc, false), http.MethodPost, "/clone/c1/checkpoint/cp1/rewind", "", true)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.False(t, svc.cancelable, "rewind runs on a context that a client disconnect cannot cancel")

	var resp models.CheckpointRewindResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, "c1", resp.CloneID)
	assert.Equal(t, "cp1", resp.Checkpoint.Name)
	assert.Equal(t, "host=h port=6001 user=u dbname=d", resp.DSN)
	assert.Equal(t, "6001", resp.Port)
	assert.Equal(t, int64(420), resp.RewindDurationMs)
	assert.Equal(t, models.StatusOK, resp.Status.Code)
}

func TestRewindCheckpointRefusedUnderObservation(t *testing.T) {
	svc := &fakeCheckpointService{}

	rec := serveCheckpoint(t, newCheckpointRouter(svc, true), http.MethodPost, "/clone/c1/checkpoint/cp1/rewind", "", true)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), "under observation")
	assert.Empty(t, svc.calls)
}

func TestCheckpointRoutesRegisteredOnServer(t *testing.T) {
	r := mux.NewRouter()
	(&Server{}).registerCheckpointRoutes(r, mw.NewAuth(func() string { return "" }, nil))

	paths := make([]string, 0)
	require.NoError(t, r.Walk(func(route *mux.Route, _ *mux.Router, _ []*mux.Route) error {
		tpl, _ := route.GetPathTemplate()
		methods, _ := route.GetMethods()
		paths = append(paths, strings.Join(methods, ",")+" "+tpl)

		return nil
	}))

	assert.ElementsMatch(t, []string{
		"POST /clone/{id}/checkpoint",
		"GET /clone/{id}/checkpoints",
		"GET /clone/{id}/checkpoint",
		"POST /clone/{id}/checkpoint/{name}/rewind",
		"DELETE /clone/{id}/checkpoint/{name}",
	}, paths)
}
