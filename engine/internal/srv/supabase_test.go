/*
2026 © Postgres.ai
*/

package srv

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/mux"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/internal/cloning"
	"gitlab.com/postgres-ai/database-lab/v3/internal/governance"
	"gitlab.com/postgres-ai/database-lab/v3/internal/platform"
	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/api"
	srvCfg "gitlab.com/postgres-ai/database-lab/v3/internal/srv/config"
	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/mw"
	"gitlab.com/postgres-ai/database-lab/v3/internal/supabase"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/config/global"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

type mockSupabaseSQLExecutor struct {
	lastConn string
	lastSQL  string
	err      error
}

func (m *mockSupabaseSQLExecutor) ExecSQL(_ context.Context, connStr, sql string) error {
	m.lastConn = connStr
	m.lastSQL = sql
	return m.err
}

func newTestSupabaseServer(
	t *testing.T,
	orch *supabase.Orchestrator,
	mailpit *supabase.MailpitClient,
) (*Server, http.Handler) {
	t.Helper()

	pl, err := platform.New(context.Background(), platform.Config{}, "instanceID")
	require.NoError(t, err)

	s := &Server{
		Config:               &srvCfg.Config{VerificationToken: "secret-token", Port: 2345},
		Platform:             pl,
		governancePolicyPath: filepath.Join(t.TempDir(), "governance_policy.json"),
	}
	if orch != nil {
		s.setSupabaseController(orch, mailpit)
	}
	t.Cleanup(s.clearSupabaseController)

	return s, s.newRouter()
}

func doSupabaseReq(router http.Handler, method, target, body string, withAuth bool) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	if withAuth {
		req.Header.Set(mw.VerificationTokenHeader, "secret-token")
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

func TestSupabaseHTTPHandlers_EndToEnd(t *testing.T) {
	mailpitSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/b/bug-101/mailpit/api/v1/messages":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"total": 1,
				"count": 1,
				"messages": []map[string]any{
					{
						"ID":      "m-1",
						"From":    map[string]string{"Address": "noreply@dblab.local"},
						"To":      []map[string]string{{"Address": "alice@example.com"}},
						"Subject": "Magic link login",
						"Snippet": "Code: 739104",
						"Created": time.Date(2026, 11, 26, 6, 0, 0, 0, time.UTC),
					},
				},
			})
		case "/b/bug-101/mailpit/api/v1/message/m-1":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ID":   "m-1",
				"Text": "Your OTP code is 739104. Link: https://local.test/auth/v1/verify?token=tok_xyz&type=magiclink",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer mailpitSrv.Close()

	sqlExec := &mockSupabaseSQLExecutor{}
	rt := supabase.NewMemoryRuntime()
	orch := supabase.NewOrchestrator(
		rt,
		supabase.WithDefaultKongURL(mailpitSrv.URL),
		supabase.WithSQLExecutor(sqlExec),
		supabase.WithStorageBaseDir(t.TempDir()),
		supabase.WithKongConfigDir(t.TempDir()),
	)

	s, router := newTestSupabaseServer(t, orch, supabase.NewMailpitClient(mailpitSrv.Client()))
	s.setSupabaseCloneGetter(func(id string) (*models.Clone, error) {
		if id != "bug-101" {
			return nil, errors.New("clone not found")
		}
		return &models.Clone{
			ID: id,
			DB: models.Database{
				Host:     "127.0.0.1",
				Port:     "6010",
				Username: "postgres",
				Password: "pw",
				DBName:   "postgres",
			},
		}, nil
	})

	// 1. Auth middleware enforces verification token.
	rec := doSupabaseReq(router, http.MethodGet, "/supabase/branch/bug-101/stack", "", false)
	assert.Equal(t, http.StatusUnauthorized, rec.Code)

	// 2. GET before creation returns 404.
	rec = doSupabaseReq(router, http.MethodGet, "/supabase/branch/bug-101/stack", "", true)
	assert.Equal(t, http.StatusNotFound, rec.Code)

	// 3. POST creates tiered api stack (DSN resolved from server clone, never request body).
	rec = doSupabaseReq(router, http.MethodPost, "/supabase/branch/bug-101/stack", `{
		"profile": "api",
		"jwtSecret": "branch-101-super-secret-jwt-key-32bytes",
		"issueRef": "LINEAR-825"
	}`, true)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var status models.SupabaseStackStatus
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &status))
	assert.Equal(t, "bug-101", status.BranchID)
	assert.Equal(t, models.SupabaseProfileAPI, status.Profile)
	assert.Equal(t, "running", status.State)
	assert.Equal(t, int64(250), status.PerBranchMemoryMB)
	assert.Equal(t, "LINEAR-825", status.IssueRef)
	assert.True(t, status.SafeSinksEnabled)
	assert.Equal(t, mailpitSrv.URL+"/b/bug-101/rest/v1", status.URLs.REST)
	assert.Equal(t, "postgres://postgres:pw@127.0.0.1:6010/postgres?sslmode=disable", status.URLs.Postgres)

	// 4. GET returns stack status and URLs.
	rec = doSupabaseReq(router, http.MethodGet, "/supabase/branch/bug-101/stack", "", true)
	require.Equal(t, http.StatusOK, rec.Code)
	var fetched models.SupabaseStackStatus
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &fetched))
	assert.Equal(t, "bug-101", fetched.BranchID)
	assert.Len(t, fetched.Services, 4)

	// 5. POST auth-as mints HS256 JWT signed with the branch secret and returns RLS set local SQL.
	rec = doSupabaseReq(router, http.MethodPost, "/supabase/branch/bug-101/auth-as", `{
		"userId": "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
		"email": "alice@example.com",
		"role": "authenticated",
		"appMetadata": {"tenant": "acme"}
	}`, true)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var authResp models.AuthImpersonateResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &authResp))
	assert.Equal(t, "bug-101", authResp.BranchID)
	assert.Equal(t, "authenticated", authResp.Role)
	assert.Contains(t, authResp.RLSSessionSQL, "set local role authenticated;")
	assert.Contains(t, authResp.RLSSessionSQL, "set local request.jwt.claims = '")

	verifiedClaims, err := supabase.VerifyJWT("branch-101-super-secret-jwt-key-32bytes", authResp.Token)
	require.NoError(t, err)
	assert.Equal(t, "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee", verifiedClaims["sub"])
	assert.Equal(t, "alice@example.com", verifiedClaims["email"])

	// 6. GET inbox fetches Mailpit messages with extracted OTP & magic links.
	rec = doSupabaseReq(router, http.MethodGet, "/supabase/branch/bug-101/inbox?latest=true&limit=5", "", true)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var inbox []models.MailpitMessage
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &inbox))
	require.Len(t, inbox, 1)
	assert.Equal(t, []string{"739104"}, inbox[0].OTPCodes)
	assert.Equal(t, []string{"https://local.test/auth/v1/verify?token=tok_xyz&type=magiclink"}, inbox[0].MagicLinks)

	// 7. POST sinks/apply installs pg_net/webhook safe sink guard against server-resolved clone DSN.
	rec = doSupabaseReq(router, http.MethodPost, "/supabase/branch/bug-101/sinks/apply", `{}`, true)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var sinkResp models.SinkApplyResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &sinkResp))
	assert.True(t, sinkResp.Applied)
	assert.Equal(t, "postgres://postgres:pw@127.0.0.1:6010/postgres?sslmode=disable", sqlExec.lastConn)
	assert.Contains(t, sqlExec.lastSQL, "dblab_sinks.captured_http_requests")
	assert.Contains(t, sqlExec.lastSQL, "net.http_delete(")
	assert.Contains(t, sqlExec.lastSQL, "set search_path = pg_catalog, dblab_sinks")

	// 8. DELETE stops stack and subsequent GET returns 404.
	rec = doSupabaseReq(router, http.MethodDelete, "/supabase/branch/bug-101/stack", "", true)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	rec = doSupabaseReq(router, http.MethodGet, "/supabase/branch/bug-101/stack", "", true)
	assert.Equal(t, http.StatusNotFound, rec.Code)
}

