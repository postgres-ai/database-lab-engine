/*
2026 © Postgres.ai
*/

package models

import (
	"fmt"
	"strings"
	"time"
)

// SupabaseProfile defines the resource tier for a per-branch Supabase companion stack.
type SupabaseProfile string

const (
	// SupabaseProfileDB runs only the Postgres clone (~150 MB per branch).
	SupabaseProfileDB SupabaseProfile = "db"

	// SupabaseProfileAPI runs shared Kong plus per-branch PostgREST, GoTrue Auth,
	// and Mailpit (~250 MB per branch for companions).
	SupabaseProfileAPI SupabaseProfile = "api"

	// SupabaseProfileFull adds on-demand Realtime, Storage with the CoW S3 proxy,
	// Edge Functions, and shared Studio UI with a branch switcher.
	SupabaseProfileFull SupabaseProfile = "full"
)

// IsValid reports whether p is a supported Supabase profile.
func (p SupabaseProfile) IsValid() bool {
	switch p {
	case SupabaseProfileDB, SupabaseProfileAPI, SupabaseProfileFull:
		return true
	default:
		return false
	}
}

// ParseSupabaseProfile parses and validates a profile string. An empty value defaults to "api".
func ParseSupabaseProfile(raw string) (SupabaseProfile, error) {
	trimmed := strings.TrimSpace(strings.ToLower(raw))
	if trimmed == "" {
		return SupabaseProfileAPI, nil
	}

	p := SupabaseProfile(trimmed)
	if !p.IsValid() {
		return "", fmt.Errorf("invalid supabase profile %q: expected one of db, api, full", raw)
	}

	return p, nil
}

// NetworkIsolationMode controls outbound network isolation for preview stacks.
type NetworkIsolationMode string

const (
	// NetworkIsolationNone uses the standard shared bridge network (default).
	NetworkIsolationNone NetworkIsolationMode = "none"

	// NetworkIsolationPII enforces zero-egress per-branch internal networking for PII previews.
	NetworkIsolationPII NetworkIsolationMode = "pii_isolated"
)

// IsValid reports whether m is a supported network isolation mode.
func (m NetworkIsolationMode) IsValid() bool {
	switch m {
	case "", NetworkIsolationNone, NetworkIsolationPII:
		return true
	default:
		return false
	}
}

// ParseNetworkIsolationMode parses and validates a network isolation mode string.
// An empty value defaults to "none".
func ParseNetworkIsolationMode(raw string) (NetworkIsolationMode, error) {
	trimmed := strings.TrimSpace(strings.ToLower(raw))
	if trimmed == "" || trimmed == string(NetworkIsolationNone) {
		return NetworkIsolationNone, nil
	}

	if trimmed == string(NetworkIsolationPII) {
		return NetworkIsolationPII, nil
	}

	return "", fmt.Errorf("invalid network isolation mode %q: expected one of none, pii_isolated", raw)
}

// StorageProxyConfig configures the per-branch Copy-on-Write S3 read-through storage proxy.
type StorageProxyConfig struct {
	OverlayDir         string   `json:"overlayDir"`
	UpstreamURL        string   `json:"upstreamUrl,omitempty"`
	UpstreamAuthHeader string   `json:"upstreamAuthHeader,omitempty"`
	SensitiveBuckets   []string `json:"sensitiveBuckets,omitempty"`
	ReadThroughEnabled bool     `json:"readThroughEnabled"`
	MaxObjectBytes     int64    `json:"maxObjectBytes,omitempty"`
}

