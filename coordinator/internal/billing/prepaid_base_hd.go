package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
)

const baseHDDepositPrefix = "base_hd"

var (
	// ErrBaseDepositAddressNotFound indicates the account has not been assigned a Base HD deposit address yet.
	ErrBaseDepositAddressNotFound = errors.New("prepaid: base deposit address not found")
	// ErrBaseAddressMismatch indicates a deposit target does not match the account's assigned Base HD address.
	ErrBaseAddressMismatch = errors.New("prepaid: base deposit address does not belong to account")
	// ErrBaseAddressCollidesPayTo indicates a derived HD index equals configured shared pay_to and should be skipped.
	ErrBaseAddressCollidesPayTo = errors.New("prepaid: derived base deposit address collides with shared pay_to")
)

// BaseDepositAddress is an immutable, watch-only BIP-44 HD Base USDC deposit
// address assigned monotonically to a single buyer account.
type BaseDepositAddress struct {
	AccountID         string `json:"account_id"`
	DerivationIndex   uint32 `json:"derivation_index"`
	DepositAddress    string `json:"deposit_address"`
	DepositAddressLow string `json:"deposit_address_lower"`
	FromBlock         uint64 `json:"from_block,omitempty"`
	LastCheckedBlock  uint64 `json:"last_checked_block,omitempty"`
	CreatedAtUTC      string `json:"created_at_utc"`
}

func baseHDTxHashKey(txHashLower, payToLower string) string {
	return baseHDDepositPrefix + ":" + strings.ToLower(strings.TrimSpace(txHashLower)) + ":" + strings.ToLower(strings.TrimSpace(payToLower))
}

func baseHDTxNonceKey(txHashLower, payToLower string) string {
	return "tx:" + baseHDTxHashKey(txHashLower, payToLower)
}

