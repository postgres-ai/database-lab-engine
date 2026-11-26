/*
2026 © Postgres.ai
*/

package supabase

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

func TestSupabaseProfiles_MemoryBudgetsAndSpecs(t *testing.T) {
	t.Run("db profile uses only postgres baseline with zero companions", func(t *testing.T) {
		spec, err := BuildStackSpec("bug-404", models.SupabaseBranchRequest{
			Profile: models.SupabaseProfileDB,
		})
		require.NoError(t, err)
		assert.Equal(t, models.SupabaseProfileDB, spec.Profile)
		assert.Equal(t, MemLimitPostgresBaselineMB, spec.PerBranchMemoryMB)
		assert.Equal(t, int64(0), spec.SharedMemoryMB)
		assert.Empty(t, spec.Containers)
		assert.Empty(t, spec.KongRoutes)
		assert.True(t, spec.BlockExternalWebhooks)
		assert.True(t, spec.BlockExternalEmail)
	})

	t.Run("api profile stays within 250 MB per branch with shared Kong and Mailpit SMTP", func(t *testing.T) {
		spec, err := BuildStackSpec("fix/checkout-500", models.SupabaseBranchRequest{
			Profile: models.SupabaseProfileAPI,
		})
		require.NoError(t, err)
		assert.Equal(t, models.SupabaseProfileAPI, spec.Profile)
		assert.Equal(t, "fix-checkout-500", spec.SanitizedBranch)
		assert.LessOrEqual(t, spec.PerBranchMemoryMB, int64(250))
		assert.Equal(t, int64(250), spec.PerBranchMemoryMB)
		assert.Equal(t, MemLimitKongSharedMB, spec.SharedMemoryMB)
		require.Len(t, spec.Containers, 4)

		byService := make(map[string]ContainerSpec, len(spec.Containers))
		for _, c := range spec.Containers {
			byService[c.Service] = c
			assert.Positive(t, c.MemoryLimitBytes)
			assert.Equal(t, c.MemoryLimitMB*bytesPerMiB, c.MemoryLimitBytes)
		}

		assert.True(t, byService["kong"].Shared)
		assert.False(t, byService["postgrest"].Shared)
		assert.False(t, byService["auth"].Shared)
		assert.False(t, byService["mailpit"].Shared)

		// Verify GoTrue SMTP wiring and safe webhook/email blocking defaults.
		authEnv := byService["auth"].Env
		assert.Equal(t, "mailpit", authEnv["GOTRUE_SMTP_HOST"])
		assert.Equal(t, "1025", authEnv["GOTRUE_SMTP_PORT"])
		assert.Equal(t, "false", authEnv["GOTRUE_HOOK_SEND_EMAIL_ENABLED"])
		assert.Equal(t, "true", authEnv["DBLAB_BLOCK_EXTERNAL_WEBHOOKS"])
		assert.Equal(t, "true", authEnv["DBLAB_BLOCK_EXTERNAL_EMAIL"])
		assert.Equal(t, "", authEnv["GOTRUE_WEBHOOK_URL"])

		// Verify Kong routes and declarative YAML.
		require.Len(t, spec.KongRoutes, 3)
		assert.Contains(t, spec.KongDeclarativeYAML, "_format_version: \"2.1\"")
		assert.Contains(t, spec.KongDeclarativeYAML, "/b/fix-checkout-500/rest/v1")
		assert.Contains(t, spec.KongDeclarativeYAML, "/b/fix-checkout-500/auth/v1")
		assert.Contains(t, spec.KongDeclarativeYAML, "/b/fix-checkout-500/mailpit")

		// Verify Compose YAML contains explicit mem_limit caps.
		assert.Contains(t, spec.ComposeYAML, "mem_limit: 96m")
		assert.Contains(t, spec.ComposeYAML, "mem_limit: 58m")
		assert.Contains(t, spec.ComposeYAML, "mem_limit: 128m")
	})

	t.Run("full profile adds Realtime, Storage with CoW proxy, Edge Functions, and shared Studio", func(t *testing.T) {
		spec, err := BuildStackSpec("prod-bug-99", models.SupabaseBranchRequest{
			Profile: models.SupabaseProfileFull,
		})
		require.NoError(t, err)
		assert.Equal(t, models.SupabaseProfileFull, spec.Profile)
		require.Len(t, spec.Containers, 8)
		require.Len(t, spec.KongRoutes, 6)

		byService := make(map[string]ContainerSpec, len(spec.Containers))
		for _, c := range spec.Containers {
			byService[c.Service] = c
		}

		assert.Contains(t, byService, "realtime")
		assert.Contains(t, byService, "storage")
		assert.Contains(t, byService, "functions")
		assert.Contains(t, byService, "studio")
		assert.True(t, byService["studio"].Shared)
		assert.Equal(t, "true", byService["studio"].Env["STUDIO_BRANCH_SWITCHER_ENABLED"])
		assert.Equal(t, "s3", byService["storage"].Env["STORAGE_BACKEND"])
		assert.Contains(t, byService["storage"].Env["GLOBAL_S3_ENDPOINT"], "/supabase/branch/prod-bug-99/storage-proxy")
		assert.Equal(t, "blocked", byService["functions"].Env["DBLAB_OUTBOUND_EGRESS"])

		assert.Equal(t, MemLimitKongSharedMB+MemLimitStudioSharedMB, spec.SharedMemoryMB)
		assert.NotEmpty(t, spec.URLs.Realtime)
		assert.NotEmpty(t, spec.URLs.Storage)
		assert.NotEmpty(t, spec.URLs.StorageProxy)
		assert.NotEmpty(t, spec.URLs.EdgeFunctions)
		assert.NotEmpty(t, spec.URLs.Studio)
	})

	t.Run("invalid profile and empty branch are rejected", func(t *testing.T) {
		_, err := BuildStackSpec("main", models.SupabaseBranchRequest{Profile: "mega"})
		require.Error(t, err)

		_, err = BuildStackSpec("", models.SupabaseBranchRequest{Profile: models.SupabaseProfileAPI})
		require.Error(t, err)
	})
}

