package notifications

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"strconv"
	"strings"
	"time"
)

// Unsubscribe tokens are stateless:
//
//	base64url(account_id + "." + issued_at_unix) + "." + base64url(HMAC-SHA256(secret, domain + payload))
//
// where payload is the first base64url part. Verification is constant time,
// tokens expire after UnsubscribeTokenTTL, and every failure maps to the one
// ErrInvalidToken so callers cannot tell a bad signature from an expired or
// malformed token.

// UnsubscribeTokenTTL is how long an unsubscribe link keeps working.
const UnsubscribeTokenTTL = 90 * 24 * time.Hour

// unsubscribeTokenFutureSkew tolerates small clock differences between
// gateway instances.
const unsubscribeTokenFutureSkew = 5 * time.Minute

// maxUnsubscribeTokenLen bounds the token before any decoding.
const maxUnsubscribeTokenLen = 512

// unsubscribeTokenDomain separates these MACs from any other use of the
// secret.
const unsubscribeTokenDomain = "malibu-email-unsubscribe-v1:"

var ErrInvalidToken = errors.New("invalid unsubscribe token")

var b64 = base64.RawURLEncoding.Strict()

// WaitlistUnsubscribeTokenTTL is longer than the account TTL: a pilot list
// can outlive 90 days, and its confirmation may be the only email with a link.
const WaitlistUnsubscribeTokenTTL = 400 * 24 * time.Hour

// waitlistUnsubscribeTokenDomain separates waitlist unsubscribe tokens from
// account ones: a token of one kind never verifies as the other, so a
// waitlist row id can never be read as an account id.
const waitlistUnsubscribeTokenDomain = "malibu-waitlist-unsubscribe-v1:"

// TokenSigner signs and verifies unsubscribe tokens.
type TokenSigner struct {
	secret []byte
	domain string
	ttl    time.Duration
}

func NewTokenSigner(secret string) (*TokenSigner, error) {
	return newTokenSigner(secret, unsubscribeTokenDomain, UnsubscribeTokenTTL)
}

// NewWaitlistTokenSigner signs waitlist unsubscribe tokens, whose subject is
// a waitlist signup id.
func NewWaitlistTokenSigner(secret string) (*TokenSigner, error) {
	return newTokenSigner(secret, waitlistUnsubscribeTokenDomain, WaitlistUnsubscribeTokenTTL)
}

func newTokenSigner(secret, domain string, ttl time.Duration) (*TokenSigner, error) {
	if len(secret) < 32 {
		return nil, errors.New("unsubscribe secret must be at least 32 bytes")
	}
	return &TokenSigner{secret: []byte(secret), domain: domain, ttl: ttl}, nil
}

func (t *TokenSigner) mac(payload string) []byte {
	m := hmac.New(sha256.New, t.secret)
	m.Write([]byte(t.domain))
	m.Write([]byte(payload))
	return m.Sum(nil)
}

// Sign returns a token for accountID issued at issuedAt.
func (t *TokenSigner) Sign(accountID string, issuedAt time.Time) (string, error) {
	if accountID == "" || strings.Contains(accountID, ".") || len(accountID) > 128 {
		return "", errors.New("account id cannot be signed")
	}
	payload := b64.EncodeToString([]byte(accountID + "." + strconv.FormatInt(issuedAt.Unix(), 10)))
	return payload + "." + b64.EncodeToString(t.mac(payload)), nil
}

// Verify returns the account id of a valid, unexpired token.
func (t *TokenSigner) Verify(token string, now time.Time) (string, error) {
	if token == "" || len(token) > maxUnsubscribeTokenLen {
		return "", ErrInvalidToken
	}
	payload, sigPart, ok := strings.Cut(token, ".")
	if !ok || payload == "" || sigPart == "" || strings.Contains(sigPart, ".") {
		return "", ErrInvalidToken
	}
	sig, err := b64.DecodeString(sigPart)
	if err != nil {
		return "", ErrInvalidToken
	}
	if !hmac.Equal(sig, t.mac(payload)) {
		return "", ErrInvalidToken
	}
	raw, err := b64.DecodeString(payload)
	if err != nil {
		return "", ErrInvalidToken
	}
	accountID, issuedRaw, ok := strings.Cut(string(raw), ".")
	if !ok || accountID == "" {
		return "", ErrInvalidToken
	}
	issuedUnix, err := strconv.ParseInt(issuedRaw, 10, 64)
	if err != nil {
		return "", ErrInvalidToken
	}
	issued := time.Unix(issuedUnix, 0)
	if issued.After(now.Add(unsubscribeTokenFutureSkew)) || now.Sub(issued) > t.ttl {
		return "", ErrInvalidToken
	}
	return accountID, nil
}
