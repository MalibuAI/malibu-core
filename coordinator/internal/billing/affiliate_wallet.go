package billing

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/eip55"
)

const (
	zeroEVMAddress = "0x0000000000000000000000000000000000000000"
	base58Alphabet = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"
)

// ErrInvalidWalletIdentity indicates an invalid chain/address pair for account wallet linking.
var ErrInvalidWalletIdentity = errors.New("affiliate: invalid wallet identity")

// decodeBase58SolanaPubkey validates and decodes a canonical Base58 32-byte Solana public key.
func decodeBase58SolanaPubkey(addr string) ([32]byte, bool) {
	var out [32]byte
	if len(addr) < 32 || len(addr) > 44 {
		return out, false
	}
	zeros := 0
	for zeros < len(addr) && addr[zeros] == '1' {
		zeros++
	}
	if zeros == len(addr) {
		return out, false
	}
	val := new(big.Int)
	radix := big.NewInt(58)
	for i := 0; i < len(addr); i++ {
		idx := strings.IndexByte(base58Alphabet, addr[i])
		if idx < 0 {
			return out, false
		}
		val.Mul(val, radix)
		val.Add(val, big.NewInt(int64(idx)))
	}
	raw := val.Bytes()
	if zeros+len(raw) != 32 {
		return out, false
	}
	copy(out[zeros:], raw)
	for _, b := range out {
		if b != 0 {
			return out, true
		}
	}
	return out, false
}

// decodeTronBase58Hex20 decodes a canonical Base58Check Tron T... address into
// its lowercase 20-byte hex body (without 0x). Returns ("", false) for any
// non-Tron or invalid-checksum string.
func decodeTronBase58Hex20(addr string) (string, bool) {
	if !strings.HasPrefix(addr, "T") || len(addr) < 26 || len(addr) > 36 {
		return "", false
	}
	zeros := 0
	for zeros < len(addr) && addr[zeros] == '1' {
		zeros++
	}
	val := new(big.Int)
	radix := big.NewInt(58)
	for i := 0; i < len(addr); i++ {
		idx := strings.IndexByte(base58Alphabet, addr[i])
		if idx < 0 {
			return "", false
		}
		val.Mul(val, radix)
		val.Add(val, big.NewInt(int64(idx)))
	}
	raw := val.Bytes()
	decoded := make([]byte, zeros+len(raw))
	copy(decoded[zeros:], raw)
	if len(decoded) != 25 || decoded[0] != 0x41 {
		return "", false
	}
	h1 := sha256.Sum256(decoded[:21])
	h2 := sha256.Sum256(h1[:])
	for i := 0; i < 4; i++ {
		if decoded[21+i] != h2[i] {
			return "", false
		}
	}
	return hex.EncodeToString(decoded[1:21]), true
}

// walletMatchesSet reports whether addr matches any entry in wallets, checking
// exact and lowercased forms as well as the shared 20-byte EVM hex form for
// Base58Check Tron addresses.
func walletMatchesSet(wallets map[string]bool, addr string) bool {
	trimmed := strings.TrimSpace(addr)
	if trimmed == "" || len(wallets) == 0 {
		return false
	}
	if wallets[trimmed] || wallets[strings.ToLower(trimmed)] {
		return true
	}
	if hex20, ok := decodeTronBase58Hex20(trimmed); ok {
		evm := "0x" + hex20
		if wallets[evm] || wallets["tron:"+evm] {
			return true
		}
	}
	return false
}

// CanonicalizeWalletLink validates and returns the canonical wallet address plus the storage/comparison key.
// EVM keys use lowercased 0x addresses to match prepaid_payments and account_payout_wallets;
// Solana keys are prefixed with "solana:" to avoid cross-namespace collisions.
func CanonicalizeWalletLink(chain, rawAddress string) (canonicalAddr, walletKey string, err error) {
	normChain := strings.ToLower(strings.TrimSpace(chain))
	trimmedAddr := strings.TrimSpace(rawAddress)
	switch normChain {
	case "evm":
		canonical, eipErr := eip55.ParseAndCanonicalize(trimmedAddr)
		if eipErr != nil || strings.EqualFold(canonical, zeroEVMAddress) {
			return "", "", ErrInvalidWalletIdentity
		}
		return canonical, strings.ToLower(canonical), nil
	case "solana":
		if _, ok := decodeBase58SolanaPubkey(trimmedAddr); !ok {
			return "", "", ErrInvalidWalletIdentity
		}
		return trimmedAddr, "solana:" + trimmedAddr, nil
	default:
		return "", "", ErrInvalidWalletIdentity
	}
}

func upsertAccountWalletLinkTx(ctx context.Context, conn *sql.Conn, accountID, normChain, canonicalAddr, walletKey string, now time.Time) error {
	nowUTC := now.UTC()
	if nowUTC.IsZero() {
		nowUTC = time.Now().UTC()
	}
	if _, execErr := conn.ExecContext(ctx, `
INSERT INTO account_wallet_links (account_id, chain, wallet_address, wallet_key, updated_at_utc)
VALUES (?, ?, ?, ?, ?)
ON CONFLICT(account_id, chain, wallet_key) DO UPDATE SET
    wallet_address = excluded.wallet_address,
    updated_at_utc = excluded.updated_at_utc`,
		accountID, normChain, canonicalAddr, walletKey, nowUTC.Format(time.RFC3339)); execErr != nil {
		return fmt.Errorf("affiliate: upsert account_wallet_links: %w", execErr)
	}
	return nil
}

// SyncAccountWallet persists an authenticated wallet identity for an account inside an immediate
// transaction and reconciles self-referrals against any previously attributed referrals.
func (s *Store) SyncAccountWallet(ctx context.Context, accountID, chain, rawAddress string, now time.Time) error {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return errors.New("affiliate: account_id required")
	}
	normChain := strings.ToLower(strings.TrimSpace(chain))
	canonicalAddr, walletKey, err := CanonicalizeWalletLink(normChain, rawAddress)
	if err != nil {
		return err
	}
	if err := s.ensureAffiliateTables(ctx); err != nil {
		return err
	}
	// Fast-path repeat logins once this canonical (account_id, chain, wallet_key) row exists
	// so steady-state authentication avoids acquiring a SQLite write lock.
	var existing int
	if qErr := s.db.QueryRowContext(ctx, `
SELECT EXISTS(SELECT 1 FROM account_wallet_links WHERE account_id = ? AND chain = ? AND wallet_key = ?)`,
		accountID, normChain, walletKey).Scan(&existing); qErr == nil && existing == 1 {
		return nil
	}

	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if err := upsertAccountWalletLinkTx(ctx, conn, accountID, normChain, canonicalAddr, walletKey, now); err != nil {
			return err
		}
		return reconcileAccountSelfReferralsTx(ctx, conn, accountID)
	})
}
