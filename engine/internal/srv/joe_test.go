/*
2026 © Postgres.ai
*/

package srv

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/mux"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"gitlab.com/postgres-ai/database-lab/v3/internal/joe"
	"gitlab.com/postgres-ai/database-lab/v3/internal/platform"
	srvCfg "gitlab.com/postgres-ai/database-lab/v3/internal/srv/config"
	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/mw"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/client/dblabapi/types"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

type stubJoeClones struct {
	clones     map[string]*models.Clone
	resetCount int
}

func (c *stubJoeClones) CloneUserIsSuperuser(context.Context, string) (bool, error) { return true, nil }

func (c *stubJoeClones) GetClone(id string) (*models.Clone, error) {
	clone, ok := c.clones[id]
	if !ok {
		return nil, errors.New("clone not found")
	}

	return clone, nil
}

func (c *stubJoeClones) ResetClone(cloneID string, _ types.ResetCloneRequest) error {
	if _, ok := c.clones[cloneID]; !ok {
		return models.New(models.ErrCodeNotFound, "clone not found")
	}

	c.resetCount++

	return nil
}

type stubJoeExecutor struct {
	lastExplain joe.ExplainQueryInput
	lastExec    joe.ExecQueryInput
	explainErr  error
	execErr     error
}

const httpTestPlanJSON = `[{
  "Plan": {
    "Node Type": "Index Scan",
    "Index Name": "idx_items_id",
    "Relation Name": "items",
    "Startup Cost": 0.15,
    "Total Cost": 8.17,
    "Plan Rows": 1,
    "Plan Width": 32,
    "Actual Startup Time": 0.050,
    "Actual Total Time": 0.120,
    "Actual Rows": 1,
    "Actual Loops": 1,
    "Shared Hit Blocks": 4,
    "Shared Read Blocks": 1
  },
  "Planning Time": 0.080,
  "Execution Time": 0.160
}]`

func (e *stubJoeExecutor) QueryExplain(_ context.Context, _ *models.Clone, input joe.ExplainQueryInput) (string, error) {
	e.lastExplain = input
	if e.explainErr != nil {
		return "", e.explainErr
	}

	return httpTestPlanJSON, nil
}

func (e *stubJoeExecutor) ExecQuery(_ context.Context, _ *models.Clone, input joe.ExecQueryInput) (joe.ExecQueryResult, error) {
	e.lastExec = input
	if e.execErr != nil {
		return joe.ExecQueryResult{}, e.execErr
	}

	return joe.ExecQueryResult{
		CommandTag:   "CREATE INDEX",
		RowsAffected: 0,
		Duration:     12 * time.Millisecond,
	}, nil
}

func newJoeTestServer(t *testing.T, token string) (*Server, *stubJoeClones, *stubJoeExecutor) {
	t.Helper()

	pl, err := platform.New(context.Background(), platform.Config{}, "test-instance")
	require.NoError(t, err)

	clones := &stubJoeClones{
		clones: map[string]*models.Clone{
			"c-main": {ID: "c-main", Branch: "main"},
			"c-exp":  {ID: "c-exp", Branch: "exp-branch"},
		},
	}
	exec := &stubJoeExecutor{}
	s := &Server{
		Config:     &srvCfg.Config{VerificationToken: token},
		Platform:   pl,
		joeService: newJoeService(clones, exec),
	}

	return s, clones, exec
}

func doJoeRequest(router http.Handler, method, path, token, body string, extraHeaders ...[2]string) *httptest.ResponseRecorder {
	bodyReader := strings.NewReader(body)
	req := httptest.NewRequest(method, path, bodyReader)

	if token != "" {
		req.Header.Set(mw.VerificationTokenHeader, token)
	}

	for _, hdr := range extraHeaders {
		req.Header.Set(hdr[0], hdr[1])
	}

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	return rec
}

