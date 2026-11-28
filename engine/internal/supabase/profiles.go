/*
2026 © Postgres.ai
*/

// Package supabase manages tiered per-branch Supabase companion stacks,
// auth JWT impersonation, safe side-effect sinks, and a CoW S3 storage proxy.
package supabase

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"regexp"
	"sort"
	"strconv"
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
	MemLimitPostgresBaselineMB  int64 = 150
	MemLimitKongSharedMB        int64 = 128
	MemLimitPostgRESTMB         int64 = 96
	MemLimitGoTrueMB            int64 = 96
	MemLimitMailpitMB           int64 = 58
	MemLimitRealtimeMB          int64 = 192
	MemLimitStorageMB           int64 = 128
	MemLimitEdgeFunctionsMB     int64 = 128
	MemLimitStudioSharedMB      int64 = 256
	MemLimitPreviewAppDefaultMB int64 = 256
	MemLimitPreviewAppMaxMB     int64 = 2048

	// Default ports for companion services.
	PortPostgres          = 5432
	PortKong              = 8000
	PortPostgREST         = 3000
	PortGoTrue            = 9999
	PortMailpitSMTP       = 1025
	PortMailpitHTTP       = 8025
	PortRealtime          = 4000
	PortStorage           = 5000
	PortEdgeFunctions     = 9000
	PortStudio            = 3000
	PortStudioHost        = 3001
	PortPreviewAppDefault = 3000

	// IsolatedKongPortBase and IsolatedKongPortRange define the loopback host-port range (18000..18999)
	// allocated to per-branch Kong containers when piiIsolated is enabled, avoiding PortKong (8000).
	IsolatedKongPortBase  = 18000
	IsolatedKongPortRange = 1000

	// IsolatedStudioPortBase and IsolatedStudioPortRange define the loopback host-port range (19000..19999)
	// allocated to per-branch Studio containers when piiIsolated is enabled, avoiding PortStudioHost (3001).
	IsolatedStudioPortBase  = 19000
	IsolatedStudioPortRange = 1000

	// CloneAliasPrefix prefixes the per-branch Postgres DNS alias inside a PII-isolated network.
	CloneAliasPrefix = "dblab-clone-"

	// DefaultEnginePort is the default Database Lab Engine HTTP port reachable from containers.
	DefaultEnginePort = 2345

	// DefaultNetwork is the shared Docker bridge network connecting Kong and per-branch companions.
	DefaultNetwork = "dblab-supabase-net"

	// InternalNetworkPrefix and InternalNetworkSuffix bracket per-branch zero-egress PII networks.
	InternalNetworkPrefix = "dblab-pii-"
	InternalNetworkSuffix = "-internal"

	// LoopbackHostIP binds exposed gateway ports strictly to the local loopback interface.
	LoopbackHostIP = "127.0.0.1"

	// ServicePreviewApp is the service name of the optional preview application container.
	ServicePreviewApp = "app"

	// DefaultKongBaseURL is the base URL of the shared Kong gateway.
	DefaultKongBaseURL = "http://localhost:8000"

	// DefaultSiteURL is the fallback GoTrue SITE_URL for local branches.
	DefaultSiteURL = "http://localhost:3000"

	// KongDeclarativeConfigPath is the in-container mount path for Kong declarative YAML config.
	KongDeclarativeConfigPath = "/kong/declarative/kong.yml"

	// HostGatewayExtraHost enables Linux Docker containers to reach host.docker.internal.
	HostGatewayExtraHost = "host.docker.internal:host-gateway"

	// Shared container names.
	SharedKongContainerName   = "dblab-sb-shared-kong"
	SharedStudioContainerName = "dblab-sb-shared-studio"

	// Container labels recording the effective network, PII-isolation state, and spec hash for drift detection.
	LabelContainerNetwork     = "dblab.supabase.network"
	LabelContainerPIIIsolated = "dblab.supabase.pii_isolated"
	LabelContainerSpecHash    = "dblab.supabase.spec_hash"

	bytesPerMiB                int64 = 1024 * 1024
	maxBranchSlugLen                 = 40
	slugHashLen                      = 8
	maxImageRefLen                   = 256
	maxEnvKeyLen                     = 128
	maxPortNumber                    = 65535
	previewAppInjectedEnvCount       = 5
	strTrue                          = "true"
	strFalse                         = "false"
	serviceKong                      = "kong"
	serviceStudio                    = "studio"
	outboundEgressBlocked            = "blocked"
	outboundEgressAllowed            = "allowed"
)