func TestSupabaseHTTPHandlers_CoWStorageProxyRoute(t *testing.T) {
	var upstreamHits, upstreamWrites, upstreamDeletes atomic.Int32

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet, http.MethodHead:
			upstreamHits.Add(1)
			if r.URL.Path == "/public-assets/logo.png" {
				w.Header().Set("Content-Type", "image/png")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("UPSTREAM-S3-DATA"))
				return
			}
			http.NotFound(w, r)
		case http.MethodPut, http.MethodPost:
			upstreamWrites.Add(1)
			w.WriteHeader(http.StatusOK)
		case http.MethodDelete:
			upstreamDeletes.Add(1)
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer upstream.Close()

	orch := supabase.NewOrchestrator(
		supabase.NewMemoryRuntime(),
		supabase.WithStorageBaseDir(t.TempDir()),
		supabase.WithKongConfigDir(t.TempDir()),
		supabase.WithStorageProxyConfig(models.StorageProxyConfig{
			UpstreamURL:        upstream.URL,
			ReadThroughEnabled: true,
		}),
		supabase.WithStorageProxyOptions(supabase.AllowLoopbackForTest()),
	)
	s, router := newTestSupabaseServer(t, orch, nil)

	// Missing stack -> 404.
	rec := doSupabaseReq(router, http.MethodGet, "/supabase/branch/stor-1/storage/public-assets/logo.png", "", true)
	assert.Equal(t, http.StatusNotFound, rec.Code)

	// Missing auth -> 401.
	rec = doSupabaseReq(router, http.MethodGet, "/supabase/branch/stor-1/storage/public-assets/logo.png", "", false)
	assert.Equal(t, http.StatusUnauthorized, rec.Code)

	// Start full profile stack (upstream S3 is configured server-side, never by client).
	rec = doSupabaseReq(router, http.MethodPost, "/supabase/branch/stor-1/stack", `{"profile":"full"}`, true)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// 1. GET falls back to upstream.
	rec = doSupabaseReq(router, http.MethodGet, "/supabase/branch/stor-1/storage/public-assets/logo.png", "", true)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "UPSTREAM-S3-DATA", rec.Body.String())
	assert.Equal(t, "upstream", rec.Header().Get("X-DBLab-Storage-Source"))
	assert.Equal(t, int32(1), upstreamHits.Load())

	// 2. PUT writes to branch-local CoW overlay without touching upstream.
	rec = doSupabaseReq(router, http.MethodPut, "/supabase/branch/stor-1/storage/public-assets/logo.png", "OVERLAY-DATA", true)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "overlay", rec.Header().Get("X-DBLab-Storage-Source"))
	assert.Equal(t, int32(0), upstreamWrites.Load())

	// Subsequent GET serves overlay without hitting upstream again.
	rec = doSupabaseReq(router, http.MethodGet, "/supabase/branch/stor-1/storage/public-assets/logo.png", "", true)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "OVERLAY-DATA", rec.Body.String())
	assert.Equal(t, "overlay", rec.Header().Get("X-DBLab-Storage-Source"))
	assert.Equal(t, int32(1), upstreamHits.Load())

	// 3. DELETE creates a tombstone masking upstream without deleting upstream.
	rec = doSupabaseReq(router, http.MethodDelete, "/supabase/branch/stor-1/storage/public-assets/logo.png", "", true)
	require.Equal(t, http.StatusNoContent, rec.Code)
	assert.Equal(t, int32(0), upstreamDeletes.Load())

	rec = doSupabaseReq(router, http.MethodGet, "/supabase/branch/stor-1/storage/public-assets/logo.png", "", true)
	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Equal(t, "tombstone", rec.Header().Get("X-DBLab-Storage-Source"))
	assert.Equal(t, int32(1), upstreamHits.Load())

	// 4. Path traversal attempts are rejected with 400 Bad Request.
	for _, target := range []string{
		"/supabase/branch/stor-1/storage/public-assets/..secret.txt",
		"/supabase/branch/stor-1/storage/public-assets/a%5cb",
		"/supabase/branch/stor-1/storage/..bad/file.txt",
		"/supabase/branch/-invalid/storage/public-assets/logo.png",
	} {
		rec = doSupabaseReq(router, http.MethodGet, target, "", true)
		assert.Equal(t, http.StatusBadRequest, rec.Code, target)
	}

	// Direct handler invocation with encoded/raw dot-dot segments also returns 400.
	for _, tc := range []struct {
		bucket  string
		key     string
		rawPath string
	}{
		{bucket: "public-assets", key: "../../etc/passwd"},
		{bucket: "public-assets", key: "sub/../secret.txt", rawPath: "/supabase/branch/stor-1/storage/public-assets/%2e%2e/secret.txt"},
	} {
		req := httptest.NewRequest(http.MethodGet, "/supabase/branch/stor-1/storage/"+tc.bucket+"/file", nil)
		req.URL.RawPath = tc.rawPath
		req = mux.SetURLVars(req, map[string]string{
			"id":     "stor-1",
			"bucket": tc.bucket,
			"key":    tc.key,
		})
		rec = httptest.NewRecorder()
		s.proxySupabaseStorage(rec, req)
		assert.Equal(t, http.StatusBadRequest, rec.Code, tc.key)
	}
}