func TestJoeHTTPRoutes_AuthEnforcement(t *testing.T) {
	const secret = "secret-joe-token"
	s, _, _ := newJoeTestServer(t, secret)
	router := s.newRouter()

	endpoints := [][2]string{
		{http.MethodPost, "/joe/sessions"},
		{http.MethodGet, "/joe/sessions"},
		{http.MethodGet, "/joe/sessions/joe-123"},
		{http.MethodPatch, "/joe/sessions/joe-123"},
		{http.MethodDelete, "/joe/sessions/joe-123"},
		{http.MethodPost, "/joe/explain"},
		{http.MethodPost, "/joe/plan"},
		{http.MethodPost, "/joe/exec"},
		{http.MethodPost, "/joe/reset"},
		{http.MethodPost, "/joe/format"},
		{http.MethodGet, "/joe/history"},
	}

	for _, ep := range endpoints {
		rec := doJoeRequest(router, ep[0], ep[1], "", `{}`)
		assert.Equal(t, http.StatusUnauthorized, rec.Code, "%s %s must enforce auth", ep[0], ep[1])

		recWrong := doJoeRequest(router, ep[0], ep[1], "wrong-token", `{}`)
		assert.Equal(t, http.StatusUnauthorized, recWrong.Code, "%s %s must reject invalid token", ep[0], ep[1])
	}

	// Valid token + forwarded user email binds session owner to caller (ignoring spoofed body user).
	rec := doJoeRequest(router, http.MethodPost, "/joe/sessions", secret,
		`{"clone_id":"c-main","name":"rls-test","user":"victim@postgres.ai"}`,
		[2]string{mw.ForwardedUserEmailHeader, "nik@postgres.ai"})
	require.Equal(t, http.StatusCreated, rec.Code)

	var sess joe.Session
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &sess))
	assert.Equal(t, "nik@postgres.ai", sess.User)
	assert.Equal(t, "main", sess.Branch)

	otherHdr := [2]string{mw.ForwardedUserEmailHeader, "other@postgres.ai"}
	sessionBody := `{"session_id":"` + sess.ID + `","query":"select 1"}`
	foreignSessionRequests := []struct {
		method string
		path   string
		body   string
	}{
		{method: http.MethodGet, path: "/joe/sessions/" + sess.ID},
		{method: http.MethodPatch, path: "/joe/sessions/" + sess.ID, body: `{"name":"x"}`},
		{method: http.MethodPost, path: "/joe/explain", body: sessionBody},
		{method: http.MethodPost, path: "/joe/plan", body: sessionBody},
		{method: http.MethodPost, path: "/joe/exec", body: sessionBody},
		{method: http.MethodPost, path: "/joe/reset", body: `{"session_id":"` + sess.ID + `"}`},
		{method: http.MethodGet, path: "/joe/history?session_id=" + sess.ID},
		{method: http.MethodDelete, path: "/joe/sessions/" + sess.ID},
	}

	for _, req := range foreignSessionRequests {
		rec := doJoeRequest(router, req.method, req.path, secret, req.body, otherHdr)
		assert.Equal(t, http.StatusForbidden, rec.Code, "%s %s: %s", req.method, req.path, rec.Body.String())
	}

	listRec := doJoeRequest(router, http.MethodGet, "/joe/sessions", secret, "", otherHdr)
	require.Equal(t, http.StatusOK, listRec.Code)
	assert.JSONEq(t, `[]`, listRec.Body.String())

	adminRec := doJoeRequest(router, http.MethodGet, "/joe/sessions/"+sess.ID, secret, "")
	assert.Equal(t, http.StatusOK, adminRec.Code)
}