var (
	nonDNSChars             = regexp.MustCompile(`[^a-z0-9-]+`)
	managedDockerHostRegexp = regexp.MustCompile(`^(?:dblab-sb-|dblab-supa-|mailpit-)[a-z0-9-]+$`)
	validAppImageRefRegexp  = regexp.MustCompile(
		`^(?:[a-zA-Z0-9](?:[a-zA-Z0-9-]*[a-zA-Z0-9])?(?:\.[a-zA-Z0-9](?:[a-zA-Z0-9-]*[a-zA-Z0-9])?)*(?::[0-9]{1,5})?/)?` +
			`[a-z0-9]+(?:[._-][a-z0-9]+)*(?:/[a-z0-9]+(?:[._-][a-z0-9]+)*)*` +
			`(?::[a-zA-Z0-9_][a-zA-Z0-9._-]{0,127})?(?:@sha256:[a-fA-F0-9]{64})?$`,
	)
	validEnvKeyRegexp = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// InternalNetworkName returns the dedicated zero-egress Docker network name for a PII-isolated branch.
func InternalNetworkName(slug string) string {
	return InternalNetworkPrefix + slug + InternalNetworkSuffix
}

// CloneNetworkAlias returns the internal Docker DNS alias attached to a branch's Postgres clone
// container inside its PII-isolated bridge network.
func CloneNetworkAlias(slug string) string {
	return CloneAliasPrefix + slug
}

// IsolatedKongPort returns a deterministic loopback host port in 18000..18999 for a PII-isolated
// branch's dedicated Kong container, avoiding collisions with shared Kong on PortKong (8000).
func IsolatedKongPort(slug string) int {
	sum := sha256.Sum256([]byte(strings.TrimSpace(slug)))
	offset := int(binary.BigEndian.Uint32(sum[:]) % IsolatedKongPortRange)

	return IsolatedKongPortBase + offset
}

// IsolatedStudioPort returns a deterministic loopback host port in 19000..19999 for a PII-isolated
// branch's dedicated Studio container, avoiding collisions with shared Studio on PortStudioHost (3001).
func IsolatedStudioPort(slug string) int {
	sum := sha256.Sum256([]byte("studio:" + strings.TrimSpace(slug)))
	offset := int(binary.BigEndian.Uint32(sum[:]) % IsolatedStudioPortRange)

	return IsolatedStudioPortBase + offset
}

// ComputeContainerSpecHash produces a deterministic SHA-256 digest of all runtime-affecting fields
// of spec (image, network, aliases, internal flag, memory limit, ports, env, cmd, mounts, extra hosts)
// so containerMatchesSpec detects any spec drift and recreates the container.
func ComputeContainerSpecHash(spec ContainerSpec) string {
	h := sha256.New()
	writeField := func(k, v string) {
		_, _ = fmt.Fprintf(h, "%s=%s\x00", k, v)
	}

	writeField("image", strings.TrimSpace(spec.Image))
	writeField("network", strings.TrimSpace(spec.Network))
	writeField("internal", strconv.FormatBool(spec.Internal))
	writeField("mem_mb", strconv.FormatInt(spec.MemoryLimitMB, 10))
	writeField("mem_bytes", strconv.FormatInt(spec.MemoryLimitBytes, 10))
	writeField("exposed_port", strconv.Itoa(spec.ExposedPort))
	writeField("host_port", strconv.Itoa(spec.HostPort))
	writeField("host_ip", strings.TrimSpace(spec.HostIP))

	aliases := append([]string(nil), spec.NetworkAliases...)
	sort.Strings(aliases)

	for _, a := range aliases {
		writeField("alias", a)
	}

	for _, kv := range sortedEnvSlice(spec.Env) {
		writeField("env", kv)
	}

	for _, arg := range spec.Cmd {
		writeField("cmd", arg)
	}

	mounts := append([]MountSpec(nil), spec.Mounts...)
	sort.Slice(mounts, func(i, j int) bool {
		if mounts[i].Target != mounts[j].Target {
			return mounts[i].Target < mounts[j].Target
		}

		if mounts[i].Source != mounts[j].Source {
			return mounts[i].Source < mounts[j].Source
		}

		return !mounts[i].ReadOnly && mounts[j].ReadOnly
	})

	for _, m := range mounts {
		writeField("mount", fmt.Sprintf("%s:%s:%t", m.Source, m.Target, m.ReadOnly))
	}

	if !spec.Internal {
		extraHosts := append([]string(nil), spec.ExtraHosts...)
		sort.Strings(extraHosts)

		for _, eh := range extraHosts {
			writeField("extra_host", eh)
		}
	}

	return hex.EncodeToString(h.Sum(nil))
}

// rewriteIsolatedDBConnStr rewrites a Postgres connection string so isolated containers connect
// directly to internalHost over the zero-egress internal bridge instead of loopback/host IPs.
// It preserves the clone's actual PG_SERVER_PORT (e.g. 6000) when present, falling back to 5432.
func rewriteIsolatedDBConnStr(rawDSN, internalHost string) string {
	trimmed := strings.TrimSpace(rawDSN)
	defaultPortStr := strconv.Itoa(PortPostgres)
	defaultDSN := fmt.Sprintf(
		"postgres://postgres:postgres@%s:%s/postgres?sslmode=disable",
		internalHost,
		defaultPortStr,
	)

	if trimmed == "" {
		return defaultDSN
	}

	if strings.HasPrefix(trimmed, "postgres://") || strings.HasPrefix(trimmed, "postgresql://") {
		u, err := url.Parse(trimmed)
		if err != nil {
			return defaultDSN
		}

		portStr := strings.TrimSpace(u.Port())
		if portStr == "" {
			portStr = defaultPortStr
		}

		u.Host = net.JoinHostPort(internalHost, portStr)

		return u.String()
	}

	fields := strings.Fields(trimmed)
	if len(fields) == 0 {
		return defaultDSN
	}

	replacedHost := false
	hasPort := false

	for i, field := range fields {
		lower := strings.ToLower(field)

		switch {
		case strings.HasPrefix(lower, "host="):
			fields[i] = "host=" + internalHost
			replacedHost = true
		case strings.HasPrefix(lower, "port="):
			if strings.TrimSpace(field[len("port="):]) != "" {
				hasPort = true
			} else {
				fields[i] = "port=" + defaultPortStr
				hasPort = true
			}
		}
	}

	if !replacedHost {
		fields = append(fields, "host="+internalHost)
	}

	if !hasPort {
		fields = append(fields, "port="+defaultPortStr)
	}

	return strings.Join(fields, " ")
}

// extractDSNHost extracts the host component from either a postgres:// URL or a libpq DSN.
func extractDSNHost(rawDSN string) string {
	trimmed := strings.TrimSpace(rawDSN)
	if trimmed == "" {
		return ""
	}

	if strings.HasPrefix(trimmed, "postgres://") || strings.HasPrefix(trimmed, "postgresql://") {
		if u, err := url.Parse(trimmed); err == nil {
			return strings.TrimSpace(u.Hostname())
		}

		return ""
	}

	for _, field := range strings.Fields(trimmed) {
		if strings.HasPrefix(strings.ToLower(field), "host=") {
			return strings.Trim(strings.TrimSpace(field[len("host="):]), "'\"")
		}
	}

	return ""
}

// isLoopbackDBConnStr reports whether rawDSN targets a host loopback address (localhost, 127.0.0.1, ::1)
// that is unreachable as-is from inside companion Docker containers.
func isLoopbackDBConnStr(rawDSN string) bool {
	host := extractDSNHost(rawDSN)
	if host == "" {
		return false
	}

	if strings.EqualFold(host, "localhost") {
		return true
	}

	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.IsLoopback()
	}

	return false
}