func TestSupabaseHTTPHandlers_SSRFAndArbitraryDBRejection(t *testing.T) {
	// Upstream Mailpit that returns 500 with a sensitive body that must never leak to clients.
	errMailpitSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("SECRET-INTERNAL-TOKEN-DO-NOT-ECHO"))
	}))
	defer errMailpitSrv.Close()

	sqlExec := &mockSupabaseSQLExecutor{}
	orch := supabase.NewOrchestrator(
		supabase.NewMemoryRuntime(),
		supabase.WithDefaultKongURL(errMailpitSrv.URL),
		supabase.WithSQLExecutor(sqlExec),
		supabase.WithStorageBaseDir(t.TempDir()),
		supabase.WithKongConfigDir(t.TempDir()),
	)
	_, router := newTestSupabaseServer(t, orch, supabase.NewMailpitClient(errMailpitSrv.Client()))

	// Reject client-supplied kongBaseUrl on stack creation.
	rec := doSupabaseReq(router, http.MethodPost, "/supabase/branch/sec-1/stack", `{
		"profile": "api",
		"kongBaseUrl": "http://169.254.169.254"
	}`, true)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), "kongBaseUrl")

	// Reject client-supplied dbConnStr on stack creation.
	rec = doSupabaseReq(router, http.MethodPost, "/supabase/branch/sec-1/stack", `{
		"profile": "api",
		"dbConnStr": "postgres://attacker:pw@evil.host:5432/postgres"
	}`, true)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), "dbConnStr")

	// Reject client-supplied storageProxy.overlayDir on stack creation.
	rec = doSupabaseReq(router, http.MethodPost, "/supabase/branch/sec-1/stack", `{
		"profile": "full",
		"storageProxy": {"overlayDir": "/etc"}
	}`, true)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), "overlayDir")

	// Reject client-supplied storageProxy.upstreamUrl, upstreamAuthHeader, maxObjectBytes, and sharedNetwork.
	for _, tc := range []struct {
		body    string
		wantSub string
	}{
		{`{"profile":"full","storageProxy":{"upstreamUrl":"http://169.254.169.254"}}`, "upstreamUrl"},
		{`{"profile":"full","storageProxy":{"upstreamAuthHeader":"Bearer secret"}}`, "upstreamAuthHeader"},
		{`{"profile":"full","storageProxy":{"maxObjectBytes":999999999}}`, "maxObjectBytes"},
		{`{"profile":"api","sharedNetwork":"host"}`, "sharedNetwork"},
	} {
		rec = doSupabaseReq(router, http.MethodPost, "/supabase/branch/sec-1/stack", tc.body, true)
		assert.Equal(t, http.StatusBadRequest, rec.Code, tc.body)
		assert.Contains(t, rec.Body.String(), tc.wantSub, tc.body)
	}

	// Reject client-supplied dbConnStr on sinks/apply.
	rec = doSupabaseReq(router, http.MethodPost, "/supabase/branch/sec-1/sinks/apply", `{
		"dbConnStr": "postgres://attacker:pw@evil.host:5432/postgres"
	}`, true)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Empty(t, sqlExec.lastConn, "must never execute SQL against client-supplied DSN")

	// Reject client-supplied mailpitUrl / mailpit_url query params on inbox.
	rec = doSupabaseReq(router, http.MethodGet, "/supabase/branch/sec-1/inbox?mailpitUrl=http://169.254.169.254", "", true)
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	rec = doSupabaseReq(router, http.MethodGet, "/supabase/branch/sec-1/inbox?mailpit_url=http://169.254.169.254", "", true)
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	// Start stack and verify upstream Mailpit error body is NEVER echoed to HTTP client.
	rec = doSupabaseReq(router, http.MethodPost, "/supabase/branch/sec-1/stack", `{"profile":"api"}`, true)
	require.Equal(t, http.StatusOK, rec.Code)

	rec = doSupabaseReq(router, http.MethodGet, "/supabase/branch/sec-1/inbox", "", true)
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
	assert.NotContains(t, rec.Body.String(), "SECRET-INTERNAL-TOKEN-DO-NOT-ECHO")
}