func TestJoeHTTPRoutes_SessionsLifecycleAndAtomicPatch(t *testing.T) {
	const token = "tok"
	s, _, _ := newJoeTestServer(t, token)
	router := s.newRouter()

	// Null body -> 400.
	recNull := doJoeRequest(router, http.MethodPost, "/joe/sessions", token, "null")
	assert.Equal(t, http.StatusBadRequest, recNull.Code)

	// without clone_id, a branch the engine refuses answers 400 before any clone is created.
	recBad := doJoeRequest(router, http.MethodPost, "/joe/sessions", token, `{"name":"no-clone","branch":"bad/branch"}`)
	assert.Equal(t, http.StatusBadRequest, recBad.Code)

	// Nonexistent clone -> 404.
	recMissingClone := doJoeRequest(router, http.MethodPost, "/joe/sessions", token, `{"clone_id":"nope"}`)
	assert.Equal(t, http.StatusNotFound, recMissingClone.Code)

	// Create session.
	recCreate := doJoeRequest(router, http.MethodPost, "/joe/sessions", token, `{"clone_id":"c-main","name":"exp-1","user":"alice"}`)
	require.Equal(t, http.StatusCreated, recCreate.Code)

	var created joe.Session
	require.NoError(t, json.Unmarshal(recCreate.Body.Bytes(), &created))
	require.NotEmpty(t, created.ID)
	assert.Equal(t, "c-main", created.CloneID)

	// Rejected PATCH with valid clone_id + empty name must leave session completely unchanged.
	recBadPatch := doJoeRequest(router, http.MethodPatch, "/joe/sessions/"+created.ID, token, `{"clone_id":"c-exp","name":""}`)
	assert.Equal(t, http.StatusBadRequest, recBadPatch.Code)

	recCheck := doJoeRequest(router, http.MethodGet, "/joe/sessions/"+created.ID, token, "")
	require.Equal(t, http.StatusOK, recCheck.Code)

	var unchanged joe.Session
	require.NoError(t, json.Unmarshal(recCheck.Body.Bytes(), &unchanged))
	assert.Equal(t, "c-main", unchanged.CloneID)
	assert.Equal(t, "main", unchanged.Branch)
	assert.Equal(t, "exp-1", unchanged.Name)

	// List sessions.
	recList := doJoeRequest(router, http.MethodGet, "/joe/sessions", token, "")
	require.Equal(t, http.StatusOK, recList.Code)

	var listed []joe.Session
	require.NoError(t, json.Unmarshal(recList.Body.Bytes(), &listed))
	require.Len(t, listed, 1)

	// Switch clone via PATCH.
	recPatch := doJoeRequest(router, http.MethodPatch, "/joe/sessions/"+created.ID, token, `{"clone_id":"c-exp"}`)
	require.Equal(t, http.StatusOK, recPatch.Code)

	var patched joe.Session
	require.NoError(t, json.Unmarshal(recPatch.Body.Bytes(), &patched))
	assert.Equal(t, "c-exp", patched.CloneID)
	assert.Equal(t, "exp-branch", patched.Branch)

	// Delete session.
	recDel := doJoeRequest(router, http.MethodDelete, "/joe/sessions/"+created.ID, token, "")
	assert.Equal(t, http.StatusNoContent, recDel.Code)

	// Subsequent GET returns 404.
	recGone := doJoeRequest(router, http.MethodGet, "/joe/sessions/"+created.ID, token, "")
	assert.Equal(t, http.StatusNotFound, recGone.Code)
}

