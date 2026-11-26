/*
2026 © Postgres.ai
*/

package supabase

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v4"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const (
	// generatedJWTSecretBytes is the entropy size (256 bits) for per-branch generated JWT secrets.
	generatedJWTSecretBytes = 32

	// DefaultTokenTTL is the default lifetime for short-lived impersonated user JWTs.
	DefaultTokenTTL = time.Hour

	daysPerYear = 365
	hoursPerDay = 24

	// DefaultAPIKeyTTL is the default lifetime (1 year) for minted anon and service_role keys.
	DefaultAPIKeyTTL = daysPerYear * hoursPerDay * time.Hour

	// Standard Supabase PostgreSQL roles.
	RoleAnon          = "anon"
	RoleAuthenticated = "authenticated"
	RoleServiceRole   = "service_role"

	defaultJWTIssuer   = "supabase"
	defaultJWTAudience = "authenticated"
)

// GenerateJWTSecret generates a cryptographically random 32-byte HS256 signing secret
// encoded as a 64-character hex string.
func GenerateJWTSecret() (string, error) {
	buf := make([]byte, generatedJWTSecretBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate random jwt secret: %w", err)
	}

	return hex.EncodeToString(buf), nil
}

var pgSafeRoleRegexp = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

// SupabaseClaims describes the claims embedded in a Supabase HS256 JWT.
type SupabaseClaims struct {
	Subject      string         `json:"sub,omitempty"`
	Email        string         `json:"email,omitempty"`
	Phone        string         `json:"phone,omitempty"`
	Role         string         `json:"role"`
	Audience     string         `json:"aud,omitempty"`
	Issuer       string         `json:"iss,omitempty"`
	SessionID    string         `json:"session_id,omitempty"`
	AppMetadata  map[string]any `json:"app_metadata,omitempty"`
	UserMetadata map[string]any `json:"user_metadata,omitempty"`
	IssuedAt     time.Time      `json:"-"`
	ExpiresAt    time.Time      `json:"-"`
}

// MintJWT signs a valid Supabase HS256 JWT for a masked auth.users row or built-in role
// (anon, authenticated, service_role).
func MintJWT(secret string, claims SupabaseClaims) (string, jwt.MapClaims, error) {
	if strings.TrimSpace(secret) == "" {
		return "", nil, fmt.Errorf("jwt secret must not be empty")
	}

	role := strings.TrimSpace(claims.Role)
	if role == "" {
		role = RoleAuthenticated
	}

	if !pgSafeRoleRegexp.MatchString(role) {
		return "", nil, fmt.Errorf("invalid postgres role %q", role)
	}

	now := claims.IssuedAt.UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}

	exp := claims.ExpiresAt.UTC()
	if exp.IsZero() {
		exp = now.Add(DefaultTokenTTL)
	}

	if !exp.After(now) {
		return "", nil, fmt.Errorf("token expiration must be after issued-at time")
	}

	iss := strings.TrimSpace(claims.Issuer)
	if iss == "" {
		iss = defaultJWTIssuer
	}

	aud := strings.TrimSpace(claims.Audience)
	if aud == "" && role == RoleAuthenticated {
		aud = defaultJWTAudience
	}

	mapClaims := jwt.MapClaims{
		"iss":  iss,
		"role": role,
		"iat":  now.Unix(),
		"exp":  exp.Unix(),
	}

	if aud != "" {
		mapClaims["aud"] = aud
	}

	if claims.Subject != "" {
		mapClaims["sub"] = claims.Subject
	}

	if claims.Email != "" {
		mapClaims["email"] = claims.Email
	}

	if claims.Phone != "" {
		mapClaims["phone"] = claims.Phone
	}

	if claims.SessionID != "" {
		mapClaims["session_id"] = claims.SessionID
	}

	if claims.AppMetadata != nil {
		mapClaims["app_metadata"] = claims.AppMetadata
	} else if claims.Subject != "" || claims.Email != "" {
		mapClaims["app_metadata"] = map[string]any{
			"provider":  "email",
			"providers": []string{"email"},
		}
	}

	if claims.UserMetadata != nil {
		mapClaims["user_metadata"] = claims.UserMetadata
	} else if claims.Subject != "" || claims.Email != "" {
		mapClaims["user_metadata"] = map[string]any{}
	}

	token := jwt.NewWithClaims(jwt.SigningMethodHS256, mapClaims)

	signed, err := token.SignedString([]byte(secret))
	if err != nil {
		return "", nil, fmt.Errorf("sign hs256 jwt: %w", err)
	}

	return signed, mapClaims, nil
}

// VerifyJWT validates an HS256 Supabase JWT signature and standard claims.
func VerifyJWT(secret, tokenString string) (jwt.MapClaims, error) {
	if strings.TrimSpace(secret) == "" {
		return nil, fmt.Errorf("jwt secret must not be empty")
	}

	parsed, err := jwt.Parse(tokenString, func(token *jwt.Token) (any, error) {
		if token.Method == nil || token.Method.Alg() != jwt.SigningMethodHS256.Alg() {
			return nil, fmt.Errorf("unexpected signing method: %v", token.Header["alg"])
		}

		return []byte(secret), nil
	})
	if err != nil {
		return nil, fmt.Errorf("verify jwt: %w", err)
	}

	claims, ok := parsed.Claims.(jwt.MapClaims)
	if !ok || !parsed.Valid {
		return nil, fmt.Errorf("invalid jwt claims")
	}

	return claims, nil
}