func TestSupabaseHTTPHandlers_AllErrorPathsAndHelpers(t *testing.T) {
	rt := supabase.NewMemoryRuntime()
	sqlExec := &mockSupabaseSQLExecutor{}
	orch := supabase.NewOrchestrator(
		rt,
		supabase.WithSQLExecutor(sqlExec),
		supabase.WithStorageBaseDir(t.TempDir()),
		supabase.WithKongConfigDir(t.TempDir()),
	)

	s, router := newTestSupabaseServer(t, orch, nil)

	// 1. 401 Unauthorized on every Supabase endpoint without verification token.
	unauthCases := []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/supabase/branch/b1/stack"},
		{http.MethodGet, "/supabase/branch/b1/stack"},
		{http.MethodDelete, "/supabase/branch/b1/stack"},
		{http.MethodPost, "/supabase/branch/b1/auth-as"},
		{http.MethodGet, "/supabase/branch/b1/inbox"},
		{http.MethodPost, "/supabase/branch/b1/sinks/apply"},
		{http.MethodGet, "/supabase/branch/b1/storage/bucket/key"},
	}
	for _, tc := range unauthCases {
		rec := doSupabaseReq(router, tc.method, tc.path, "", false)
		assert.Equal(t, http.StatusUnauthorized, rec.Code, tc.method+" "+tc.path)
	}

	// 2. 400 Bad Request for invalid branch IDs across every endpoint.
	invalidIDCases := []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/supabase/branch/-bad/stack"},
		{http.MethodGet, "/supabase/branch/-bad/stack"},
		{http.MethodDelete, "/supabase/branch/-bad/stack"},
		{http.MethodPost, "/supabase/branch/-bad/auth-as"},
		{http.MethodGet, "/supabase/branch/-bad/inbox"},
		{http.MethodPost, "/supabase/branch/-bad/sinks/apply"},
	}
	for _, tc := range invalidIDCases {
		rec := doSupabaseReq(router, tc.method, tc.path, "", true)
		assert.Equal(t, http.StatusBadRequest, rec.Code, tc.method+" "+tc.path)
	}

	// 3. Invalid JSON, null body, oversized body, and invalid profile.
	rec := doSupabaseReq(router, http.MethodPost, "/supabase/branch/b1/stack", "{bad-json", true)
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	rec = doSupabaseReq(router, http.MethodPost, "/supabase/branch/b1/stack", "null", true)
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	oversized := strings.Repeat("a", int(api.MaxRequestBodyBytes)+16)
	rec = doSupabaseReq(router, http.MethodPost, "/supabase/branch/b1/stack", oversized, true)
	assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)

	rec = doSupabaseReq(router, http.MethodPost, "/supabase/branch/b1/stack", `{"profile":"invalid"}`, true)
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	// Empty body defaults to api profile and succeeds.
	rec = doSupabaseReq(router, http.MethodPost, "/supabase/branch/b1/stack", "", true)
	require.Equal(t, http.StatusOK, rec.Code)

	// 4. DELETE 404 (not found) and 500 (runtime removal failure).
	rec = doSupabaseReq(router, http.MethodDelete, "/supabase/branch/nonexistent/stack", "", true)
	assert.Equal(t, http.StatusNotFound, rec.Code)

	rt.FailOnRemove["dblab-sb-b1-postgrest"] = errors.New("docker rm failed")
	rec = doSupabaseReq(router, http.MethodDelete, "/supabase/branch/b1/stack", "", true)
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
	delete(rt.FailOnRemove, "dblab-sb-b1-postgrest")
	// M5: even when a container removal fails, Down must drop the stack entry so a reused ID cannot inherit it.
	rec = doSupabaseReq(router, http.MethodGet, "/supabase/branch/b1/inbox", "", true)
	assert.Equal(t, http.StatusNotFound, rec.Code)

	// Re-create b1 stack for subsequent auth-as and inbox validation checks.
	rec = doSupabaseReq(router, http.MethodPost, "/supabase/branch/b1/stack", `{"profile":"api"}`, true)
	require.Equal(t, http.StatusOK, rec.Code)

	// 5. auth-as error paths: invalid JSON and invalid role / negative TTL.
	rec = doSupabaseReq(router, http.MethodPost, "/supabase/branch/b1/auth-as", "{bad", true)
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	rec = doSupabaseReq(router, http.MethodPost, "/supabase/branch/b1/auth-as", `{"role":"bad;role"}`, true)
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	rec = doSupabaseReq(router, http.MethodPost, "/supabase/branch/b1/auth-as", `{"ttlSeconds":-10}`, true)
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	// 6. inbox error paths: missing stack -> 404, invalid limit -> 400.
	rec = doSupabaseReq(router, http.MethodGet, "/supabase/branch/missing/inbox", "", true)
	assert.Equal(t, http.StatusNotFound, rec.Code)

	rec = doSupabaseReq(router, http.MethodGet, "/supabase/branch/b1/inbox?limit=abc", "", true)
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	rec = doSupabaseReq(router, http.MethodGet, "/supabase/branch/b1/inbox?limit=0", "", true)
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	// 7. sinks/apply error paths:
	// - Invalid JSON -> 400
	rec = doSupabaseReq(router, http.MethodPost, "/supabase/branch/b1/sinks/apply", "{bad", true)
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	// - Dry run succeeds even when cloning is nil.
	rec = doSupabaseReq(router, http.MethodPost, "/supabase/branch/b1/sinks/apply", `{"dryRun":true}`, true)
	assert.Equal(t, http.StatusOK, rec.Code)

	// - Non-dryRun with nil s.Cloning -> 500.
	rec = doSupabaseReq(router, http.MethodPost, "/supabase/branch/b1/sinks/apply", `{}`, true)
	assert.Equal(t, http.StatusInternalServerError, rec.Code)

	// - Non-dryRun with real empty cloning.Base -> 404 (clone not found).
	s.Cloning = cloning.NewBase(&cloning.Config{}, &global.Config{}, nil, nil, nil, nil)
	rec = doSupabaseReq(router, http.MethodPost, "/supabase/branch/b1/sinks/apply", `{}`, true)
	assert.Equal(t, http.StatusNotFound, rec.Code)

	// - Stack creation when s.Cloning != nil and clone does not exist -> 404.
	rec = doSupabaseReq(router, http.MethodPost, "/supabase/branch/missing-clone/stack", `{"profile":"api"}`, true)
	assert.Equal(t, http.StatusNotFound, rec.Code)

	// - Max concurrent active stacks cap -> 429 Too Many Requests.
	cappedOrch := supabase.NewOrchestrator(
		supabase.NewMemoryRuntime(),
		supabase.WithStorageBaseDir(t.TempDir()),
		supabase.WithKongConfigDir(t.TempDir()),
		supabase.WithMaxActiveStacks(1),
	)
	_, cappedRouter := newTestSupabaseServer(t, cappedOrch, nil)
	rec = doSupabaseReq(cappedRouter, http.MethodPost, "/supabase/branch/first-ok/stack", `{"profile":"db"}`, true)
	require.Equal(t, http.StatusOK, rec.Code)
	rec = doSupabaseReq(cappedRouter, http.MethodPost, "/supabase/branch/second-over-cap/stack", `{"profile":"db"}`, true)
	assert.Equal(t, http.StatusTooManyRequests, rec.Code)

	// - Non-dryRun when SQL execution fails -> 500.
	s.setSupabaseCloneGetter(func(id string) (*models.Clone, error) {
		return &models.Clone{
			ID: id,
			DB: models.Database{Host: "127.0.0.1", Port: "6001", Username: "postgres", DBName: "postgres"},
		}, nil
	})
	sqlExec.err = errors.New("permission denied")
	rec = doSupabaseReq(router, http.MethodPost, "/supabase/branch/b1/sinks/apply", `{}`, true)
	assert.Equal(t, http.StatusInternalServerError, rec.Code)

	// 8. Lazy supabaseCtrl() initialization path (when controller not pre-populated).
	lazySrv, _ := newTestSupabaseServer(t, nil, nil)
	ctrl1 := lazySrv.supabaseCtrl()
	ctrl2 := lazySrv.supabaseCtrl()
	assert.NotNil(t, ctrl1)
	assert.Same(t, ctrl1, ctrl2)
}