func TestJoeHTTPRoutes_ExplainPlanExecResetFormatHistory(t *testing.T) {
	const token = "tok"
	s, clones, exec := newJoeTestServer(t, token)
	router := s.newRouter()

	// Create a session bound to c-main.
	recSess := doJoeRequest(router, http.MethodPost, "/joe/sessions", token, `{"clone_id":"c-main","name":"bench"}`)
	require.Equal(t, http.StatusCreated, recSess.Code)

	var sess joe.Session
	require.NoError(t, json.Unmarshal(recSess.Body.Bytes(), &sess))

	// 1. POST /joe/explain with 2 passes + impersonate_jwt_claims.
	explainBody := `{"session_id":"` + sess.ID + `","query":"select * from items where id = 1","passes":2,"impersonate_jwt_claims":{"sub":"u1","role":"authenticated"}}`
	recExp := doJoeRequest(router, http.MethodPost, "/joe/explain", token, explainBody)
	require.Equal(t, http.StatusOK, recExp.Code)

	var expResp joe.ExplainResponse
	require.NoError(t, json.Unmarshal(recExp.Body.Bytes(), &expResp))
	assert.Equal(t, sess.ID, expResp.SessionID)
	assert.Equal(t, "c-main", expResp.CloneID)
	assert.Len(t, expResp.Passes, 2)
	assert.Equal(t, uint64(4), expResp.Summary.SharedHitBlocks)
	assert.Equal(t, uint64(1), expResp.Summary.SharedReadBlocks)
	assert.Contains(t, expResp.PlanText, "Index Scan using idx_items_id on items")
	require.Len(t, exec.lastExplain.SetupStatements, 2)
	assert.Equal(t, "set local role authenticated", exec.lastExplain.SetupStatements[0])
	assert.Contains(t, exec.lastExplain.SetupStatements[1], "set local request.jwt.claims =")

	// 2. POST /joe/plan (no spaces around = -> same fingerprint).
	recPlan := doJoeRequest(router, http.MethodPost, "/joe/plan", token, `{"session_id":"`+sess.ID+`","query":"SELECT * FROM items WHERE id=99"}`)
	require.Equal(t, http.StatusOK, recPlan.Code)

	var planResp joe.PlanResponse
	require.NoError(t, json.Unmarshal(recPlan.Body.Bytes(), &planResp))
	assert.Equal(t, expResp.Fingerprint, planResp.Fingerprint)

	// 3. POST /joe/exec with role & username.
	recExec := doJoeRequest(router, http.MethodPost, "/joe/exec", token,
		`{"session_id":"`+sess.ID+`","query":"create index idx_items_name on items (name)","role":"app_owner","username":"app_user"}`)
	require.Equal(t, http.StatusOK, recExec.Code)

	var execResp joe.ExecResponse
	require.NoError(t, json.Unmarshal(recExec.Body.Bytes(), &execResp))
	assert.Equal(t, "ok", execResp.Status)
	assert.Equal(t, "create index idx_items_name on items (name)", exec.lastExec.SQL)
	assert.Equal(t, "app_owner", exec.lastExec.Role)
	assert.Equal(t, "app_user", exec.lastExec.Username)

	// 3b. User SQL syntax error (pgconn.PgError 42601) returns HTTP 400, not 500.
	exec.explainErr = &pgconn.PgError{Code: "42601", Message: `syntax error at or near "SELEC"`}
	recPGUserErr := doJoeRequest(router, http.MethodPost, "/joe/explain", token, `{"session_id":"`+sess.ID+`","query":"SELEC 1"}`)
	assert.Equal(t, http.StatusBadRequest, recPGUserErr.Code)

	// Infrastructure PG error (08006) stays HTTP 500.
	exec.explainErr = &pgconn.PgError{Code: "08006", Message: "connection failure"}
	recPGInfraErr := doJoeRequest(router, http.MethodPost, "/joe/explain", token, `{"session_id":"`+sess.ID+`","query":"select 1"}`)
	assert.Equal(t, http.StatusInternalServerError, recPGInfraErr.Code)
	exec.explainErr = nil

	// 4. POST /joe/reset.
	recReset := doJoeRequest(router, http.MethodPost, "/joe/reset", token, `{"session_id":"`+sess.ID+`"}`)
	require.Equal(t, http.StatusOK, recReset.Code)
	assert.Equal(t, 1, clones.resetCount)

	// 5. POST /joe/format — raw JSON array AND wrapped {"plan_json": ...} envelope AND raw single object.
	recFmtRaw := doJoeRequest(router, http.MethodPost, "/joe/format", token, httpTestPlanJSON)
	require.Equal(t, http.StatusOK, recFmtRaw.Code)

	var fmtResp joe.FormatResponse
	require.NoError(t, json.Unmarshal(recFmtRaw.Body.Bytes(), &fmtResp))
	assert.Contains(t, fmtResp.PlanText, "Index Scan")
	require.NotNil(t, fmtResp.Tree)
	assert.Equal(t, uint64(5), fmtResp.Tree.Buffers.TotalShared)

	envelopeBody, err := json.Marshal(map[string]any{"plan_json": json.RawMessage(httpTestPlanJSON)})
	require.NoError(t, err)
	recFmtEnv := doJoeRequest(router, http.MethodPost, "/joe/format", token, string(envelopeBody))
	require.Equal(t, http.StatusOK, recFmtEnv.Code)

	// Raw single object must NOT lose Planning Time / Execution Time.
	singleObj := `{"Plan":{"Node Type":"Seq Scan","Relation Name":"t","Shared Hit Blocks":7},"Planning Time":0.5,"Execution Time":2.5}`
	recFmtSingle := doJoeRequest(router, http.MethodPost, "/joe/format", token, singleObj)
	require.Equal(t, http.StatusOK, recFmtSingle.Code)

	var fmtSingle joe.FormatResponse
	require.NoError(t, json.Unmarshal(recFmtSingle.Body.Bytes(), &fmtSingle))
	assert.InDelta(t, 2.5, fmtSingle.Summary.ExecutionTimeMS, 0.001)
	assert.InDelta(t, 0.5, fmtSingle.Summary.PlanningTimeMS, 0.001)
	assert.Equal(t, uint64(7), fmtSingle.Summary.SharedHitBlocks)

	// Invalid format payload -> 400.
	recFmtBad := doJoeRequest(router, http.MethodPost, "/joe/format", token, `{invalid`)
	assert.Equal(t, http.StatusBadRequest, recFmtBad.Code)

	// 6. GET /joe/history filtered by fingerprint and session_id.
	recHist := doJoeRequest(router, http.MethodGet, "/joe/history?session_id="+sess.ID+"&fingerprint="+expResp.Fingerprint, token, "")
	require.Equal(t, http.StatusOK, recHist.Code)

	var histResp joe.HistoryResponse
	require.NoError(t, json.Unmarshal(recHist.Body.Bytes(), &histResp))
	assert.Equal(t, 2, histResp.Total)
	assert.Len(t, histResp.Entries, 2)

	// Invalid limit -> 400.
	recBadLimit := doJoeRequest(router, http.MethodGet, "/joe/history?limit=abc", token, "")
	assert.Equal(t, http.StatusBadRequest, recBadLimit.Code)

	// Ensure body bytes are valid JSON.
	assert.True(t, json.Valid(bytes.TrimSpace(recHist.Body.Bytes())))
}

