/*
2026 © Postgres.ai
*/

// Package supabase manages tiered per-branch Supabase companion stacks,
// auth JWT impersonation, safe side-effect sinks, and a CoW S3 storage proxy.
package supabase

import (
	"fmt"
	"regexp"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const (
	// Default container images for Supabase companion services.
	ImageKong        = "kong:2.8.1"
	ImagePostgREST   = "postgrest/postgrest:v12.2.3"
	ImageGoTrue      = "supabase/gotrue:v2.164.0"
	ImageMailpit     = "axllent/mailpit:v1.21"
	ImageRealtime    = "supabase/realtime:v2.33.58"
	ImageStorage     = "supabase/storage-api:v1.11.13"
	ImageEdgeRuntime = "supabase/edge-runtime:v1.62.1"
	ImageStudio      = "supabase/studio:20241029-46e1e40"

	// Per-branch and shared memory budgets (MiB).
	MemLimitPostgresBaselineMB int64 = 150
	MemLimitKongSharedMB       int64 = 128
	MemLimitPostgRESTMB        int64 = 96
	MemLimitGoTrueMB           int64 = 96
	MemLimitMailpitMB          int64 = 58
	MemLimitRealtimeMB         int64 = 192
	MemLimitStorageMB          int64 = 128
	MemLimitEdgeFunctionsMB    int64 = 128
	MemLimitStudioSharedMB     int64 = 256

	// Default ports for companion services.
	PortKong          = 8000
	PortPostgREST     = 3000
	PortGoTrue        = 9999
	PortMailpitSMTP   = 1025
	PortMailpitHTTP   = 8025
	PortRealtime      = 4000
	PortStorage       = 5000
	PortEdgeFunctions = 9000
	PortStudio        = 3000

	// DefaultNetwork is the shared Docker bridge network connecting Kong and per-branch companions.
	DefaultNetwork = "dblab-supabase-net"

	// DefaultKongBaseURL is the base URL of the shared Kong gateway.
	DefaultKongBaseURL = "http://localhost:8000"

	// DefaultSiteURL is the fallback GoTrue SITE_URL for local branches.
	DefaultSiteURL = "http://localhost:3000"

	// Shared container names.
	SharedKongContainerName   = "dblab-sb-shared-kong"
	SharedStudioContainerName = "dblab-sb-shared-studio"

	bytesPerMiB int64 = 1024 * 1024
)

var nonDNSChars = regexp.MustCompile(`[^a-z0-9-]+`)

// ContainerSpec describes a single companion container with a strict memory limit.
type ContainerSpec struct {
	Service          string            `json:"service"`
	Name             string            `json:"name"`
	Image            string            `json:"image"`
	Shared           bool              `json:"shared,omitempty"`
	MemoryLimitMB    int64             `json:"memoryLimitMB"`
	MemoryLimitBytes int64             `json:"memoryLimitBytes"`
	Env              map[string]string `json:"env,omitempty"`
	Cmd              []string          `json:"cmd,omitempty"`
	ExposedPort      int               `json:"exposedPort,omitempty"`
	HostPort         int               `json:"hostPort,omitempty"`
	Labels           map[string]string `json:"labels,omitempty"`
	Network          string            `json:"network"`
	NetworkAliases   []string          `json:"networkAliases,omitempty"`
}

// KongRoute defines a dynamic upstream route mounted on the shared Kong gateway for a branch.
type KongRoute struct {
	Name        string   `json:"name"`
	ServiceName string   `json:"serviceName"`
	UpstreamURL string   `json:"upstreamUrl"`
	Paths       []string `json:"paths"`
	StripPath   bool     `json:"stripPath"`
}

// StackSpec holds the full declarative specification for a branch Supabase companion stack.
type StackSpec struct {
	BranchID              string                 `json:"branchId"`
	SanitizedBranch       string                 `json:"sanitizedBranch"`
	Profile               models.SupabaseProfile `json:"profile"`
	Network               string                 `json:"network"`
	KongBaseURL           string                 `json:"kongBaseUrl"`
	PerBranchMemoryMB     int64                  `json:"perBranchMemoryMB"`
	SharedMemoryMB        int64                  `json:"sharedMemoryMB"`
	BlockExternalWebhooks bool                   `json:"blockExternalWebhooks"`
	BlockExternalEmail    bool                   `json:"blockExternalEmail"`
	Containers            []ContainerSpec        `json:"containers"`
	KongRoutes            []KongRoute            `json:"kongRoutes"`
	KongDeclarativeYAML   string                 `json:"kongDeclarativeYaml,omitempty"`
	ComposeYAML           string                 `json:"composeYaml,omitempty"`
	URLs                  models.SupabaseURLs    `json:"urls"`
}

// SanitizeBranchName converts an arbitrary branch identifier into a Docker- and DNS-safe slug.
func SanitizeBranchName(branchID string) string {
	s := strings.ToLower(strings.TrimSpace(branchID))
	s = nonDNSChars.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-")
	if len(s) > 40 {
		s = strings.TrimRight(s[:40], "-")
	}

	return s
}

// BuildStackSpec constructs the exact container, memory-limit, Kong-route, and Compose
// specification for a branch under the requested Supabase profile.
func BuildStackSpec(branchID string, req models.SupabaseBranchRequest) (*StackSpec, error) {
	if strings.TrimSpace(branchID) == "" {
		return nil, fmt.Errorf("branch id must not be empty")
	}

	slug := SanitizeBranchName(branchID)
	if slug == "" {
		return nil, fmt.Errorf("branch id %q contains no valid identifier characters", branchID)
	}

	profile, err := models.ParseSupabaseProfile(string(req.Profile))
	if err != nil {
		return nil, err
	}

	network := strings.TrimSpace(req.SharedNetwork)
	if network == "" {
		network = DefaultNetwork
	}

	kongBase := strings.TrimRight(strings.TrimSpace(req.KongBaseURL), "/")
	if kongBase == "" {
		kongBase = DefaultKongBaseURL
	}

	siteURL := strings.TrimSpace(req.SiteURL)
	if siteURL == "" {
		siteURL = DefaultSiteURL
	}

	jwtSecret := strings.TrimSpace(req.JWTSecret)
	if jwtSecret == "" {
		jwtSecret = DefaultJWTSecret
	}

	dbConnStr := strings.TrimSpace(req.DBConnStr)
	if dbConnStr == "" {
		dbConnStr = fmt.Sprintf("postgres://postgres:postgres@dblab-clone-%s:5432/postgres?sslmode=disable", slug)
	}

	blockWebhooks := true
	if req.BlockExternalWebhooks != nil {
		blockWebhooks = *req.BlockExternalWebhooks
	}

	blockEmail := true
	if req.BlockExternalEmail != nil {
		blockEmail = *req.BlockExternalEmail
	}

	spec := &StackSpec{
		BranchID:              branchID,
		SanitizedBranch:       slug,
		Profile:               profile,
		Network:               network,
		KongBaseURL:           kongBase,
		BlockExternalWebhooks: blockWebhooks,
		BlockExternalEmail:    blockEmail,
		URLs: models.SupabaseURLs{
			Postgres: dbConnStr,
		},
	}

	// Profile "db": Postgres clone only (~150 MB), zero companion containers.
	if profile == models.SupabaseProfileDB {
		spec.PerBranchMemoryMB = MemLimitPostgresBaselineMB
		spec.SharedMemoryMB = 0
		return spec, nil
	}

	branchPrefix := fmt.Sprintf("dblab-sb-%s", slug)
	routePrefix := fmt.Sprintf("/b/%s", slug)

	baseLabels := func(service string, shared bool) map[string]string {
		labels := map[string]string{
			"dblab.supabase.managed": "true",
			"dblab.supabase.service": service,
			"dblab.supabase.profile": string(profile),
		}
		if shared {
			labels["dblab.supabase.shared"] = "true"
		} else {
			labels["dblab.supabase.branch"] = branchID
		}

		return labels
	}

	// Shared Kong gateway (amortized across all branches).
	kongSpec := ContainerSpec{
		Service:          "kong",
		Name:             SharedKongContainerName,
		Image:            ImageKong,
		Shared:           true,
		MemoryLimitMB:    MemLimitKongSharedMB,
		MemoryLimitBytes: MemLimitKongSharedMB * bytesPerMiB,
		ExposedPort:      PortKong,
		HostPort:         PortKong,
		Network:          network,
		NetworkAliases:   []string{"kong"},
		Labels:           baseLabels("kong", true),
		Env: map[string]string{
			"KONG_DATABASE":               "off",
			"KONG_DECLARATIVE_CONFIG":     "/var/lib/kong/kong.yml",
			"KONG_PROXY_LISTEN":           "0.0.0.0:8000",
			"KONG_ADMIN_LISTEN":           "127.0.0.1:8001",
			"KONG_PLUGINS":                "request-transformer,cors,key-auth,acl",
			"KONG_NGINX_WORKER_PROCESSES": "1",
		},
	}

	mailpitName := branchPrefix + "-mailpit"
	postgrestName := branchPrefix + "-postgrest"
	authName := branchPrefix + "-auth"

	mailpitSpec := ContainerSpec{
		Service:          "mailpit",
		Name:             mailpitName,
		Image:            ImageMailpit,
		Shared:           false,
		MemoryLimitMB:    MemLimitMailpitMB,
		MemoryLimitBytes: MemLimitMailpitMB * bytesPerMiB,
		ExposedPort:      PortMailpitHTTP,
		Network:          network,
		NetworkAliases:   []string{mailpitName, fmt.Sprintf("mailpit-%s", slug)},
		Labels:           baseLabels("mailpit", false),
		Env: map[string]string{
			"MP_SMTP_BIND_ADDR":           fmt.Sprintf("0.0.0.0:%d", PortMailpitSMTP),
			"MP_UI_BIND_ADDR":             fmt.Sprintf("0.0.0.0:%d", PortMailpitHTTP),
			"MP_MAX_MESSAGES":             "500",
			"MP_SMTP_AUTH_ACCEPT_ANY":     "1",
			"MP_SMTP_AUTH_ALLOW_INSECURE": "1",
		},
	}

	postgrestSpec := ContainerSpec{
		Service:          "postgrest",
		Name:             postgrestName,
		Image:            ImagePostgREST,
		Shared:           false,
		MemoryLimitMB:    MemLimitPostgRESTMB,
		MemoryLimitBytes: MemLimitPostgRESTMB * bytesPerMiB,
		ExposedPort:      PortPostgREST,
		Network:          network,
		NetworkAliases:   []string{postgrestName},
		Labels:           baseLabels("postgrest", false),
		Env: map[string]string{
			"PGRST_DB_URI":                      dbConnStr,
			"PGRST_DB_SCHEMAS":                  "public,storage,graphql_public",
			"PGRST_DB_ANON_ROLE":                RoleAnon,
			"PGRST_JWT_SECRET":                  jwtSecret,
			"PGRST_DB_POOL":                     "5",
			"PGRST_DB_POOL_ACQUISITION_TIMEOUT": "10",
			"PGRST_OPENAPI_MODE":                "follow-privileges",
		},
	}

	smtpHost := "mailpit"
	if !blockEmail {
		smtpHost = mailpitName
	}

	authEnv := map[string]string{
		"GOTRUE_API_HOST":               "0.0.0.0",
		"GOTRUE_API_PORT":               fmt.Sprintf("%d", PortGoTrue),
		"API_EXTERNAL_URL":              kongBase + routePrefix,
		"GOTRUE_DB_DRIVER":              "postgres",
		"GOTRUE_DB_DATABASE_URL":        dbConnStr,
		"GOTRUE_SITE_URL":               siteURL,
		"GOTRUE_JWT_SECRET":             jwtSecret,
		"GOTRUE_JWT_DEFAULT_GROUP_NAME": RoleAuthenticated,
		"GOTRUE_JWT_EXP":                "3600",
		"GOTRUE_EXTERNAL_EMAIL_ENABLED": "true",
		"GOTRUE_MAILER_AUTOCONFIRM":     "false",
		"GOTRUE_SMTP_HOST":              smtpHost,
		"GOTRUE_SMTP_PORT":              fmt.Sprintf("%d", PortMailpitSMTP),
		"GOTRUE_SMTP_ADMIN_EMAIL":       "admin@dblab.local",
		"GOTRUE_SMTP_SENDER_NAME":       "DBLab Local Auth",
		"GOTRUE_SMS_AUTOCONFIRM":        "true",
		"GOTRUE_DB_MAX_POOL_SIZE":       "4",
		"DBLAB_MAILPIT_CONTAINER":       mailpitName,
		"DBLAB_BLOCK_EXTERNAL_EMAIL":    fmt.Sprintf("%t", blockEmail),
		"DBLAB_BLOCK_EXTERNAL_WEBHOOKS": fmt.Sprintf("%t", blockWebhooks),
	}
	if blockEmail {
		// Wire SMTP directly to local Mailpit and disable external email hooks.
		authEnv["GOTRUE_SMTP_HOST"] = "mailpit"
		authEnv["GOTRUE_HOOK_SEND_EMAIL_ENABLED"] = "false"
		authEnv["GOTRUE_HOOK_SEND_SMS_ENABLED"] = "false"
	}
	if blockWebhooks {
		authEnv["GOTRUE_WEBHOOK_URL"] = ""
		authEnv["GOTRUE_HOOK_BEFORE_USER_CREATED_ENABLED"] = "false"
	}

	authSpec := ContainerSpec{
		Service:          "auth",
		Name:             authName,
		Image:            ImageGoTrue,
		Shared:           false,
		MemoryLimitMB:    MemLimitGoTrueMB,
		MemoryLimitBytes: MemLimitGoTrueMB * bytesPerMiB,
		ExposedPort:      PortGoTrue,
		Network:          network,
		NetworkAliases:   []string{authName},
		Labels:           baseLabels("auth", false),
		Env:              authEnv,
	}

	spec.Containers = append(spec.Containers, kongSpec, postgrestSpec, authSpec, mailpitSpec)
	spec.KongRoutes = append(spec.KongRoutes,
		KongRoute{
			Name:        fmt.Sprintf("%s-rest", slug),
			ServiceName: postgrestName,
			UpstreamURL: fmt.Sprintf("http://%s:%d", postgrestName, PortPostgREST),
			Paths:       []string{routePrefix + "/rest/v1"},
			StripPath:   true,
		},
		KongRoute{
			Name:        fmt.Sprintf("%s-auth", slug),
			ServiceName: authName,
			UpstreamURL: fmt.Sprintf("http://%s:%d", authName, PortGoTrue),
			Paths:       []string{routePrefix + "/auth/v1"},
			StripPath:   true,
		},
		KongRoute{
			Name:        fmt.Sprintf("%s-mailpit", slug),
			ServiceName: mailpitName,
			UpstreamURL: fmt.Sprintf("http://%s:%d", mailpitName, PortMailpitHTTP),
			Paths:       []string{routePrefix + "/mailpit"},
			StripPath:   true,
		},
	)

	spec.URLs.API = kongBase + routePrefix
	spec.URLs.REST = kongBase + routePrefix + "/rest/v1"
	spec.URLs.Auth = kongBase + routePrefix + "/auth/v1"
	spec.URLs.MailpitUI = kongBase + routePrefix + "/mailpit"
	spec.URLs.MailpitAPI = kongBase + routePrefix + "/mailpit/api/v1"

	if profile == models.SupabaseProfileFull {
		realtimeName := branchPrefix + "-realtime"
		storageName := branchPrefix + "-storage"
		functionsName := branchPrefix + "-functions"

		storageProxyEndpoint := fmt.Sprintf("http://host.docker.internal:2345/supabase/branch/%s/storage-proxy", slug)
		if req.StorageProxy != nil && strings.TrimSpace(req.StorageProxy.UpstreamURL) != "" {
			spec.URLs.StorageProxy = storageProxyEndpoint
		} else {
			spec.URLs.StorageProxy = storageProxyEndpoint
		}

		realtimeSpec := ContainerSpec{
			Service:          "realtime",
			Name:             realtimeName,
			Image:            ImageRealtime,
			Shared:           false,
			MemoryLimitMB:    MemLimitRealtimeMB,
			MemoryLimitBytes: MemLimitRealtimeMB * bytesPerMiB,
			ExposedPort:      PortRealtime,
			Network:          network,
			NetworkAliases:   []string{realtimeName},
			Labels:           baseLabels("realtime", false),
			Env: map[string]string{
				"PORT":                          fmt.Sprintf("%d", PortRealtime),
				"DB_URL":                        dbConnStr,
				"API_JWT_SECRET":                jwtSecret,
				"SECRET_KEY_BASE":               jwtSecret,
				"RLIMIT_NOFILE":                 "10000",
				"APP_NAME":                      "realtime",
				"SEED_SELF_HOST":                "true",
				"DBLAB_BLOCK_EXTERNAL_WEBHOOKS": fmt.Sprintf("%t", blockWebhooks),
			},
		}

		storageSpec := ContainerSpec{
			Service:          "storage",
			Name:             storageName,
			Image:            ImageStorage,
			Shared:           false,
			MemoryLimitMB:    MemLimitStorageMB,
			MemoryLimitBytes: MemLimitStorageMB * bytesPerMiB,
			ExposedPort:      PortStorage,
			Network:          network,
			NetworkAliases:   []string{storageName},
			Labels:           baseLabels("storage", false),
			Env: map[string]string{
				"POSTGREST_URL":               fmt.Sprintf("http://%s:%d", postgrestName, PortPostgREST),
				"PGRST_JWT_SECRET":            jwtSecret,
				"DATABASE_URL":                dbConnStr,
				"STORAGE_BACKEND":             "s3",
				"GLOBAL_S3_ENDPOINT":          storageProxyEndpoint,
				"GLOBAL_S3_FORCE_PATH_STYLE":  "true",
				"GLOBAL_S3_BUCKET":            fmt.Sprintf("dblab-branch-%s", slug),
				"REGION":                      "local",
				"TENANT_ID":                   slug,
				"ENABLE_IMAGE_TRANSFORMATION": "false",
			},
		}

		functionsEnv := map[string]string{
			"JWT_SECRET":                    jwtSecret,
			"SUPABASE_URL":                  kongBase + routePrefix,
			"SUPABASE_DB_URL":               dbConnStr,
			"VERIFY_JWT":                    "true",
			"DBLAB_BLOCK_EXTERNAL_WEBHOOKS": fmt.Sprintf("%t", blockWebhooks),
			"DBLAB_OUTBOUND_EGRESS":         "blocked",
		}
		if !blockWebhooks {
			functionsEnv["DBLAB_OUTBOUND_EGRESS"] = "allowed"
		}

		functionsSpec := ContainerSpec{
			Service:          "functions",
			Name:             functionsName,
			Image:            ImageEdgeRuntime,
			Shared:           false,
			MemoryLimitMB:    MemLimitEdgeFunctionsMB,
			MemoryLimitBytes: MemLimitEdgeFunctionsMB * bytesPerMiB,
			ExposedPort:      PortEdgeFunctions,
			Network:          network,
			NetworkAliases:   []string{functionsName},
			Labels:           baseLabels("functions", false),
			Cmd:              []string{"start", "--main-service", "/home/deno/functions/main"},
			Env:              functionsEnv,
		}

		studioSpec := ContainerSpec{
			Service:          "studio",
			Name:             SharedStudioContainerName,
			Image:            ImageStudio,
			Shared:           true,
			MemoryLimitMB:    MemLimitStudioSharedMB,
			MemoryLimitBytes: MemLimitStudioSharedMB * bytesPerMiB,
			ExposedPort:      PortStudio,
			HostPort:         3001,
			Network:          network,
			NetworkAliases:   []string{"studio"},
			Labels:           baseLabels("studio", true),
			Env: map[string]string{
				"STUDIO_PG_META_URL":             kongBase + routePrefix + "/pg",
				"SUPABASE_URL":                   kongBase + routePrefix,
				"SUPABASE_PUBLIC_URL":            kongBase + routePrefix,
				"STUDIO_BRANCH_SWITCHER_ENABLED": "true",
				"STUDIO_DEFAULT_BRANCH":          branchID,
				"NEXT_PUBLIC_ENABLE_LOGS":        "false",
			},
		}

		spec.Containers = append(spec.Containers, realtimeSpec, storageSpec, functionsSpec, studioSpec)
		spec.KongRoutes = append(spec.KongRoutes,
			KongRoute{
				Name:        fmt.Sprintf("%s-realtime", slug),
				ServiceName: realtimeName,
				UpstreamURL: fmt.Sprintf("http://%s:%d", realtimeName, PortRealtime),
				Paths:       []string{routePrefix + "/realtime/v1"},
				StripPath:   true,
			},
			KongRoute{
				Name:        fmt.Sprintf("%s-storage", slug),
				ServiceName: storageName,
				UpstreamURL: fmt.Sprintf("http://%s:%d", storageName, PortStorage),
				Paths:       []string{routePrefix + "/storage/v1"},
				StripPath:   true,
			},
			KongRoute{
				Name:        fmt.Sprintf("%s-functions", slug),
				ServiceName: functionsName,
				UpstreamURL: fmt.Sprintf("http://%s:%d", functionsName, PortEdgeFunctions),
				Paths:       []string{routePrefix + "/functions/v1"},
				StripPath:   true,
			},
		)

		spec.URLs.Realtime = kongBase + routePrefix + "/realtime/v1"
		spec.URLs.Storage = kongBase + routePrefix + "/storage/v1"
		spec.URLs.EdgeFunctions = kongBase + routePrefix + "/functions/v1"
		spec.URLs.Studio = "http://localhost:3001?branch=" + slug
	}

	var perBranchMB, sharedMB int64
	for _, c := range spec.Containers {
		if c.Shared {
			sharedMB += c.MemoryLimitMB
		} else {
			perBranchMB += c.MemoryLimitMB
		}
	}
	spec.PerBranchMemoryMB = perBranchMB
	spec.SharedMemoryMB = sharedMB

	kongYAML, err := RenderKongDeclarativeYAML(spec.KongRoutes)
	if err != nil {
		return nil, fmt.Errorf("render kong declarative config: %w", err)
	}
	spec.KongDeclarativeYAML = kongYAML

	composeYAML, err := RenderComposeYAML(spec)
	if err != nil {
		return nil, fmt.Errorf("render compose config: %w", err)
	}
	spec.ComposeYAML = composeYAML

	return spec, nil
}

// RenderKongDeclarativeYAML renders a Kong 2.x declarative YAML config for the supplied routes.
func RenderKongDeclarativeYAML(routes []KongRoute) (string, error) {
	type kongRouteDoc struct {
		Name      string   `yaml:"name"`
		Paths     []string `yaml:"paths"`
		StripPath bool     `yaml:"strip_path"`
	}
	type kongServiceDoc struct {
		Name   string         `yaml:"name"`
		URL    string         `yaml:"url"`
		Routes []kongRouteDoc `yaml:"routes"`
	}
	type kongDoc struct {
		FormatVersion string           `yaml:"_format_version"`
		Services      []kongServiceDoc `yaml:"services"`
	}

	doc := kongDoc{
		FormatVersion: "2.1",
		Services:      make([]kongServiceDoc, 0, len(routes)),
	}

	for _, r := range routes {
		doc.Services = append(doc.Services, kongServiceDoc{
			Name: r.ServiceName,
			URL:  r.UpstreamURL,
			Routes: []kongRouteDoc{
				{
					Name:      r.Name,
					Paths:     r.Paths,
					StripPath: r.StripPath,
				},
			},
		})
	}

	raw, err := yaml.Marshal(doc)
	if err != nil {
		return "", err
	}

	return string(raw), nil
}

// RenderComposeYAML renders a Docker Compose specification with explicit mem_limit caps.
func RenderComposeYAML(spec *StackSpec) (string, error) {
	type composeService struct {
		Image         string            `yaml:"image"`
		ContainerName string            `yaml:"container_name"`
		MemLimit      string            `yaml:"mem_limit"`
		Environment   map[string]string `yaml:"environment,omitempty"`
		Command       []string          `yaml:"command,omitempty"`
		Ports         []string          `yaml:"ports,omitempty"`
		Labels        map[string]string `yaml:"labels,omitempty"`
		Networks      []string          `yaml:"networks,omitempty"`
	}
	type composeDoc struct {
		Services map[string]composeService `yaml:"services"`
		Networks map[string]map[string]any `yaml:"networks"`
	}

	services := make(map[string]composeService, len(spec.Containers))
	for _, c := range spec.Containers {
		svc := composeService{
			Image:         c.Image,
			ContainerName: c.Name,
			MemLimit:      fmt.Sprintf("%dm", c.MemoryLimitMB),
			Environment:   c.Env,
			Command:       c.Cmd,
			Labels:        c.Labels,
			Networks:      []string{spec.Network},
		}
		if c.HostPort > 0 && c.ExposedPort > 0 {
			svc.Ports = []string{fmt.Sprintf("%d:%d", c.HostPort, c.ExposedPort)}
		}
		services[c.Service] = svc
	}

	doc := composeDoc{
		Services: services,
		Networks: map[string]map[string]any{
			spec.Network: {"external": false},
		},
	}

	raw, err := yaml.Marshal(doc)
	if err != nil {
		return "", err
	}

	return string(raw), nil
}

// sortedEnvSlice converts an env map into a deterministically ordered []string of KEY=VALUE.
func sortedEnvSlice(env map[string]string) []string {
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+env[k])
	}

	return out
}