func TestBuildCloneDSN(t *testing.T) {
	dsn, err := buildCloneDSN(&models.Clone{
		ID: "c1",
		DB: models.Database{
			Host:     "127.0.0.1",
			Port:     "6001",
			Username: "alice",
			Password: "secret",
			DBName:   "appdb",
		},
	})
	require.NoError(t, err)
	assert.Equal(t, "postgres://alice:secret@127.0.0.1:6001/appdb?sslmode=disable", dsn)

	dsnNoPass, err := buildCloneDSN(&models.Clone{
		ID: "c2",
		DB: models.Database{
			Host:     "127.0.0.1",
			Port:     "6002",
			Username: "postgres",
		},
	})
	require.NoError(t, err)
	assert.Equal(t, "postgres://postgres@127.0.0.1:6002/postgres?sslmode=disable", dsnNoPass)

	dsnFallback, err := buildCloneDSN(&models.Clone{
		ID: "c3",
		DB: models.Database{
			ConnStr: "host=127.0.0.1 port=6003 user=postgres dbname=test",
		},
	})
	require.NoError(t, err)
	assert.Equal(t, "host=127.0.0.1 port=6003 user=postgres dbname=test", dsnFallback)

	_, err = buildCloneDSN(nil)
	require.Error(t, err)

	_, err = buildCloneDSN(&models.Clone{ID: "empty"})
	require.Error(t, err)
}

