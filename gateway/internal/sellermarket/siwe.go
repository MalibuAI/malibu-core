package sellermarket

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/augstar/macprovider-gateway/internal/auth"
)

const (
	// SellerKeyPrefix scopes programmatic seller API keys minted via SIWE.
	// Keys with this prefix are never accepted on buyer inference or billing routes.
	SellerKeyPrefix = "ml_seller_"

	// SellerWalletAccountPrefix namespaces seller accounts created by SIWE so
	// they never collide with Console (GitHub OAuth) account IDs.
	SellerWalletAccountPrefix = "seller_wallet_"

	// DefaultMaxChallengesPerIP bounds outstanding SIWE challenges per client IP.
	DefaultMaxChallengesPerIP = 20

	siweChallengeTTL    = 10 * time.Minute
	sellerSIWEURI       = "https://malibu.tech/seller/auth"
	sellerSIWEStatement = "Authorize a Malibu seller API key (ml_seller_) to manage API-key offers and Base USDC payouts."

	sellerKeyRandomBytes = 24
	sellerKeyPrefixShown = 8
)

var (
	ErrChallengeAddressMismatch = errors.New("challenge_address_mismatch")
	ErrInvalidSIWESignature     = errors.New("invalid_siwe_signature")
	ErrInvalidSellerAddress     = errors.New("invalid_seller_address")
)

// IsSellerAPIKey reports whether token carries the scoped seller key prefix.
func IsSellerAPIKey(token string) bool {
	return strings.HasPrefix(strings.TrimSpace(token), SellerKeyPrefix)
}

// HashSellerAPIKey returns the SHA-256 hex digest stored for a seller key.
// Keys carry 192 random bits, so an unsalted digest is sufficient.
func HashSellerAPIKey(token string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(token)))
	return hex.EncodeToString(sum[:])
}

// ValidateBaseAddress returns the EIP-55 checksummed form of a Base (EVM)
// address, rejecting malformed, bad-checksum, and zero addresses.
func ValidateBaseAddress(raw string) (string, error) {
	addr, err := auth.CanonicalizeWalletAddress(auth.WalletAuthChainEVM, strings.TrimSpace(raw))
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidSellerAddress, err)
	}
	return addr, nil
}

// SellerAccountIDForWallet derives the seller account ID bound to a wallet.
func SellerAccountIDForWallet(canonicalAddr string) string {
	return SellerWalletAccountPrefix + strings.ToLower(strings.TrimPrefix(canonicalAddr, "0x"))
}

// FormatSellerSIWEMessage builds the seller EIP-4361 message; its statement
// and URI differ from buyer login so those signatures never mint seller keys.
func FormatSellerSIWEMessage(canonicalAddr, nonce string, issuedAt, expiresAt time.Time) string {
	return fmt.Sprintf(
		"%s wants you to sign in with your Ethereum account:\n%s\n\n%s\n\nURI: %s\nVersion: 1\nChain ID: %d\nNonce: %s\nIssued At: %s\nExpiration Time: %s",
		auth.WalletAuthDomain,
		canonicalAddr,
		sellerSIWEStatement,
		sellerSIWEURI,
		auth.WalletAuthChainID,
		nonce,
		issuedAt.UTC().Format(time.RFC3339),
		expiresAt.UTC().Format(time.RFC3339),
	)
}

