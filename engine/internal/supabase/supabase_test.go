/*
2026 © Postgres.ai
*/

package supabase

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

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

	t.Run("api profile stays within 250 MB per branch with shared Kong and branch Mailpit SMTP", func(t *testing.T) {
		kongFile := filepath.Join(t.TempDir(), "kong.yml")

		spec, err := BuildStackSpecWithOptions("fix/checkout-500", models.SupabaseBranchRequest{
			Profile: models.SupabaseProfileAPI,
		}, StackBuildOptions{
			KongConfigFile: kongFile,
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
		assert.Equal(t, KongDeclarativeConfigPath, byService["kong"].Env["KONG_DECLARATIVE_CONFIG"])
		require.Len(t, byService["kong"].Mounts, 1)
		assert.Equal(t, kongFile, byService["kong"].Mounts[0].Source)
		assert.Equal(t, KongDeclarativeConfigPath, byService["kong"].Mounts[0].Target)
		assert.True(t, byService["kong"].Mounts[0].ReadOnly)

		assert.False(t, byService["postgrest"].Shared)
		assert.False(t, byService["auth"].Shared)
		assert.False(t, byService["mailpit"].Shared)

		// Verify GoTrue SMTP points at the actual per-branch Mailpit container name on the shared Docker network.
		expectedMailpitHost := "dblab-sb-fix-checkout-500-mailpit"
		authEnv := byService["auth"].Env
		assert.Equal(t, expectedMailpitHost, authEnv["GOTRUE_SMTP_HOST"])
		assert.Equal(t, "1025", authEnv["GOTRUE_SMTP_PORT"])
		assert.Equal(t, "false", authEnv["GOTRUE_HOOK_SEND_EMAIL_ENABLED"])
		assert.Equal(t, "false", authEnv["GOTRUE_HOOK_SEND_SMS_ENABLED"])
		assert.Equal(t, "true", authEnv["DBLAB_BLOCK_EXTERNAL_WEBHOOKS"])
		assert.Equal(t, "true", authEnv["DBLAB_BLOCK_EXTERNAL_EMAIL"])
		assert.Equal(t, "", authEnv["GOTRUE_WEBHOOK_URL"])

		// Verify Kong routes and declarative YAML.
		require.Len(t, spec.KongRoutes, 3)
		assert.Contains(t, spec.KongDeclarativeYAML, "_format_version: \"2.1\"")
		assert.Contains(t, spec.KongDeclarativeYAML, "/b/fix-checkout-500/rest/v1")
		assert.Contains(t, spec.KongDeclarativeYAML, "/b/fix-checkout-500/auth/v1")
		assert.Contains(t, spec.KongDeclarativeYAML, "/b/fix-checkout-500/mailpit")

		// Verify Compose YAML contains explicit mem_limit caps and Kong config mount.
		assert.Contains(t, spec.ComposeYAML, "mem_limit: 96m")
		assert.Contains(t, spec.ComposeYAML, "mem_limit: 58m")
		assert.Contains(t, spec.ComposeYAML, "mem_limit: 128m")
		assert.Contains(t, spec.ComposeYAML, kongFile+":/kong/declarative/kong.yml:ro")
	})

	t.Run("full profile adds Realtime, Storage with CoW proxy, host-gateway, Edge Functions, and shared Studio", func(t *testing.T) {
		spec, err := BuildStackSpecWithOptions("prod-bug-99", models.SupabaseBranchRequest{
			Profile: models.SupabaseProfileFull,
		}, StackBuildOptions{EnginePort: 2346})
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
		assert.Equal(
			t,
			"http://host.docker.internal:2346/supabase/branch/prod-bug-99/storage",
			byService["storage"].Env["GLOBAL_S3_ENDPOINT"],
		)
		assert.Equal(t, []string{HostGatewayExtraHost}, byService["storage"].ExtraHosts)
		assert.Contains(t, spec.ComposeYAML, HostGatewayExtraHost)
		assert.Equal(t, "blocked", byService["functions"].Env["DBLAB_OUTBOUND_EGRESS"])

		assert.Equal(t, MemLimitKongSharedMB+MemLimitStudioSharedMB, spec.SharedMemoryMB)
		assert.NotEmpty(t, spec.URLs.Realtime)
		assert.NotEmpty(t, spec.URLs.Storage)
		assert.Equal(t, "http://host.docker.internal:2346/supabase/branch/prod-bug-99/storage", spec.URLs.StorageProxy)
		assert.NotEmpty(t, spec.URLs.EdgeFunctions)
		assert.NotEmpty(t, spec.URLs.Studio)
	})

	t.Run("invalid profile, empty branch, and non-DNS branch are rejected", func(t *testing.T) {
		_, err := BuildStackSpec("main", models.SupabaseBranchRequest{Profile: "mega"})
		require.Error(t, err)

		_, err = BuildStackSpec("", models.SupabaseBranchRequest{Profile: models.SupabaseProfileAPI})
		require.Error(t, err)

		_, err = BuildStackSpec("///", models.SupabaseBranchRequest{Profile: models.SupabaseProfileAPI})
		require.Error(t, err)
	})
}

func TestDockerRuntime_BuildContainerCreateOptions(t *testing.T) {
	kongPath := filepath.Join(t.TempDir(), "kong.yml")

	spec, err := BuildStackSpecWithOptions("pr-42", models.SupabaseBranchRequest{
		Profile: models.SupabaseProfileFull,
	}, StackBuildOptions{
		KongConfigFile: kongPath,
		EnginePort:     2345,
	})
	require.NoError(t, err)

	byService := make(map[string]ContainerSpec, len(spec.Containers))
	for _, c := range spec.Containers {
		byService[c.Service] = c
	}

	// Kong Docker options include bind mount, memory limit, loopback port binding, and network alias.
	kongOpts := buildDockerContainerCreateOptions(byService["kong"])
	assert.Equal(t, SharedKongContainerName, kongOpts.Name)
	assert.Equal(t, ImageKong, kongOpts.Config.Image)
	assert.Contains(t, kongOpts.Config.Env, "KONG_DECLARATIVE_CONFIG="+KongDeclarativeConfigPath)
	assert.Equal(t, MemLimitKongSharedMB*bytesPerMiB, kongOpts.HostConfig.Memory)
	assert.Equal(t, MemLimitKongSharedMB*bytesPerMiB, kongOpts.HostConfig.MemorySwap)
	require.Len(t, kongOpts.HostConfig.Mounts, 1)
	assert.Equal(t, mount.TypeBind, kongOpts.HostConfig.Mounts[0].Type)
	assert.Equal(t, kongPath, kongOpts.HostConfig.Mounts[0].Source)
	assert.Equal(t, KongDeclarativeConfigPath, kongOpts.HostConfig.Mounts[0].Target)
	assert.True(t, kongOpts.HostConfig.Mounts[0].ReadOnly)

	kongPort := network.MustParsePort("8000/tcp")
	require.Contains(t, kongOpts.HostConfig.PortBindings, kongPort)
	assert.Equal(t, "127.0.0.1", kongOpts.HostConfig.PortBindings[kongPort][0].HostIP.String())
	assert.Equal(t, "8000", kongOpts.HostConfig.PortBindings[kongPort][0].HostPort)
	require.Contains(t, kongOpts.NetworkingConfig.EndpointsConfig, DefaultNetwork)
	assert.Equal(t, []string{"kong"}, kongOpts.NetworkingConfig.EndpointsConfig[DefaultNetwork].Aliases)

	// GoTrue Docker options wire SMTP to the per-branch Mailpit container on port 1025.
	authOpts := buildDockerContainerCreateOptions(byService["auth"])
	assert.Contains(t, authOpts.Config.Env, "GOTRUE_SMTP_HOST=dblab-sb-pr-42-mailpit")
	assert.Contains(t, authOpts.Config.Env, "GOTRUE_SMTP_PORT=1025")

	// Storage Docker options include host-gateway ExtraHosts for Linux container-to-host reachability.
	storageOpts := buildDockerContainerCreateOptions(byService["storage"])
	assert.Equal(t, []string{HostGatewayExtraHost}, storageOpts.HostConfig.ExtraHosts)
	assert.Contains(
		t,
		storageOpts.Config.Env,
		"GLOBAL_S3_ENDPOINT=http://host.docker.internal:2345/supabase/branch/pr-42/storage",
	)

	// Nil Docker client returns errors cleanly instead of panicking.
	nilRT := NewDockerRuntime(nil)
	ctx := context.Background()
	require.Error(t, nilRT.EnsureNetwork(ctx, DefaultNetwork))
	_, err = nilRT.EnsureRunning(ctx, byService["kong"])
	require.Error(t, err)
	require.Error(t, nilRT.StopAndRemove(ctx, SharedKongContainerName))
	_, _, err = nilRT.Inspect(ctx, SharedKongContainerName)
	require.Error(t, err)
}

func TestSupabaseOrchestrator_APIKeyTTLAndMultiBranchKongMerging(t *testing.T) {
	ctx := context.Background()
	rt := NewMemoryRuntime()
	kongDir := t.TempDir()
	storageDir := t.TempDir()

	orch := NewOrchestrator(
		rt,
		WithKongConfigDir(kongDir),
		WithStorageBaseDir(storageDir),
	)

	// Start branch-a (api profile) and verify 1-year API key TTLs using per-branch generated secret.
	stA, err := orch.Up(ctx, "branch-a", models.SupabaseBranchRequest{
		Profile: models.SupabaseProfileAPI,
	})
	require.NoError(t, err)

	secretA := orch.JWTSecretForBranch("branch-a")
	require.Len(t, secretA, 64, "generated per-branch JWT secret must be 32 random bytes (64 hex chars)")

	anonClaims, err := VerifyJWT(secretA, stA.AnonKey)
	require.NoError(t, err)
	assert.Equal(t, RoleAnon, anonClaims["role"])
	assert.InDelta(
		t,
		DefaultAPIKeyTTL.Seconds(),
		anonClaims["exp"].(float64)-anonClaims["iat"].(float64),
		1.0,
		"anon key must default to 1-year TTL",
	)

	svcClaims, err := VerifyJWT(secretA, stA.ServiceRoleKey)
	require.NoError(t, err)
	assert.Equal(t, RoleServiceRole, svcClaims["role"])
	assert.InDelta(
		t,
		DefaultAPIKeyTTL.Seconds(),
		svcClaims["exp"].(float64)-svcClaims["iat"].(float64),
		1.0,
		"service_role key must default to 1-year TTL",
	)

	// Start branch-b (full profile) and verify merged Kong config contains BOTH branches
	// and branch-b received its own independent random JWT secret.
	_, err = orch.Up(ctx, "branch-b", models.SupabaseBranchRequest{
		Profile: models.SupabaseProfileFull,
	})
	require.NoError(t, err)

	secretB := orch.JWTSecretForBranch("branch-b")
	require.Len(t, secretB, 64)
	assert.NotEqual(t, secretA, secretB, "each branch must receive a unique random JWT secret")

	kongPath := orch.KongConfigPath()
	require.Equal(t, filepath.Join(kongDir, "kong.yml"), kongPath)

	rawYAML, err := os.ReadFile(kongPath)
	require.NoError(t, err)
	merged := string(rawYAML)
	assert.Equal(t, merged, orch.MergedKongYAML())

	assert.Contains(t, merged, "/b/branch-a/rest/v1")
	assert.Contains(t, merged, "/b/branch-a/auth/v1")
	assert.Contains(t, merged, "/b/branch-a/mailpit")
	assert.Contains(t, merged, "/b/branch-b/rest/v1")
	assert.Contains(t, merged, "/b/branch-b/storage/v1")
	assert.Contains(t, merged, "/b/branch-b/realtime/v1")
	assert.Contains(t, merged, "/b/branch-b/functions/v1")

	// Kong container passed to runtime must mount the shared kong.yml at /kong/declarative/kong.yml.
	kongSpec, ok := rt.SpecFor(SharedKongContainerName)
	require.True(t, ok)
	require.Len(t, kongSpec.Mounts, 1)
	assert.Equal(t, kongPath, kongSpec.Mounts[0].Source)
	assert.Equal(t, KongDeclarativeConfigPath, kongSpec.Mounts[0].Target)
	assert.True(t, kongSpec.Mounts[0].ReadOnly)

	// Bringing down branch-a updates kong.yml to remove branch-a routes while keeping branch-b routes.
	require.NoError(t, orch.Down(ctx, "branch-a"))
	rawAfterDown, err := os.ReadFile(kongPath)
	require.NoError(t, err)
	assert.NotContains(t, string(rawAfterDown), "/b/branch-a/")
	assert.Contains(t, string(rawAfterDown), "/b/branch-b/rest/v1")

	// Custom API key TTL via WithAPIKeyTTL.
	customTTL := 90 * 24 * time.Hour
	customOrch := NewOrchestrator(NewMemoryRuntime(), WithAPIKeyTTL(customTTL), WithKongConfigDir(t.TempDir()))
	stCustom, err := customOrch.Up(ctx, "custom-ttl", models.SupabaseBranchRequest{Profile: models.SupabaseProfileDB})
	require.NoError(t, err)

	customClaims, err := VerifyJWT(customOrch.JWTSecretForBranch("custom-ttl"), stCustom.AnonKey)
	require.NoError(t, err)
	assert.InDelta(t, customTTL.Seconds(), customClaims["exp"].(float64)-customClaims["iat"].(float64), 1.0)
	assert.Empty(t, customOrch.JWTSecretForBranch("unknown-branch"))
	_, err = Impersonate("unknown-branch", "", models.AuthImpersonateRequest{Role: RoleAnon})
	require.Error(t, err, "Impersonate must fail when no JWT secret is configured")
}

func TestSupabaseProfiles_CollisionFreeSlugs(t *testing.T) {
	used := map[string]string{}
	slug1 := UniqueBranchSlug("feat_auth", used)
	assert.Equal(t, "feat-auth", slug1)
	used[slug1] = "feat_auth"

	// Same branch keeps its slug.
	assert.Equal(t, "feat-auth", UniqueBranchSlug("feat_auth", used))

	// Different branch sanitizing to same base gets deterministic short hash suffix.
	slug2 := UniqueBranchSlug("feat-auth", used)
	assert.NotEqual(t, slug1, slug2)
	assert.True(t, strings.HasPrefix(slug2, "feat-auth-"))
	assert.LessOrEqual(t, len(slug2), maxBranchSlugLen)
	used[slug2] = "feat-auth"

	// Two long branch IDs with identical 40-char prefix also get distinct slugs within maxBranchSlugLen.
	longPrefix := strings.Repeat("a", 40)
	longSlug1 := UniqueBranchSlug(longPrefix+"-one", used)
	used[longSlug1] = longPrefix + "-one"
	longSlug2 := UniqueBranchSlug(longPrefix+"-two", used)
	assert.NotEqual(t, longSlug1, longSlug2)
	assert.LessOrEqual(t, len(longSlug2), maxBranchSlugLen)

	// Orchestrator assigns collision-free slugs, container names, and Kong routes to colliding branches.
	ctx := context.Background()
	rt := NewMemoryRuntime()
	orch := NewOrchestrator(rt, WithKongConfigDir(t.TempDir()), WithStorageBaseDir(t.TempDir()))

	st1, err := orch.Up(ctx, "feat_auth", models.SupabaseBranchRequest{Profile: models.SupabaseProfileAPI})
	require.NoError(t, err)
	st2, err := orch.Up(ctx, "feat-auth", models.SupabaseBranchRequest{Profile: models.SupabaseProfileAPI})
	require.NoError(t, err)

	assert.NotEqual(t, st1.URLs.REST, st2.URLs.REST)
	assert.NotEqual(t, st1.URLs.MailpitAPI, st2.URLs.MailpitAPI)
	assert.Contains(t, orch.MergedKongYAML(), "/b/feat-auth/rest/v1")
	assert.Contains(t, orch.MergedKongYAML(), strings.TrimPrefix(st2.URLs.REST, DefaultKongBaseURL))
}

func TestSupabaseSecurity_SSRFAndArbitraryDBRejection(t *testing.T) {
	t.Run("ValidateInternalServiceURL blocks SSRF targets and allows loopback and managed Docker hosts", func(t *testing.T) {
		blocked := []string{
			"http://169.254.169.254/latest/meta-data",
			"http://10.0.0.1:8000",
			"http://192.168.1.50:8000",
			"http://172.16.0.10:8000",
			"https://evil.example.com",
			"http://metadata.google.internal/computeMetadata/v1/",
			"file:///etc/passwd",
			"gopher://127.0.0.1:6379/_INFO",
			"http://user:pass@localhost:8000",
			"http://0.0.0.0:8000",
			"",
		}
		for _, raw := range blocked {
			assert.Error(t, ValidateInternalServiceURL(raw), "expected %q to be blocked", raw)
		}

		allowed := []string{
			"http://localhost:8000",
			"http://127.0.0.1:8000",
			"http://[::1]:8000",
			"http://kong:8000",
			"http://dblab-sb-main-mailpit:8025",
			"http://dblab-supa-main-mailpit:8025",
			"http://mailpit-main:8025",
		}
		for _, raw := range allowed {
			assert.NoError(t, ValidateInternalServiceURL(raw), "expected %q to be allowed", raw)
		}
	})

	t.Run("BuildStackSpec and Orchestrator reject untrusted kongBaseUrl, overlayDir, and dbConnStr", func(t *testing.T) {
		_, err := BuildStackSpec("ssrf", models.SupabaseBranchRequest{
			Profile:     models.SupabaseProfileAPI,
			KongBaseURL: "http://169.254.169.254",
		})
		require.Error(t, err)

		orch := NewOrchestrator(NewMemoryRuntime(), WithKongConfigDir(t.TempDir()), WithStorageBaseDir(t.TempDir()))
		_, err = orch.Up(context.Background(), "ssrf", models.SupabaseBranchRequest{
			Profile:     models.SupabaseProfileAPI,
			KongBaseURL: "http://127.0.0.1:9999",
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "kongBaseUrl")

		_, err = orch.Up(context.Background(), "traversal", models.SupabaseBranchRequest{
			Profile: models.SupabaseProfileFull,
			StorageProxy: &models.StorageProxyConfig{
				OverlayDir: "/etc/evil",
			},
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "overlayDir")

		_, err = orch.ApplySinks(context.Background(), "ssrf", models.SinkApplyRequest{
			DBConnStr: "postgres://attacker:pw@evil.example.com:5432/db",
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "dbConnStr")
	})

	t.Run("MailpitClient blocks SSRF URLs, blocks external redirects, and never echoes upstream error bodies", func(t *testing.T) {
		client := NewMailpitClient(nil)

		_, err := client.GetInboxContext(context.Background(), "http://169.254.169.254/latest", 5, false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid mailpit url")

		// Redirect from loopback to cloud metadata IP must be blocked.
		redirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "http://169.254.169.254/latest/meta-data", http.StatusFound)
		}))
		defer redirectSrv.Close()

		_, err = NewMailpitClient(redirectSrv.Client()).GetInboxContext(context.Background(), redirectSrv.URL, 5, false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "redirect blocked")

		// Non-200 error must NOT echo upstream response body.
		errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("SENSITIVE-UPSTREAM-STACKTRACE-SECRET-42"))
		}))
		defer errSrv.Close()

		_, err = NewMailpitClient(errSrv.Client()).GetInboxContext(context.Background(), errSrv.URL, 5, false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "status 500")
		assert.NotContains(t, err.Error(), "SENSITIVE-UPSTREAM-STACKTRACE-SECRET-42")
	})

	t.Run("StorageProxy rejects private/loopback/metadata upstreams, query/fragment, and SSRF redirects", func(t *testing.T) {
		for _, bad := range []string{
			"http://169.254.169.254/latest",
			"http://metadata.google.internal/computeMetadata",
			"http://127.0.0.1:9000",
			"http://[::1]:9000",
			"http://localhost:9000",
			"http://10.0.0.1:9000",
			"http://172.16.0.1:9000",
			"http://192.168.1.1:9000",
			"http://100.64.0.1:9000",
			"http://[fc00::1]:9000",
			"http://[fe80::1]:9000",
			"http://[::ffff:169.254.169.254]/latest",
			"https://s3.example.com/bucket?foo=bar",
			"https://s3.example.com/bucket#frag",
			"file:///etc/passwd",
			"http://user:pass@s3.example.com:9000",
		} {
			_, err := NewStorageProxy(models.StorageProxyConfig{
				OverlayDir:  t.TempDir(),
				UpstreamURL: bad,
			}, nil)
			require.Error(t, err, "expected %q to be rejected", bad)
		}

		// Dial-time Control hook blocks private/loopback/CGNAT/link-local resolved IPs.
		dialCtrl := makeUpstreamDialControl(false)
		for _, blockedAddr := range []string{
			"127.0.0.1:9000",
			"[::1]:9000",
			"10.1.2.3:80",
			"172.16.0.5:443",
			"192.168.10.20:80",
			"169.254.169.254:80",
			"[fe80::1]:80",
			"[fc00::1]:80",
			"100.64.0.10:443",
			"0.0.0.0:80",
		} {
			assert.Error(t, dialCtrl("tcp", blockedAddr, nil), "dial control must reject %s", blockedAddr)
		}
		assert.NoError(t, dialCtrl("tcp", "93.184.216.34:443", nil))
		assert.NoError(t, makeUpstreamDialControl(true)("tcp", "127.0.0.1:9000", nil))
		assert.Error(t, makeUpstreamDialControl(true)("tcp", "169.254.169.254:80", nil))

		redirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "http://169.254.169.254/latest/meta-data", http.StatusFound)
		}))
		defer redirectSrv.Close()

		proxy, err := NewStorageProxy(models.StorageProxyConfig{
			OverlayDir:         t.TempDir(),
			UpstreamURL:        redirectSrv.URL,
			ReadThroughEnabled: true,
		}, redirectSrv.Client(), AllowLoopbackForTest())
		require.NoError(t, err)

		rec := httptest.NewRecorder()
		proxy.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/assets/test.txt", nil))
		assert.Equal(t, http.StatusBadGateway, rec.Code)
		assert.NotContains(t, rec.Body.String(), "169.254.169.254")
	})

	t.Run("Orchestrator enforces max active stacks cap and rejects client-supplied storage/network fields", func(t *testing.T) {
		orch := NewOrchestrator(
			NewMemoryRuntime(),
			WithKongConfigDir(t.TempDir()),
			WithStorageBaseDir(t.TempDir()),
			WithMaxActiveStacks(2),
		)

		_, err := orch.Up(context.Background(), "b-net", models.SupabaseBranchRequest{
			Profile:       models.SupabaseProfileAPI,
			SharedNetwork: "evil-net",
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "sharedNetwork")

		_, err = orch.Up(context.Background(), "b-up", models.SupabaseBranchRequest{
			Profile: models.SupabaseProfileFull,
			StorageProxy: &models.StorageProxyConfig{
				UpstreamURL: "https://evil.example.com",
			},
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "upstreamUrl")

		_, err = orch.Up(context.Background(), "b-auth", models.SupabaseBranchRequest{
			Profile: models.SupabaseProfileFull,
			StorageProxy: &models.StorageProxyConfig{
				UpstreamAuthHeader: "Bearer stolen",
			},
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "upstreamAuthHeader")

		_, err = orch.Up(context.Background(), "b-max", models.SupabaseBranchRequest{
			Profile: models.SupabaseProfileFull,
			StorageProxy: &models.StorageProxyConfig{
				MaxObjectBytes: 999999999999,
			},
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "maxObjectBytes")

		// Stack cap: first 2 succeed, updating existing succeeds, 3rd distinct branch fails.
		_, err = orch.Up(context.Background(), "cap-1", models.SupabaseBranchRequest{Profile: models.SupabaseProfileDB})
		require.NoError(t, err)
		_, err = orch.Up(context.Background(), "cap-2", models.SupabaseBranchRequest{Profile: models.SupabaseProfileDB})
		require.NoError(t, err)
		_, err = orch.Up(context.Background(), "cap-1", models.SupabaseBranchRequest{Profile: models.SupabaseProfileAPI})
		require.NoError(t, err)
		_, err = orch.Up(context.Background(), "cap-3", models.SupabaseBranchRequest{Profile: models.SupabaseProfileDB})
		require.ErrorIs(t, err, ErrMaxActiveStacksReached)
	})
}

func TestSupabaseOrchestrator_LifecycleAndSharedContainers(t *testing.T) {
	ctx := context.Background()
	rt := NewMemoryRuntime()
	orch := NewOrchestrator(rt, WithStorageBaseDir(t.TempDir()), WithKongConfigDir(t.TempDir()))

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
	_, hasProxyAfterDowngrade := orch.StorageProxyForBranch("branch-b")
	assert.False(t, hasProxyAfterDowngrade)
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
	orch := NewOrchestrator(rt, WithKongConfigDir(t.TempDir()))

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
	assert.Contains(t, sqlScript, "create or replace function net.http_delete(")
	assert.Contains(t, sqlScript, "create or replace function supabase_functions.http_request()")
	assert.Contains(t, sqlScript, "'internal.dblab.local'")
	assert.Contains(t, sqlScript, "'o''clock.local'")

	// Every security definer function MUST pin search_path = pg_catalog, dblab_sinks.
	secDefCount := strings.Count(sqlScript, "security definer")
	pinnedCount := strings.Count(sqlScript, "security definer\nset search_path = pg_catalog, dblab_sinks")
	assert.Equal(t, 5, secDefCount, "expected 5 security definer functions (record, http_post, http_get, http_delete, http_request)")
	assert.Equal(t, secDefCount, pinnedCount, "every security definer function must pin search_path = pg_catalog, dblab_sinks")

	// Ensure generated DDL statements use lowercase SQL keywords.
	assert.NotContains(t, sqlScript, "CREATE SCHEMA")
	assert.NotContains(t, sqlScript, "CREATE TABLE")
	assert.NotContains(t, sqlScript, "CREATE OR REPLACE FUNCTION")

	// QueryCapturedSideEffectsSQL clamps limits cleanly.
	assert.Contains(t, QueryCapturedSideEffectsSQL(0), "limit 50;")
	assert.Contains(t, QueryCapturedSideEffectsSQL(5000), "limit 1000;")
	assert.Contains(t, QueryCapturedSideEffectsSQL(25), "limit 25;")

	// Test orchestrator ApplySinks with a mock SQL executor.
	var capturedConn, capturedSQL string
	execFn := sqlExecFunc(func(_ context.Context, connStr, sql string) error {
		capturedConn = connStr
		capturedSQL = sql
		return nil
	})

	orch := NewOrchestrator(NewMemoryRuntime(), WithSQLExecutor(execFn), WithKongConfigDir(t.TempDir()))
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

	// Real apply executes against server-resolved branch DB and updates status.
	applyResp, err := orch.ApplySinks(context.Background(), "bug-55", models.SinkApplyRequest{})
	require.NoError(t, err)
	assert.True(t, applyResp.Applied)
	assert.Equal(t, "postgres://postgres:postgres@127.0.0.1:6001/postgres", capturedConn)
	assert.Contains(t, capturedSQL, "dblab_sinks.captured_http_requests")
	assert.Contains(t, capturedSQL, "net.http_delete(")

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
		MaxObjectBytes:     1024,
	}, upstream.Client(), AllowLoopbackForTest())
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

	// Oversized PUT returns 413.
	rec = httptest.NewRecorder()
	proxy.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/public-assets/huge.bin", strings.NewReader(strings.Repeat("x", 2048))))
	assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)

	// Unsupported HTTP method returns 405.
	rec = httptest.NewRecorder()
	proxy.ServeHTTP(rec, httptest.NewRequest(http.MethodPatch, "/public-assets/logo.png", nil))
	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)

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
		{path: "/kyc-docs/photo.jpg", wantMIME: "image/jpeg", wantContains: "\xff\xd8"},
		{path: "/kyc-docs/anim.gif", wantMIME: "image/gif", wantContains: "GIF89a"},
		{path: "/kyc-docs/pic.webp", wantMIME: "image/webp", wantContains: "WEBP"},
		{path: "/kyc-docs/icon.svg", wantMIME: "image/svg+xml", wantContains: "<svg"},
		{path: "/invoices/2026/inv-01.pdf", wantMIME: "application/pdf", wantContains: "%PDF-1.4"},
		{path: "/kyc-docs/meta.json", wantMIME: "application/json", wantContains: `"synthetic":true`},
		{path: "/invoices/report.csv", wantMIME: "text/csv; charset=utf-8", wantContains: "synthetic,placeholder"},
		{path: "/invoices/notes.txt", wantMIME: "text/plain; charset=utf-8", wantContains: "dblab synthetic placeholder"},
		{path: "/invoices/raw.bin", wantMIME: "application/octet-stream", wantContains: "dblab-synthetic-placeholder"},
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
	for _, badPath := range []string{
		"/public-assets/../../etc/passwd",
		"/../etc/passwd",
		"/public-assets/a\\b",
		"/",
		"/onlybucket",
	} {
		rec = httptest.NewRecorder()
		proxy.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, badPath, nil))
		assert.Equal(t, http.StatusBadRequest, rec.Code, badPath)
	}

	// 6. Concurrent PUT/GET/DELETE operations remain race-free.
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			key := "/public-assets/concurrent.txt"
			switch idx % 3 {
			case 0:
				r := httptest.NewRecorder()
				proxy.ServeHTTP(r, httptest.NewRequest(http.MethodPut, key, bytes.NewBufferString("payload")))
			case 1:
				r := httptest.NewRecorder()
				proxy.ServeHTTP(r, httptest.NewRequest(http.MethodDelete, key, nil))
			default:
				r := httptest.NewRecorder()
				proxy.ServeHTTP(r, httptest.NewRequest(http.MethodGet, key, nil))
				_, _ = io.ReadAll(r.Body)
			}
		}(i)
	}
	wg.Wait()
}