// GetOrCreateBaseDepositAddress atomically returns the account's immutable Base HD
// deposit address or assigns the next monotonic BIP-44 derivation index (0, 1, 2, ...).
// It also records or refreshes the account in prepaid_base_hd_watch so the background
// poller monitors recent addresses for incoming confirmed Base USDC Transfer logs.
func (s *Store) GetOrCreateBaseDepositAddress(
	ctx context.Context,
	accountID string,
	derive func(index uint32) (eip55Addr, lowerAddr string, err error),
	fromBlock uint64,
	now time.Time,
) (BaseDepositAddress, error) {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" || derive == nil {
		return BaseDepositAddress{}, ErrPrepaidInvalid
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowStamp := now.UTC().Format(time.RFC3339Nano)

	var out BaseDepositAddress
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		var idx int64
		err := conn.QueryRowContext(ctx, `
SELECT account_id, derivation_index, deposit_address, deposit_address_lower, created_at_utc
  FROM prepaid_base_deposit_addresses
 WHERE account_id = ?`, accountID).Scan(
			&out.AccountID, &idx, &out.DepositAddress, &out.DepositAddressLow, &out.CreatedAtUTC,
		)
		if err == nil {
			if idx < 0 || idx > math.MaxInt32 {
				return errors.New("prepaid: stored base derivation index out of range")
			}
			out.DerivationIndex = uint32(idx)
			// Refresh viewed_at_utc without moving from_block or last_checked_block backward.
			if _, wErr := conn.ExecContext(ctx, `
INSERT INTO prepaid_base_hd_watch (account_id, from_block, last_checked_block, viewed_at_utc, checked_at_utc)
VALUES (?, ?, ?, ?, '')
ON CONFLICT(account_id) DO UPDATE SET viewed_at_utc = excluded.viewed_at_utc`,
				accountID, int64(fromBlock), int64(fromBlock), nowStamp); wErr != nil {
				return fmt.Errorf("prepaid: touch base watch: %w", wErr)
			}
			var fb, lcb int64
			if qErr := conn.QueryRowContext(ctx, `
SELECT from_block, last_checked_block FROM prepaid_base_hd_watch WHERE account_id = ?`, accountID).Scan(&fb, &lcb); qErr != nil {
				return fmt.Errorf("prepaid: read base watch: %w", qErr)
			}
			out.FromBlock = uint64(max(fb, 0))
			out.LastCheckedBlock = uint64(max(lcb, 0))
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("prepaid: lookup base deposit address: %w", err)
		}

		var nextIdx int64
		if err := conn.QueryRowContext(ctx, `
SELECT COALESCE(MAX(derivation_index) + 1, 0) FROM prepaid_base_deposit_addresses`).Scan(&nextIdx); err != nil {
			return fmt.Errorf("prepaid: next base derivation index: %w", err)
		}
		const maxCollisionSkips = 16
		var assignedIdx int64
		var eip55Addr, lowerAddr string
		derived := false
		for skip := int64(0); skip < maxCollisionSkips; skip++ {
			candIdx := nextIdx + skip
			if candIdx < 0 || candIdx > math.MaxInt32 {
				return errors.New("prepaid: base derivation index exhausted")
			}
			cEIP55, cLower, dErr := derive(uint32(candIdx))
			if errors.Is(dErr, ErrBaseAddressCollidesPayTo) {
				continue
			}
			if dErr != nil {
				return fmt.Errorf("prepaid: derive base address: %w", dErr)
			}
			assignedIdx = candIdx
			eip55Addr = cEIP55
			lowerAddr = cLower
			derived = true
			break
		}
		if !derived {
			return errors.New("prepaid: base derivation collided repeatedly with shared pay_to")
		}
		eip55Addr = strings.TrimSpace(eip55Addr)
		lowerAddr = strings.ToLower(strings.TrimSpace(lowerAddr))
		if eip55Addr == "" || lowerAddr == "" || !strings.EqualFold(eip55Addr, lowerAddr) {
			return ErrPrepaidInvalid
		}
		if _, err := conn.ExecContext(ctx, `
INSERT INTO prepaid_base_deposit_addresses (
    account_id, derivation_index, deposit_address, deposit_address_lower, created_at_utc
) VALUES (?, ?, ?, ?, ?)`,
			accountID, assignedIdx, eip55Addr, lowerAddr, nowStamp); err != nil {
			return fmt.Errorf("prepaid: insert base deposit address: %w", err)
		}
		if _, err := conn.ExecContext(ctx, `
INSERT INTO prepaid_base_hd_watch (account_id, from_block, last_checked_block, viewed_at_utc, checked_at_utc)
VALUES (?, ?, ?, ?, '')
ON CONFLICT(account_id) DO UPDATE SET viewed_at_utc = excluded.viewed_at_utc`,
			accountID, int64(fromBlock), int64(fromBlock), nowStamp); err != nil {
			return fmt.Errorf("prepaid: insert base watch: %w", err)
		}
		out = BaseDepositAddress{
			AccountID:         accountID,
			DerivationIndex:   uint32(assignedIdx),
			DepositAddress:    eip55Addr,
			DepositAddressLow: lowerAddr,
			FromBlock:         fromBlock,
			LastCheckedBlock:  fromBlock,
			CreatedAtUTC:      nowStamp,
		}
		return nil
	})
	return out, err
}

// GetBaseDepositAddress returns the account's assigned Base HD deposit address if one exists.
func (s *Store) GetBaseDepositAddress(ctx context.Context, accountID string) (BaseDepositAddress, error) {
	var out BaseDepositAddress
	var idx, fb, lcb int64
	err := s.db.QueryRowContext(ctx, `
SELECT a.account_id, a.derivation_index, a.deposit_address, a.deposit_address_lower,
       COALESCE(w.from_block, 0), COALESCE(w.last_checked_block, 0), a.created_at_utc
  FROM prepaid_base_deposit_addresses a
  LEFT JOIN prepaid_base_hd_watch w ON w.account_id = a.account_id
 WHERE a.account_id = ?`, strings.TrimSpace(accountID)).Scan(
		&out.AccountID, &idx, &out.DepositAddress, &out.DepositAddressLow,
		&fb, &lcb, &out.CreatedAtUTC,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return BaseDepositAddress{}, ErrBaseDepositAddressNotFound
	}
	if err != nil {
		return BaseDepositAddress{}, fmt.Errorf("prepaid: get base deposit address: %w", err)
	}
	if idx < 0 || idx > math.MaxInt32 {
		return BaseDepositAddress{}, errors.New("prepaid: stored base derivation index out of range")
	}
	out.DerivationIndex = uint32(idx)
	out.FromBlock = uint64(max(fb, 0))
	out.LastCheckedBlock = uint64(max(lcb, 0))
	return out, nil
}