// SupabaseBranchRequest starts or updates a tiered Supabase companion stack for a branch.
type SupabaseBranchRequest struct {
	Profile               SupabaseProfile      `json:"profile"`
	DBConnStr             string               `json:"dbConnStr,omitempty"`
	JWTSecret             string               `json:"jwtSecret,omitempty"`
	BlockExternalWebhooks *bool                `json:"blockExternalWebhooks,omitempty"`
	BlockExternalEmail    *bool                `json:"blockExternalEmail,omitempty"`
	StorageProxy          *StorageProxyConfig  `json:"storageProxy,omitempty"`
	KongBaseURL           string               `json:"kongBaseUrl,omitempty"`
	SharedNetwork         string               `json:"sharedNetwork,omitempty"`
	SiteURL               string               `json:"siteUrl,omitempty"`
	IssueRef              string               `json:"issueRef,omitempty"`
	SnapshotID            string               `json:"snapshotId,omitempty"`
	NetworkIsolation      NetworkIsolationMode `json:"networkIsolation,omitempty"`
	PIIIsolated           bool                 `json:"piiIsolated,omitempty"`
	AppContainerImage     string               `json:"appContainerImage,omitempty"`
	AppContainerEnv       map[string]string    `json:"appContainerEnv,omitempty"`
	AppContainerPort      int                  `json:"appContainerPort,omitempty"`
	AppContainerMemoryMB  int64                `json:"appContainerMemoryMB,omitempty"`
}

// IsPIIIsolated reports whether the request enables zero-egress PII network isolation.
// It returns an error when networkIsolation is invalid or contradicts piiIsolated.
func (r SupabaseBranchRequest) IsPIIIsolated() (bool, error) {
	raw := strings.TrimSpace(string(r.NetworkIsolation))
	if raw == "" {
		return r.PIIIsolated, nil
	}

	mode, err := ParseNetworkIsolationMode(raw)
	if err != nil {
		return false, err
	}

	if r.PIIIsolated && mode == NetworkIsolationNone {
		return false, fmt.Errorf(
			"conflicting isolation settings: piiIsolated=true cannot be combined with networkIsolation=%q",
			mode,
		)
	}

	return mode == NetworkIsolationPII || r.PIIIsolated, nil
}

// SupabaseServiceStatus reports the runtime status and memory budget of one companion service.
type SupabaseServiceStatus struct {
	Name          string `json:"name"`
	ContainerName string `json:"containerName"`
	Image         string `json:"image"`
	State         string `json:"state"`
	Shared        bool   `json:"shared,omitempty"`
	MemoryLimitMB int64  `json:"memoryLimitMB"`
	Port          int    `json:"port,omitempty"`
	URL           string `json:"url,omitempty"`
}

// SupabaseURLs lists branch-scoped endpoints exposed through shared Kong and local services.
type SupabaseURLs struct {
	Postgres      string `json:"postgres,omitempty"`
	API           string `json:"api,omitempty"`
	REST          string `json:"rest,omitempty"`
	Auth          string `json:"auth,omitempty"`
	MailpitUI     string `json:"mailpitUi,omitempty"`
	MailpitAPI    string `json:"mailpitApi,omitempty"`
	Realtime      string `json:"realtime,omitempty"`
	Storage       string `json:"storage,omitempty"`
	StorageProxy  string `json:"storageProxy,omitempty"`
	EdgeFunctions string `json:"edgeFunctions,omitempty"`
	Studio        string `json:"studio,omitempty"`
	App           string `json:"app,omitempty"`
}

// SupabaseStackStatus describes the active Supabase companion stack attached to a branch.
type SupabaseStackStatus struct {
	BranchID           string                  `json:"branchId"`
	Profile            SupabaseProfile         `json:"profile"`
	State              string                  `json:"state"`
	PerBranchMemoryMB  int64                   `json:"perBranchMemoryMB"`
	SharedMemoryMB     int64                   `json:"sharedMemoryMB"`
	Services           []SupabaseServiceStatus `json:"services"`
	URLs               SupabaseURLs            `json:"urls"`
	AnonKey            string                  `json:"anonKey,omitempty"`
	ServiceRoleKey     string                  `json:"serviceRoleKey,omitempty"`
	SafeSinksEnabled   bool                    `json:"safeSinksEnabled"`
	SinksApplied       bool                    `json:"sinksApplied"`
	NetworkIsolated    bool                    `json:"networkIsolated"`
	InternalNetwork    string                  `json:"internalNetwork,omitempty"`
	CloneEgressWarning string                  `json:"cloneEgressWarning,omitempty"`
	IssueRef           string                  `json:"issueRef,omitempty"`
	UpdatedAt          time.Time               `json:"updatedAt"`
}

