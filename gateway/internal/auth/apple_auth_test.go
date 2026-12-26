package auth

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
)

func signAppleTestJWT(t *testing.T, key *rsa.PrivateKey, kid string, claims map[string]any) string {
	t.Helper()
	hdr, _ := json.Marshal(map[string]any{"alg": "RS256", "kid": kid, "typ": "JWT"})
	pld, _ := json.Marshal(claims)
	input := base64.RawURLEncoding.EncodeToString(hdr) + "." + base64.RawURLEncoding.EncodeToString(pld)
	sum := sha256.Sum256([]byte(input))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return input + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func TestAppleVerifierValidAndFailures(t *testing.T) {
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	jwks := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"keys": []map[string]any{{
				"kty": "RSA",
				"kid": "apple-k1",
				"n":   base64.RawURLEncoding.EncodeToString(priv.N.Bytes()),
				"e":   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(priv.E)).Bytes()),
			}},
		})
	}))
	defer jwks.Close()

	cfg := config.AppleAuthConfig{
		AllowedAudiences: []string{"tech.malibu.ios"},
		JWKSURL:          jwks.URL,
		Issuer:           "https://appleid.apple.com",
	}
	verifier := NewAppleVerifier(cfg, jwks.Client())
	now := time.Now().UTC()
	rawNonce := "0123456789abcdef0123456789abcdef"
	nonceSum := sha256.Sum256([]byte(rawNonce))
	nonceHex := hex.EncodeToString(nonceSum[:])

	tok := signAppleTestJWT(t, priv, "apple-k1", map[string]any{
		"iss":              "https://appleid.apple.com",
		"aud":              "tech.malibu.ios",
		"sub":              "001234.abcdef",
		"exp":              now.Add(10 * time.Minute).Unix(),
		"iat":              now.Unix(),
		"nonce":            nonceHex,
		"email":            "alice@gmail.com",
		"email_verified":   "true",
		"is_private_email": "false",
	})
	id, err := verifier.Verify(context.Background(), tok, rawNonce, now)
	if err != nil {
		t.Fatalf("expected valid token, got %v", err)
	}
	if id.Sub != "001234.abcdef" || id.Email != "alice@gmail.com" || !id.EmailVerified || id.IsPrivateEmail {
		t.Fatalf("unexpected identity: %+v", id)
	}

	// Wrong nonce must fail.
	if _, err := verifier.Verify(context.Background(), tok, "ffffffffffffffffffffffffffffffff", now); err == nil {
		t.Fatal("expected nonce mismatch failure")
	}

	// Wrong audience must fail.
	badAud := signAppleTestJWT(t, priv, "apple-k1", map[string]any{
		"iss": "https://appleid.apple.com", "aud": "evil.app", "sub": "s",
		"exp": now.Add(time.Minute).Unix(), "iat": now.Unix(), "nonce": nonceHex,
	})
	if _, err := verifier.Verify(context.Background(), badAud, rawNonce, now); err == nil {
		t.Fatal("expected audience mismatch failure")
	}

	// Private relay address flagged properly.
	relayTok := signAppleTestJWT(t, priv, "apple-k1", map[string]any{
		"iss": "https://appleid.apple.com", "aud": "tech.malibu.ios", "sub": "s2",
		"exp": now.Add(time.Minute).Unix(), "iat": now.Unix(), "nonce": nonceHex,
		"email": "abc@privaterelay.appleid.com", "email_verified": true,
	})
	relayID, err := verifier.Verify(context.Background(), relayTok, rawNonce, now)
	if err != nil || !relayID.IsPrivateEmail {
		t.Fatalf("expected private relay true, got id=%+v err=%v", relayID, err)
	}

	// Non-canonical whitespace in signature segment must be rejected.
	if _, err := verifier.Verify(context.Background(), tok+"\n", rawNonce, now); err == nil {
		t.Fatal("expected trailing newline in JWT to be rejected")
	}
	if len(id.TokenHash) != 32 {
		t.Fatalf("expected 32-byte canonical TokenHash, got %d", len(id.TokenHash))
	}
}