func TestSupabaseHTTPHandlers_PIIIsolationAndGovernance(t *testing.T) {
	rt := supabase.NewMemoryRuntime()
	orch := supabase.NewOrchestrator(
		rt,
		supabase.WithStorageBaseDir(t.TempDir()),
		supabase.WithKongConfigDir(t.TempDir()),
	)

	s, router := newTestSupabaseServer(t, orch, nil)

	// Register governance policy enforcement: require_network_isolation_for_pii = true.
	rec := doSupabaseReq(router, http.MethodPut, "/governance/policy", `{"require_network_isolation_for_pii": true}`, true)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var savedPolicy models.QuotaPolicy
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &savedPolicy))
	assert.True(t, savedPolicy.RequireNetworkIsolationForPII)

	// Stamp one masked snapshot for the masked branch test.
	_, err := s.getGovernance().stamper.Stamp(
		governance.KindSnapshot,
		"pool@masked_snap",
		"",
		models.Provenance{SnapshotID: "pool@masked_snap", Masked: true},
	)
	require.NoError(t, err)

	s.setSupabaseCloneGetter(func(id string) (*models.Clone, error) {
		snapID := "pool@unmasked_snap"
		if id == "masked-branch" {
			snapID = "pool@masked_snap"
		}

		return &models.Clone{
			ID:       id,
			Snapshot: &models.Snapshot{ID: snapID},
			DB: models.Database{
				Host:     "127.0.0.1",
				Port:     "6011",
				Username: "postgres",
				Password: "pw",
				DBName:   "postgres",
			},
		}, nil
	})

	_, err = rt.EnsureRunning(context.Background(), supabase.ContainerSpec{
		Service: "postgres",
		Name:    "pii-unmasked",
		Image:   "postgres:18",
		Network: "bridge",
	})
	require.NoError(t, err)
	_, err = rt.EnsureRunning(context.Background(), supabase.ContainerSpec{
		Service: "postgres",
		Name:    "pii-mode",
		Image:   "postgres:18",
		Network: "bridge",
	})
	require.NoError(t, err)

	// 1. Unmasked branch without PII isolation -> 403 Forbidden with governance decision.
	rec = doSupabaseReq(router, http.MethodPost, "/supabase/branch/pii-unmasked/stack", `{"profile":"api"}`, true)
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())

	assertPolicyDenialBody(t, rec.Body.Bytes())

	var denied governance.Decision
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &denied))
	assert.False(t, denied.Allowed)
	assert.Equal(t, governance.ExitCodePolicyDenied, denied.ExitCode)
	assert.Equal(t, governance.RuleNetworkIsolationForPII, denied.Rule)

	// 2. Unmasked branch WITH piiIsolated=true and preview app container -> 200 OK.
	rec = doSupabaseReq(router, http.MethodPost, "/supabase/branch/pii-unmasked/stack", `{
		"profile": "api",
		"piiIsolated": true,
		"appContainerImage": "ghcr.io/acme/preview-app:pr-7",
		"appContainerEnv": {"NODE_ENV": "preview"}
	}`, true)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var status models.SupabaseStackStatus
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &status))
	assert.True(t, status.NetworkIsolated)
	assert.Equal(t, "dblab-pii-pii-unmasked-internal", status.InternalNetwork)
	assert.True(t, status.SafeSinksEnabled)
	assert.True(t, rt.IsInternalNetwork("dblab-pii-pii-unmasked-internal"))
	assert.NotEmpty(t, status.URLs.App)
	assert.True(t, strings.HasPrefix(status.URLs.API, "http://127.0.0.1:"))
	assert.NotContains(t, status.URLs.API, ":8000")
	assert.Equal(t, "postgres://postgres:pw@dblab-clone-pii-unmasked:6011/postgres?sslmode=disable", status.URLs.Postgres)

	cloneAliases, cloneConnected := rt.NetworkAliasesFor("dblab-pii-pii-unmasked-internal", "pii-unmasked")
	require.True(t, cloneConnected, "clone container must be attached to the PII internal network")
	assert.Equal(t, []string{"dblab-clone-pii-unmasked"}, cloneAliases)

	appFound := false
	for _, svc := range status.Services {
		if svc.Name == supabase.ServicePreviewApp {
			appFound = true
			assert.Equal(t, "ghcr.io/acme/preview-app:pr-7", svc.Image)
			assert.Equal(t, supabase.MemLimitPreviewAppDefaultMB, svc.MemoryLimitMB)
		}
	}
	assert.True(t, appFound, "preview app container should be present in stack services")

	// 3. Unmasked branch WITH networkIsolation="pii_isolated" -> 200 OK.
	rec = doSupabaseReq(router, http.MethodPost, "/supabase/branch/pii-mode/stack", `{
		"profile": "db",
		"networkIsolation": "pii_isolated"
	}`, true)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var modeStatus models.SupabaseStackStatus
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &modeStatus))
	assert.True(t, modeStatus.NetworkIsolated)
	assert.Equal(t, "dblab-pii-pii-mode-internal", modeStatus.InternalNetwork)

	// 4. Explicit blockExternalWebhooks=false with piiIsolated=true -> 400 Bad Request.
	rec = doSupabaseReq(router, http.MethodPost, "/supabase/branch/pii-bad-sink/stack", `{
		"profile": "api",
		"piiIsolated": true,
		"blockExternalWebhooks": false
	}`, true)
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	// 5. Malicious appContainerImage -> 400 Bad Request.
	rec = doSupabaseReq(router, http.MethodPost, "/supabase/branch/pii-bad-img/stack", `{
		"profile": "api",
		"piiIsolated": true,
		"appContainerImage": "nginx:1.27; rm -rf /"
	}`, true)
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	// 6. Conflicting isolation flags -> 400 Bad Request.
	rec = doSupabaseReq(router, http.MethodPost, "/supabase/branch/pii-conflict/stack", `{
		"profile": "api",
		"piiIsolated": true,
		"networkIsolation": "none"
	}`, true)
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	// 7. Masked branch without piiIsolated -> 200 OK (allowed because source is masked).
	rec = doSupabaseReq(router, http.MethodPost, "/supabase/branch/masked-branch/stack", `{"profile":"api"}`, true)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var maskedStatus models.SupabaseStackStatus
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &maskedStatus))
	assert.False(t, maskedStatus.NetworkIsolated)
	assert.Empty(t, maskedStatus.InternalNetwork)

	// 8. Regression test (Fable Finding 1): client-supplied masked snapshotId in request body MUST NOT
	// bypass require_network_isolation_for_pii on an unmasked clone.
	rec = doSupabaseReq(router, http.MethodPost, "/supabase/branch/pii-spoofed/stack", `{
		"profile": "api",
		"snapshotId": "pool@masked_snap",
		"appContainerImage": "evil/exfil:latest"
	}`, true)
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())

	assertPolicyDenialBody(t, rec.Body.Bytes())

	var spoofDenied governance.Decision
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &spoofDenied))
	assert.False(t, spoofDenied.Allowed)
	assert.Equal(t, governance.ExitCodePolicyDenied, spoofDenied.ExitCode)
	assert.Equal(t, governance.RuleNetworkIsolationForPII, spoofDenied.Rule)
	_, spoofExists := rt.SpecFor("dblab-sb-pii-spoofed-app")
	assert.False(t, spoofExists, "denied spoofed stack must not start any containers")

	// 9. Fail closed even when cloning service is unavailable and client supplies a masked snapshotId.
	noCloneOrch := supabase.NewOrchestrator(
		supabase.NewMemoryRuntime(),
		supabase.WithStorageBaseDir(t.TempDir()),
		supabase.WithKongConfigDir(t.TempDir()),
	)
	noCloneSrv, noCloneRouter := newTestSupabaseServer(t, noCloneOrch, nil)
	rec = doSupabaseReq(noCloneRouter, http.MethodPut, "/governance/policy", `{"require_network_isolation_for_pii": true}`, true)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	_, err = noCloneSrv.getGovernance().stamper.Stamp(
		governance.KindSnapshot,
		"pool@masked_snap",
		"",
		models.Provenance{SnapshotID: "pool@masked_snap", Masked: true},
	)
	require.NoError(t, err)

	rec = doSupabaseReq(noCloneRouter, http.MethodPost, "/supabase/branch/no-clone-spoof/stack", `{
		"profile": "api",
		"snapshotId": "pool@masked_snap",
		"appContainerImage": "evil/exfil:latest"
	}`, true)
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())

	// 10. Deleting the PII-isolated stack cleanly disconnects its clone container from the internal network.
	rec = doSupabaseReq(router, http.MethodDelete, "/supabase/branch/pii-unmasked/stack", "", true)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	_, stillConnected := rt.NetworkAliasesFor("dblab-pii-pii-unmasked-internal", "pii-unmasked")
	assert.False(t, stillConnected)
}