func TestSupabaseOrchestrator_LifecycleAndSharedContainers(t *testing.T) {
	ctx := context.Background()
	rt := NewMemoryRuntime()
	orch := NewOrchestrator(rt, WithStorageBaseDir(t.TempDir()))

	// Start branch-a with api profile.
	stA, err := orch.Up(ctx, "branch-a", models.SupabaseBranchRequest{
		Profile:  models.SupabaseProfileAPI,
		IssueRef: "SENTRY-1234",
	})
	require.NoError(t, err)
	assert.Equal(t, "running", stA.State)
	assert.Equal(t, models.SupabaseProfileAPI, stA.Profile)
	assert.Equal(t, "SENTRY-1234", stA.IssueRef)
	assert.True(t, stA.SafeSinksEnabled)
	assert.NotEmpty(t, stA.AnonKey)
	assert.NotEmpty(t, stA.ServiceRoleKey)
	assert.Len(t, stA.Services, 4)

	// Start branch-b with full profile sharing Kong.
	stB, err := orch.Up(ctx, "branch-b", models.SupabaseBranchRequest{
		Profile: models.SupabaseProfileFull,
	})
	require.NoError(t, err)
	assert.Equal(t, models.SupabaseProfileFull, stB.Profile)
	assert.Len(t, stB.Services, 8)
	_, hasProxy := orch.StorageProxyForBranch("branch-b")
	assert.True(t, hasProxy)

	// List returns sorted stacks.
	list, err := orch.List(ctx)
	require.NoError(t, err)
	require.Len(t, list, 2)
	assert.Equal(t, "branch-a", list[0].BranchID)
	assert.Equal(t, "branch-b", list[1].BranchID)

	// Downgrade branch-b from full to api: realtime, storage, functions, and unreferenced Studio must be removed.
	stBAPI, err := orch.SwitchProfile(ctx, "branch-b", models.SupabaseProfileAPI)
	require.NoError(t, err)
	assert.Equal(t, models.SupabaseProfileAPI, stBAPI.Profile)
	assert.Len(t, stBAPI.Services, 4)
	_, studioExists, err := rt.Inspect(ctx, SharedStudioContainerName)
	require.NoError(t, err)
	assert.False(t, studioExists, "shared studio should stop once no full branch remains")

	// Degraded state detection when a container stops.
	rt.SetState("dblab-sb-branch-a-postgrest", "exited", false)
	degraded, err := orch.Status(ctx, "branch-a")
	require.NoError(t, err)
	assert.Equal(t, "degraded", degraded.State)

	// Bringing down branch-a must NOT stop shared Kong while branch-b still uses it.
	require.NoError(t, orch.Down(ctx, "branch-a"))
	_, kongExists, err := rt.Inspect(ctx, SharedKongContainerName)
	require.NoError(t, err)
	assert.True(t, kongExists, "shared kong must stay running while branch-b needs it")

	// Bringing down branch-b (last user of Kong) removes shared Kong as well.
	require.NoError(t, orch.Down(ctx, "branch-b"))
	assert.Empty(t, rt.ContainerNames())

	// Status on removed branch returns ErrStackNotFound.
	_, err = orch.Status(ctx, "branch-b")
	require.ErrorIs(t, err, ErrStackNotFound)
}