func TestRequestContextWithCaller_NormalizesEmailViaOwnerFromEmail(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/joe/history", nil)
	req = req.WithContext(mw.WithUserIdentity(req.Context(), platform.UserIdentity{
		Email: "  Nik Samokhvalov <nik@example.com>  ",
	}))

	ctx, err := requestContextWithCaller(req)
	require.NoError(t, err)

	caller, ok := joe.CallerFromContext(ctx)
	require.True(t, ok)
	assert.Equal(t, "nik@example.com", caller)
}

func TestJoeRoutes_RefuseAUserIdentityWithoutEmail(t *testing.T) {
	const adminToken = "admin-secret"

	s, _, _ := newJoeTestServer(t, adminToken)
	verifier := fakePersonalTokenVerifier{"no-email-token": ""}
	router := mux.NewRouter().StrictSlash(true)
	s.registerJoeRoutes(router, mw.NewAuth(s.verificationToken, verifier))

	rec := doJoeRequest(router, http.MethodPost, "/joe/sessions", adminToken, `{"clone_id":"c-main","user":"alice@example.com"}`)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

	var sess joe.Session
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &sess))

	requests := []struct {
		method string
		path   string
		body   string
	}{
		{method: http.MethodGet, path: "/joe/sessions"},
		{method: http.MethodPost, path: "/joe/sessions", body: `{"clone_id":"c-main"}`},
		{method: http.MethodGet, path: "/joe/sessions/" + sess.ID},
		{method: http.MethodPatch, path: "/joe/sessions/" + sess.ID, body: `{"name":"x"}`},
		{method: http.MethodDelete, path: "/joe/sessions/" + sess.ID},
		{method: http.MethodPost, path: "/joe/explain", body: `{"session_id":"` + sess.ID + `","query":"select 1"}`},
		{method: http.MethodPost, path: "/joe/reset", body: `{"session_id":"` + sess.ID + `"}`},
		{method: http.MethodGet, path: "/joe/history"},
	}

	for _, req := range requests {
		rec := doJoeRequest(router, req.method, req.path, "no-email-token", req.body)
		assert.Equal(t, http.StatusForbidden, rec.Code, "%s %s: %s", req.method, req.path, rec.Body.String())
	}

	rec = doJoeRequest(router, http.MethodGet, "/joe/sessions/"+sess.ID, adminToken, "")
	assert.Equal(t, http.StatusOK, rec.Code, "the session is left as it was")
}

