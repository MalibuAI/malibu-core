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
// RS256 identity token.
type AppleIdentity struct {
	Sub            string
	Email          string
	EmailVerified  bool
	IsPrivateEmail bool
	ExpiresAt      time.Time
}

// AppleTokenVerifier validates an Apple Sign-In identity token bound to the
// caller's raw nonce.
type AppleTokenVerifier interface {
	Verify(ctx context.Context, identityToken, rawNonce string, now time.Time) (AppleIdentity, error)
}

// AppleVerifier verifies Apple RS256 identity tokens against Apple's JWKS with
// in-memory caching and a single cooldown-gated refresh on unknown kid.
type AppleVerifier struct {
	cfg    config.AppleAuthConfig
	client *http.Client

	mu            sync.Mutex
	keys          map[string]*rsa.PublicKey
	fetchedAt     time.Time
	lastRefreshAt time.Time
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

// Verify checks header, signature, issuer, audience, timestamps, subject, and
// SHA-256(rawNonce) binding for an Apple identity token.
func (v *AppleVerifier) Verify(ctx context.Context, identityToken, rawNonce string, now time.Time) (AppleIdentity, error) {
	if !validAppleNonce(rawNonce) {
		return AppleIdentity{}, errors.New("apple nonce invalid")
	}
	parts := strings.Split(identityToken, ".")
	if len(parts) != 3 {
		return AppleIdentity{}, errors.New("apple token malformed")
	}
	headerBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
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
	pub, err := v.keyForKID(ctx, header.Kid, now)
	if err != nil {
		return AppleIdentity{}, err
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return AppleIdentity{}, errors.New("apple token signature invalid")
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, digest[:], sig); err != nil {
		return AppleIdentity{}, errors.New("apple token signature mismatch")
	}

	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return AppleIdentity{}, errors.New("apple token payload invalid")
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
	if now.IsZero() {
		now = time.Now().UTC()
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
	isPrivate := parseAppleBool(claims.IsPrivateEmail) || strings.HasSuffix(strings.ToLower(email), "@privaterelay.appleid.com")
	if !emailVerified || !DeliverableEmail(email) {
		email = ""
		emailVerified = false
	}
	return AppleIdentity{
		Sub:            sub,
		Email:          email,
		EmailVerified:  emailVerified,
		IsPrivateEmail: isPrivate,
		ExpiresAt:      expTime,
	}, nil
}

func parseAppleBool(raw json.RawMessage) bool {
	s := strings.Trim(strings.TrimSpace(string(raw)), `"`)
	return strings.EqualFold(s, "true")
}

func (v *AppleVerifier) keyForKID(ctx context.Context, kid string, now time.Time) (*rsa.PublicKey, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if pub, ok := v.keys[kid]; ok && now.Sub(v.fetchedAt) < appleJWKSCacheTTL {
		return pub, nil
	}
	if !v.lastRefreshAt.IsZero() && now.Sub(v.lastRefreshAt) < appleRefreshCooldown {
		if pub, ok := v.keys[kid]; ok {
			return pub, nil
		}
		return nil, errors.New("apple jwks unknown kid")
	}
	if err := v.refreshJWKSLocked(ctx, now); err != nil {
		if pub, ok := v.keys[kid]; ok {
			return pub, nil
		}
		return nil, err
	}
	pub, ok := v.keys[kid]
	if !ok {
		return nil, errors.New("apple jwks unknown kid")
	}
	return pub, nil
}

func (v *AppleVerifier) refreshJWKSLocked(ctx context.Context, now time.Time) error {
	v.lastRefreshAt = now
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, v.cfg.JWKSURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := v.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		return fmt.Errorf("apple jwks status %d", resp.StatusCode)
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
		return err
	}
	parsed := make(map[string]*rsa.PublicKey, len(jwks.Keys))
	for _, k := range jwks.Keys {
		if k.Kty != "RSA" || strings.TrimSpace(k.Kid) == "" {
			continue
		}
		nb, err := base64.RawURLEncoding.DecodeString(k.N)
		if err != nil || len(nb) == 0 {
			continue
		}
		eb, err := base64.RawURLEncoding.DecodeString(k.E)
		if err != nil || len(eb) == 0 {
			continue
		}
		n := new(big.Int).SetBytes(nb)
		e := int(new(big.Int).SetBytes(eb).Int64())
		if n.BitLen() < appleMinRSABits || e < 3 || e%2 == 0 {
			continue
		}
		parsed[k.Kid] = &rsa.PublicKey{N: n, E: e}
	}
	if len(parsed) == 0 {
		return errors.New("apple jwks contained no valid rsa keys")
	}
	v.keys = parsed
	v.fetchedAt = now
	return nil
}