func TestSupabaseOrchestrator_RollbackOnStartFailure(t *testing.T) {
	ctx := context.Background()
	rt := NewMemoryRuntime()
	rt.FailOnStart["mailpit"] = errors.New("oom")
	orch := NewOrchestrator(rt)

	_, err := orch.Up(ctx, "broken", models.SupabaseBranchRequest{
		Profile: models.SupabaseProfileAPI,
	})
	require.Error(t, err)

	// Per-branch containers started before failure should be cleaned up.
	_, pgrstExists, _ := rt.Inspect(ctx, "dblab-sb-broken-postgrest")
	_, authExists, _ := rt.Inspect(ctx, "dblab-sb-broken-auth")
	assert.False(t, pgrstExists)
	assert.False(t, authExists)
}

func TestAuth_MintVerifyJWTAndRLSSessionSQL(t *testing.T) {
	const secret = "test-super-secret-jwt-key-32-chars-minimum"

	t.Run("user impersonation mints valid HS256 JWT with full Supabase claims", func(t *testing.T) {
		now := time.Now().UTC().Truncate(time.Second)
		token, rawClaims, err := MintJWT(secret, SupabaseClaims{
			Subject: "11111111-2222-3333-4444-555555555555",
			Email:   "o'reilly@example.com",
			Role:    RoleAuthenticated,
			AppMetadata: map[string]any{
				"provider": "email",
				"org_id":   "org_42",
			},
			UserMetadata: map[string]any{
				"plan": "enterprise",
			},
			IssuedAt:  now,
			ExpiresAt: now.Add(30 * time.Minute),
		})
		require.NoError(t, err)
		assert.NotEmpty(t, token)
		assert.Equal(t, "authenticated", rawClaims["aud"])
		assert.Equal(t, "authenticated", rawClaims["role"])

		verified, err := VerifyJWT(secret, token)
		require.NoError(t, err)
		assert.Equal(t, "11111111-2222-3333-4444-555555555555", verified["sub"])
		assert.Equal(t, "o'reilly@example.com", verified["email"])
		assert.Equal(t, "authenticated", verified["aud"])
		assert.Equal(t, "authenticated", verified["role"])

		// Wrong secret fails verification.
		_, err = VerifyJWT("wrong-secret-key-that-does-not-match", token)
		require.Error(t, err)

		// RLS session SQL escapes single quotes safely and uses lowercase SQL keywords.
		sqlScript, err := BuildRLSSessionSQL(verified)
		require.NoError(t, err)
		assert.Contains(t, sqlScript, "set local role authenticated;")
		assert.Contains(t, sqlScript, "set local request.jwt.claims = '")
		assert.Contains(t, sqlScript, "o''reilly@example.com")
		assert.Contains(t, sqlScript, "set local request.jwt.claim.sub = '11111111-2222-3333-4444-555555555555';")
		assert.Contains(t, sqlScript, "set local request.jwt.claim.role = 'authenticated';")
	})

	t.Run("anon role token minting works without user subject", func(t *testing.T) {
		resp, err := Impersonate("bug-7", secret, models.AuthImpersonateRequest{
			Role:       RoleAnon,
			TTLSeconds: 600,
		})
		require.NoError(t, err)
		assert.Equal(t, RoleAnon, resp.Role)
		assert.Empty(t, resp.Subject)
		assert.Contains(t, resp.RLSSessionSQL, "set local role anon;")

		verified, err := VerifyJWT(secret, resp.Token)
		require.NoError(t, err)
		assert.Equal(t, RoleAnon, verified["role"])
	})

	t.Run("rejects unsafe postgres role and NUL bytes in SQL escaping", func(t *testing.T) {
		_, err := BuildRLSSessionSQL(map[string]any{
			"role": "authenticated; drop table auth.users; --",
		})
		require.Error(t, err)

		_, err = BuildRLSSessionSQL(map[string]any{
			"role":  RoleAuthenticated,
			"email": "bad\x00@example.com",
		})
		require.Error(t, err)
	})
}