// extractContainerHostFromDSN returns the container hostname embedded in rawDSN when it refers to
// a Docker container rather than loopback, host.docker.internal, or a literal IP address.
func extractContainerHostFromDSN(rawDSN string) string {
	host := extractDSNHost(rawDSN)
	if host == "" {
		return ""
	}

	lower := strings.ToLower(host)
	if lower == "localhost" || lower == "host.docker.internal" {
		return ""
	}

	if _, err := netip.ParseAddr(host); err == nil {
		return ""
	}

	return host
}

// ValidateAppContainerImage ensures a preview application container image reference is a safe OCI ref
// without shell metacharacters, flag injection, or privileged directives.
func ValidateAppContainerImage(raw string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}

	if len(trimmed) > maxImageRefLen {
		return fmt.Errorf("appContainerImage exceeds maximum length of %d characters", maxImageRefLen)
	}

	if strings.HasPrefix(trimmed, "-") {
		return fmt.Errorf("appContainerImage %q must not start with '-'", raw)
	}

	lower := strings.ToLower(trimmed)
	if strings.Contains(lower, "privileged") || strings.Contains(lower, "--cap-add") || strings.Contains(lower, "--net") {
		return fmt.Errorf("appContainerImage %q contains disallowed container flags", raw)
	}

	if strings.ContainsAny(trimmed, " \t\r\n\x00;|&$`()<>\\'\"*?!{}[]") {
		return fmt.Errorf("appContainerImage %q contains disallowed shell metacharacters", raw)
	}

	if strings.Contains(trimmed, "..") || strings.Contains(trimmed, "//") {
		return fmt.Errorf("appContainerImage %q contains invalid path sequence", raw)
	}

	if !validAppImageRefRegexp.MatchString(trimmed) {
		return fmt.Errorf("appContainerImage %q is not a valid container image reference", raw)
	}

	return nil
}

// ValidateAppContainerEnv validates user-provided environment variables for the preview app container.
func ValidateAppContainerEnv(env map[string]string) error {
	for k, v := range env {
		if len(k) == 0 || len(k) > maxEnvKeyLen || !validEnvKeyRegexp.MatchString(k) {
			return fmt.Errorf("invalid appContainerEnv variable name %q", k)
		}

		switch strings.ToUpper(k) {
		case "DOCKER_HOST", "LD_PRELOAD", "LD_LIBRARY_PATH":
			return fmt.Errorf("appContainerEnv variable %q is not allowed", k)
		}

		if strings.ContainsAny(v, "\x00\r\n") {
			return fmt.Errorf("appContainerEnv variable %q contains disallowed control characters", k)
		}
	}

	return nil
}

// MountSpec describes a bind mount attached to a companion container.
type MountSpec struct {
	Source   string `json:"source"`
	Target   string `json:"target"`
	ReadOnly bool   `json:"readOnly,omitempty"`
}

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
	HostIP           string            `json:"hostIp,omitempty"`
	Labels           map[string]string `json:"labels,omitempty"`
	Network          string            `json:"network"`
	NetworkAliases   []string          `json:"networkAliases,omitempty"`
	Internal         bool              `json:"internal,omitempty"`
	Mounts           []MountSpec       `json:"mounts,omitempty"`
	ExtraHosts       []string          `json:"extraHosts,omitempty"`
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
	NetworkIsolated       bool                   `json:"networkIsolated"`
	InternalNetwork       string                 `json:"internalNetwork,omitempty"`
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

// StackBuildOptions holds server-controlled options applied when building a StackSpec.
type StackBuildOptions struct {
	Slug               string
	EnginePort         int
	KongConfigFile     string
	IsolatedKongPort   int
	IsolatedStudioPort int
	CloneContainerName string
}

// SanitizeBranchName converts an arbitrary branch identifier into a Docker- and DNS-safe slug.
// The reserved slug "shared" is suffixed to prevent collisions with shared Kong/Studio containers.
func SanitizeBranchName(branchID string) string {
	s := strings.ToLower(strings.TrimSpace(branchID))
	s = nonDNSChars.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-")

	if len(s) > maxBranchSlugLen {
		s = strings.TrimRight(s[:maxBranchSlugLen], "-")
	}

	if s == "shared" {
		sum := sha256.Sum256([]byte(branchID))
		return "shared-" + hex.EncodeToString(sum[:])[:slugHashLen]
	}

	return s
}