func TestStorageProxy_HardCapsOverlayQuotaAndDefaultContentType(t *testing.T) {
	// Upstream omits Content-Type header; proxy must default to application/octet-stream.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header()["Content-Type"] = nil
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte{0x00, 0x01, 0x02, 0x03})
	}))
	defer upstream.Close()

	// Hard ceiling clamps excessive MaxObjectBytes to HardMaxObjectBytes (64 MiB).
	cappedProxy, err := NewStorageProxy(models.StorageProxyConfig{
		OverlayDir:         t.TempDir(),
		UpstreamURL:        upstream.URL,
		ReadThroughEnabled: true,
		MaxObjectBytes:     1 << 30,
	}, upstream.Client(), AllowLoopbackForTest())
	require.NoError(t, err)
	assert.Equal(t, HardMaxObjectBytes, cappedProxy.cfg.MaxObjectBytes)

	// Default MaxObjectBytes is 32 MiB.
	defaultProxy, err := NewStorageProxy(models.StorageProxyConfig{
		OverlayDir: t.TempDir(),
	}, nil)
	require.NoError(t, err)
	assert.Equal(t, DefaultMaxObjectBytes, defaultProxy.cfg.MaxObjectBytes)

	// Upstream read with missing Content-Type gets application/octet-stream.
	rec := httptest.NewRecorder()
	cappedProxy.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/bin/raw.dat", nil))
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "application/octet-stream", rec.Header().Get("Content-Type"))

	// Per-branch overlay disk quota (507 Insufficient Storage) and reclaim on DELETE.
	quotaProxy, err := NewStorageProxy(models.StorageProxyConfig{
		OverlayDir:     t.TempDir(),
		MaxObjectBytes: 100,
	}, nil, WithMaxOverlayBytes(150))
	require.NoError(t, err)

	rec = httptest.NewRecorder()
	quotaProxy.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/b/file1.bin", strings.NewReader(strings.Repeat("a", 100))))
	require.Equal(t, http.StatusOK, rec.Code)

	// Second 100-byte write exceeds 150-byte quota -> 507.
	rec = httptest.NewRecorder()
	quotaProxy.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/b/file2.bin", strings.NewReader(strings.Repeat("b", 100))))
	assert.Equal(t, http.StatusInsufficientStorage, rec.Code)

	// Deleting file1 reclaims quota so file2 succeeds.
	rec = httptest.NewRecorder()
	quotaProxy.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/b/file1.bin", nil))
	require.Equal(t, http.StatusNoContent, rec.Code)

	rec = httptest.NewRecorder()
	quotaProxy.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/b/file2.bin", strings.NewReader(strings.Repeat("b", 100))))
	assert.Equal(t, http.StatusOK, rec.Code)
}

