package execmemory

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// TokenSource yields a bearer token for a single MemKeys call. Implementations
// must be safe for concurrent use. The v1 implementation mints an HS256 JWT
// from the shared run-token secret; the interface keeps that swappable — a
// later workload-identity source is just a different TokenSource, the Client is
// unchanged.
type TokenSource interface {
	Token(ctx context.Context) (string, error)
}

// DefaultTokenTTL keeps minted tokens short-lived; the server re-checks exp on
// every call. Minting is a cheap HMAC, so HS256TokenSource mints fresh per call
// and never has to worry about a cached token expiring mid-flight.
const DefaultTokenTTL = 5 * time.Minute

// HS256TokenSource mints a short-lived HS256 JWT from MEMKEYS_RUN_TOKEN_SECRET
// (k8s secret memkeys-run-token). The server derives the tenant floor from
// company_id and the provenance principal from sub; neither is ever a request
// argument. Hand-minted (crypto/hmac) to avoid a JWT dependency for ~20 lines.
type HS256TokenSource struct {
	Secret    []byte        // HMAC key = MEMKEYS_RUN_TOKEN_SECRET
	CompanyID string        // → company_id claim → MemKeys tenant floor
	Subject   string        // → sub claim → entity.agent + provenance principal (workload id)
	TTL       time.Duration // token lifetime; DefaultTokenTTL when zero
	// Now overrides the clock; time.Now when nil (tests set it for determinism).
	Now func() time.Time
}

// Token mints and returns a signed JWT. It never returns an expired token: exp
// is TTL ahead of the mint instant.
func (s *HS256TokenSource) Token(context.Context) (string, error) {
	if s == nil || len(s.Secret) == 0 {
		return "", &InputError{"token source has no secret"}
	}
	if strings.TrimSpace(s.CompanyID) == "" || strings.TrimSpace(s.Subject) == "" {
		return "", &InputError{"token source needs company_id and sub"}
	}
	now := time.Now
	if s.Now != nil {
		now = s.Now
	}
	ttl := s.TTL
	if ttl <= 0 {
		ttl = DefaultTokenTTL
	}
	t := now()
	claims := map[string]any{
		"company_id": s.CompanyID,
		"sub":        s.Subject,
		"iat":        t.Unix(),
		"exp":        t.Add(ttl).Unix(),
	}
	return signHS256(s.Secret, claims)
}

func signHS256(secret []byte, claims map[string]any) (string, error) {
	enc := base64.RawURLEncoding
	// Header is fixed for HS256; encode the literal to avoid a marshal.
	header := enc.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	payloadJSON, err := json.Marshal(claims)
	if err != nil {
		return "", fmt.Errorf("execmemory: encoding JWT claims: %w", err)
	}
	signingInput := header + "." + enc.EncodeToString(payloadJSON)
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write([]byte(signingInput)) // hash.Write never errors
	return signingInput + "." + enc.EncodeToString(mac.Sum(nil)), nil
}

// StaticToken is a TokenSource returning a fixed, pre-minted token — for tests
// and for a sidecar/injected-token deployment where minting lives elsewhere.
type StaticToken string

// Token returns the fixed token.
func (t StaticToken) Token(context.Context) (string, error) { return string(t), nil }