// HasBaseDepositAddress reports whether addrLower matches any assigned per-account
// Base HD deposit address, guarding against post-assignment PayTo collisions.
func (s *Store) HasBaseDepositAddress(ctx context.Context, addrLower string) (bool, error) {
	norm := strings.ToLower(strings.TrimSpace(addrLower))
	if norm == "" {
		return false, nil
	}
	var exists int
	if err := s.db.QueryRowContext(ctx, `
SELECT EXISTS(SELECT 1 FROM prepaid_base_deposit_addresses WHERE deposit_address_lower = ?)`, norm).Scan(&exists); err != nil {
		return false, fmt.Errorf("prepaid: check base deposit address collision: %w", err)
	}
	return exists == 1, nil
}

// RefreshBaseHDWatchViewedIfStale extends viewed_at_utc when the account's watch
// timestamp is older than minAge so active returning buyers stay in the background
// polling window on GET /v1/balance without thrashing writes on every request.
func (s *Store) RefreshBaseHDWatchViewedIfStale(ctx context.Context, accountID string, minAge time.Duration, now time.Time) error {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowStamp := now.UTC().Format(time.RFC3339Nano)
	cutoffStamp := now.UTC().Add(-minAge).Format(time.RFC3339Nano)
	_, err := s.db.ExecContext(ctx, `
UPDATE prepaid_base_hd_watch
   SET viewed_at_utc = ?
 WHERE account_id = ? AND viewed_at_utc < ?`,
		nowStamp, accountID, cutoffStamp)
	return err
}