func TestJoeSessionRoutes_RefuseUnknownFields(t *testing.T) {
	const token = "secret-joe-token"

	s, _, _ := newJoeTestServer(t, token)
	router := s.newRouter()

	rec := doJoeRequest(router, http.MethodPost, "/joe/sessions", token, `{"clone_id":"c-main"}`)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

	var sess joe.Session
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &sess))

	testCases := []struct {
		name   string
		method string
		path   string
		body   string
	}{
		{name: "create with a camelCase clone id", method: http.MethodPost, path: "/joe/sessions", body: `{"cloneId":"c-main"}`},
		{name: "branch switch with a camelCase clone id", method: http.MethodPatch, path: "/joe/sessions/" + sess.ID,
			body: `{"branch":"main","cloneId":"c-exp"}`},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			rec := doJoeRequest(router, tc.method, tc.path, token, tc.body)
			assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			assert.Contains(t, rec.Body.String(), `unknown field \"cloneId\"`)

			sessions := s.joeSvc().ListSessions(context.Background(), "")
			require.Len(t, sessions, 1)
			assert.Equal(t, "c-main", sessions[0].CloneID)
		})
	}
}

func TestJoeOpenAPISchemasMatchTheWire(t *testing.T) {
	raw, err := os.ReadFile("../../api/openapi-v5.yaml")
	require.NoError(t, err)

	var doc struct {
		Components struct {
			Schemas map[string]struct {
				Properties map[string]any `yaml:"properties"`
			} `yaml:"schemas"`
		} `yaml:"components"`
	}
	require.NoError(t, yaml.Unmarshal(raw, &doc))

	testCases := []struct {
		schema string
		value  any
	}{
		{schema: "JoeSession", value: joe.Session{}},
		{schema: "CreateJoeSession", value: joe.CreateSessionRequest{}},
		{schema: "UpdateJoeSession", value: joe.UpdateSessionRequest{}},
		{schema: "JoeExplain", value: joe.ExplainRequest{}},
		{schema: "JoePlan", value: joe.PlanRequest{}},
		{schema: "JoeExec", value: joe.ExecRequest{}},
		{schema: "JoeReset", value: joe.ResetRequest{}},
		{schema: "JoeExplainResult", value: joe.ExplainResponse{}},
		{schema: "JoeExplainPass", value: joe.ExplainPass{}},
		{schema: "JoePlanResult", value: joe.PlanResponse{}},
		{schema: "JoeExecResult", value: joe.ExecResponse{}},
		{schema: "JoeResetResult", value: joe.ResetResponse{}},
		{schema: "JoeHistory", value: joe.HistoryResponse{}},
		{schema: "JoeHistoryEntry", value: joe.HistoryEntry{}},
		{schema: "JoePlanSummary", value: joe.PlanSummary{}},
		{schema: "JoePlanNode", value: joe.PlanTreeNode{}},
		{schema: "JoeBufferMetrics", value: joe.BufferMetrics{}},
	}

	for _, tc := range testCases {
		t.Run(tc.schema, func(t *testing.T) {
			schema, ok := doc.Components.Schemas[tc.schema]
			require.True(t, ok, "schema %s missing from openapi-v5.yaml", tc.schema)

			var fields []string

			rt := reflect.TypeOf(tc.value)
			for i := range rt.NumField() {
				fields = append(fields, strings.Split(rt.Field(i).Tag.Get("json"), ",")[0])
			}

			properties := make([]string, 0, len(schema.Properties))
			for name := range schema.Properties {
				properties = append(properties, name)
			}

			assert.ElementsMatch(t, fields, properties)
		})
	}
}