// BuildRLSSessionSQL generates lowercase PostgreSQL set local statements so Joe
// explain (analyze, buffers) runs RLS-filtered queries against real table sizes.
func BuildRLSSessionSQL(claims map[string]any) (string, error) {
	if claims == nil {
		claims = map[string]any{}
	}

	role := RoleAuthenticated

	if rawRole, ok := claims["role"]; ok {
		roleStr, ok := rawRole.(string)
		if !ok || strings.TrimSpace(roleStr) == "" {
			return "", fmt.Errorf("claims.role must be a non-empty string")
		}

		role = strings.TrimSpace(roleStr)
	}

	if !pgSafeRoleRegexp.MatchString(role) {
		return "", fmt.Errorf("invalid postgres role %q for set local role", role)
	}

	claimsJSON, err := json.Marshal(claims)
	if err != nil {
		return "", fmt.Errorf("marshal jwt claims: %w", err)
	}

	escapedJSON, err := escapeSQLStringLiteral(string(claimsJSON))
	if err != nil {
		return "", fmt.Errorf("escape jwt claims: %w", err)
	}

	var b strings.Builder

	fmt.Fprintf(&b, "set local role %s;\n", role)
	fmt.Fprintf(&b, "set local request.jwt.claims = '%s';", escapedJSON)

	if sub, ok := claims["sub"].(string); ok && sub != "" {
		escapedSub, err := escapeSQLStringLiteral(sub)
		if err != nil {
			return "", fmt.Errorf("escape sub claim: %w", err)
		}

		fmt.Fprintf(&b, "\nset local request.jwt.claim.sub = '%s';", escapedSub)
	}

	escapedRole, err := escapeSQLStringLiteral(role)
	if err != nil {
		return "", fmt.Errorf("escape role claim: %w", err)
	}

	fmt.Fprintf(&b, "\nset local request.jwt.claim.role = '%s';", escapedRole)

	if email, ok := claims["email"].(string); ok && email != "" {
		escapedEmail, err := escapeSQLStringLiteral(email)
		if err != nil {
			return "", fmt.Errorf("escape email claim: %w", err)
		}

		fmt.Fprintf(&b, "\nset local request.jwt.claim.email = '%s';", escapedEmail)
	}

	return b.String(), nil
}

// Impersonate mints a Supabase JWT and generates its matching RLS set local SQL for a branch.
func Impersonate(
	branchID, defaultSecret string,
	req models.AuthImpersonateRequest,
) (*models.AuthImpersonateResponse, error) {
	secret := strings.TrimSpace(req.JWTSecret)
	if secret == "" {
		secret = strings.TrimSpace(defaultSecret)
	}

	if secret == "" {
		return nil, fmt.Errorf("jwt secret is not configured for branch %q", branchID)
	}

	ttl := DefaultTokenTTL

	switch {
	case req.TTLSeconds > 0:
		ttl = time.Duration(req.TTLSeconds) * time.Second
	case req.TTLSeconds < 0:
		return nil, fmt.Errorf("ttlSeconds must be non-negative")
	}

	now := time.Now().UTC().Truncate(time.Second)
	exp := now.Add(ttl)

	claimsInput := SupabaseClaims{
		Subject:      strings.TrimSpace(req.UserID),
		Email:        strings.TrimSpace(req.Email),
		Phone:        strings.TrimSpace(req.Phone),
		Role:         strings.TrimSpace(req.Role),
		Audience:     strings.TrimSpace(req.Audience),
		SessionID:    strings.TrimSpace(req.SessionID),
		AppMetadata:  req.AppMetadata,
		UserMetadata: req.UserMetadata,
		IssuedAt:     now,
		ExpiresAt:    exp,
	}

	token, mapClaims, err := MintJWT(secret, claimsInput)
	if err != nil {
		return nil, err
	}

	plainClaims := make(map[string]any, len(mapClaims))
	for k, v := range mapClaims {
		plainClaims[k] = v
	}

	rlsSQL, err := BuildRLSSessionSQL(plainClaims)
	if err != nil {
		return nil, err
	}

	roleStr, _ := plainClaims["role"].(string)

	return &models.AuthImpersonateResponse{
		BranchID:      branchID,
		Token:         token,
		Role:          roleStr,
		Subject:       claimsInput.Subject,
		Email:         claimsInput.Email,
		ExpiresAt:     exp,
		Claims:        plainClaims,
		RLSSessionSQL: rlsSQL,
	}, nil
}

// escapeSQLStringLiteral escapes single quotes for PostgreSQL standard string literals
// and rejects NUL bytes.
func escapeSQLStringLiteral(s string) (string, error) {
	if strings.ContainsRune(s, '\x00') {
		return "", fmt.Errorf("string literal contains NUL byte")
	}

	return strings.ReplaceAll(s, "'", "''"), nil
}
