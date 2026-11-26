/*
2026 © Postgres.ai
*/

package srv

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/internal/platform"
	srvCfg "gitlab.com/postgres-ai/database-lab/v3/internal/srv/config"
	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/mw"
	"gitlab.com/postgres-ai/database-lab/v3/internal/supabase"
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
	)

	pl, err := platform.New(context.Background(), platform.Config{}, "instanceID")
	require.NoError(t, err)

	s := &Server{
		Config:   &srvCfg.Config{VerificationToken: "secret-token"},
		Platform: pl,
	}
	s.setSupabaseController(orch, supabase.NewMailpitClient(mailpitSrv.Client()))
	t.Cleanup(s.clearSupabaseController)

	router := s.newRouter()

	doReq := func(method, target, body string, withAuth bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, strings.NewReader(body))
		if withAuth {
			req.Header.Set(mw.VerificationTokenHeader, "secret-token")
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	// 1. Auth middleware enforces verification token.
	rec := doReq(http.MethodGet, "/supabase/branch/bug-101/stack", "", false)
	assert.Equal(t, http.StatusUnauthorized, rec.Code)

	// 2. GET before creation returns 404.
	rec = doReq(http.MethodGet, "/supabase/branch/bug-101/stack", "", true)
	assert.Equal(t, http.StatusNotFound, rec.Code)

	// 3. POST creates tiered api stack.
	rec = doReq(http.MethodPost, "/supabase/branch/bug-101/stack", `{
		"profile": "api",
		"dbConnStr": "postgres://postgres:postgres@127.0.0.1:6010/postgres",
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

	// 4. GET returns stack status and URLs.
	rec = doReq(http.MethodGet, "/supabase/branch/bug-101/stack", "", true)
	require.Equal(t, http.StatusOK, rec.Code)
	var fetched models.SupabaseStackStatus
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &fetched))
	assert.Equal(t, "bug-101", fetched.BranchID)
	assert.Len(t, fetched.Services, 4)

	// 5. POST auth-as mints HS256 JWT signed with the branch secret and returns RLS set local SQL.
	rec = doReq(http.MethodPost, "/supabase/branch/bug-101/auth-as", `{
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
	rec = doReq(http.MethodGet, "/supabase/branch/bug-101/inbox?latest=true", "", true)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var inbox []models.MailpitMessage
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &inbox))
	require.Len(t, inbox, 1)
	assert.Equal(t, []string{"739104"}, inbox[0].OTPCodes)
	assert.Equal(t, []string{"https://local.test/auth/v1/verify?token=tok_xyz&type=magiclink"}, inbox[0].MagicLinks)

	// 7. POST sinks/apply installs pg_net/webhook safe sink guard against branch DB.
	rec = doReq(http.MethodPost, "/supabase/branch/bug-101/sinks/apply", `{}`, true)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var sinkResp models.SinkApplyResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &sinkResp))
	assert.True(t, sinkResp.Applied)
	assert.Equal(t, "postgres://postgres:postgres@127.0.0.1:6010/postgres", sqlExec.lastConn)
	assert.Contains(t, sqlExec.lastSQL, "dblab_sinks.captured_http_requests")

	// 8. DELETE stops stack and subsequent GET returns 404.
	rec = doReq(http.MethodDelete, "/supabase/branch/bug-101/stack", "", true)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	rec = doReq(http.MethodGet, "/supabase/branch/bug-101/stack", "", true)
	assert.Equal(t, http.StatusNotFound, rec.Code)
}