// CreateSIWEChallenge issues a single-use seller SIWE challenge, bounded per
// client IP when maxPerIP > 0.
func CreateSIWEChallenge(ctx context.Context, store *Store, rawAddress, clientIP string, maxPerIP int, now time.Time) (SIWEChallenge, error) {
	if store == nil {
		return SIWEChallenge{}, errors.New("seller store unavailable")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	addr, err := ValidateBaseAddress(rawAddress)
	if err != nil {
		return SIWEChallenge{}, err
	}
	nonce, err := auth.NewWalletAuthChallengeNonce()
	if err != nil {
		return SIWEChallenge{}, err
	}
	expiresAt := now.Add(siweChallengeTTL)
	ch := SIWEChallenge{
		Nonce:         nonce,
		WalletAddress: addr,
		Message:       FormatSellerSIWEMessage(addr, nonce, now, expiresAt),
		ClientIP:      strings.TrimSpace(clientIP),
		ExpiresAt:     expiresAt,
	}
	if err := store.SaveSIWEChallengeWithCap(ctx, ch, maxPerIP, now); err != nil {
		return SIWEChallenge{}, err
	}
	return ch, nil
}

// VerifySIWEChallenge consumes a seller SIWE challenge and checks the EIP-191
// signature over its stored message, proving control of the wallet. It
// returns the canonical address.
func VerifySIWEChallenge(ctx context.Context, store *Store, rawAddress, nonce, signature string, now time.Time) (string, error) {
	if store == nil {
		return "", errors.New("seller store unavailable")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	addr, err := ValidateBaseAddress(rawAddress)
	if err != nil {
		return "", err
	}
	_, err = store.ConsumeSIWEChallenge(ctx, strings.TrimSpace(nonce), now, func(ch SIWEChallenge) error {
		if ch.WalletAddress != addr {
			return ErrChallengeAddressMismatch
		}
		if auth.VerifyWalletAuthSignature(auth.WalletAuthChainEVM, addr, ch.Message, strings.TrimSpace(signature)) != nil {
			return ErrInvalidSIWESignature
		}
		return nil
	})
	return addr, err
}

// IsSellerSessionKey reports whether a mint asks for a Console session key:
// an explicit session flag, or the label the Console mints with (so the
// Console in production gets session keys without sending a new field).
func IsSellerSessionKey(label string, session bool) bool {
	return session || sanitizeLabel(label) == SellerSessionKeyLabel
}

// VerifySIWEAndMintKey verifies the SIWE challenge and returns a new
// ml_seller_ key for the wallet (hash stored only). A session key expires
// after SellerSessionKeyTTL and, at the key cap, evicts the oldest session
// keys (their IDs are returned).
func VerifySIWEAndMintKey(ctx context.Context, store *Store, rawAddress, nonce, signature, label string, session bool, now time.Time) (string, SellerAPIKey, []string, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	addr, err := VerifySIWEChallenge(ctx, store, rawAddress, nonce, signature, now)
	if err != nil {
		return "", SellerAPIKey{}, nil, err
	}

	raw := make([]byte, sellerKeyRandomBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", SellerAPIKey{}, nil, err
	}
	plaintext := SellerKeyPrefix + hex.EncodeToString(raw)
	idBytes := make([]byte, 8)
	if _, err := rand.Read(idBytes); err != nil {
		return "", SellerAPIKey{}, nil, err
	}
	meta := SellerAPIKey{
		ID:            "skey_" + hex.EncodeToString(idBytes),
		SellerAccount: SellerAccountIDForWallet(addr),
		WalletAddress: addr,
		KeyPrefix:     plaintext[:len(SellerKeyPrefix)+sellerKeyPrefixShown],
		KeyHash:       HashSellerAPIKey(plaintext),
		Label:         sanitizeLabel(label),
		Status:        SellerKeyStatusActive,
		CreatedAt:     now,
	}
	if IsSellerSessionKey(label, session) {
		meta.ExpiresAt = now.Add(SellerSessionKeyTTL)
	}
	evicted, err := store.SaveSellerAPIKey(ctx, meta)
	if err != nil {
		return "", SellerAPIKey{}, nil, err
	}
	return plaintext, meta, evicted, nil
}

// ValidateSellerAPIKey resolves a bearer ml_seller_ token to its key live at
// now (active and, for a session key, not expired).
func ValidateSellerAPIKey(ctx context.Context, store *Store, token string, now time.Time) (SellerAPIKey, bool, error) {
	token = strings.TrimSpace(token)
	if store == nil || !IsSellerAPIKey(token) || len(token) != len(SellerKeyPrefix)+2*sellerKeyRandomBytes {
		return SellerAPIKey{}, false, nil
	}
	return store.LookupSellerAPIKeyByHash(ctx, HashSellerAPIKey(token), now)
}

func sanitizeLabel(label string) string {
	var b strings.Builder
	for _, r := range strings.ToValidUTF8(strings.TrimSpace(label), "") {
		// Drop control and format characters (including bidi overrides).
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			continue
		}
		if b.Len()+utf8.RuneLen(r) > maxLabelLen {
			break
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}