type ownedCloneProvider struct {
	clone      *models.Clone
	restricted bool
}

func (p ownedCloneProvider) CloneUserIsSuperuser(context.Context, string) (bool, error) {
	return !p.restricted, nil
}

func (p ownedCloneProvider) GetClone(string) (*models.Clone, error) {
	return p.clone, nil
}

func (p ownedCloneProvider) ResetClone(string, types.ResetCloneRequest) error {
	return nil
}

func TestNewJoeService_UsesEngineCloneAuthorization(t *testing.T) {
	svc := newJoeService(ownedCloneProvider{clone: &models.Clone{ID: "c-alice", DB: models.Database{OwnerUser: "alice@example.com"}}}, nil)

	identityCtx := func(email string) context.Context {
		req := httptest.NewRequest(http.MethodPost, "/joe/sessions", nil)

		ctx, err := requestContextWithCaller(req.WithContext(mw.WithUserIdentity(req.Context(), platform.UserIdentity{Email: email})))
		require.NoError(t, err)

		return ctx
	}

	t.Run("another user is refused with forbidden", func(t *testing.T) {
		_, err := svc.CreateSession(identityCtx("bob@example.com"), joe.CreateSessionRequest{CloneID: "c-alice"})

		var modelErr *models.Error
		require.ErrorAs(t, err, &modelErr)
		assert.Equal(t, models.ErrCodeForbidden, modelErr.Code)
	})

	t.Run("the owner is allowed", func(t *testing.T) {
		_, err := svc.CreateSession(identityCtx("alice@example.com"), joe.CreateSessionRequest{CloneID: "c-alice"})
		require.NoError(t, err)
	})

	t.Run("the shared token is allowed, as on every other clone route", func(t *testing.T) {
		_, err := svc.CreateSession(context.Background(), joe.CreateSessionRequest{CloneID: "c-alice"})
		require.NoError(t, err)
	})

	t.Run("a clone with a restricted user is refused, even for its owner and the shared token", func(t *testing.T) {
		clone := &models.Clone{ID: "c-restricted", DB: models.Database{OwnerUser: "alice@example.com"}}
		restrictedSvc := newJoeService(ownedCloneProvider{clone: clone, restricted: true}, nil)

		for _, ctx := range []context.Context{identityCtx("alice@example.com"), context.Background()} {
			_, err := restrictedSvc.CreateSession(ctx, joe.CreateSessionRequest{CloneID: "c-restricted"})

			var modelErr *models.Error
			require.ErrorAs(t, err, &modelErr)
			assert.Equal(t, models.ErrCodeForbidden, modelErr.Code)
			assert.Contains(t, modelErr.Message, "restricted user")
		}
	})
}

