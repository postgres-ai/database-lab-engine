/*
2026 © Postgres.ai
*/

package pull

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const (
	remotesDirMode  = 0o750
	remotesFileMode = 0o600
)

var (
	// ErrRemoteNotFound is returned when a remote name is not configured.
	ErrRemoteNotFound = errors.New("remote not found")
	// ErrRemoteExists is returned when adding a remote whose name already exists.
	ErrRemoteExists = errors.New("remote already exists")

	remoteNameRegexp = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,63}$`)
	// Only DBLAB_REMOTE_* environment variables may be referenced as remote verification tokens
	// to prevent exfiltrating arbitrary secrets such as PGPASSWORD or AWS_SECRET_ACCESS_KEY.
	envVarRegexp = regexp.MustCompile(`^DBLAB_REMOTE_[A-Z0-9_]+$`)

	// cloudMetadataIPs lists cloud instance metadata endpoints that must be blocked unconditionally,
	// even when AllowPrivateRemotes is enabled (AWS/GCP/Azure, AWS IPv6 IMDS, GCP IPv6, EKS Pod Identity,
	// Alibaba Cloud, Azure WireServer, and OCI classic).
	cloudMetadataIPs = []net.IP{
		net.ParseIP("169.254.169.254").To4(),
		net.ParseIP("168.63.129.16").To4(),
		net.ParseIP("192.0.0.192").To4(),
		net.ParseIP("100.100.100.200").To4(),
		net.ParseIP("fd00:ec2::254"),
		net.ParseIP("fd20:ce::254"),
		net.ParseIP("fd00:ec2::23"),
	}
)

// IsValidRemoteName reports whether name is a safe remote identifier.
func IsValidRemoteName(name string) bool {
	return remoteNameRegexp.MatchString(name)
}

// IsValidTokenEnv reports whether envName matches the strict DBLAB_REMOTE_* allowlist.
func IsValidTokenEnv(envName string) bool {
	return envVarRegexp.MatchString(envName)
}

// RemotePolicy controls which non-public remote IP classes are allowed for pull/push sync.
// Both flags default to false (SSRF-safe). Cloud metadata and link-local ranges remain blocked unconditionally.
type RemotePolicy struct {
	AllowLoopback       bool
	AllowPrivateRemotes bool
}

// ValidateRemoteURL verifies that rawURL is a safe https remote endpoint. Plain http is rejected
// because the remote's token travels in a request header; it is accepted only for a loopback host
// when allowLoopback is enabled. The function also rejects
// userinfo, query parameters, URL fragments, private/CGNAT/link-local/cloud metadata endpoints
// (e.g. 169.254.169.254, 10/8, 172.16/12, 192.168/16, 100.64/10, fe80::/10), unspecified
// addresses, and loopback addresses unless allowLoopback is explicitly enabled.
func ValidateRemoteURL(rawURL string, allowLoopback bool) error {
	return ValidateRemoteURLWithPolicy(rawURL, RemotePolicy{AllowLoopback: allowLoopback})
}

// ValidateRemoteURLWithPolicy validates rawURL according to policy. Cloud metadata hostnames,
// link-local addresses, userinfo, queries, and fragments are always rejected regardless of policy.
func ValidateRemoteURLWithPolicy(rawURL string, policy RemotePolicy) error {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return fmt.Errorf("invalid remote url %q: must be http or https with a host", rawURL)
	}

	if parsed.User != nil {
		return fmt.Errorf("invalid remote url %q: embedded user credentials are not allowed", rawURL)
	}

	if parsed.RawQuery != "" || parsed.ForceQuery {
		return fmt.Errorf("invalid remote url %q: query parameters are not allowed", rawURL)
	}

	if parsed.Fragment != "" {
		return fmt.Errorf("invalid remote url %q: URL fragments are not allowed", rawURL)
	}

	host := strings.ToLower(strings.TrimSpace(parsed.Hostname()))
	allowPlainHTTP := (policy.AllowLoopback && isLoopbackHost(host)) ||
		(policy.AllowPrivateRemotes && isPrivateOrCGNATLiteral(host))

	if parsed.Scheme == "http" && !allowPlainHTTP {
		return fmt.Errorf("invalid remote url %q: must use https, the remote's token would be sent in clear text", rawURL)
	}

	if host == "" {
		return fmt.Errorf("invalid remote url %q: empty host", rawURL)
	}

	// Always block cloud metadata hostnames.
	if host == "metadata.google.internal" || host == "metadata.goog" || strings.HasSuffix(host, ".internal.metadata") {
		return fmt.Errorf("invalid remote url %q: cloud metadata host is not allowed", rawURL)
	}

	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		if !policy.AllowLoopback {
			return fmt.Errorf("invalid remote url %q: loopback host is not allowed", rawURL)
		}

		return nil
	}

	if ip := net.ParseIP(host); ip != nil {
		if err := validateRemoteIPWithPolicy(ip, policy); err != nil {
			return fmt.Errorf("invalid remote url %q: %w", rawURL, err)
		}
	}

	return nil
}

// isPrivateOrCGNATLiteral reports whether host is an IP literal in RFC 1918, IPv6 ULA, or RFC 6598 CGNAT/Tailscale space,
// excluding unconditionally blocked cloud metadata endpoints.
func isPrivateOrCGNATLiteral(host string) bool {
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}

	if v4 := ip.To4(); v4 != nil {
		ip = v4
	}

	if isCloudMetadataIP(ip) {
		return false
	}

	return ip.IsPrivate() || isCGNATIP(ip)
}

// isCloudMetadataIP reports whether ip is a known cloud instance metadata endpoint
// (AWS/GCP/Azure 169.254.169.254, AWS IPv6 IMDS fd00:ec2::254, Alibaba Cloud 100.100.100.200).
func isCloudMetadataIP(ip net.IP) bool {
	if ip == nil {
		return false
	}

	if v4 := ip.To4(); v4 != nil {
		ip = v4
	}

	for _, meta := range cloudMetadataIPs {
		if meta != nil && ip.Equal(meta) {
			return true
		}
	}

	return false
}

// isLoopbackHost reports whether host names the local machine.
func isLoopbackHost(host string) bool {
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}

	ip := net.ParseIP(host)

	return ip != nil && ip.IsLoopback()
}

// validateRemoteIPWithPolicy rejects loopback (unless AllowLoopback), RFC 1918 / IPv6 ULA private
// and CGNAT (100.64.0.0/10) (unless AllowPrivateRemotes), cloud metadata endpoints (always),
// link-local (169.254.0.0/16, fe80::/10), multicast, and unspecified IPs.
func validateRemoteIPWithPolicy(ip net.IP, policy RemotePolicy) error {
	if ip == nil {
		return errors.New("empty IP address")
	}

	// Unwrap IPv4-mapped IPv6 addresses (e.g. ::ffff:127.0.0.1 or ::ffff:169.254.169.254).
	if v4 := ip.To4(); v4 != nil {
		ip = v4
	}

	if ip.IsUnspecified() {
		return fmt.Errorf("unspecified IP %s is not allowed", ip)
	}

	if isCloudMetadataIP(ip) {
		return fmt.Errorf("cloud metadata IP %s is not allowed", ip)
	}

	if ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
		return fmt.Errorf("link-local / metadata IP %s is not allowed", ip)
	}

	if ip.IsMulticast() {
		return fmt.Errorf("multicast IP %s is not allowed", ip)
	}

	if ip.IsLoopback() {
		if !policy.AllowLoopback {
			return fmt.Errorf("loopback IP %s is not allowed", ip)
		}

		return nil
	}

	if ip.IsPrivate() {
		if !policy.AllowPrivateRemotes {
			return fmt.Errorf("private IP %s is not allowed", ip)
		}

		return nil
	}

	if isCGNATIP(ip) {
		if !policy.AllowPrivateRemotes {
			return fmt.Errorf("CGNAT IP %s is not allowed", ip)
		}

		return nil
	}

	return nil
}

// isCGNATIP reports whether ip falls within RFC 6598 Shared Address Space (100.64.0.0/10).
func isCGNATIP(ip net.IP) bool {
	v4 := ip.To4()
	if v4 == nil {
		return false
	}

	return v4[0] == 100 && v4[1] >= 64 && v4[1] <= 127
}

type remotesFile struct {
	Remotes []models.RemoteConfig `json:"remotes"`
}

// RemoteStore persists configured DBLab pull remotes in a JSON file (remotes.json).
type RemoteStore struct {
	path                string
	mu                  sync.RWMutex
	now                 func() time.Time
	AllowLoopback       bool
	AllowPrivateRemotes bool
	// PolicyFunc, when set, dynamically resolves the active SSRF remote policy on every call
	// so live config reloads take effect immediately without restarting the engine.
	PolicyFunc func() RemotePolicy
}

// NewRemoteStore creates a RemoteStore backed by the JSON file at path.
func NewRemoteStore(path string) *RemoteStore {
	return &RemoteStore{
		path: path,
		now:  func() time.Time { return time.Now().UTC() },
	}
}

// Policy returns the active RemotePolicy for this store.
func (s *RemoteStore) Policy() RemotePolicy {
	if s.PolicyFunc != nil {
		return s.PolicyFunc()
	}

	return RemotePolicy{
		AllowLoopback:       s.AllowLoopback,
		AllowPrivateRemotes: s.AllowPrivateRemotes,
	}
}

// AddRemote validates and stores a new remote configuration.
func (s *RemoteStore) AddRemote(cfg models.RemoteConfig) (models.RemoteConfig, error) {
	normalized, err := validateRemoteConfig(cfg, s.Policy())
	if err != nil {
		return models.RemoteConfig{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	remotes, err := s.loadLocked()
	if err != nil {
		return models.RemoteConfig{}, err
	}

	for _, existing := range remotes {
		if existing.Name == normalized.Name {
			return models.RemoteConfig{}, fmt.Errorf("%w: %s", ErrRemoteExists, normalized.Name)
		}
	}

	if normalized.AddedAt.IsZero() {
		normalized.AddedAt = s.now()
	}

	remotes = append(remotes, normalized)
	sort.Slice(remotes, func(i, j int) bool {
		return remotes[i].Name < remotes[j].Name
	})

	if err := s.saveLocked(remotes); err != nil {
		return models.RemoteConfig{}, err
	}

	return normalized, nil
}

// RemoveRemote deletes the named remote from remotes.json.
func (s *RemoteStore) RemoveRemote(name string) error {
	if !IsValidRemoteName(name) {
		return fmt.Errorf("invalid remote name %q", name)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	remotes, err := s.loadLocked()
	if err != nil {
		return err
	}

	idx := -1

	for i, existing := range remotes {
		if existing.Name == name {
			idx = i
			break
		}
	}

	if idx < 0 {
		return fmt.Errorf("%w: %s", ErrRemoteNotFound, name)
	}

	remotes = append(remotes[:idx], remotes[idx+1:]...)

	return s.saveLocked(remotes)
}

// ListRemotes returns all configured remotes sorted by name.
func (s *RemoteStore) ListRemotes() ([]models.RemoteConfig, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	remotes, err := s.loadLocked()
	if err != nil {
		return nil, err
	}

	out := make([]models.RemoteConfig, len(remotes))
	copy(out, remotes)

	return out, nil
}

// GetRemote looks up a single remote by name.
func (s *RemoteStore) GetRemote(name string) (models.RemoteConfig, error) {
	if !IsValidRemoteName(name) {
		return models.RemoteConfig{}, fmt.Errorf("invalid remote name %q", name)
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	remotes, err := s.loadLocked()
	if err != nil {
		return models.RemoteConfig{}, err
	}

	for _, existing := range remotes {
		if existing.Name == name {
			return existing, nil
		}
	}

	return models.RemoteConfig{}, fmt.Errorf("%w: %s", ErrRemoteNotFound, name)
}

// ResolveToken reads the verification token from the environment variable named by remote.TokenEnv,
// enforcing the DBLAB_REMOTE_* prefix allowlist as defense-in-depth.
func ResolveToken(remote models.RemoteConfig) string {
	if remote.TokenEnv == "" || !IsValidTokenEnv(remote.TokenEnv) {
		return ""
	}

	return os.Getenv(remote.TokenEnv)
}

func validateRemoteConfig(cfg models.RemoteConfig, policy RemotePolicy) (models.RemoteConfig, error) {
	cfg.Name = strings.TrimSpace(cfg.Name)
	cfg.URL = strings.TrimRight(strings.TrimSpace(cfg.URL), "/")
	cfg.TokenEnv = strings.TrimSpace(cfg.TokenEnv)

	if !IsValidRemoteName(cfg.Name) {
		return models.RemoteConfig{}, fmt.Errorf("invalid remote name %q", cfg.Name)
	}

	if err := ValidateRemoteURLWithPolicy(cfg.URL, policy); err != nil {
		return models.RemoteConfig{}, err
	}

	if cfg.TokenEnv != "" && !IsValidTokenEnv(cfg.TokenEnv) {
		return models.RemoteConfig{}, fmt.Errorf(
			"invalid token_env name %q: must match ^DBLAB_REMOTE_[A-Z0-9_]+$",
			cfg.TokenEnv,
		)
	}

	return cfg, nil
}

func (s *RemoteStore) loadLocked() ([]models.RemoteConfig, error) {
	data, err := os.ReadFile(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []models.RemoteConfig{}, nil
		}

		return nil, fmt.Errorf("failed to read remotes file %s: %w", s.path, err)
	}

	if len(strings.TrimSpace(string(data))) == 0 {
		return []models.RemoteConfig{}, nil
	}

	var doc remotesFile
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("failed to parse remotes file %s: %w", s.path, err)
	}

	if doc.Remotes == nil {
		return []models.RemoteConfig{}, nil
	}

	return doc.Remotes, nil
}

func (s *RemoteStore) saveLocked(remotes []models.RemoteConfig) error {
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, remotesDirMode); err != nil {
		return fmt.Errorf("failed to create remotes directory %s: %w", dir, err)
	}

	data, err := json.MarshalIndent(remotesFile{Remotes: remotes}, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal remotes: %w", err)
	}

	tmp, err := os.CreateTemp(dir, ".remotes-*.tmp")
	if err != nil {
		return fmt.Errorf("failed to create temp remotes file: %w", err)
	}

	tmpName := tmp.Name()
	cleanup := true

	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if err := tmp.Chmod(remotesFileMode); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("failed to set permissions on temp remotes file: %w", err)
	}

	if _, err := tmp.Write(append(data, '\n')); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("failed to write temp remotes file: %w", err)
	}

	if err := tmp.Close(); err != nil {
		return fmt.Errorf("failed to close temp remotes file: %w", err)
	}

	if err := os.Rename(tmpName, s.path); err != nil {
		return fmt.Errorf("failed to replace remotes file %s: %w", s.path, err)
	}

	cleanup = false

	return nil
}