// UniqueBranchSlug returns a DNS-safe slug for branchID guaranteed not to collide with
// any other branch in usedSlugs (map of slug -> ownerBranchID). When a collision occurs,
// a deterministic short SHA-256 hash suffix of branchID is appended.
func UniqueBranchSlug(branchID string, usedSlugs map[string]string) string {
	base := SanitizeBranchName(branchID)
	if base == "" {
		return ""
	}

	if owner, exists := usedSlugs[base]; !exists || owner == branchID {
		return base
	}

	sum := sha256.Sum256([]byte(branchID))
	hashHex := hex.EncodeToString(sum[:])[:slugHashLen]
	maxPrefix := maxBranchSlugLen - slugHashLen - 1

	prefix := base
	if len(prefix) > maxPrefix {
		prefix = strings.TrimRight(prefix[:maxPrefix], "-")
	}

	candidate := prefix + "-" + hashHex
	if owner, exists := usedSlugs[candidate]; !exists || owner == branchID {
		return candidate
	}

	for i := 1; ; i++ {
		suffix := "-" + hashHex + "-" + strconv.Itoa(i)
		limit := maxBranchSlugLen - len(suffix)

		p := base
		if limit > 0 && len(p) > limit {
			p = strings.TrimRight(p[:limit], "-")
		}

		next := p + suffix
		if owner, exists := usedSlugs[next]; !exists || owner == branchID {
			return next
		}
	}
}

// ValidateInternalServiceURL ensures a service URL points exclusively to a loopback address
// or a managed Supabase Docker network container hostname, preventing SSRF.
func ValidateInternalServiceURL(rawURL string) error {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return fmt.Errorf("parse service url: %w", err)
	}

	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("unsupported service url scheme %q: must be http or https", u.Scheme)
	}

	if u.User != nil {
		return fmt.Errorf("userinfo is not allowed in internal service url")
	}

	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" {
		return fmt.Errorf("service url host must not be empty")
	}

	if host == "localhost" {
		return nil
	}

	if addr, err := netip.ParseAddr(host); err == nil {
		if addr.IsLoopback() {
			return nil
		}

		return fmt.Errorf("internal service host %q must be loopback", host)
	}

	if host == serviceKong || host == "mailpit" || managedDockerHostRegexp.MatchString(host) {
		return nil
	}

	return fmt.Errorf("internal service host %q is not an allowed loopback or docker network host", host)
}

// BuildStackSpec constructs the exact container, memory-limit, Kong-route, and Compose
// specification for a branch under the requested Supabase profile.
func BuildStackSpec(branchID string, req models.SupabaseBranchRequest) (*StackSpec, error) {
	return BuildStackSpecWithOptions(branchID, req, StackBuildOptions{})
}