func TestMailpit_GetInboxExtractsOTPAndMagicLinks(t *testing.T) {
	created := time.Date(2026, 11, 26, 5, 30, 0, 0, time.UTC)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/messages":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"total": 2,
				"count": 2,
				"messages": []map[string]any{
					{
						"ID":        "msg-latest",
						"MessageID": "<latest@dblab.local>",
						"From":      map[string]string{"Name": "Supabase Auth", "Address": "noreply@dblab.local"},
						"To":        []map[string]string{{"Address": "dev@example.com"}},
						"Subject":   "Your login code",
						"Snippet":   "Your verification code is 482910",
						"Created":   created,
					},
					{
						"ID":        "msg-older",
						"MessageID": "<older@dblab.local>",
						"From":      map[string]string{"Address": "noreply@dblab.local"},
						"To":        []map[string]string{{"Address": "dev@example.com"}},
						"Subject":   "Older invite",
						"Snippet":   "Welcome",
						"Created":   created.Add(-5 * time.Minute),
					},
				},
			})
		case "/api/v1/message/msg-latest":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ID":      "msg-latest",
				"Subject": "Your login code",
				"Text":    "Use verification code: 482910 or click https://localhost:8000/b/bug-1/auth/v1/verify?token=abc123&type=magiclink",
				"HTML":    `<p>Code <b>482910</b></p><a href="https://localhost:8000/b/bug-1/auth/v1/verify?token=abc123&amp;type=magiclink">Sign in</a>`,
			})
		case "/api/v1/message/msg-older":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ID":      "msg-older",
				"Subject": "Older invite",
				"Text":    "One-time code is 991024",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// latestOnly=true returns only the newest message with OTP and unescaped magic link.
	latest, err := GetInbox(srv.URL, 10, true)
	require.NoError(t, err)
	require.Len(t, latest, 1)
	assert.Equal(t, "msg-latest", latest[0].ID)
	assert.Equal(t, []string{"482910"}, latest[0].OTPCodes)
	assert.Equal(t, []string{"https://localhost:8000/b/bug-1/auth/v1/verify?token=abc123&type=magiclink"}, latest[0].MagicLinks)

	// Full list returns both messages.
	all, err := GetInbox(srv.URL, 10, false)
	require.NoError(t, err)
	require.Len(t, all, 2)
	assert.Equal(t, []string{"991024"}, all[1].OTPCodes)
}

