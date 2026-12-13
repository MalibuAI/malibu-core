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

	"github.com/augstar/macprovider-gateway/internal/auth"
)

const (
	// SellerKeyPrefix scopes programmatic seller API keys minted via SIWE.
	// Keys with this prefix MUST NEVER be accepted on buyer inference/billing routes.
	SellerKeyPrefix = "ml_seller_"

	siweChallengeTTL = 10 * time.Minute
)

// IsSellerAPIKey returns true if token carries the scoped seller key prefix.
func IsSellerAPIKey(token string) bool {
	return strings.HasPrefix(strings.TrimSpace(token), SellerKeyPrefix)
}

// HashSellerAPIKey computes the SHA-256 hex digest stored in seller_api_keys.
func HashSellerAPIKey(token string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(token)))
	return hex.EncodeToString(sum[:])
}

// CreateSIWEChallenge issues a single-use SIWE challenge for wallet-based seller onboarding.
func CreateSIWEChallenge(ctx context.Context, store *Store, rawAddress string, now time.Time) (SIWEChallenge, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	canonicalAddr, err := ValidateBaseAddress(rawAddress)
	if err != nil {
		return SIWEChallenge{}, err
	}
	nonce, err := auth.NewWalletAuthChallengeNonce()
	if err != nil {
		return SIWEChallenge{}, err
	}
	expiresAt := now.Add(siweChallengeTTL)
	msg, err := auth.FormatWalletAuthMessage(
		auth.WalletAuthChainEVM,
		canonicalAddr,
		auth.WalletAuthDomain,
		auth.WalletAuthURI,
		nonce,
		now,
		expiresAt,
	)
	if err != nil {
		return SIWEChallenge{}, err
	}
	ch := SIWEChallenge{
		Nonce:         nonce,
		WalletAddress: canonicalAddr,
		Message:       msg,
		ExpiresAt:     expiresAt,
	}
	if err := store.SaveSIWEChallenge(ctx, ch); err != nil {
		return SIWEChallenge{}, err
	}
	return ch, nil
}

// VerifySIWEAndMintKey verifies a signed SIWE challenge and mints a scoped ml_seller_ key.
func VerifySIWEAndMintKey(ctx context.Context, store *Store, rawAddress, nonce, signature, label string, now time.Time) (plaintextKey string, meta SellerAPIKey, err error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	canonicalAddr, err := ValidateBaseAddress(rawAddress)
	if err != nil {
		return "", SellerAPIKey{}, err
	}
	ch, err := store.ConsumeSIWEChallenge(ctx, strings.TrimSpace(nonce), now)
	if err != nil {
		return "", SellerAPIKey{}, err
	}
	if !strings.EqualFold(ch.WalletAddress, canonicalAddr) {
		return "", SellerAPIKey{}, errors.New("challenge_address_mismatch")
	}
	if err := auth.VerifyWalletAuthSignature(auth.WalletAuthChainEVM, canonicalAddr, ch.Message, strings.TrimSpace(signature)); err != nil {
		return "", SellerAPIKey{}, fmt.Errorf("invalid_siwe_signature: %w", err)
	}

	rawKeyBytes := make([]byte, 24)
	if _, err := rand.Read(rawKeyBytes); err != nil {
		return "", SellerAPIKey{}, err
	}
	plaintextKey = SellerKeyPrefix + hex.EncodeToString(rawKeyBytes)
	keyIDBytes := make([]byte, 8)
	_, _ = rand.Read(keyIDBytes)

	sellerAccountID := "seller_wallet_" + strings.ToLower(strings.TrimPrefix(canonicalAddr, "0x"))
	meta = SellerAPIKey{
		ID:            "skey_" + hex.EncodeToString(keyIDBytes),
		SellerAccount: sellerAccountID,
		WalletAddress: canonicalAddr,
		KeyPrefix:     plaintextKey[:len(SellerKeyPrefix)+8],
		KeyHash:       HashSellerAPIKey(plaintextKey),
		Label:         strings.TrimSpace(label),
		Status:        "active",
		CreatedAt:     now,
	}
	if err := store.SaveSellerAPIKey(ctx, meta); err != nil {
		return "", SellerAPIKey{}, err
	}
	// Automatically bind the SIWE wallet as the seller's Base payout address.
	_ = store.SetPayoutWallet(ctx, sellerAccountID, canonicalAddr, "siwe")
	return plaintextKey, meta, nil
}

// ValidateSellerAPIKey verifies a bearer ml_seller_ token and returns its metadata.
func ValidateSellerAPIKey(ctx context.Context, store *Store, token string) (SellerAPIKey, bool, error) {
	if !IsSellerAPIKey(token) || store == nil {
		return SellerAPIKey{}, false, nil
	}
	return store.LookupSellerAPIKeyByHash(ctx, HashSellerAPIKey(token))
}
