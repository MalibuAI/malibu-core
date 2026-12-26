package auth

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
)

const (
	appleJWKSBodyLimit   = 64 << 10
	appleJWKSTimeout     = 10 * time.Second
	appleJWKSCacheTTL    = time.Hour
	appleRefreshCooldown = 60 * time.Second
	appleMinRSABits      = 2048
	appleMaxSubjectBytes = 255
	appleMaxSkew         = 5 * time.Minute
	appleMaxTokenAge     = 24 * time.Hour
)

// AppleIdentity is the verified subset of claims extracted from an Apple Sign-In
// RS256 identity token. TokenHash is the SHA-256 of the canonical signed payload
// (header.payload) so non-canonical signature encodings cannot bypass replay checks.
type AppleIdentity struct {
	Sub            string
	Email          string
	EmailVerified  bool
	IsPrivateEmail bool
	ExpiresAt      time.Time
	TokenHash      []byte
}

// AppleTokenVerifier validates an Apple Sign-In identity token bound to the
// caller's raw nonce.
type AppleTokenVerifier interface {
	Verify(ctx context.Context, identityToken, rawNonce string, now time.Time) (AppleIdentity, error)
}

// AppleVerifier verifies Apple RS256 identity tokens against Apple's JWKS with
// non-blocking cache reads and a single cooldown-gated background refresh on
// unknown kid or cache expiration.
type AppleVerifier struct {
	cfg    config.AppleAuthConfig
	client *http.Client

	mu            sync.RWMutex
	keys          map[string]*rsa.PublicKey
	fetchedAt     time.Time
	lastRefreshAt time.Time
	refreshMu     sync.Mutex
}

// NewAppleVerifier constructs an AppleVerifier for cfg.
func NewAppleVerifier(cfg config.AppleAuthConfig, client *http.Client) *AppleVerifier {
	if client == nil {
		client = &http.Client{
			Timeout: appleJWKSTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	} else {
		cp := *client
		cp.CheckRedirect = func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}
		client = &cp
	}
	return &AppleVerifier{
		cfg:    cfg,
		client: client,
		keys:   make(map[string]*rsa.PublicKey),
	}
}

func validAppleNonce(raw string) bool {
	if len(raw) < 16 || len(raw) > 128 {
		return false
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < 0x21 || raw[i] > 0x7e {
			return false
		}
	}
	return true
}

func isBase64URLSegment(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_'
		if !ok {
			return false
		}
	}
	return true
}

// IsApplePrivateRelayAddress reports whether email belongs to Apple's
// Hide My Email relay domain or any subdomain (ignoring trailing dots/case).
func IsApplePrivateRelayAddress(email string) bool {
	e := strings.ToLower(strings.TrimSpace(email))
	at := strings.LastIndexByte(e, '@')
	if at < 0 {
		return false
	}
	domain := strings.TrimRight(e[at+1:], ".")
	return domain == "privaterelay.appleid.com" || strings.HasSuffix(domain, ".privaterelay.appleid.com")
}

// Verify checks strict JWT encoding, header, RS256 signature, issuer, audience,
// timestamps, subject, and SHA-256(rawNonce) binding for an Apple identity token.
func (v *AppleVerifier) Verify(ctx context.Context, identityToken, rawNonce string, now time.Time) (AppleIdentity, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	if !validAppleNonce(rawNonce) {
		return AppleIdentity{}, errors.New("apple nonce invalid")
	}
	parts := strings.Split(identityToken, ".")
	if len(parts) != 3 || !isBase64URLSegment(parts[0]) || !isBase64URLSegment(parts[1]) || !isBase64URLSegment(parts[2]) {
		return AppleIdentity{}, errors.New("apple token malformed")
	}
	headerBytes, err := base64.RawURLEncoding.Strict().DecodeString(parts[0])
	if err != nil {
		return AppleIdentity{}, errors.New("apple token header invalid")
	}
	var header struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if err := json.Unmarshal(headerBytes, &header); err != nil {
		return AppleIdentity{}, errors.New("apple token header invalid")
	}
	if header.Alg != "RS256" || strings.TrimSpace(header.Kid) == "" {
		return AppleIdentity{}, errors.New("apple token alg or kid unsupported")
	}
	sig, err := base64.RawURLEncoding.Strict().DecodeString(parts[2])
	if err != nil || base64.RawURLEncoding.EncodeToString(sig) != parts[2] {
		return AppleIdentity{}, errors.New("apple token signature invalid")
	}
	payloadBytes, err := base64.RawURLEncoding.Strict().DecodeString(parts[1])
	if err != nil {
		return AppleIdentity{}, errors.New("apple token payload invalid")
	}
	pub, err := v.keyForKID(header.Kid, now)
	if err != nil {
		return AppleIdentity{}, err
	}
	signedInput := []byte(parts[0] + "." + parts[1])
	digest := sha256.Sum256(signedInput)
	if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, digest[:], sig); err != nil {
		return AppleIdentity{}, errors.New("apple token signature mismatch")
	}

	var claims struct {
		Iss            string          `json:"iss"`
		Aud            string          `json:"aud"`
		Sub            string          `json:"sub"`
		Exp            int64           `json:"exp"`
		Iat            int64           `json:"iat"`
		Nonce          string          `json:"nonce"`
		Email          string          `json:"email"`
		EmailVerified  json.RawMessage `json:"email_verified"`
		IsPrivateEmail json.RawMessage `json:"is_private_email"`
	}
	if err := json.Unmarshal(payloadBytes, &claims); err != nil {
		return AppleIdentity{}, errors.New("apple token claims invalid")
	}
	if claims.Iss != v.cfg.Issuer {
		return AppleIdentity{}, errors.New("apple token issuer mismatch")
	}
	audOK := false
	for _, aud := range v.cfg.AllowedAudiences {
		if claims.Aud != "" && claims.Aud == aud {
			audOK = true
			break
		}
	}
	if !audOK {
		return AppleIdentity{}, errors.New("apple token audience mismatch")
	}
	expTime := time.Unix(claims.Exp, 0).UTC()
	iatTime := time.Unix(claims.Iat, 0).UTC()
	if !expTime.After(now) {
		return AppleIdentity{}, errors.New("apple token expired")
	}
	if iatTime.After(now.Add(appleMaxSkew)) || iatTime.Before(now.Add(-appleMaxTokenAge)) {
		return AppleIdentity{}, errors.New("apple token iat out of bounds")
	}
	sub := strings.TrimSpace(claims.Sub)
	if sub == "" || len(sub) > appleMaxSubjectBytes {
		return AppleIdentity{}, errors.New("apple token sub invalid")
	}
	wantNonceSum := sha256.Sum256([]byte(rawNonce))
	wantNonceHex := hex.EncodeToString(wantNonceSum[:])
	gotNonceHex := strings.ToLower(strings.TrimSpace(claims.Nonce))
	if subtle.ConstantTimeCompare([]byte(gotNonceHex), []byte(wantNonceHex)) != 1 {
		return AppleIdentity{}, errors.New("apple token nonce mismatch")
	}
	email := strings.TrimSpace(claims.Email)
	emailVerified := parseAppleBool(claims.EmailVerified)
	isPrivate := parseAppleBool(claims.IsPrivateEmail) || IsApplePrivateRelayAddress(email)
	if !emailVerified || !DeliverableEmail(email) {
		email = ""
		emailVerified = false
	}
	hashCopy := make([]byte, len(digest))
	copy(hashCopy, digest[:])
	return AppleIdentity{
		Sub:            sub,
		Email:          email,
		EmailVerified:  emailVerified,
		IsPrivateEmail: isPrivate,
		ExpiresAt:      expTime,
		TokenHash:      hashCopy,
	}, nil
}