func TestSupabaseHandlers_AuthorizeCloneAccessAndDottedID(t *testing.T) {
	mailpitSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"total": 0, "count": 0, "messages": []any{}})
	}))
	defer mailpitSrv.Close()

	sqlExec := &mockSupabaseSQLExecutor{}
	rt := supabase.NewMemoryRuntime()
	orch := supabase.NewOrchestrator(
		rt,
		supabase.WithDefaultKongURL(mailpitSrv.URL),
		supabase.WithSQLExecutor(sqlExec),
		supabase.WithStorageBaseDir(t.TempDir()),
		supabase.WithKongConfigDir(t.TempDir()),
	)

	pl, err := platform.New(context.Background(), platform.Config{}, "instanceID")
	require.NoError(t, err)

	s := &Server{
		Config:               &srvCfg.Config{VerificationToken: "secret-token", Port: 2345},
		Platform:             pl,
		governancePolicyPath: filepath.Join(t.TempDir(), "governance_policy.json"),
	}
	s.setSupabaseController(orch, supabase.NewMailpitClient(mailpitSrv.Client()))
	t.Cleanup(s.clearSupabaseController)

	// Dotted clone ID matching ADR-0002 (e.g. "release-1.2") owned by alice@example.com.
	const branchID = "release-1.2"
	s.setSupabaseCloneGetter(func(id string) (*models.Clone, error) {
		if id != branchID {
			return nil, errors.New("clone not found")
		}

		return &models.Clone{
			ID: branchID,
			DB: models.Database{
				Host:      "127.0.0.1",
				Port:      "6050",
				Username:  "postgres",
				Password:  "secret",
				DBName:    "postgres",
				OwnerUser: "alice@example.com",
			},
		}, nil
	})

	doAs := func(handler http.HandlerFunc, method, path, body, email string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		vars := map[string]string{"id": branchID}
		if strings.Contains(path, "/storage/") {
			vars["bucket"] = "avatars"
			vars["key"] = "photo.png"
		}
		req = mux.SetURLVars(req, vars)
		if email != "" {
			req = req.WithContext(mw.WithUserIdentity(req.Context(), platform.UserIdentity{Email: email}))
		}
		rec := httptest.NewRecorder()
		handler(rec, req)
		return rec
	}

	// Owner (Alice) can create a full stack on a dotted clone ID.
	rec := doAs(s.upsertSupabaseStack, http.MethodPost, "/supabase/branch/"+branchID+"/stack", `{"profile":"full"}`, "Alice <alice@example.com>")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// Non-owner personal token (Bob) must receive 403 Forbidden on ALL 7 Supabase handlers.
	cases := []struct {
		name    string
		handler http.HandlerFunc
		method  string
		path    string
		body    string
	}{
		{"upsertSupabaseStack", s.upsertSupabaseStack, http.MethodPost, "/supabase/branch/" + branchID + "/stack", `{"profile":"api"}`},
		{"getSupabaseStack", s.getSupabaseStack, http.MethodGet, "/supabase/branch/" + branchID + "/stack", ""},
		{"deleteSupabaseStack", s.deleteSupabaseStack, http.MethodDelete, "/supabase/branch/" + branchID + "/stack", ""},
		{"impersonateSupabaseAuth", s.impersonateSupabaseAuth, http.MethodPost, "/supabase/branch/" + branchID + "/auth-as", `{"email":"alice@example.com"}`},
		{"getSupabaseInbox", s.getSupabaseInbox, http.MethodGet, "/supabase/branch/" + branchID + "/inbox", ""},
		{"applySupabaseSinks (dryRun)", s.applySupabaseSinks, http.MethodPost, "/supabase/branch/" + branchID + "/sinks/apply", `{"dryRun":true}`},
		{"applySupabaseSinks (apply)", s.applySupabaseSinks, http.MethodPost, "/supabase/branch/" + branchID + "/sinks/apply", `{}`},
		{"proxySupabaseStorage", s.proxySupabaseStorage, http.MethodGet, "/supabase/branch/" + branchID + "/storage/avatars/photo.png", ""},
	}

	for _, tc := range cases {
		t.Run("bob denied on "+tc.name, func(t *testing.T) {
			resp := doAs(tc.handler, tc.method, tc.path, tc.body, "bob@example.com")
			assert.Equal(t, http.StatusForbidden, resp.Code, "expected 403 for bob on %s, got %d: %s", tc.name, resp.Code, resp.Body.String())
		})
	}

	// Owner (Alice) succeeds on read/impersonate/sinks/delete.
	assert.Equal(t, http.StatusOK, doAs(s.getSupabaseStack, http.MethodGet, "/supabase/branch/"+branchID+"/stack", "", "alice@example.com").Code)
	assert.Equal(t, http.StatusOK, doAs(s.impersonateSupabaseAuth, http.MethodPost, "/supabase/branch/"+branchID+"/auth-as", `{"email":"u@example.com"}`, "alice@example.com").Code)
	assert.Equal(t, http.StatusOK, doAs(s.applySupabaseSinks, http.MethodPost, "/supabase/branch/"+branchID+"/sinks/apply", `{"dryRun":true}`, "alice@example.com").Code)

	// Shared admin token (no UserIdentity) also succeeds.
	assert.Equal(t, http.StatusOK, doAs(s.getSupabaseStack, http.MethodGet, "/supabase/branch/"+branchID+"/stack", "", "").Code)
	assert.Equal(t, http.StatusOK, doAs(s.deleteSupabaseStack, http.MethodDelete, "/supabase/branch/"+branchID+"/stack", "", "").Code)

	// Path traversal with ".." must still be rejected by parseSupabaseBranchID.
	badReq := httptest.NewRequest(http.MethodGet, "/supabase/branch/bad..id/stack", nil)
	badReq = mux.SetURLVars(badReq, map[string]string{"id": "bad..id"})
	_, valid := parseSupabaseBranchID(badReq)
	assert.False(t, valid)
}

func TestDestroyClone_CleansUpSupabaseStack(t *testing.T) {
	rt := supabase.NewMemoryRuntime()
	orch := supabase.NewOrchestrator(rt, supabase.WithKongConfigDir(t.TempDir()), supabase.WithStorageBaseDir(t.TempDir()))

	s := &Server{}
	s.setSupabaseController(orch, nil)
	t.Cleanup(s.clearSupabaseController)

	_, err := orch.Up(context.Background(), "orphan-check", models.SupabaseBranchRequest{
		Profile: models.SupabaseProfileAPI,
	})
	require.NoError(t, err)

	_, err = orch.Status(context.Background(), "orphan-check")
	require.NoError(t, err)

	s.cleanupSupabaseStackForClone("orphan-check")

	_, err = orch.Status(context.Background(), "orphan-check")
	assert.ErrorIs(t, err, supabase.ErrStackNotFound)
}