// RecentlyViewedBaseDepositAddresses returns up to limit recently viewed Base HD
// deposit addresses in least-recently-checked order for bounded background polling.
func (s *Store) RecentlyViewedBaseDepositAddresses(ctx context.Context, since time.Time, limit int) ([]BaseDepositAddress, error) {
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT a.account_id, a.derivation_index, a.deposit_address, a.deposit_address_lower,
       w.from_block, w.last_checked_block, a.created_at_utc
  FROM prepaid_base_hd_watch w
  JOIN prepaid_base_deposit_addresses a ON a.account_id = w.account_id
 WHERE w.viewed_at_utc >= ?
 ORDER BY w.checked_at_utc ASC, w.viewed_at_utc DESC
 LIMIT ?`, since.UTC().Format(time.RFC3339Nano), limit)
	if err != nil {
		return nil, fmt.Errorf("prepaid: list base watched addresses: %w", err)
	}
	defer rows.Close()
	var out []BaseDepositAddress
	for rows.Next() {
		var a BaseDepositAddress
		var idx, fb, lcb int64
		if err := rows.Scan(&a.AccountID, &idx, &a.DepositAddress, &a.DepositAddressLow, &fb, &lcb, &a.CreatedAtUTC); err != nil {
			return nil, err
		}
		if idx < 0 || idx > math.MaxInt32 {
			return nil, errors.New("prepaid: stored base derivation index out of range")
		}
		a.DerivationIndex = uint32(idx)
		a.FromBlock = uint64(max(fb, 0))
		a.LastCheckedBlock = uint64(max(lcb, 0))
		out = append(out, a)
	}
	return out, rows.Err()
}

// BaseHDWatchCheck is one address's result of a background poll.
type BaseHDWatchCheck struct {
	AccountID      string
	ScannedToBlock uint64
}

// baseHDCheckedAtLayout has a fixed width, so the stored text sorts by time.
const baseHDCheckedAtLayout = "2006-01-02T15:04:05.000000000Z07:00"

// TouchBaseHDWatchChecks records one background poll in a single transaction.
// It advances each last_checked_block monotonically and stamps checked_at_utc
// in the given order, so the first account is the first to be polled again.
func (s *Store) TouchBaseHDWatchChecks(ctx context.Context, checks []BaseHDWatchCheck, now time.Time) error {
	if len(checks) == 0 {
		return nil
	}
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC()
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		for i, c := range checks {
			if _, err := conn.ExecContext(ctx, `
UPDATE prepaid_base_hd_watch
   SET checked_at_utc = ?,
       last_checked_block = MAX(last_checked_block, ?)
 WHERE account_id = ?`,
				now.Add(time.Duration(i)).Format(baseHDCheckedAtLayout), int64(c.ScannedToBlock), strings.TrimSpace(c.AccountID)); err != nil {
				return fmt.Errorf("prepaid: touch base watch: %w", err)
			}
		}
		return nil
	})
}

// IsBaseHDDepositCreditedToAccount reports whether (txHashLower, payToLower) has
// already been credited to accountID.
func (s *Store) IsBaseHDDepositCreditedToAccount(ctx context.Context, accountID, payToLower, txHashLower string) (bool, error) {
	txHashKey := baseHDTxHashKey(txHashLower, payToLower)
	rawHash := strings.ToLower(strings.TrimSpace(txHashLower))
	payLow := strings.ToLower(strings.TrimSpace(payToLower))
	var exists int
	err := s.db.QueryRowContext(ctx, `
SELECT EXISTS(
    SELECT 1 FROM prepaid_payments
     WHERE account_id = ?
       AND (tx_hash = ? OR (tx_hash = ? AND LOWER(pay_to) = ?))
)`, strings.TrimSpace(accountID), txHashKey, rawHash, payLow).Scan(&exists)
	if err != nil {
		return false, err
	}
	return exists == 1, nil
}

// CreditedBaseHDDepositTxHashes returns the subset of lowercase txHashes already
// credited to payToLower in prepaid_payments.
func (s *Store) CreditedBaseHDDepositTxHashes(ctx context.Context, payToLower string, txHashes []string) (map[string]bool, error) {
	out := make(map[string]bool)
	payLow := strings.ToLower(strings.TrimSpace(payToLower))
	if payLow == "" || len(txHashes) == 0 {
		return out, nil
	}
	keys := make([]string, 0, len(txHashes))
	for _, h := range txHashes {
		hl := strings.ToLower(strings.TrimSpace(h))
		if hl != "" {
			keys = append(keys, baseHDTxHashKey(hl, payLow))
		}
	}
	credited, err := s.CreditedDirectDepositTxHashes(ctx, keys)
	if err != nil {
		return nil, err
	}
	prefix := baseHDDepositPrefix + ":"
	suffix := ":" + payLow
	for k := range credited {
		if strings.HasPrefix(k, prefix) && strings.HasSuffix(k, suffix) {
			raw := strings.TrimSuffix(strings.TrimPrefix(k, prefix), suffix)
			if raw != "" {
				out[raw] = true
			}
		}
	}
	return out, nil
}

// RejectedBaseHDDepositTxHashes returns the subset of lowercase txHashes that
// have already been finally rejected for accountID (non-creditable or
// below_min_deposit under a threshold <= currentMinDepositCredits).
func (s *Store) RejectedBaseHDDepositTxHashes(ctx context.Context, accountID string, txHashes []string, currentMinDepositCredits int64) (map[string]bool, error) {
	out := make(map[string]bool)
	accountID = strings.TrimSpace(accountID)
	if accountID == "" || len(txHashes) == 0 {
		return out, nil
	}
	const chunkSize = 200
	for start := 0; start < len(txHashes); start += chunkSize {
		end := min(start+chunkSize, len(txHashes))
		args := make([]any, 0, 2+(end-start))
		args = append(args, accountID, currentMinDepositCredits)
		for _, h := range txHashes[start:end] {
			hl := strings.ToLower(strings.TrimSpace(h))
			if hl != "" {
				args = append(args, hl)
			}
		}
		if len(args) <= 2 {
			continue
		}
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(args)-2), ",")
		rows, err := s.db.QueryContext(ctx, `
SELECT tx_hash FROM prepaid_base_hd_rejected_txs
 WHERE account_id = ?
   AND (reason <> 'below_min_deposit' OR min_deposit_credits <= ?)
   AND tx_hash IN (`+placeholders+`)`, args...)
		if err != nil {
			return nil, fmt.Errorf("prepaid: check rejected base tx hashes: %w", err)
		}
		for rows.Next() {
			var txHash string
			if err := rows.Scan(&txHash); err != nil {
				_ = rows.Close()
				return nil, err
			}
			out[txHash] = true
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()
	}
	return out, nil
}

// RecordRejectedBaseHDDepositTx idempotently persists a finally rejected Base HD
// candidate txHash for accountID so subsequent background ticks skip re-verifying
// it unless minDepositCredits is lowered.
func (s *Store) RecordRejectedBaseHDDepositTx(ctx context.Context, accountID, txHashLower, reason string, minDepositCredits int64, blockNumber uint64, now time.Time) error {
	accountID = strings.TrimSpace(accountID)
	txHashLower = strings.ToLower(strings.TrimSpace(txHashLower))
	reason = strings.TrimSpace(reason)
	if accountID == "" || txHashLower == "" || minDepositCredits < 0 {
		return ErrPrepaidInvalid
	}
	if reason == "" {
		reason = "rejected"
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO prepaid_base_hd_rejected_txs (account_id, tx_hash, reason, min_deposit_credits, block_number, rejected_at_utc)
VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT(account_id, tx_hash) DO UPDATE SET
    reason = excluded.reason,
    min_deposit_credits = excluded.min_deposit_credits,
    block_number = excluded.block_number,
    rejected_at_utc = excluded.rejected_at_utc`,
		accountID, txHashLower, reason, minDepositCredits, int64(blockNumber), now.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return fmt.Errorf("prepaid: record rejected base tx hash: %w", err)
	}
	return nil
}