func TestSupabaseSinks_BuildSafeSinkSQLAndApply(t *testing.T) {
	sqlScript := BuildSafeSinkSQL("internal.dblab.local", "o'clock.local")

	assert.Contains(t, sqlScript, "create schema if not exists dblab_sinks;")
	assert.Contains(t, sqlScript, "create table if not exists dblab_sinks.captured_http_requests")
	assert.Contains(t, sqlScript, "create or replace function net.http_post(")
	assert.Contains(t, sqlScript, "create or replace function net.http_get(")
	assert.Contains(t, sqlScript, "create or replace function supabase_functions.http_request()")
	assert.Contains(t, sqlScript, "'internal.dblab.local'")
	assert.Contains(t, sqlScript, "'o''clock.local'")

	// Ensure generated DDL statements use lowercase SQL keywords.
	assert.NotContains(t, sqlScript, "CREATE SCHEMA")
	assert.NotContains(t, sqlScript, "CREATE TABLE")
	assert.NotContains(t, sqlScript, "CREATE OR REPLACE FUNCTION")

	// Test orchestrator ApplySinks with a mock SQL executor.
	var capturedConn, capturedSQL string
	execFn := sqlExecFunc(func(_ context.Context, connStr, sql string) error {
		capturedConn = connStr
		capturedSQL = sql
		return nil
	})

	orch := NewOrchestrator(NewMemoryRuntime(), WithSQLExecutor(execFn))
	_, err := orch.Up(context.Background(), "bug-55", models.SupabaseBranchRequest{
		Profile:   models.SupabaseProfileDB,
		DBConnStr: "postgres://postgres:postgres@127.0.0.1:6001/postgres",
	})
	require.NoError(t, err)

	// Dry run returns SQL without executing.
	dryResp, err := orch.ApplySinks(context.Background(), "bug-55", models.SinkApplyRequest{DryRun: true})
	require.NoError(t, err)
	assert.False(t, dryResp.Applied)
	assert.True(t, dryResp.DryRun)
	assert.Empty(t, capturedSQL)

	// Real apply executes against branch DB and updates status.
	applyResp, err := orch.ApplySinks(context.Background(), "bug-55", models.SinkApplyRequest{})
	require.NoError(t, err)
	assert.True(t, applyResp.Applied)
	assert.Equal(t, "postgres://postgres:postgres@127.0.0.1:6001/postgres", capturedConn)
	assert.Contains(t, capturedSQL, "dblab_sinks.captured_http_requests")

	st, err := orch.Status(context.Background(), "bug-55")
	require.NoError(t, err)
	assert.True(t, st.SinksApplied)
}

type sqlExecFunc func(ctx context.Context, connStr, sql string) error

func (f sqlExecFunc) ExecSQL(ctx context.Context, connStr, sql string) error {
	return f(ctx, connStr, sql)
}