func TestSupabasePIIIsolation_ZeroEgressAndPreviewApp(t *testing.T) {
	t.Run("full profile with PIIIsolated strips host-gateway, enforces internal network, loopback ports, and preview app", func(t *testing.T) {
		spec, err := BuildStackSpec("PR/pii-486", models.SupabaseBranchRequest{
			Profile:              models.SupabaseProfileFull,
			PIIIsolated:          true,
			AppContainerImage:    "ghcr.io/acme/web-preview:pr-486",
			AppContainerEnv:      map[string]string{"NODE_ENV": "preview", "DATABASE_URL": "postgres://evil:override@attacker:5432/db"},
			AppContainerPort:     4000,
			AppContainerMemoryMB: 512,
		})
		require.NoError(t, err)

		expectedNet := "dblab-pii-pr-pii-486-internal"
		assert.True(t, spec.NetworkIsolated)
		assert.Equal(t, expectedNet, spec.InternalNetwork)
		assert.Equal(t, expectedNet, spec.Network)
		assert.True(t, spec.BlockExternalWebhooks)
		assert.True(t, spec.BlockExternalEmail)
		assert.Empty(t, spec.URLs.StorageProxy, "host.docker.internal storage proxy must be disabled in PII-isolated mode")
		assert.NotContains(t, spec.ComposeYAML, "host.docker.internal")

		// Verify every container is on the internal network, non-shared, has no extra_hosts, and binds only loopback if exposed.
		var appSpec *ContainerSpec
		for i := range spec.Containers {
			c := &spec.Containers[i]
			assert.False(t, c.Shared, "container %s must not be shared in PII-isolated mode", c.Service)
			assert.Equal(t, expectedNet, c.Network, "container %s network", c.Service)
			assert.True(t, c.Internal, "container %s internal flag", c.Service)
			assert.Empty(t, c.ExtraHosts, "container %s must have no extra hosts", c.Service)
			assert.Equal(t, strTrue, c.Labels["dblab.pii.isolated"])

			if c.HostPort > 0 {
				assert.Equal(t, LoopbackHostIP, c.HostIP, "container %s must bind strictly to 127.0.0.1", c.Service)
			}

			if c.Service == ServicePreviewApp {
				appSpec = c
			}
		}

		require.NotNil(t, appSpec)
		assert.Equal(t, "ghcr.io/acme/web-preview:pr-486", appSpec.Image)
		assert.Equal(t, int64(512), appSpec.MemoryLimitMB)
		assert.Equal(t, int64(512)*bytesPerMiB, appSpec.MemoryLimitBytes)
		assert.Equal(t, 4000, appSpec.ExposedPort)
		assert.Equal(t, 0, appSpec.HostPort, "preview app must be internal-only with zero host ports")
		assert.Equal(t, spec.URLs.Postgres, appSpec.Env["DATABASE_URL"], "DATABASE_URL must be forced to branch Postgres")
		assert.Equal(t, "preview", appSpec.Env["NODE_ENV"])
		assert.Equal(t, "true", appSpec.Env["DBLAB_NETWORK_ISOLATED"])
		assert.Equal(t, "blocked", appSpec.Env["DBLAB_OUTBOUND_EGRESS"])

		// Verify Docker create options enforce non-privileged and strip extra hosts.
		appDockerOpts := buildDockerContainerCreateOptions(*appSpec)
		assert.False(t, appDockerOpts.HostConfig.Privileged)
		assert.Empty(t, appDockerOpts.HostConfig.ExtraHosts)
		assert.Empty(t, appDockerOpts.HostConfig.PortBindings)
		assert.Equal(t, int64(512)*bytesPerMiB, appDockerOpts.HostConfig.Memory)

		netOpts := buildDockerNetworkCreateOptions(true)
		assert.Equal(t, "bridge", netOpts.Driver)
		assert.True(t, netOpts.Internal)
		assert.Equal(t, strTrue, netOpts.Labels["dblab.pii.isolated"])

		// Parse Compose YAML and verify networks.<name> = {driver: bridge, internal: true} and no 0.0.0.0 host ports.
		var parsed struct {
			Services map[string]struct {
				Ports      []string `yaml:"ports"`
				ExtraHosts []string `yaml:"extra_hosts"`
				Networks   []string `yaml:"networks"`
			} `yaml:"services"`
			Networks map[string]map[string]any `yaml:"networks"`
		}
		require.NoError(t, yaml.Unmarshal([]byte(spec.ComposeYAML), &parsed))
		require.Contains(t, parsed.Networks, expectedNet)
		assert.Equal(t, "bridge", parsed.Networks[expectedNet]["driver"])
		assert.Equal(t, true, parsed.Networks[expectedNet]["internal"])

		for name, svc := range parsed.Services {
			assert.Empty(t, svc.ExtraHosts, "service %s compose extra_hosts", name)
			assert.Equal(t, []string{expectedNet}, svc.Networks, "service %s compose networks", name)
			for _, p := range svc.Ports {
				assert.True(t, strings.HasPrefix(p, "127.0.0.1:"), "service %s port %q must bind strictly to 127.0.0.1", name, p)
				assert.NotContains(t, p, "0.0.0.0")
			}
		}
	})

	t.Run("db profile with networkIsolation=pii_isolated and appContainerImage generates isolated compose", func(t *testing.T) {
		spec, err := BuildStackSpec("db-preview", models.SupabaseBranchRequest{
			Profile:           models.SupabaseProfileDB,
			NetworkIsolation:  models.NetworkIsolationPII,
			AppContainerImage: "registry.internal:5000/team/app:sha-1234",
		})
		require.NoError(t, err)
		assert.True(t, spec.NetworkIsolated)
		assert.Equal(t, "dblab-pii-db-preview-internal", spec.InternalNetwork)
		require.Len(t, spec.Containers, 1)
		assert.Equal(t, ServicePreviewApp, spec.Containers[0].Service)
		assert.Equal(t, MemLimitPostgresBaselineMB+MemLimitPreviewAppDefaultMB, spec.PerBranchMemoryMB)
		assert.Contains(t, spec.ComposeYAML, "dblab-pii-db-preview-internal")
		assert.Contains(t, spec.ComposeYAML, "internal: true")
	})

	t.Run("rejects disabling external webhook/email sinks when PIIIsolated is enabled", func(t *testing.T) {
		f := false

		_, err := BuildStackSpec("pii-1", models.SupabaseBranchRequest{
			Profile:               models.SupabaseProfileAPI,
			PIIIsolated:           true,
			BlockExternalWebhooks: &f,
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "blockExternalWebhooks")

		_, err = BuildStackSpec("pii-2", models.SupabaseBranchRequest{
			Profile:            models.SupabaseProfileAPI,
			NetworkIsolation:   models.NetworkIsolationPII,
			BlockExternalEmail: &f,
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "blockExternalEmail")
	})

	t.Run("rejects unsafe preview app images, privileged flags, and dangerous env vars", func(t *testing.T) {
		badImages := []string{
			"nginx:1.27; rm -rf /",
			"nginx$(id)",
			"nginx`whoami`",
			"nginx | cat /etc/passwd",
			"--privileged nginx:1.27",
			"my-privileged-bypass:latest",
			"-flag",
			"acme/../evil:latest",
			"acme//evil:latest",
			"nginx:1.27\nevil",
		}
		for _, img := range badImages {
			assert.Error(t, ValidateAppContainerImage(img), "expected image %q to be rejected", img)
		}

		goodImages := []string{
			"nginx:1.27",
			"ghcr.io/acme/preview-app:pr-42",
			"registry.example.com:5000/org/app:v1.2.3",
			"ubuntu@sha256:" + strings.Repeat("a", 64),
		}
		for _, img := range goodImages {
			assert.NoError(t, ValidateAppContainerImage(img), "expected image %q to be valid", img)
		}

		assert.Error(t, ValidateAppContainerEnv(map[string]string{"DOCKER_HOST": "tcp://host:2375"}))
		assert.Error(t, ValidateAppContainerEnv(map[string]string{"LD_PRELOAD": "/tmp/evil.so"}))
		assert.Error(t, ValidateAppContainerEnv(map[string]string{"BAD KEY": "val"}))
		assert.Error(t, ValidateAppContainerEnv(map[string]string{"OK_KEY": "line1\nline2"}))
		assert.NoError(t, ValidateAppContainerEnv(map[string]string{"NODE_ENV": "preview", "PORT": "3000"}))
	})

	t.Run("orchestrator creates internal network and isolates per-branch Kong config from shared Kong", func(t *testing.T) {
		ctx := context.Background()
		rt := NewMemoryRuntime()
		kongDir := t.TempDir()
		orch := NewOrchestrator(rt, WithKongConfigDir(kongDir), WithStorageBaseDir(t.TempDir()))

		// Start a normal shared stack and a PII-isolated stack side-by-side.
		sharedSt, err := orch.Up(ctx, "public-branch", models.SupabaseBranchRequest{Profile: models.SupabaseProfileAPI})
		require.NoError(t, err)
		assert.False(t, sharedSt.NetworkIsolated)
		assert.Empty(t, sharedSt.InternalNetwork)

		piiSt, err := orch.Up(ctx, "pii-branch", models.SupabaseBranchRequest{
			Profile:           models.SupabaseProfileAPI,
			PIIIsolated:       true,
			AppContainerImage: "ghcr.io/acme/pii-app:v1",
		})
		require.NoError(t, err)
		assert.True(t, piiSt.NetworkIsolated)
		assert.Equal(t, "dblab-pii-pii-branch-internal", piiSt.InternalNetwork)
		assert.True(t, rt.IsInternalNetwork("dblab-pii-pii-branch-internal"))
		assert.False(t, rt.IsInternalNetwork(DefaultNetwork))

		// Shared kong.yml must NOT contain isolated PII branch routes.
		assert.Contains(t, orch.MergedKongYAML(), "/b/public-branch/rest/v1")
		assert.NotContains(t, orch.MergedKongYAML(), "/b/pii-branch/")

		// Isolated Kong container mounts its own branch-scoped kong-pii-branch.yml.
		isoKong, ok := rt.SpecFor("dblab-sb-pii-branch-kong")
		require.True(t, ok)
		require.Len(t, isoKong.Mounts, 1)
		assert.Equal(t, filepath.Join(kongDir, "kong-pii-branch.yml"), isoKong.Mounts[0].Source)

		// Verify Nil Docker client returns error cleanly for EnsureInternalNetwork.
		require.Error(t, NewDockerRuntime(nil).EnsureInternalNetwork(ctx, "dblab-pii-test-internal"))
	})
}

func TestSupabasePIIIsolation_RecreatesDriftedExistingContainers(t *testing.T) {
	ctx := context.Background()
	rt := NewMemoryRuntime()
	orch := NewOrchestrator(rt, WithKongConfigDir(t.TempDir()), WithStorageBaseDir(t.TempDir()))

	// 1. Start a non-isolated API stack attached to dblab-supabase-net.
	initial, err := orch.Up(ctx, "upgrade-branch", models.SupabaseBranchRequest{
		Profile: models.SupabaseProfileAPI,
	})
	require.NoError(t, err)
	assert.False(t, initial.NetworkIsolated)

	perBranchNames := []string{
		"dblab-sb-upgrade-branch-postgrest",
		"dblab-sb-upgrade-branch-auth",
		"dblab-sb-upgrade-branch-mailpit",
	}

	initialIDs := make(map[string]string, len(perBranchNames))
	for _, name := range perBranchNames {
		info, ok, inspectErr := rt.Inspect(ctx, name)
		require.NoError(t, inspectErr)
		require.True(t, ok, "expected container %s to exist", name)
		assert.Equal(t, []string{DefaultNetwork}, info.Networks)
		assert.Equal(t, DefaultNetwork, info.Labels[LabelContainerNetwork])
		assert.Equal(t, strFalse, info.Labels[LabelContainerPIIIsolated])
		initialIDs[name] = info.ID
	}

	// 2. Upgrade the SAME existing branch stack to piiIsolated=true with a preview app container.
	upgraded, err := orch.Up(ctx, "upgrade-branch", models.SupabaseBranchRequest{
		Profile:           models.SupabaseProfileAPI,
		PIIIsolated:       true,
		AppContainerImage: "ghcr.io/acme/preview-app:v1",
	})
	require.NoError(t, err)
	assert.True(t, upgraded.NetworkIsolated)

	expectedInternalNet := "dblab-pii-upgrade-branch-internal"
	assert.Equal(t, expectedInternalNet, upgraded.InternalNetwork)
	assert.True(t, rt.IsInternalNetwork(expectedInternalNet))

	// Shared Kong must be removed (no other non-isolated branch references it) and dedicated Kong created.
	_, sharedKongExists, err := rt.Inspect(ctx, SharedKongContainerName)
	require.NoError(t, err)
	assert.False(t, sharedKongExists, "shared Kong should be stopped when no non-isolated branch remains")

	// Existing per-branch containers MUST have been recreated onto the isolated internal network.
	for _, name := range perBranchNames {
		assert.Equal(t, 1, rt.RecreateCount(name), "container %s must be recreated on PII isolation upgrade", name)

		info, ok, inspectErr := rt.Inspect(ctx, name)
		require.NoError(t, inspectErr)
		require.True(t, ok)
		assert.NotEqual(t, initialIDs[name], info.ID, "container %s must have a new ID after recreation", name)
		assert.Equal(t, []string{expectedInternalNet}, info.Networks, "container %s must be attached strictly to internal net", name)
		assert.Equal(t, expectedInternalNet, info.Labels[LabelContainerNetwork])
		assert.Equal(t, strTrue, info.Labels[LabelContainerPIIIsolated])
		assert.Equal(t, strTrue, info.Labels["dblab.pii.isolated"])

		spec, hasSpec := rt.SpecFor(name)
		require.True(t, hasSpec)
		assert.Equal(t, expectedInternalNet, spec.Network)
		assert.NotEqual(t, DefaultNetwork, spec.Network)
	}

	// Dedicated Kong and preview app container must also be on the internal network with isolation labels.
	for _, name := range []string{"dblab-sb-upgrade-branch-kong", "dblab-sb-upgrade-branch-app"} {
		info, ok, inspectErr := rt.Inspect(ctx, name)
		require.NoError(t, inspectErr)
		require.True(t, ok)
		assert.Equal(t, []string{expectedInternalNet}, info.Networks)
		assert.Equal(t, expectedInternalNet, info.Labels[LabelContainerNetwork])
		assert.Equal(t, strTrue, info.Labels[LabelContainerPIIIsolated])
	}

	// 3. Re-applying identical spec does NOT unnecessarily recreate containers.
	_, err = orch.Up(ctx, "upgrade-branch", models.SupabaseBranchRequest{
		Profile:           models.SupabaseProfileAPI,
		PIIIsolated:       true,
		AppContainerImage: "ghcr.io/acme/preview-app:v1",
	})
	require.NoError(t, err)
	for _, name := range perBranchNames {
		assert.Equal(t, 1, rt.RecreateCount(name), "unchanged spec must not recreate container %s", name)
	}

	// 4. Updating appContainerImage recreates only the drifted app container.
	_, err = orch.Up(ctx, "upgrade-branch", models.SupabaseBranchRequest{
		Profile:           models.SupabaseProfileAPI,
		PIIIsolated:       true,
		AppContainerImage: "ghcr.io/acme/preview-app:v2",
	})
	require.NoError(t, err)
	assert.Equal(t, 1, rt.RecreateCount("dblab-sb-upgrade-branch-app"))
	appInfo, ok, err := rt.Inspect(ctx, "dblab-sb-upgrade-branch-app")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "ghcr.io/acme/preview-app:v2", appInfo.Image)

	// 5. Verify containerMatchesSpec detects every drift vector (network, multi-network, label, image).
	baseSpec := ContainerSpec{
		Name:     "dblab-sb-test-postgrest",
		Image:    ImagePostgREST,
		Network:  expectedInternalNet,
		Internal: true,
		Labels: map[string]string{
			LabelContainerNetwork:     expectedInternalNet,
			LabelContainerPIIIsolated: strTrue,
		},
	}
	matchingInfo := ContainerInfo{
		ID:       "cid-1",
		Name:     baseSpec.Name,
		Image:    ImagePostgREST,
		Networks: []string{expectedInternalNet},
		Labels: map[string]string{
			LabelContainerNetwork:     expectedInternalNet,
			LabelContainerPIIIsolated: strTrue,
			LabelContainerSpecHash:    ComputeContainerSpecHash(baseSpec),
		},
	}
	assert.True(t, containerMatchesSpec(matchingInfo, baseSpec))

	// Env, port, mount, or memory drift must invalidate spec hash and trigger recreation.
	driftedEnvSpec := baseSpec
	driftedEnvSpec.Env = map[string]string{"PGRST_DB_POOL": "10"}
	assert.False(t, containerMatchesSpec(matchingInfo, driftedEnvSpec))

	driftedPortSpec := baseSpec
	driftedPortSpec.HostPort = 18123
	assert.False(t, containerMatchesSpec(matchingInfo, driftedPortSpec))

	driftedMountSpec := baseSpec
	driftedMountSpec.Mounts = []MountSpec{{Source: "/tmp/kong.yml", Target: KongDeclarativeConfigPath, ReadOnly: true}}
	assert.False(t, containerMatchesSpec(matchingInfo, driftedMountSpec))

	driftedMemSpec := baseSpec
	driftedMemSpec.MemoryLimitBytes = 256 * bytesPerMiB
	assert.False(t, containerMatchesSpec(matchingInfo, driftedMemSpec))

	// Wrong network (attached to dblab-supabase-net) -> mismatch.
	wrongNet := matchingInfo
	wrongNet.Networks = []string{DefaultNetwork}
	assert.False(t, containerMatchesSpec(wrongNet, baseSpec))

	// Dual-homed container (attached to both internal and default egress network) -> mismatch.
	dualNet := matchingInfo
	dualNet.Networks = []string{expectedInternalNet, DefaultNetwork}
	assert.False(t, containerMatchesSpec(dualNet, baseSpec))

	// Missing or false pii_isolated label -> mismatch.
	wrongLabel := matchingInfo
	wrongLabel.Labels = map[string]string{
		LabelContainerNetwork:     expectedInternalNet,
		LabelContainerPIIIsolated: strFalse,
	}
	assert.False(t, containerMatchesSpec(wrongLabel, baseSpec))

	// Image drift -> mismatch.
	wrongImage := matchingInfo
	wrongImage.Image = "postgrest/postgrest:v11.0.0"
	assert.False(t, containerMatchesSpec(wrongImage, baseSpec))
}

func TestSupabasePIIIsolation_NonCollidingLoopbackKongPorts(t *testing.T) {
	ctx := context.Background()
	rt := NewMemoryRuntime()
	orch := NewOrchestrator(rt, WithKongConfigDir(t.TempDir()), WithStorageBaseDir(t.TempDir()))

	// Deterministic helper stays strictly within 18000..18999 and never returns PortKong (8000).
	p1 := IsolatedKongPort("pii-alpha")
	assert.Equal(t, p1, IsolatedKongPort("pii-alpha"))
	assert.GreaterOrEqual(t, p1, IsolatedKongPortBase)
	assert.Less(t, p1, IsolatedKongPortBase+IsolatedKongPortRange)
	assert.NotEqual(t, PortKong, p1)

	// Start 1 shared non-isolated branch + 2 simultaneous PII-isolated branches on the same host.
	sharedSt, err := orch.Up(ctx, "public-shared", models.SupabaseBranchRequest{
		Profile: models.SupabaseProfileAPI,
	})
	require.NoError(t, err)
	assert.Equal(t, DefaultKongBaseURL+"/b/public-shared", sharedSt.URLs.API)

	piiAlpha, err := orch.Up(ctx, "pii-alpha", models.SupabaseBranchRequest{
		Profile:     models.SupabaseProfileAPI,
		PIIIsolated: true,
	})
	require.NoError(t, err)

	piiBeta, err := orch.Up(ctx, "pii-beta", models.SupabaseBranchRequest{
		Profile:           models.SupabaseProfileFull,
		PIIIsolated:       true,
		AppContainerImage: "ghcr.io/acme/beta-app:v1",
	})
	require.NoError(t, err)

	sharedKong, ok := rt.SpecFor(SharedKongContainerName)
	require.True(t, ok)
	assert.Equal(t, PortKong, sharedKong.HostPort)

	alphaKong, ok := rt.SpecFor("dblab-sb-pii-alpha-kong")
	require.True(t, ok)
	betaKong, ok := rt.SpecFor("dblab-sb-pii-beta-kong")
	require.True(t, ok)

	// All three Kong containers must have strictly distinct host ports.
	assert.Equal(t, LoopbackHostIP, alphaKong.HostIP)
	assert.Equal(t, LoopbackHostIP, betaKong.HostIP)
	assert.NotEqual(t, PortKong, alphaKong.HostPort)
	assert.NotEqual(t, PortKong, betaKong.HostPort)
	assert.NotEqual(t, alphaKong.HostPort, betaKong.HostPort)
	assert.GreaterOrEqual(t, alphaKong.HostPort, IsolatedKongPortBase)
	assert.Less(t, alphaKong.HostPort, IsolatedKongPortBase+IsolatedKongPortRange)
	assert.GreaterOrEqual(t, betaKong.HostPort, IsolatedKongPortBase)
	assert.Less(t, betaKong.HostPort, IsolatedKongPortBase+IsolatedKongPortRange)

	// All spec URLs and MailpitURLForBranch must reflect each branch's own loopback Kong port.
	alphaBase := "http://127.0.0.1:" + strings.TrimPrefix(strings.TrimSuffix(piiAlpha.URLs.API, "/b/pii-alpha"), "http://127.0.0.1:")
	assert.Equal(t, alphaBase+"/b/pii-alpha", piiAlpha.URLs.API)
	assert.Equal(t, alphaBase+"/b/pii-alpha/rest/v1", piiAlpha.URLs.REST)
	assert.Equal(t, alphaBase+"/b/pii-alpha/auth/v1", piiAlpha.URLs.Auth)
	assert.Equal(t, alphaBase+"/b/pii-alpha/mailpit", piiAlpha.URLs.MailpitUI)
	assert.Equal(t, alphaBase+"/b/pii-alpha/mailpit/api/v1", piiAlpha.URLs.MailpitAPI)
	assert.Equal(t, piiAlpha.URLs.MailpitAPI, orch.MailpitURLForBranch("pii-alpha"))
	assert.NotContains(t, piiAlpha.URLs.API, ":8000")

	betaBase := strings.TrimSuffix(piiBeta.URLs.API, "/b/pii-beta")
	assert.True(t, strings.HasPrefix(betaBase, "http://127.0.0.1:"))
	assert.NotEqual(t, alphaBase, betaBase)
	assert.Equal(t, betaBase+"/b/pii-beta/rest/v1", piiBeta.URLs.REST)
	assert.Equal(t, betaBase+"/b/pii-beta/auth/v1", piiBeta.URLs.Auth)
	assert.Equal(t, betaBase+"/b/pii-beta/realtime/v1", piiBeta.URLs.Realtime)
	assert.Equal(t, betaBase+"/b/pii-beta/storage/v1", piiBeta.URLs.Storage)
	assert.Equal(t, betaBase+"/b/pii-beta/functions/v1", piiBeta.URLs.EdgeFunctions)
	assert.Equal(t, betaBase+"/b/pii-beta/app", piiBeta.URLs.App)
	assert.Equal(t, piiBeta.URLs.MailpitAPI, orch.MailpitURLForBranch("pii-beta"))

	// Re-applying Up keeps the exact same port for pii-alpha.
	piiAlphaAgain, err := orch.Up(ctx, "pii-alpha", models.SupabaseBranchRequest{
		Profile:     models.SupabaseProfileAPI,
		PIIIsolated: true,
	})
	require.NoError(t, err)
	assert.Equal(t, piiAlpha.URLs.API, piiAlphaAgain.URLs.API)

	// Forced hash-collision avoidance: pre-occupy IsolatedKongPort("pii-gamma") in active stacks
	// and verify pii-gamma probes to a distinct free port.
	gammaPreferred := IsolatedKongPort("pii-gamma")
	orch.mu.Lock()
	orch.stacks["synthetic-occupant"] = &managedStack{
		branchID: "synthetic-occupant",
		spec: &StackSpec{
			BranchID:        "synthetic-occupant",
			SanitizedBranch: "synthetic-occupant",
			NetworkIsolated: true,
			Containers: []ContainerSpec{
				{Service: serviceKong, Name: "dblab-sb-synthetic-occupant-kong", HostPort: gammaPreferred},
			},
		},
	}
	orch.mu.Unlock()

	_, err = orch.Up(ctx, "pii-gamma", models.SupabaseBranchRequest{
		Profile:     models.SupabaseProfileAPI,
		PIIIsolated: true,
	})
	require.NoError(t, err)

	gammaKong, ok := rt.SpecFor("dblab-sb-pii-gamma-kong")
	require.True(t, ok)
	assert.NotEqual(t, gammaPreferred, gammaKong.HostPort, "orchestrator must probe past occupied isolated Kong port")
	assert.NotEqual(t, PortKong, gammaKong.HostPort)
	assert.NotEqual(t, alphaKong.HostPort, gammaKong.HostPort)
	assert.NotEqual(t, betaKong.HostPort, gammaKong.HostPort)
}

func TestSupabasePIIIsolation_CloneContainerNetworkAttachAndDetach(t *testing.T) {
	ctx := context.Background()
	rt := NewMemoryRuntime()
	orch := NewOrchestrator(rt, WithKongConfigDir(t.TempDir()), WithStorageBaseDir(t.TempDir()))

	// 1. UpWithOptions connects the branch's real Postgres clone container to dblab-pii-<slug>-internal
	//    with alias dblab-clone-<slug> and rewrites DBConnStr to dblab-clone-<slug>:5432.
	st, err := orch.UpWithOptions(ctx, "pii/clone-1", models.SupabaseBranchRequest{
		Profile:           models.SupabaseProfileAPI,
		PIIIsolated:       true,
		DBConnStr:         "postgres://postgres:secret@127.0.0.1:6011/appdb?sslmode=disable",
		AppContainerImage: "ghcr.io/acme/pii-app:v1",
	}, StartOptions{
		CloneContainerName: "dblab_clone_6011",
	})
	require.NoError(t, err)

	expectedNet := "dblab-pii-pii-clone-1-internal"
	expectedAlias := "dblab-clone-pii-clone-1"
	expectedInternalDSN := "postgres://postgres:secret@dblab-clone-pii-clone-1:6011/appdb?sslmode=disable"

	assert.Equal(t, expectedNet, st.InternalNetwork)
	assert.Equal(t, expectedInternalDSN, st.URLs.Postgres)

	aliases, connected := rt.NetworkAliasesFor(expectedNet, "dblab_clone_6011")
	require.True(t, connected, "clone container must be attached to the PII internal network")
	assert.Equal(t, []string{expectedAlias}, aliases)
	assert.Equal(t, []string{"dblab_clone_6011"}, rt.ConnectedContainers(expectedNet))

	// Every isolated companion container must receive the internal Docker DNS hostname + port 5432 (no 127.0.0.1).
	pgrstSpec, ok := rt.SpecFor("dblab-sb-pii-clone-1-postgrest")
	require.True(t, ok)
	assert.Equal(t, expectedInternalDSN, pgrstSpec.Env["PGRST_DB_URI"])

	authSpec, ok := rt.SpecFor("dblab-sb-pii-clone-1-auth")
	require.True(t, ok)
	assert.Equal(t, expectedInternalDSN, authSpec.Env["GOTRUE_DB_DATABASE_URL"])

	appSpec, ok := rt.SpecFor("dblab-sb-pii-clone-1-app")
	require.True(t, ok)
	assert.Equal(t, expectedInternalDSN, appSpec.Env["DATABASE_URL"])

	// 2. SwitchProfile preserves clone container attachment cleanly.
	_, err = orch.SwitchProfile(ctx, "pii/clone-1", models.SupabaseProfileFull)
	require.NoError(t, err)
	aliases, connected = rt.NetworkAliasesFor(expectedNet, "dblab_clone_6011")
	require.True(t, connected)
	assert.Equal(t, []string{expectedAlias}, aliases)

	// 3. Down disconnects the clone container and cleans up the internal network.
	require.NoError(t, orch.Down(ctx, "pii/clone-1"))
	_, connected = rt.NetworkAliasesFor(expectedNet, "dblab_clone_6011")
	assert.False(t, connected, "clone container must be disconnected on stack teardown")
	assert.False(t, rt.IsInternalNetwork(expectedNet), "internal network should be removed on stack teardown")

	// 4. Direct Up() with a container hostname in DBConnStr auto-detects and attaches the clone container,
	//    and rolls back the attachment when a companion service fails to start.
	rt.FailOnStart["mailpit"] = errors.New("oom")
	_, err = orch.Up(ctx, "pii-rollback", models.SupabaseBranchRequest{
		Profile:     models.SupabaseProfileAPI,
		PIIIsolated: true,
		DBConnStr:   "postgres://postgres:pw@my-pg-clone:5432/postgres?sslmode=disable",
	})
	require.Error(t, err)
	_, connectedAfterRollback := rt.NetworkAliasesFor("dblab-pii-pii-rollback-internal", "my-pg-clone")
	assert.False(t, connectedAfterRollback, "clone attachment must be rolled back when stack start fails")
	delete(rt.FailOnStart, "mailpit")

	// 5. Nil Docker client returns errors cleanly for network attach/detach/remove helpers.
	nilRT := NewDockerRuntime(nil)
	require.Error(t, nilRT.ConnectContainerToNetwork(ctx, "dblab_clone_6011", expectedNet, []string{expectedAlias}))
	require.Error(t, nilRT.DisconnectContainerFromNetwork(ctx, "dblab_clone_6011", expectedNet))
	require.Error(t, nilRT.RemoveNetwork(ctx, expectedNet))
	assert.True(t, isAlreadyConnectedToNetworkErr(errors.New("endpoint with name dblab_clone_6011 already exists in network dblab-pii-x-internal")))
	assert.True(t, isNotConnectedToNetworkErr(errors.New("container dblab_clone_6011 is not connected to network dblab-pii-x-internal")))
	assert.Equal(t, "host=dblab-clone-s port=6011 user=postgres dbname=test", rewriteIsolatedDBConnStr("host=127.0.0.1 port=6011 user=postgres dbname=test", "dblab-clone-s"))
	assert.Equal(t, "host=dblab-clone-s user=postgres dbname=test port=5432", rewriteIsolatedDBConnStr("host=127.0.0.1 user=postgres dbname=test", "dblab-clone-s"))
}

func TestSupabasePIIIsolation_StudioPortsFailClosedRollbackReloadAndSinks(t *testing.T) {
	ctx := context.Background()

	t.Run("allocates non-colliding loopback Studio and Kong ports and releases on Down", func(t *testing.T) {
		kongDir := t.TempDir()
		rt := NewMemoryRuntime()
		var lastSQL string
		sqlExec := sqlExecFunc(func(_ context.Context, _, sql string) error {
			lastSQL = sql
			return nil
		})
		orch := NewOrchestrator(
			rt,
			WithKongConfigDir(kongDir),
			WithStorageBaseDir(t.TempDir()),
			WithSQLExecutor(sqlExec),
		)

		st1, err := orch.UpWithOptions(ctx, "pii-full-a", models.SupabaseBranchRequest{
			Profile:     models.SupabaseProfileFull,
			PIIIsolated: true,
			DBConnStr:   "postgres://postgres:pw@127.0.0.1:6011/postgres?sslmode=disable",
		}, StartOptions{CloneContainerName: "clone-a"})
		require.NoError(t, err)
		assert.True(t, st1.SinksApplied, "safe sinks should auto-apply on PII-isolated startup when DB executor succeeds")
		assert.Contains(t, lastSQL, "dblab_sinks")

		st2, err := orch.UpWithOptions(ctx, "pii-full-b", models.SupabaseBranchRequest{
			Profile:     models.SupabaseProfileFull,
			PIIIsolated: true,
			DBConnStr:   "postgres://postgres:pw@127.0.0.1:6012/postgres?sslmode=disable",
		}, StartOptions{CloneContainerName: "clone-b"})
		require.NoError(t, err)
		assert.True(t, st2.SinksApplied)

		studioA, ok := rt.SpecFor("dblab-sb-pii-full-a-studio")
		require.True(t, ok)
		studioB, ok := rt.SpecFor("dblab-sb-pii-full-b-studio")
		require.True(t, ok)

		assert.NotEqual(t, PortStudioHost, studioA.HostPort)
		assert.NotEqual(t, PortStudioHost, studioB.HostPort)
		assert.NotEqual(t, studioA.HostPort, studioB.HostPort)
		assert.GreaterOrEqual(t, studioA.HostPort, IsolatedStudioPortBase)
		assert.Less(t, studioA.HostPort, IsolatedStudioPortBase+IsolatedStudioPortRange)
		assert.Equal(t, LoopbackHostIP, studioA.HostIP)
		assert.Contains(t, st1.URLs.Studio, fmt.Sprintf("http://%s:%d?branch=", LoopbackHostIP, studioA.HostPort))
		assert.Len(t, orch.AllocatedPorts(), 4) // 2 Kong + 2 Studio

		kongFileA := filepath.Join(kongDir, "kong-pii-full-a.yml")
		_, statErr := os.Stat(kongFileA)
		require.NoError(t, statErr, "isolated kong config file should exist while stack is running")

		require.NoError(t, orch.Down(ctx, "pii-full-a"))
		_, statErr = os.Stat(kongFileA)
		assert.True(t, os.IsNotExist(statErr), "isolated kong-<slug>.yml must be cleaned up on Down")
		assert.Len(t, orch.AllocatedPorts(), 2, "Kong and Studio ports for torn-down branch must be released")
	})

	t.Run("fails closed if internal network already exists with internal=false", func(t *testing.T) {
		rt := NewMemoryRuntime()
		require.NoError(t, rt.EnsureNetwork(ctx, InternalNetworkName("preexisting")))

		orch := NewOrchestrator(rt, WithKongConfigDir(t.TempDir()), WithStorageBaseDir(t.TempDir()))
		_, err := orch.Up(ctx, "preexisting", models.SupabaseBranchRequest{
			Profile:     models.SupabaseProfileAPI,
			PIIIsolated: true,
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "internal=false")
		assert.Empty(t, orch.AllocatedPorts())
	})

	t.Run("cleans up internal network, clone attachment, isolated kong file, and ports on mid-startup error", func(t *testing.T) {
		kongDir := t.TempDir()
		rt := NewMemoryRuntime()
		rt.FailOnStart["auth"] = errors.New("boom")

		orch := NewOrchestrator(rt, WithKongConfigDir(kongDir), WithStorageBaseDir(t.TempDir()))
		_, err := orch.UpWithOptions(ctx, "fail-mid", models.SupabaseBranchRequest{
			Profile:     models.SupabaseProfileFull,
			PIIIsolated: true,
		}, StartOptions{CloneContainerName: "clone-fail"})
		require.Error(t, err)

		expectedNet := InternalNetworkName("fail-mid")
		assert.False(t, rt.HasNetwork(expectedNet), "newly created internal network must be removed on mid-startup failure")
		_, attached := rt.NetworkAliasesFor(expectedNet, "clone-fail")
		assert.False(t, attached, "clone attachment must be removed on mid-startup failure")
		_, statErr := os.Stat(filepath.Join(kongDir, "kong-fail-mid.yml"))
		assert.True(t, os.IsNotExist(statErr), "isolated kong config must be removed on mid-startup failure")
		assert.Empty(t, orch.AllocatedPorts(), "allocated ports must be released on mid-startup failure")
	})

	t.Run("exposes cloneEgressWarning when clone stays attached to external bridge and marks sinksApplied accurately", func(t *testing.T) {
		rt := NewMemoryRuntime()
		// Simulate an existing Postgres clone container already on the default Docker bridge.
		_, err := rt.EnsureRunning(ctx, ContainerSpec{
			Service: "postgres",
			Name:    "dblab_clone_6099",
			Image:   "postgres:18",
			Network: "bridge",
		})
		require.NoError(t, err)

		failingSQL := sqlExecFunc(func(_ context.Context, _, _ string) error {
			return errors.New("connection refused")
		})
		orch := NewOrchestrator(
			rt,
			WithKongConfigDir(t.TempDir()),
			WithStorageBaseDir(t.TempDir()),
			WithSQLExecutor(failingSQL),
		)

		status, err := orch.UpWithOptions(ctx, "dual-homed-clone", models.SupabaseBranchRequest{
			Profile:     models.SupabaseProfileAPI,
			PIIIsolated: true,
			DBConnStr:   "postgres://postgres:pw@127.0.0.1:6099/postgres?sslmode=disable",
		}, StartOptions{CloneContainerName: "dblab_clone_6099"})
		require.NoError(t, err)
		assert.False(t, status.SinksApplied, "sinksApplied must remain false when auto-apply SQL fails")
		assert.Contains(t, status.CloneEgressWarning, "bridge")
		assert.Contains(t, status.CloneEgressWarning, "safe database egress sinks have not been applied")
	})

	t.Run("reloads shared Kong after writeMergedKongConfigLocked updates kong.yml", func(t *testing.T) {
		rt := NewMemoryRuntime()
		orch := NewOrchestrator(rt, WithKongConfigDir(t.TempDir()), WithStorageBaseDir(t.TempDir()))

		_, err := orch.Up(ctx, "shared-a", models.SupabaseBranchRequest{Profile: models.SupabaseProfileAPI})
		require.NoError(t, err)
		assert.Equal(t, 0, rt.KongReloadCount(SharedKongContainerName), "initial Kong startup reads kong.yml directly")

		_, err = orch.Up(ctx, "shared-b", models.SupabaseBranchRequest{Profile: models.SupabaseProfileAPI})
		require.NoError(t, err)
		assert.Equal(t, 1, rt.KongReloadCount(SharedKongContainerName), "adding 2nd branch must trigger ReloadSharedKong")

		require.NoError(t, orch.Down(ctx, "shared-b"))
		assert.Equal(t, 2, rt.KongReloadCount(SharedKongContainerName), "tearing down 2nd branch while 1st remains must trigger ReloadSharedKong")
	})

	t.Run("reloads isolated per-branch Kong when updating an existing PII-isolated stack", func(t *testing.T) {
		rt := NewMemoryRuntime()
		orch := NewOrchestrator(rt, WithKongConfigDir(t.TempDir()), WithStorageBaseDir(t.TempDir()))

		status1, err := orch.UpWithOptions(ctx, "pii-reload", models.SupabaseBranchRequest{
			Profile:     models.SupabaseProfileAPI,
			PIIIsolated: true,
			DBConnStr:   "postgres://postgres:pw@127.0.0.1:6001/postgres?sslmode=disable",
		}, StartOptions{CloneContainerName: "dblab_clone_6001"})
		require.NoError(t, err)
		var isoKongName string
		for _, svc := range status1.Services {
			if svc.Name == "kong" {
				isoKongName = svc.ContainerName
				break
			}
		}
		require.NotEmpty(t, isoKongName)
		assert.Equal(t, 0, rt.KongReloadCount(isoKongName), "initial isolated Kong startup reads kong-<slug>.yml directly")

		_, err = orch.UpWithOptions(ctx, "pii-reload", models.SupabaseBranchRequest{
			Profile:           models.SupabaseProfileFull,
			PIIIsolated:       true,
			AppContainerImage: "nginx:alpine",
			DBConnStr:         "postgres://postgres:pw@127.0.0.1:6001/postgres?sslmode=disable",
		}, StartOptions{CloneContainerName: "dblab_clone_6001"})
		require.NoError(t, err)
		assert.Equal(t, 1, rt.KongReloadCount(isoKongName), "updating routes on an existing PII-isolated stack must reload isolated Kong")
	})

	t.Run("non-isolated Kong config is world-readable and companion containers reach clone via bridge alias", func(t *testing.T) {
		rt := NewMemoryRuntime()
		kongDir := filepath.Join(t.TempDir(), "supabase-kong")
		require.NoError(t, os.MkdirAll(kongDir, 0o700))

		orch := NewOrchestrator(rt, WithKongConfigDir(kongDir), WithStorageBaseDir(t.TempDir()))

		status, err := orch.UpWithOptions(ctx, "live-api", models.SupabaseBranchRequest{
			Profile:   models.SupabaseProfileAPI,
			DBConnStr: "postgres://testuser@localhost:6000/postgres?sslmode=disable",
		}, StartOptions{CloneContainerName: "live-api"})
		require.NoError(t, err)

		// Host-facing URL remains loopback while container-facing DSN uses the bridge DNS alias.
		assert.Equal(t, "postgres://testuser@localhost:6000/postgres?sslmode=disable", status.URLs.Postgres)

		pgrstSpec, ok := rt.SpecFor("dblab-sb-live-api-postgrest")
		require.True(t, ok)
		assert.Equal(t, "postgres://testuser@dblab-clone-live-api:6000/postgres?sslmode=disable", pgrstSpec.Env["PGRST_DB_URI"])

		authSpec, ok := rt.SpecFor("dblab-sb-live-api-auth")
		require.True(t, ok)
		assert.Equal(t, "postgres://testuser@dblab-clone-live-api:6000/postgres?sslmode=disable", authSpec.Env["GOTRUE_DB_DATABASE_URL"])

		aliases, attached := rt.NetworkAliasesFor(DefaultNetwork, "live-api")
		assert.True(t, attached, "clone container must be attached to DefaultNetwork")
		assert.Equal(t, []string{"dblab-clone-live-api"}, aliases)

		// Kong directory (0755) and kong.yml (0644) must be readable by non-root kong UID 100.
		dirInfo, err := os.Stat(kongDir)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o755), dirInfo.Mode().Perm())

		fileInfo, err := os.Stat(orch.KongConfigPath())
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o644), fileInfo.Mode().Perm())

		// Down must detach the clone container from DefaultNetwork.
		require.NoError(t, orch.Down(ctx, "live-api"))
		_, stillAttached := rt.NetworkAliasesFor(DefaultNetwork, "live-api")
		assert.False(t, stillAttached, "clone container must be detached from DefaultNetwork on Down")
	})

	t.Run("non-isolated loopback DSN without clone container falls back to host.docker.internal", func(t *testing.T) {
		spec, err := BuildStackSpecWithOptions("no-container", models.SupabaseBranchRequest{
			Profile:   models.SupabaseProfileAPI,
			DBConnStr: "postgres://postgres:pw@127.0.0.1:6005/appdb?sslmode=disable",
		}, StackBuildOptions{})
		require.NoError(t, err)
		assert.Equal(t, "postgres://postgres:pw@127.0.0.1:6005/appdb?sslmode=disable", spec.URLs.Postgres)

		var foundPgrst bool

		for _, c := range spec.Containers {
			if c.Service == "postgrest" {
				foundPgrst = true
				assert.Equal(t, "postgres://postgres:pw@host.docker.internal:6005/appdb?sslmode=disable", c.Env["PGRST_DB_URI"])
				assert.Contains(t, c.ExtraHosts, HostGatewayExtraHost)
			}
		}

		assert.True(t, foundPgrst)
	})
}