func TestJoeRoutes_EnforceCloneAuthorization(t *testing.T) {
	const adminToken = "admin-secret"

	verifier := fakePersonalTokenVerifier{"alice-token": "alice@example.com", "bob-token": "bob@example.com"}
	clones := &stubJoeClones{clones: map[string]*models.Clone{
		"c-alice": {ID: "c-alice", Branch: "main", DB: models.Database{OwnerUser: "alice@example.com"}},
	}}

	s := &Server{
		Config:               &srvCfg.Config{VerificationToken: adminToken},
		governancePolicyPath: filepath.Join(t.TempDir(), "governance_policy.json"),
		joeService:           newJoeService(clones, &stubJoeExecutor{}),
	}

	router := mux.NewRouter().StrictSlash(true)
	s.registerJoeRoutes(router, mw.NewAuth(s.verificationToken, verifier))

	requests := []struct {
		path string
		body string
	}{
		{path: "/joe/explain", body: `{"clone_id":"c-alice","query":"select 1"}`},
		{path: "/joe/exec", body: `{"clone_id":"c-alice","query":"select 1"}`},
		{path: "/joe/reset", body: `{"clone_id":"c-alice"}`},
	}

	testCases := []struct {
		name      string
		token     string
		forwarded string
		code      int
	}{
		{name: "the shared token is allowed", token: adminToken, code: http.StatusOK},
		{name: "the owner is allowed", token: "alice-token", code: http.StatusOK},
		{name: "another user is refused", token: "bob-token", code: http.StatusForbidden},
		{name: "the shared token forwarding the owner is allowed", token: adminToken, forwarded: "alice@example.com", code: http.StatusOK},
		{name: "the shared token forwarding another user is refused", token: adminToken, forwarded: "bob@example.com",
			code: http.StatusForbidden},
		{name: "a personal token cannot forward the owner", token: "bob-token", forwarded: "alice@example.com",
			code: http.StatusForbidden},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			var headers [][2]string
			if tc.forwarded != "" {
				headers = append(headers, [2]string{mw.ForwardedUserEmailHeader, tc.forwarded})
			}

			for _, request := range requests {
				rec := doJoeRequest(router, http.MethodPost, request.path, tc.token, request.body, headers...)
				assert.Equal(t, tc.code, rec.Code, "%s: %s", request.path, rec.Body.String())
			}
		})
	}
}

func TestJoeSessionsSurviveARestartAndFollowCloneRemoval(t *testing.T) {
	const token = "tok"

	path := filepath.Join(t.TempDir(), joeSessionsFileName)

	before, _, _ := newJoeTestServer(t, token)
	before.restoreJoeSessions(path)
	beforeRouter := before.newRouter()

	createSession := func(body string) joe.Session {
		rec := doJoeRequest(beforeRouter, http.MethodPost, "/joe/sessions", token, body)
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

		var sess joe.Session
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &sess))

		return sess
	}

	kept := createSession(`{"clone_id":"c-main","name":"kept"}`)
	onLostClone := createSession(`{"clone_id":"c-exp"}`)

	after, clones, _ := newJoeTestServer(t, token)
	after.supabaseStateRoot = t.TempDir()
	delete(clones.clones, "c-exp")
	after.restoreJoeSessions(path)
	afterRouter := after.newRouter()

	rec := doJoeRequest(afterRouter, http.MethodGet, "/joe/sessions/"+kept.ID, token, "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var restored joe.Session
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &restored))
	assert.Equal(t, "kept", restored.Name)
	assert.Equal(t, "c-main", restored.CloneID)
	assert.Equal(t, "main", restored.Branch)

	assert.Equal(t, http.StatusNotFound, doJoeRequest(afterRouter, http.MethodGet, "/joe/sessions/"+onLostClone.ID, token, "").Code)

	gov := after.getGovernance()
	gov.agentMu.Lock()
	gov.cloneAgents["c-main"] = "agent-1"
	gov.agentMu.Unlock()

	after.onCloneDestroyed("c-main")
	assert.Equal(t, http.StatusNotFound, doJoeRequest(afterRouter, http.MethodGet, "/joe/sessions/"+kept.ID, token, "").Code)
	assert.Empty(t, gov.cloneAgent("c-main"))

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.JSONEq(t, `{"version":1,"sessions":[]}`, string(data))
}