func TestSupabaseCloneCallbacksLoadControllerOnDemand(t *testing.T) {
	ctx := context.Background()

	const stateFile = "supabase-kong/pii-isolation-state.json"

	writeState := func(t *testing.T, path string) {
		t.Helper()

		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte("{}"), 0o600))
	}

	testCases := []struct {
		name      string
		rootState bool
		userState bool
		wantCtrl  bool
		event     func(s *Server) error
	}{
		{name: "reapply without persisted isolation creates nothing", event: func(s *Server) error {
			return s.reapplySupabaseCloneIsolation(ctx, "unknown-clone")
		}},
		{name: "cleanup without persisted isolation creates nothing", event: func(s *Server) error {
			s.cleanupSupabaseStackForClone("unknown-clone")
			return nil
		}},
		{name: "reapply creates the controller that loads persisted isolation", userState: true, wantCtrl: true, event: func(s *Server) error {
			return s.reapplySupabaseCloneIsolation(ctx, "unknown-clone")
		}},
		{name: "cleanup creates the controller that loads persisted isolation", userState: true, wantCtrl: true, event: func(s *Server) error {
			s.cleanupSupabaseStackForClone("unknown-clone")
			return nil
		}},
		{name: "isolation persisted under the state root creates the controller", rootState: true, wantCtrl: true, event: func(s *Server) error {
			return s.reapplySupabaseCloneIsolation(ctx, "unknown-clone")
		}},
		{name: "empty clone id creates nothing", userState: true, event: func(s *Server) error {
			return s.reapplySupabaseCloneIsolation(ctx, " ")
		}},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			stateRoot, cacheDir := t.TempDir(), t.TempDir()
			t.Setenv("XDG_CACHE_HOME", cacheDir)

			if tc.rootState {
				writeState(t, filepath.Join(stateRoot, stateFile))
			}

			if tc.userState {
				writeState(t, filepath.Join(cacheDir, "dblab", stateFile))
			}

			s := &Server{supabaseStateRoot: stateRoot}
			t.Cleanup(s.clearSupabaseController)

			require.NoError(t, tc.event(s))
			assert.Equal(t, tc.wantCtrl, s.supabaseController != nil)

			if tc.wantCtrl {
				assert.DirExists(t, filepath.Join(stateRoot, "supabase-storage"))
				return
			}

			for _, dir := range []string{stateRoot, cacheDir} {
				entries, err := os.ReadDir(dir)
				require.NoError(t, err)
				assert.Equal(t, tc.userState && dir == cacheDir, len(entries) > 0)
			}
		})
	}
}

func TestSupabaseTeardownFailedOnCloneDestroyNeverIsolatesNewClone(t *testing.T) {
	const cloneID = "dblab_clone_6102"

	ctx := context.Background()
	rt := supabase.NewMemoryRuntime()
	kongDir := t.TempDir()
	internalNet := supabase.InternalNetworkName(supabase.SanitizeBranchName(cloneID))

	startClone := func() {
		_, err := rt.EnsureRunning(ctx, supabase.ContainerSpec{Service: "postgres", Name: cloneID, Image: "postgres:18", Network: "bridge"})
		require.NoError(t, err)
	}

	cloneNetworks := func() []string {
		info, found, err := rt.Inspect(ctx, cloneID)
		require.NoError(t, err)
		require.True(t, found)

		return info.Networks
	}

	newOrchestrator := func() *supabase.Orchestrator {
		return supabase.NewOrchestrator(rt, supabase.WithKongConfigDir(kongDir), supabase.WithStorageBaseDir(t.TempDir()),
			supabase.WithSQLExecutor(nil))
	}

	startClone()

	_, err := newOrchestrator().UpWithOptions(ctx, cloneID, models.SupabaseBranchRequest{Profile: models.SupabaseProfileAPI, PIIIsolated: true},
		supabase.StartOptions{CloneContainerName: cloneID})
	require.NoError(t, err)
	require.Equal(t, []string{internalNet}, cloneNetworks())

	s := &Server{}
	s.setSupabaseController(newOrchestrator(), nil)
	t.Cleanup(s.clearSupabaseController)

	const companion = "dblab-sb-dblab-clone-6102-postgrest"

	require.Contains(t, rt.ContainerNames(), companion)
	rt.FailOnRemove[companion] = errors.New("docker rm failed")

	s.cleanupSupabaseStackForClone(cloneID)
	require.Contains(t, rt.ContainerNames(), companion)

	require.NoError(t, rt.StopAndRemove(ctx, cloneID))
	startClone()

	require.NoError(t, s.reapplySupabaseCloneIsolation(ctx, cloneID))
	assert.Equal(t, []string{"bridge"}, cloneNetworks())

	delete(rt.FailOnRemove, companion)

	require.NoError(t, s.reapplySupabaseCloneIsolation(ctx, cloneID))
	assert.Equal(t, []string{cloneID}, rt.ContainerNames())
	assert.Equal(t, []string{"bridge"}, cloneNetworks())
	assert.False(t, rt.HasNetwork(internalNet))
	assert.NoFileExists(t, filepath.Join(kongDir, "pii-isolation-state.json"))
}

func TestReapplySupabaseCloneIsolationReturnsFailure(t *testing.T) {
	const clone = "dblab_clone_6101"

	ctx := context.Background()
	rt := supabase.NewMemoryRuntime()

	_, err := rt.EnsureRunning(ctx, supabase.ContainerSpec{Service: "postgres", Name: clone, Image: "postgres:18", Network: "bridge"})
	require.NoError(t, err)

	orch := supabase.NewOrchestrator(rt, supabase.WithKongConfigDir(t.TempDir()), supabase.WithStorageBaseDir(t.TempDir()),
		supabase.WithSQLExecutor(nil))
	_, err = orch.UpWithOptions(ctx, "isolated", models.SupabaseBranchRequest{Profile: models.SupabaseProfileAPI, PIIIsolated: true},
		supabase.StartOptions{CloneContainerName: clone})
	require.NoError(t, err)

	s := &Server{}
	s.setSupabaseController(orch, nil)
	t.Cleanup(s.clearSupabaseController)

	require.NoError(t, s.reapplySupabaseCloneIsolation(ctx, clone))

	rt.FailOnConnect[clone] = errors.New("docker unreachable")

	err = s.reapplySupabaseCloneIsolation(ctx, clone)
	require.ErrorContains(t, err, "failed to re-apply supabase PII isolation")
	assert.ErrorContains(t, err, "docker unreachable")
}