func parseAppleBool(raw json.RawMessage) bool {
	s := strings.Trim(strings.TrimSpace(string(raw)), `"`)
	return strings.EqualFold(s, "true")
}

func (v *AppleVerifier) keyForKID(kid string, now time.Time) (*rsa.PublicKey, error) {
	v.mu.RLock()
	pub, ok := v.keys[kid]
	fresh := !v.fetchedAt.IsZero() && now.Sub(v.fetchedAt) < appleJWKSCacheTTL
	v.mu.RUnlock()
	if ok && fresh {
		return pub, nil
	}

	// Serialize outbound JWKS refreshes without holding v.mu so cache hits
	// never block behind network latency, and use a bounded background context
	// so one client disconnect cannot cancel a shared refresh.
	v.refreshMu.Lock()
	defer v.refreshMu.Unlock()

	v.mu.RLock()
	pub, ok = v.keys[kid]
	fresh = !v.fetchedAt.IsZero() && now.Sub(v.fetchedAt) < appleJWKSCacheTTL
	coolingDown := !v.lastRefreshAt.IsZero() && now.Sub(v.lastRefreshAt) < appleRefreshCooldown
	v.mu.RUnlock()
	if ok && fresh {
		return pub, nil
	}
	if coolingDown {
		if ok {
			return pub, nil
		}
		return nil, errors.New("apple jwks unknown kid")
	}

	fetchCtx, cancel := context.WithTimeout(context.Background(), appleJWKSTimeout)
	defer cancel()
	parsed, err := v.fetchJWKS(fetchCtx)

	v.mu.Lock()
	v.lastRefreshAt = now
	if err == nil {
		v.keys = parsed
		v.fetchedAt = now
	}
	pub, ok = v.keys[kid]
	v.mu.Unlock()

	if err != nil {
		if ok {
			return pub, nil
		}
		return nil, err
	}
	if !ok {
		return nil, errors.New("apple jwks unknown kid")
	}
	return pub, nil
}

func (v *AppleVerifier) fetchJWKS(ctx context.Context) (map[string]*rsa.PublicKey, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, v.cfg.JWKSURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := v.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		return nil, fmt.Errorf("apple jwks status %d", resp.StatusCode)
	}
	var jwks struct {
		Keys []struct {
			Kty string `json:"kty"`
			Kid string `json:"kid"`
			N   string `json:"n"`
			E   string `json:"e"`
		} `json:"keys"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, appleJWKSBodyLimit)).Decode(&jwks); err != nil {
		return nil, err
	}
	parsed := make(map[string]*rsa.PublicKey, len(jwks.Keys))
	for _, k := range jwks.Keys {
		if k.Kty != "RSA" || strings.TrimSpace(k.Kid) == "" {
			continue
		}
		nb, err := base64.RawURLEncoding.Strict().DecodeString(k.N)
		if err != nil || len(nb) == 0 {
			continue
		}
		eb, err := base64.RawURLEncoding.Strict().DecodeString(k.E)
		if err != nil || len(eb) == 0 {
			continue
		}
		n := new(big.Int).SetBytes(nb)
		eBig := new(big.Int).SetBytes(eb)
		if !eBig.IsInt64() {
			continue
		}
		e64 := eBig.Int64()
		if n.BitLen() < appleMinRSABits || e64 < 3 || e64 > math.MaxInt32 || e64%2 == 0 {
			continue
		}
		parsed[k.Kid] = &rsa.PublicKey{N: n, E: int(e64)}
	}
	if len(parsed) == 0 {
		return nil, errors.New("apple jwks contained no valid rsa keys")
	}
	return parsed, nil
}