// BuildStackSpecWithOptions constructs a StackSpec using server-controlled slug, port,
// and Kong declarative config mount options.
func BuildStackSpecWithOptions(
	branchID string,
	req models.SupabaseBranchRequest,
	opts StackBuildOptions,
) (*StackSpec, error) {
	if strings.TrimSpace(branchID) == "" {
		return nil, fmt.Errorf("branch id must not be empty")
	}

	slug := strings.TrimSpace(opts.Slug)
	if slug == "" {
		slug = SanitizeBranchName(branchID)
	}

	if slug == "" {
		return nil, fmt.Errorf("branch id %q contains no valid identifier characters", branchID)
	}

	profile, err := models.ParseSupabaseProfile(string(req.Profile))
	if err != nil {
		return nil, err
	}

	piiIsolated, err := req.IsPIIIsolated()
	if err != nil {
		return nil, err
	}

	appImage := strings.TrimSpace(req.AppContainerImage)
	if err := ValidateAppContainerImage(appImage); err != nil {
		return nil, err
	}

	if err := ValidateAppContainerEnv(req.AppContainerEnv); err != nil {
		return nil, err
	}

	if req.AppContainerPort < 0 || req.AppContainerPort > maxPortNumber {
		return nil, fmt.Errorf("invalid appContainerPort %d: expected 1..%d", req.AppContainerPort, maxPortNumber)
	}

	if req.AppContainerMemoryMB < 0 || req.AppContainerMemoryMB > MemLimitPreviewAppMaxMB {
		return nil, fmt.Errorf(
			"invalid appContainerMemoryMB %d: expected 1..%d",
			req.AppContainerMemoryMB,
			MemLimitPreviewAppMaxMB,
		)
	}

	network := strings.TrimSpace(req.SharedNetwork)
	if network == "" {
		network = DefaultNetwork
	}

	internalNet := ""
	isolatedKongPort := 0
	isolatedStudioPort := 0

	if piiIsolated {
		internalNet = InternalNetworkName(slug)
		network = internalNet
		isolatedKongPort = opts.IsolatedKongPort

		if isolatedKongPort <= 0 || isolatedKongPort > maxPortNumber {
			isolatedKongPort = IsolatedKongPort(slug)
		}

		isolatedStudioPort = opts.IsolatedStudioPort
		if isolatedStudioPort <= 0 || isolatedStudioPort > maxPortNumber {
			isolatedStudioPort = IsolatedStudioPort(slug)
		}
	}

	kongBase := strings.TrimRight(strings.TrimSpace(req.KongBaseURL), "/")
	if kongBase == "" {
		if piiIsolated {
			kongBase = fmt.Sprintf("http://%s:%d", LoopbackHostIP, isolatedKongPort)
		} else {
			kongBase = DefaultKongBaseURL
		}
	}

	if err := ValidateInternalServiceURL(kongBase); err != nil {
		return nil, fmt.Errorf("invalid kong base url: %w", err)
	}

	enginePort := opts.EnginePort
	if enginePort <= 0 {
		enginePort = DefaultEnginePort
	}

	siteURL := strings.TrimSpace(req.SiteURL)
	if siteURL == "" {
		siteURL = DefaultSiteURL
	}

	jwtSecret := strings.TrimSpace(req.JWTSecret)
	if jwtSecret == "" {
		generated, genErr := GenerateJWTSecret()
		if genErr != nil {
			return nil, fmt.Errorf("generate jwt secret: %w", genErr)
		}

		jwtSecret = generated
	}

	cloneAlias := CloneNetworkAlias(slug)

	dbConnStr := strings.TrimSpace(req.DBConnStr)
	if dbConnStr == "" {
		dbConnStr = fmt.Sprintf(
			"postgres://postgres:postgres@%s:%d/postgres?sslmode=disable",
			cloneAlias,
			PortPostgres,
		)
	} else if piiIsolated {
		dbConnStr = rewriteIsolatedDBConnStr(dbConnStr, cloneAlias)
	}

	// Companion containers run on Docker bridge networks where localhost/127.0.0.1 refers to the
	// companion container itself, not the Postgres clone. Rewrite loopback DSNs to the attached
	// clone alias (or host.docker.internal when no clone container name is known) while keeping
	// spec.URLs.Postgres host-facing for engine/client callers.
	containerDBConnStr := dbConnStr

	var dbExtraHosts []string

	if !piiIsolated && isLoopbackDBConnStr(dbConnStr) {
		if strings.TrimSpace(opts.CloneContainerName) != "" {
			containerDBConnStr = rewriteIsolatedDBConnStr(dbConnStr, cloneAlias)
		} else {
			containerDBConnStr = rewriteIsolatedDBConnStr(dbConnStr, "host.docker.internal")
			dbExtraHosts = []string{HostGatewayExtraHost}
		}
	}

	blockWebhooks := true

	if req.BlockExternalWebhooks != nil {
		if piiIsolated && !*req.BlockExternalWebhooks {
			return nil, fmt.Errorf("blockExternalWebhooks cannot be disabled when piiIsolated is enabled")
		}

		blockWebhooks = *req.BlockExternalWebhooks
	}

	blockEmail := true

	if req.BlockExternalEmail != nil {
		if piiIsolated && !*req.BlockExternalEmail {
			return nil, fmt.Errorf("blockExternalEmail cannot be disabled when piiIsolated is enabled")
		}

		blockEmail = *req.BlockExternalEmail
	}

	if piiIsolated {
		blockWebhooks = true
		blockEmail = true
	}

	spec := &StackSpec{
		BranchID:              branchID,
		SanitizedBranch:       slug,
		Profile:               profile,
		Network:               network,
		NetworkIsolated:       piiIsolated,
		InternalNetwork:       internalNet,
		KongBaseURL:           kongBase,
		BlockExternalWebhooks: blockWebhooks,
		BlockExternalEmail:    blockEmail,
		URLs: models.SupabaseURLs{
			Postgres: dbConnStr,
		},
	}

	branchPrefix := branchContainerPrefix(slug)
	routePrefix := fmt.Sprintf("/b/%s", slug)

	baseLabels := func(service string, shared bool) map[string]string {
		labels := map[string]string{
			"dblab.supabase.managed":  strTrue,
			"dblab.supabase.service":  service,
			"dblab.supabase.profile":  string(profile),
			LabelContainerNetwork:     network,
			LabelContainerPIIIsolated: strconv.FormatBool(piiIsolated),
		}
		if shared {
			labels["dblab.supabase.shared"] = strTrue
		} else {
			labels["dblab.supabase.branch"] = branchID
		}

		if piiIsolated {
			labels["dblab.pii.isolated"] = strTrue
		}

		return labels
	}

	// Profile "db": Postgres clone only (~150 MB), plus optional preview app container.
	if profile == models.SupabaseProfileDB {
		spec.PerBranchMemoryMB = MemLimitPostgresBaselineMB
		spec.SharedMemoryMB = 0

		if appImage != "" {
			appSpec := buildPreviewAppContainerSpec(
				branchID, branchPrefix, network, containerDBConnStr, "", appImage,
				req.AppContainerEnv, req.AppContainerPort, req.AppContainerMemoryMB,
				piiIsolated, blockWebhooks, dbExtraHosts, baseLabels,
			)
			spec.Containers = append(spec.Containers, appSpec)
			spec.PerBranchMemoryMB += appSpec.MemoryLimitMB
			spec.URLs.App = fmt.Sprintf("http://%s:%d", appSpec.Name, appSpec.ExposedPort)
		}

		if piiIsolated || len(spec.Containers) > 0 {
			composeYAML, err := RenderComposeYAML(spec)
			if err != nil {
				return nil, fmt.Errorf("render compose config: %w", err)
			}

			spec.ComposeYAML = composeYAML
		}

		return spec, nil
	}

	// Shared Kong gateway in normal mode; dedicated per-branch loopback-only Kong in PII-isolated mode.
	kongName := SharedKongContainerName
	kongShared := true
	kongHostIP := ""
	kongHostPort := PortKong

	if piiIsolated {
		kongName = branchPrefix + "-kong"
		kongShared = false
		kongHostIP = LoopbackHostIP
		kongHostPort = isolatedKongPort
	}

	kongSpec := ContainerSpec{
		Service:          serviceKong,
		Name:             kongName,
		Image:            ImageKong,
		Shared:           kongShared,
		MemoryLimitMB:    MemLimitKongSharedMB,
		MemoryLimitBytes: MemLimitKongSharedMB * bytesPerMiB,
		ExposedPort:      PortKong,
		HostPort:         kongHostPort,
		HostIP:           kongHostIP,
		Network:          network,
		NetworkAliases:   []string{serviceKong},
		Internal:         piiIsolated,
		Labels:           baseLabels(serviceKong, kongShared),
		Env: map[string]string{
			"KONG_DATABASE":               "off",
			"KONG_DECLARATIVE_CONFIG":     KongDeclarativeConfigPath,
			"KONG_PROXY_LISTEN":           "0.0.0.0:8000",
			"KONG_ADMIN_LISTEN":           "127.0.0.1:8001",
			"KONG_PLUGINS":                "request-transformer,cors,key-auth,acl",
			"KONG_NGINX_WORKER_PROCESSES": "1",
		},
	}

	if strings.TrimSpace(opts.KongConfigFile) != "" {
		kongSpec.Mounts = []MountSpec{
			{
				Source:   opts.KongConfigFile,
				Target:   KongDeclarativeConfigPath,
				ReadOnly: true,
			},
		}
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
		Internal:         piiIsolated,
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
		Internal:         piiIsolated,
		ExtraHosts:       append([]string(nil), dbExtraHosts...),
		Labels:           baseLabels("postgrest", false),
		Env: map[string]string{
			"PGRST_DB_URI":                      containerDBConnStr,
			"PGRST_DB_SCHEMAS":                  "public,storage,graphql_public",
			"PGRST_DB_ANON_ROLE":                RoleAnon,
			"PGRST_JWT_SECRET":                  jwtSecret,
			"PGRST_DB_POOL":                     "5",
			"PGRST_DB_POOL_ACQUISITION_TIMEOUT": "10",
			"PGRST_OPENAPI_MODE":                "follow-privileges",
		},
	}

	// Always point GoTrue SMTP at this branch's actual Mailpit container on the Docker network.
	authEnv := map[string]string{
		"GOTRUE_API_HOST":               "0.0.0.0",
		"GOTRUE_API_PORT":               strconv.Itoa(PortGoTrue),
		"API_EXTERNAL_URL":              kongBase + routePrefix,
		"GOTRUE_DB_DRIVER":              "postgres",
		"GOTRUE_DB_DATABASE_URL":        containerDBConnStr,
		"GOTRUE_SITE_URL":               siteURL,
		"GOTRUE_JWT_SECRET":             jwtSecret,
		"GOTRUE_JWT_DEFAULT_GROUP_NAME": RoleAuthenticated,
		"GOTRUE_JWT_EXP":                "3600",
		"GOTRUE_EXTERNAL_EMAIL_ENABLED": strTrue,
		"GOTRUE_MAILER_AUTOCONFIRM":     strFalse,
		"GOTRUE_SMTP_HOST":              mailpitName,
		"GOTRUE_SMTP_PORT":              strconv.Itoa(PortMailpitSMTP),
		"GOTRUE_SMTP_ADMIN_EMAIL":       "admin@dblab.local",
		"GOTRUE_SMTP_SENDER_NAME":       "DBLab Local Auth",
		"GOTRUE_SMS_AUTOCONFIRM":        strTrue,
		"GOTRUE_DB_MAX_POOL_SIZE":       "4",
		"DBLAB_MAILPIT_CONTAINER":       mailpitName,
		"DBLAB_BLOCK_EXTERNAL_EMAIL":    strconv.FormatBool(blockEmail),
		"DBLAB_BLOCK_EXTERNAL_WEBHOOKS": strconv.FormatBool(blockWebhooks),
	}

	if piiIsolated {
		authEnv["DBLAB_NETWORK_ISOLATED"] = strTrue
		authEnv["DBLAB_OUTBOUND_EGRESS"] = outboundEgressBlocked
	}

	if blockEmail {
		// Disable external email/SMS hooks while keeping SMTP pointed at the branch Mailpit container.
		authEnv["GOTRUE_SMTP_HOST"] = mailpitName
		authEnv["GOTRUE_HOOK_SEND_EMAIL_ENABLED"] = strFalse
		authEnv["GOTRUE_HOOK_SEND_SMS_ENABLED"] = strFalse
	}

	if blockWebhooks {
		authEnv["GOTRUE_WEBHOOK_URL"] = ""
		authEnv["GOTRUE_HOOK_BEFORE_USER_CREATED_ENABLED"] = strFalse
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
		Internal:         piiIsolated,
		ExtraHosts:       append([]string(nil), dbExtraHosts...),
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
		appendFullProfileServices(
			spec,
			branchID,
			slug,
			branchPrefix,
			routePrefix,
			network,
			kongBase,
			containerDBConnStr,
			jwtSecret,
			postgrestName,
			enginePort,
			isolatedStudioPort,
			blockWebhooks,
			piiIsolated,
			dbExtraHosts,
			baseLabels,
		)
	}

	if appImage != "" {
		appSpec := buildPreviewAppContainerSpec(
			branchID, branchPrefix, network, containerDBConnStr, kongBase+routePrefix, appImage,
			req.AppContainerEnv, req.AppContainerPort, req.AppContainerMemoryMB,
			piiIsolated, blockWebhooks, dbExtraHosts, baseLabels,
		)
		spec.Containers = append(spec.Containers, appSpec)
		spec.KongRoutes = append(spec.KongRoutes, KongRoute{
			Name:        fmt.Sprintf("%s-app", slug),
			ServiceName: appSpec.Name,
			UpstreamURL: fmt.Sprintf("http://%s:%d", appSpec.Name, appSpec.ExposedPort),
			Paths:       []string{routePrefix + "/app"},
			StripPath:   true,
		})
		spec.URLs.App = kongBase + routePrefix + "/app"
	}

	if piiIsolated {
		// Defense-in-depth: strip host-gateway extra hosts and disallow 0.0.0.0 host bindings.
		for i := range spec.Containers {
			spec.Containers[i].ExtraHosts = nil
			spec.Containers[i].Internal = true

			if spec.Containers[i].HostPort > 0 {
				spec.Containers[i].HostIP = LoopbackHostIP
			}
		}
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

// branchContainerPrefix returns the name prefix shared by the containers a branch owns.
func branchContainerPrefix(slug string) string {
	return fmt.Sprintf("dblab-sb-%s", slug)
}

func previewAppContainerName(branchPrefix string) string {
	return branchPrefix + "-" + ServicePreviewApp
}

func buildPreviewAppContainerSpec(
	branchID, branchPrefix, network, dbConnStr, supabaseURL, image string,
	userEnv map[string]string,
	appPort int,
	memMB int64,
	piiIsolated, blockWebhooks bool,
	extraHosts []string,
	baseLabels func(service string, shared bool) map[string]string,
) ContainerSpec {
	if appPort <= 0 {
		appPort = PortPreviewAppDefault
	}

	if memMB <= 0 {
		memMB = MemLimitPreviewAppDefaultMB
	}

	appName := previewAppContainerName(branchPrefix)

	env := make(map[string]string, len(userEnv)+previewAppInjectedEnvCount)
	for k, v := range userEnv {
		env[k] = v
	}

	// Always point the preview app at this branch's Postgres container and stamp isolation flags.
	env["DATABASE_URL"] = dbConnStr
	env["DBLAB_BRANCH_ID"] = branchID
	env["DBLAB_NETWORK_ISOLATED"] = strconv.FormatBool(piiIsolated)

	if supabaseURL != "" {
		if _, exists := env["SUPABASE_URL"]; !exists {
			env["SUPABASE_URL"] = supabaseURL
		}
	}

	if piiIsolated || blockWebhooks {
		env["DBLAB_OUTBOUND_EGRESS"] = outboundEgressBlocked
	} else {
		env["DBLAB_OUTBOUND_EGRESS"] = outboundEgressAllowed
	}

	return ContainerSpec{
		Service:          ServicePreviewApp,
		Name:             appName,
		Image:            image,
		Shared:           false,
		MemoryLimitMB:    memMB,
		MemoryLimitBytes: memMB * bytesPerMiB,
		ExposedPort:      appPort,
		HostPort:         0, // Internal-only; never expose public host ports on preview app containers.
		Network:          network,
		NetworkAliases:   []string{appName, ServicePreviewApp},
		Internal:         piiIsolated,
		ExtraHosts:       append([]string(nil), extraHosts...),
		Labels:           baseLabels(ServicePreviewApp, false),
		Env:              env,
	}
}

func appendFullProfileServices(
	spec *StackSpec,
	branchID, slug, branchPrefix, routePrefix, network, kongBase, dbConnStr, jwtSecret, postgrestName string,
	enginePort, isolatedStudioPort int,
	blockWebhooks bool,
	piiIsolated bool,
	dbExtraHosts []string,
	baseLabels func(service string, shared bool) map[string]string,
) {
	realtimeName := branchPrefix + "-realtime"
	storageName := branchPrefix + "-storage"
	functionsName := branchPrefix + "-functions"

	realtimeEnv := map[string]string{
		"PORT":                          strconv.Itoa(PortRealtime),
		"DB_URL":                        dbConnStr,
		"API_JWT_SECRET":                jwtSecret,
		"SECRET_KEY_BASE":               jwtSecret,
		"RLIMIT_NOFILE":                 "10000",
		"APP_NAME":                      "realtime",
		"SEED_SELF_HOST":                strTrue,
		"DBLAB_BLOCK_EXTERNAL_WEBHOOKS": strconv.FormatBool(blockWebhooks),
	}
	if piiIsolated {
		realtimeEnv["DBLAB_NETWORK_ISOLATED"] = strTrue
		realtimeEnv["DBLAB_OUTBOUND_EGRESS"] = outboundEgressBlocked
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
		Internal:         piiIsolated,
		ExtraHosts:       append([]string(nil), dbExtraHosts...),
		Labels:           baseLabels("realtime", false),
		Env:              realtimeEnv,
	}

	storageEnv := map[string]string{
		"POSTGREST_URL":               fmt.Sprintf("http://%s:%d", postgrestName, PortPostgREST),
		"PGRST_JWT_SECRET":            jwtSecret,
		"DATABASE_URL":                dbConnStr,
		"GLOBAL_S3_BUCKET":            fmt.Sprintf("dblab-branch-%s", slug),
		"REGION":                      "local",
		"TENANT_ID":                   slug,
		"ENABLE_IMAGE_TRANSFORMATION": strFalse,
	}

	var storageExtraHosts []string

	if piiIsolated {
		// In zero-egress PII isolation mode, never attach host.docker.internal or external proxy endpoints.
		storageEnv["STORAGE_BACKEND"] = "file"
		storageEnv["FILE_STORAGE_BACKEND_PATH"] = "/var/lib/storage"
		storageEnv["DBLAB_NETWORK_ISOLATED"] = strTrue
		storageEnv["DBLAB_OUTBOUND_EGRESS"] = outboundEgressBlocked
	} else {
		storageProxyEndpoint := fmt.Sprintf(
			"http://host.docker.internal:%d/supabase/branch/%s/storage",
			enginePort,
			url.PathEscape(branchID),
		)
		spec.URLs.StorageProxy = storageProxyEndpoint
		storageEnv["STORAGE_BACKEND"] = "s3"
		storageEnv["GLOBAL_S3_ENDPOINT"] = storageProxyEndpoint
		storageEnv["GLOBAL_S3_FORCE_PATH_STYLE"] = strTrue
		storageExtraHosts = []string{HostGatewayExtraHost}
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
		Internal:         piiIsolated,
		ExtraHosts:       storageExtraHosts,
		Labels:           baseLabels("storage", false),
		Env:              storageEnv,
	}

	functionsEnv := map[string]string{
		"JWT_SECRET":                    jwtSecret,
		"SUPABASE_URL":                  kongBase + routePrefix,
		"SUPABASE_DB_URL":               dbConnStr,
		"VERIFY_JWT":                    strTrue,
		"DBLAB_BLOCK_EXTERNAL_WEBHOOKS": strconv.FormatBool(blockWebhooks),
		"DBLAB_OUTBOUND_EGRESS":         outboundEgressBlocked,
	}
	if !blockWebhooks && !piiIsolated {
		functionsEnv["DBLAB_OUTBOUND_EGRESS"] = outboundEgressAllowed
	}

	if piiIsolated {
		functionsEnv["DBLAB_NETWORK_ISOLATED"] = strTrue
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
		Internal:         piiIsolated,
		ExtraHosts:       append([]string(nil), dbExtraHosts...),
		Labels:           baseLabels("functions", false),
		Cmd:              []string{"start", "--main-service", "/home/deno/functions/main"},
		Env:              functionsEnv,
	}

	studioName := SharedStudioContainerName
	studioShared := true
	studioHostIP := ""
	studioHostPort := PortStudioHost

	if piiIsolated {
		studioName = branchPrefix + "-studio"
		studioShared = false
		studioHostIP = LoopbackHostIP
		studioHostPort = isolatedStudioPort

		if studioHostPort <= 0 || studioHostPort > maxPortNumber {
			studioHostPort = IsolatedStudioPort(slug)
		}
	}

	studioSpec := ContainerSpec{
		Service:          serviceStudio,
		Name:             studioName,
		Image:            ImageStudio,
		Shared:           studioShared,
		MemoryLimitMB:    MemLimitStudioSharedMB,
		MemoryLimitBytes: MemLimitStudioSharedMB * bytesPerMiB,
		ExposedPort:      PortStudio,
		HostPort:         studioHostPort,
		HostIP:           studioHostIP,
		Network:          network,
		NetworkAliases:   []string{serviceStudio},
		Internal:         piiIsolated,
		Labels:           baseLabels(serviceStudio, studioShared),
		Env: map[string]string{
			"STUDIO_PG_META_URL":             kongBase + routePrefix + "/pg",
			"SUPABASE_URL":                   kongBase + routePrefix,
			"SUPABASE_PUBLIC_URL":            kongBase + routePrefix,
			"STUDIO_BRANCH_SWITCHER_ENABLED": strTrue,
			"STUDIO_DEFAULT_BRANCH":          branchID,
			"NEXT_PUBLIC_ENABLE_LOGS":        strFalse,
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

	if piiIsolated {
		spec.URLs.Studio = fmt.Sprintf("http://%s:%d?branch=%s", LoopbackHostIP, studioHostPort, slug)
	} else {
		spec.URLs.Studio = fmt.Sprintf("http://localhost:%d?branch=%s", studioHostPort, slug)
	}
}

// MergeKongRoutes merges routes from multiple active branch StackSpecs in deterministic order.
func MergeKongRoutes(specs []*StackSpec) []KongRoute {
	ordered := make([]*StackSpec, 0, len(specs))

	for _, s := range specs {
		if s != nil && len(s.KongRoutes) > 0 {
			ordered = append(ordered, s)
		}
	}

	sort.Slice(ordered, func(i, j int) bool {
		return ordered[i].BranchID < ordered[j].BranchID
	})

	seen := make(map[string]struct{})

	var merged []KongRoute

	for _, s := range ordered {
		for _, r := range s.KongRoutes {
			if _, dup := seen[r.Name]; dup {
				continue
			}

			seen[r.Name] = struct{}{}

			merged = append(merged, r)
		}
	}

	return merged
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
		Volumes       []string          `yaml:"volumes,omitempty"`
		ExtraHosts    []string          `yaml:"extra_hosts,omitempty"`
		Labels        map[string]string `yaml:"labels,omitempty"`
		Networks      []string          `yaml:"networks,omitempty"`
	}

	type composeDoc struct {
		Services map[string]composeService `yaml:"services"`
		Networks map[string]map[string]any `yaml:"networks"`
	}

	services := make(map[string]composeService, len(spec.Containers))

	for _, c := range spec.Containers {
		extraHosts := c.ExtraHosts
		if spec.NetworkIsolated {
			extraHosts = nil
		}

		svc := composeService{
			Image:         c.Image,
			ContainerName: c.Name,
			MemLimit:      fmt.Sprintf("%dm", c.MemoryLimitMB),
			Environment:   c.Env,
			Command:       c.Cmd,
			ExtraHosts:    extraHosts,
			Labels:        c.Labels,
			Networks:      []string{spec.Network},
		}

		if c.HostPort > 0 && c.ExposedPort > 0 {
			if spec.NetworkIsolated || c.HostIP != "" {
				hostIP := strings.TrimSpace(c.HostIP)
				if hostIP == "" {
					hostIP = LoopbackHostIP
				}

				svc.Ports = []string{fmt.Sprintf("%s:%d:%d", hostIP, c.HostPort, c.ExposedPort)}
			} else {
				svc.Ports = []string{fmt.Sprintf("%d:%d", c.HostPort, c.ExposedPort)}
			}
		}

		for _, m := range c.Mounts {
			entry := fmt.Sprintf("%s:%s", m.Source, m.Target)
			if m.ReadOnly {
				entry += ":ro"
			}

			svc.Volumes = append(svc.Volumes, entry)
		}

		services[c.Service] = svc
	}

	netDef := map[string]any{"external": false}
	if spec.NetworkIsolated {
		netDef = map[string]any{
			"driver":   "bridge",
			"internal": true,
		}
	}

	doc := composeDoc{
		Services: services,
		Networks: map[string]map[string]any{
			spec.Network: netDef,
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