// AuthImpersonateRequest requests a Supabase HS256 JWT and RLS session SQL for a user or role.
type AuthImpersonateRequest struct {
	UserID       string         `json:"userId,omitempty"`
	Email        string         `json:"email,omitempty"`
	Phone        string         `json:"phone,omitempty"`
	Role         string         `json:"role,omitempty"`
	Audience     string         `json:"aud,omitempty"`
	SessionID    string         `json:"sessionId,omitempty"`
	AppMetadata  map[string]any `json:"appMetadata,omitempty"`
	UserMetadata map[string]any `json:"userMetadata,omitempty"`
	TTLSeconds   int64          `json:"ttlSeconds,omitempty"`
	JWTSecret    string         `json:"jwtSecret,omitempty"`
}

// AuthImpersonateResponse returns a signed Supabase JWT and matching set local RLS SQL.
type AuthImpersonateResponse struct {
	BranchID      string         `json:"branchId"`
	Token         string         `json:"token"`
	Role          string         `json:"role"`
	Subject       string         `json:"sub,omitempty"`
	Email         string         `json:"email,omitempty"`
	ExpiresAt     time.Time      `json:"expiresAt"`
	Claims        map[string]any `json:"claims"`
	RLSSessionSQL string         `json:"rlsSessionSql"`
}

// MailpitAddress represents a sender or recipient address in a captured Mailpit message.
type MailpitAddress struct {
	Name    string `json:"name,omitempty"`
	Address string `json:"address"`
}

// MailpitMessage represents an email captured by the per-branch Mailpit sink,
// including extracted OTP codes and Supabase magic/verification links.
type MailpitMessage struct {
	ID         string           `json:"id"`
	MessageID  string           `json:"messageId,omitempty"`
	From       MailpitAddress   `json:"from"`
	To         []MailpitAddress `json:"to"`
	Subject    string           `json:"subject"`
	Snippet    string           `json:"snippet,omitempty"`
	Text       string           `json:"text,omitempty"`
	HTML       string           `json:"html,omitempty"`
	Created    time.Time        `json:"created"`
	OTPCodes   []string         `json:"otpCodes,omitempty"`
	MagicLinks []string         `json:"magicLinks,omitempty"`
}

// SideEffectCapture represents a blocked outbound HTTP or webhook call logged in dblab_sinks.
type SideEffectCapture struct {
	ID         int64          `json:"id"`
	CapturedAt time.Time      `json:"capturedAt"`
	Source     string         `json:"source"`
	Method     string         `json:"method"`
	URL        string         `json:"url"`
	Headers    map[string]any `json:"headers,omitempty"`
	Body       string         `json:"body,omitempty"`
	Blocked    bool           `json:"blocked"`
	Reason     string         `json:"reason,omitempty"`
}

// SinkApplyRequest configures applying the branch-local pg_net and webhook safe sink guard.
type SinkApplyRequest struct {
	DBConnStr  string   `json:"dbConnStr,omitempty"`
	AllowHosts []string `json:"allowHosts,omitempty"`
	DryRun     bool     `json:"dryRun,omitempty"`
}

// SinkApplyResponse reports the result of generating or applying the safe sink SQL guard.
type SinkApplyResponse struct {
	BranchID   string   `json:"branchId"`
	Applied    bool     `json:"applied"`
	DryRun     bool     `json:"dryRun"`
	AllowHosts []string `json:"allowHosts,omitempty"`
	SQL        string   `json:"sql"`
	Message    string   `json:"message,omitempty"`
}