// ReevaluableBaseHDRejectedTxHashes returns up to limit previously rejected
// below_min_deposit tx hashes for accountID that now qualify because
// min_deposit_credits was lowered below the stored threshold.
func (s *Store) ReevaluableBaseHDRejectedTxHashes(ctx context.Context, accountID string, currentMinDepositCredits int64, limit int) ([]string, error) {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" || limit <= 0 {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT r.tx_hash
  FROM prepaid_base_hd_rejected_txs r
  JOIN prepaid_base_deposit_addresses a ON a.account_id = r.account_id
 WHERE r.account_id = ?
   AND r.reason = 'below_min_deposit'
   AND r.min_deposit_credits > ?
   AND NOT EXISTS (
       SELECT 1 FROM prepaid_payments p
        WHERE p.account_id = r.account_id
          AND p.tx_hash = 'base_hd:' || r.tx_hash || ':' || a.deposit_address_lower
   )
 ORDER BY r.block_number ASC, r.tx_hash ASC
 LIMIT ?`, accountID, currentMinDepositCredits, limit)
	if err != nil {
		return nil, fmt.Errorf("prepaid: list re-evaluable rejected base tx hashes: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err != nil {
			return nil, err
		}
		if h != "" {
			out = append(out, h)
		}
	}
	return out, rows.Err()
}

// CreditBaseHDDeposit atomically credits prepaid_balances idempotently keyed by
// ("base_hd", txHashLower, payToLower) inside a single immediate transaction,
// verifies payToLower belongs to accountID, and invokes the referral
// first-deposit bonus and self-referral reconciliation hooks.
func (s *Store) CreditBaseHDDeposit(
	ctx context.Context,
	accountID, payerLower, payToLower, txHashLower string,
	amountCredits int64,
	blockNumber uint64,
	now time.Time,
) (int64, error) {
	accountID = strings.TrimSpace(accountID)
	payerLower = strings.ToLower(strings.TrimSpace(payerLower))
	payToLower = strings.ToLower(strings.TrimSpace(payToLower))
	txHashLower = strings.ToLower(strings.TrimSpace(txHashLower))
	if accountID == "" || payerLower == "" || payToLower == "" || txHashLower == "" || amountCredits <= 0 {
		return 0, ErrPrepaidInvalid
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}

	txHashKey := baseHDTxHashKey(txHashLower, payToLower)
	nonce := baseHDTxNonceKey(txHashLower, payToLower)
	nowStamp := now.UTC().Format(time.RFC3339Nano)

	var bonusGranted int64
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		var assignedLower string
		err := conn.QueryRowContext(ctx, `
SELECT deposit_address_lower FROM prepaid_base_deposit_addresses WHERE account_id = ?`, accountID).Scan(&assignedLower)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrBaseDepositAddressNotFound
		}
		if err != nil {
			return fmt.Errorf("prepaid: verify base address ownership: %w", err)
		}
		if assignedLower != payToLower {
			return ErrBaseAddressMismatch
		}

		var existingAcct string
		err = conn.QueryRowContext(ctx, `
SELECT account_id FROM prepaid_payments
 WHERE tx_hash = ? OR (tx_hash = ? AND LOWER(pay_to) = ?)
 LIMIT 1`, txHashKey, txHashLower, payToLower).Scan(&existingAcct)
		if err == nil {
			return ErrDepositTxAlreadyUsed
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("prepaid: check base tx hash: %w", err)
		}

		// Snapshot prior purchase BEFORE inserting this deposit so first_purchase_only
		// crypto promo claims evaluate accurately inside the same transaction.
		priorPurchase, err := hasPriorPurchaseTx(ctx, conn, accountID)
		if err != nil {
			return err
		}

		if _, err := conn.ExecContext(ctx, `
INSERT INTO prepaid_payments (
    payer, nonce, account_id, pay_to, amount_credits, from_block, valid_before,
    status, tx_hash, created_at_utc, checked_at_utc, closed_at_utc
) VALUES (?, ?, ?, ?, ?, ?, ?, 'credited', ?, ?, ?, ?)`,
			payerLower, nonce, accountID, payToLower, amountCredits, int64(blockNumber), now.UTC().Unix(),
			txHashKey, nowStamp, nowStamp, nowStamp); err != nil {
			if strings.Contains(err.Error(), "UNIQUE constraint") {
				return ErrDepositTxAlreadyUsed
			}
			return fmt.Errorf("prepaid: insert base hd payment: %w", err)
		}

		if _, err := conn.ExecContext(ctx, `
INSERT INTO prepaid_balances (account_id, paid_credits) VALUES (?, ?)
ON CONFLICT(account_id) DO UPDATE SET paid_credits = paid_credits + excluded.paid_credits`,
			accountID, amountCredits); err != nil {
			return fmt.Errorf("prepaid: base hd balance credit: %w", err)
		}
		if err := creditCryptoHeadroomTx(ctx, conn, accountID, amountCredits); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, `
DELETE FROM prepaid_base_hd_rejected_txs WHERE account_id = ? AND tx_hash = ?`,
			accountID, txHashLower); err != nil {
			return fmt.Errorf("prepaid: clear rejected base hd row: %w", err)
		}

		// D5: evaluate anchored crypto promo claim vs referral first-deposit bonus
		// (max(promoBonus, refBonus), never stacked).
		bonus, err := settleCryptoDepositBonusesTx(ctx, conn, s.AffiliateConfig(), accountID, PromoRailBaseUSDC, payerLower, txHashKey, amountCredits, blockNumber, 0, priorPurchase, now)
		if err != nil {
			return err
		}
		bonusGranted = bonus
		return reconcileAccountSelfReferralsTx(ctx, conn, accountID)
	})
	return bonusGranted, err
}