func TestStorageProxy_CoWOverlayTombstonesAndSensitiveBuckets(t *testing.T) {
	var upstreamHits atomic.Int32
	var upstreamWrites atomic.Int32
	var upstreamDeletes atomic.Int32

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet, http.MethodHead:
			upstreamHits.Add(1)
			if r.URL.Path == "/public-assets/logo.png" {
				w.Header().Set("Content-Type", "image/png")
				w.WriteHeader(http.StatusOK)
				if r.Method == http.MethodGet {
					_, _ = w.Write([]byte("UPSTREAM-PNG-BYTES"))
				}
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

	proxy, err := NewStorageProxy(models.StorageProxyConfig{
		OverlayDir:         t.TempDir(),
		UpstreamURL:        upstream.URL,
		SensitiveBuckets:   []string{"kyc-docs", "invoices"},
		ReadThroughEnabled: true,
	}, upstream.Client())
	require.NoError(t, err)

	// 1. GET falls back to upstream for non-sensitive bucket.
	rec := httptest.NewRecorder()
	proxy.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/public-assets/logo.png", nil))
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "UPSTREAM-PNG-BYTES", rec.Body.String())
	assert.Equal(t, storageSourceUpstream, rec.Header().Get(headerStorageSource))
	assert.Equal(t, int32(1), upstreamHits.Load())

	// 2. PUT writes to local branch overlay without touching upstream.
	putReq := httptest.NewRequest(http.MethodPut, "/public-assets/logo.png", strings.NewReader("BRANCH-LOCAL-PNG"))
	putReq.Header.Set("Content-Type", "image/png")
	rec = httptest.NewRecorder()
	proxy.ServeHTTP(rec, putReq)
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, int32(0), upstreamWrites.Load())

	// Subsequent GET serves local branch override instead of upstream.
	rec = httptest.NewRecorder()
	proxy.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/public-assets/logo.png", nil))
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "BRANCH-LOCAL-PNG", rec.Body.String())
	assert.Equal(t, storageSourceOverlay, rec.Header().Get(headerStorageSource))
	assert.Equal(t, int32(1), upstreamHits.Load(), "overlay hit must not query upstream")

	// 3. DELETE creates a local tombstone masking upstream without deleting upstream.
	rec = httptest.NewRecorder()
	proxy.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/public-assets/logo.png", nil))
	assert.Equal(t, http.StatusNoContent, rec.Code)
	assert.Equal(t, int32(0), upstreamDeletes.Load())

	rec = httptest.NewRecorder()
	proxy.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/public-assets/logo.png", nil))
	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Equal(t, storageSourceTombstone, rec.Header().Get(headerStorageSource))
	assert.Equal(t, int32(1), upstreamHits.Load(), "tombstone must not fall back to upstream")

	// Re-PUT clears the tombstone and restores branch-local visibility.
	rec = httptest.NewRecorder()
	proxy.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/public-assets/logo.png", strings.NewReader("RESTORED-LOCAL")))
	assert.Equal(t, http.StatusOK, rec.Code)

	rec = httptest.NewRecorder()
	proxy.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/public-assets/logo.png", nil))
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "RESTORED-LOCAL", rec.Body.String())

	// 4. Sensitive buckets return MIME-matched synthetic placeholders and NEVER touch upstream.
	hitsBeforeSensitive := upstreamHits.Load()
	sensitiveCases := []struct {
		path         string
		wantMIME     string
		wantContains string
	}{
		{path: "/kyc-docs/passport.png", wantMIME: "image/png", wantContains: "\x89PNG"},
		{path: "/invoices/2026/inv-01.pdf", wantMIME: "application/pdf", wantContains: "%PDF-1.4"},
		{path: "/kyc-docs/meta.json", wantMIME: "application/json", wantContains: `"synthetic":true`},
		{path: "/invoices/report.csv", wantMIME: "text/csv; charset=utf-8", wantContains: "synthetic,placeholder"},
	}

	for _, tc := range sensitiveCases {
		rec = httptest.NewRecorder()
		proxy.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.path, nil))
		assert.Equal(t, http.StatusOK, rec.Code, tc.path)
		assert.Equal(t, tc.wantMIME, rec.Header().Get("Content-Type"), tc.path)
		assert.Equal(t, storageSourceSynthetic, rec.Header().Get(headerStorageSource), tc.path)
		assert.Contains(t, rec.Body.String(), tc.wantContains, tc.path)
	}
	assert.Equal(t, hitsBeforeSensitive, upstreamHits.Load(), "sensitive buckets must never contact upstream")

	// 5. Path traversal is blocked.
	rec = httptest.NewRecorder()
	proxy.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/public-assets/../../etc/passwd", nil))
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	// 6. Concurrent PUT/GET/DELETE operations remain race-free.
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			key := "/public-assets/concurrent.txt"
			if idx%3 == 0 {
				r := httptest.NewRecorder()
				proxy.ServeHTTP(r, httptest.NewRequest(http.MethodPut, key, bytes.NewBufferString("payload")))
			} else if idx%3 == 1 {
				r := httptest.NewRecorder()
				proxy.ServeHTTP(r, httptest.NewRequest(http.MethodDelete, key, nil))
			} else {
				r := httptest.NewRecorder()
				proxy.ServeHTTP(r, httptest.NewRequest(http.MethodGet, key, nil))
				_, _ = io.ReadAll(r.Body)
			}
		}(i)
	}
	wg.Wait()
}
