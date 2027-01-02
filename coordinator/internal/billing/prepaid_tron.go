package billing

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"
)

const (
	// TronDepositRail is the canonical rail identifier for USDT on Tron (TRC-20).
	TronDepositRail = "tron_trc20"
	// BaseUSDCDepositRail is the canonical rail identifier for USDC on Base.
	BaseUSDCDepositRail = "base_usdc"
)

var (
	// ErrTronDepositAddressNotFound indicates the account has not been assigned a Tron deposit address yet.
	ErrTronDepositAddressNotFound = errors.New("prepaid: tron deposit address not found")
	// ErrTronAddressMismatch indicates a deposit target does not match the account's assigned Tron address.
	ErrTronAddressMismatch = errors.New("prepaid: tron deposit address does not belong to account")
)

// TronDepositAddress is an immutable, watch-only BIP-44 HD Tron deposit address
// assigned monotonically to a single buyer account.
type TronDepositAddress struct {
	AccountID       string `json:"account_id"`
	DerivationIndex uint32 `json:"derivation_index"`
	TronAddress     string `json:"tron_address"`
	TronHexAddress  string `json:"tron_hex_address"`
	CreatedAtUTC    string `json:"created_at_utc"`
	IsIdle          bool   `json:"-"`
	// ViewedAtUTC is set by RecentlyViewedTronDepositAddresses.
	ViewedAtUTC  string `json:"-"`
	checkedAtUTC string
	overdue      time.Duration
}

func tronTxHashKey(txidLower string) string {
	return TronDepositRail + ":" + strings.ToLower(strings.TrimSpace(txidLower))
}

func tronTxNonceKey(txidLower string) string {
	return "tx:" + tronTxHashKey(txidLower)
}

// GetOrCreateTronDepositAddress atomically returns the account's immutable Tron
// deposit address or assigns the next monotonic BIP-44 derivation index (0, 1, 2, ...).
// It also records the account in prepaid_tron_watch so the background poller
// monitors recent addresses for incoming confirmed TRC-20 transfers.
func (s *Store) GetOrCreateTronDepositAddress(
	ctx context.Context,
	accountID string,
	derive func(index uint32) (tronAddress, tronHexAddress string, err error),
	now time.Time,
) (TronDepositAddress, error) {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" || derive == nil {
		return TronDepositAddress{}, ErrPrepaidInvalid
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowStamp := now.UTC().Format(time.RFC3339Nano)

	var out TronDepositAddress
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		var idx int64
		err := conn.QueryRowContext(ctx, `
SELECT account_id, derivation_index, tron_address, tron_hex_address, created_at_utc
  FROM prepaid_tron_deposit_addresses
 WHERE account_id = ?`, accountID).Scan(
			&out.AccountID, &idx, &out.TronAddress, &out.TronHexAddress, &out.CreatedAtUTC,
		)
		if err == nil {
			out.DerivationIndex = uint32(idx)
			_, wErr := conn.ExecContext(ctx, `
INSERT INTO prepaid_tron_watch (account_id, viewed_at_utc, checked_at_utc)
VALUES (?, ?, '')
ON CONFLICT(account_id) DO UPDATE SET viewed_at_utc = excluded.viewed_at_utc`,
				accountID, nowStamp)
			return wErr
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("prepaid: lookup tron address: %w", err)
		}

		var nextIdx int64
		if err := conn.QueryRowContext(ctx, `
SELECT COALESCE(MAX(derivation_index) + 1, 0) FROM prepaid_tron_deposit_addresses`).Scan(&nextIdx); err != nil {
			return fmt.Errorf("prepaid: next tron derivation index: %w", err)
		}
		if nextIdx < 0 || nextIdx > math.MaxInt32 {
			return errors.New("prepaid: tron derivation index exhausted")
		}
		tronAddr, tronHex, dErr := derive(uint32(nextIdx))
		if dErr != nil {
			return fmt.Errorf("prepaid: derive tron address: %w", dErr)
		}
		tronAddr = strings.TrimSpace(tronAddr)
		tronHex = strings.ToLower(strings.TrimSpace(tronHex))
		if tronAddr == "" || tronHex == "" {
			return ErrPrepaidInvalid
		}
		if _, err := conn.ExecContext(ctx, `
INSERT INTO prepaid_tron_deposit_addresses (
    account_id, derivation_index, tron_address, tron_hex_address, created_at_utc
) VALUES (?, ?, ?, ?, ?)`,
			accountID, nextIdx, tronAddr, tronHex, nowStamp); err != nil {
			return fmt.Errorf("prepaid: insert tron address: %w", err)
		}
		if _, err := conn.ExecContext(ctx, `
INSERT INTO prepaid_tron_watch (account_id, viewed_at_utc, checked_at_utc)
VALUES (?, ?, '')
ON CONFLICT(account_id) DO UPDATE SET viewed_at_utc = excluded.viewed_at_utc`,
			accountID, nowStamp); err != nil {
			return fmt.Errorf("prepaid: insert tron watch: %w", err)
		}
		out = TronDepositAddress{
			AccountID:       accountID,
			DerivationIndex: uint32(nextIdx),
			TronAddress:     tronAddr,
			TronHexAddress:  tronHex,
			CreatedAtUTC:    nowStamp,
		}
		return nil
	})
	return out, err
}

// GetTronDepositAddress returns the account's assigned Tron deposit address if one exists.
func (s *Store) GetTronDepositAddress(ctx context.Context, accountID string) (TronDepositAddress, error) {
	var out TronDepositAddress
	var idx int64
	err := s.db.QueryRowContext(ctx, `
SELECT account_id, derivation_index, tron_address, tron_hex_address, created_at_utc
  FROM prepaid_tron_deposit_addresses
 WHERE account_id = ?`, strings.TrimSpace(accountID)).Scan(
		&out.AccountID, &idx, &out.TronAddress, &out.TronHexAddress, &out.CreatedAtUTC,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return TronDepositAddress{}, ErrTronDepositAddressNotFound
	}
	if err != nil {
		return TronDepositAddress{}, fmt.Errorf("prepaid: get tron address: %w", err)
	}
	out.DerivationIndex = uint32(idx)
	return out, nil
}

// tronIdleWatchShare keeps a quarter of each background poll for idle addresses
// when more are due than fit.
const tronIdleWatchShare = 4

// farFutureStamp sorts after every stored timestamp.
const farFutureStamp = "9999"

// TronWatchDue says which watched Tron addresses a background poll picks up.
// Addresses viewed since ActiveSince are always due. Idle ones viewed since
// RecentSince are due when last checked before RecentCheckedBefore, and older
// ones, back to Since, when last checked before OldCheckedBefore.
type TronWatchDue struct {
	ActiveSince         time.Time
	RecentSince         time.Time
	RecentCheckedBefore time.Time
	Since               time.Time
	OldCheckedBefore    time.Time
}

// RecentlyViewedTronDepositAddresses returns up to limit due Tron deposit
// addresses for bounded background polling. Active ones come first, in
// least-recently-checked order. The others follow, longest overdue first, so
// that recent addresses cannot hold up old ones.
func (s *Store) RecentlyViewedTronDepositAddresses(ctx context.Context, due TronWatchDue, limit int) ([]TronDepositAddress, error) {
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	stamp := func(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }
	activeFrom, recentFrom := stamp(due.ActiveSince), stamp(due.RecentSince)
	active, err := s.listTronWatch(ctx, activeFrom, farFutureStamp, farFutureStamp, limit, false)
	if err != nil {
		return nil, err
	}
	idle, err := s.listTronWatch(ctx, recentFrom, activeFrom, stamp(due.RecentCheckedBefore), limit, true)
	if err != nil {
		return nil, err
	}
	old, err := s.listTronWatch(ctx, stamp(due.Since), recentFrom, stamp(due.OldCheckedBefore), limit, true)
	if err != nil {
		return nil, err
	}
	setOverdue := func(list []TronDepositAddress, checkedBefore time.Time) {
		for i := range list {
			// An unreadable time counts as never checked; the next check
			// replaces it.
			checked, _ := time.Parse(time.RFC3339Nano, list[i].checkedAtUTC)
			list[i].overdue = checkedBefore.Sub(checked)
		}
	}
	setOverdue(idle, due.RecentCheckedBefore)
	setOverdue(old, due.OldCheckedBefore)
	idle = append(idle, old...)
	slices.SortStableFunc(idle, func(a, b TronDepositAddress) int { return cmp.Compare(b.overdue, a.overdue) })
	active = active[:min(len(active), limit-min(len(idle), limit/tronIdleWatchShare))]
	return append(active, idle[:min(len(idle), limit-len(active))]...), nil
}

func (s *Store) listTronWatch(ctx context.Context, viewedFrom, viewedBefore, checkedBefore string, limit int, isIdle bool) ([]TronDepositAddress, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT a.account_id, a.derivation_index, a.tron_address, a.tron_hex_address, a.created_at_utc, viewed_at_utc, checked_at_utc
  FROM (
        SELECT account_id, checked_at_utc, viewed_at_utc
          FROM prepaid_tron_watch
         WHERE viewed_at_utc >= ? AND viewed_at_utc < ? AND checked_at_utc < ?
         ORDER BY checked_at_utc ASC, viewed_at_utc DESC
         LIMIT ?
       )
  JOIN prepaid_tron_deposit_addresses a USING (account_id)
 ORDER BY checked_at_utc ASC, viewed_at_utc DESC`, viewedFrom, viewedBefore, checkedBefore, limit)
	if err != nil {
		return nil, fmt.Errorf("prepaid: list tron watched addresses: %w", err)
	}
	defer rows.Close()
	var out []TronDepositAddress
	for rows.Next() {
		var a TronDepositAddress
		var idx int64
		if err := rows.Scan(&a.AccountID, &idx, &a.TronAddress, &a.TronHexAddress, &a.CreatedAtUTC, &a.ViewedAtUTC, &a.checkedAtUTC); err != nil {
			return nil, err
		}
		a.DerivationIndex = uint32(idx)
		a.IsIdle = isIdle
		out = append(out, a)
	}
	return out, rows.Err()
}

// TouchTronDepositWatchCheck advances an account's background poll timestamp.
func (s *Store) TouchTronDepositWatchCheck(ctx context.Context, accountID string, now time.Time) error {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	_, err := s.db.ExecContext(ctx, `
UPDATE prepaid_tron_watch SET checked_at_utc = ? WHERE account_id = ?`,
		now.UTC().Format(time.RFC3339Nano), strings.TrimSpace(accountID))
	return err
}

// IsTronDepositCreditedToAccount reports whether ("tron_trc20", txid) has
// already been credited to accountID.
func (s *Store) IsTronDepositCreditedToAccount(ctx context.Context, accountID, txidLower string) (bool, error) {
	var exists int
	err := s.db.QueryRowContext(ctx, `
SELECT EXISTS(SELECT 1 FROM prepaid_payments WHERE account_id = ? AND tx_hash = ?)`,
		strings.TrimSpace(accountID), tronTxHashKey(txidLower)).Scan(&exists)
	if err != nil {
		return false, err
	}
	return exists == 1, nil
}

// CreditedTronDepositTxIDs returns the subset of raw lowercase Tron txids
// already present in prepaid_payments.
func (s *Store) CreditedTronDepositTxIDs(ctx context.Context, txids []string) (map[string]bool, error) {
	out := make(map[string]bool)
	if len(txids) == 0 {
		return out, nil
	}
	keys := make([]string, 0, len(txids))
	for _, id := range txids {
		tl := strings.ToLower(strings.TrimSpace(id))
		if tl != "" {
			keys = append(keys, tronTxHashKey(tl))
		}
	}
	credited, err := s.CreditedDirectDepositTxHashes(ctx, keys)
	if err != nil {
		return nil, err
	}
	prefix := TronDepositRail + ":"
	for k := range credited {
		if strings.HasPrefix(k, prefix) {
			out[strings.TrimPrefix(k, prefix)] = true
		}
	}
	return out, nil
}

// RejectedTronDepositTxIDs returns the subset of raw lowercase Tron txids that
// have already been finally rejected for accountID (wrong contract, REVERT,
// invalid txid, or below_min_deposit under a threshold <= currentMinDepositCredits)
// so background polling verifies each txid at most once while automatically
// re-evaluating prior below_min_deposit txids if min_deposit_credits is lowered.
func (s *Store) RejectedTronDepositTxIDs(ctx context.Context, accountID string, txids []string, currentMinDepositCredits int64) (map[string]bool, error) {
	out := make(map[string]bool)
	accountID = strings.TrimSpace(accountID)
	if accountID == "" || len(txids) == 0 {
		return out, nil
	}
	const chunkSize = 200
	for start := 0; start < len(txids); start += chunkSize {
		end := min(start+chunkSize, len(txids))
		args := make([]any, 0, 2+(end-start))
		args = append(args, accountID, currentMinDepositCredits)
		for _, id := range txids[start:end] {
			tl := strings.ToLower(strings.TrimSpace(id))
			if tl != "" {
				args = append(args, tl)
			}
		}
		if len(args) <= 2 {
			continue
		}
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(args)-2), ",")
		rows, err := s.db.QueryContext(ctx, `
SELECT txid FROM prepaid_tron_rejected_txs
 WHERE account_id = ?
   AND (reason <> 'below_min_deposit' OR min_deposit_credits <= ?)
   AND txid IN (`+placeholders+`)`, args...)
		if err != nil {
			return nil, fmt.Errorf("prepaid: check rejected tron txids: %w", err)
		}
		for rows.Next() {
			var txid string
			if err := rows.Scan(&txid); err != nil {
				_ = rows.Close()
				return nil, err
			}
			out[txid] = true
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()
	}
	return out, nil
}

// RecordRejectedTronDepositTx idempotently persists a finally rejected Tron
// candidate txid for accountID (together with the active minDepositCredits
// threshold for below_min_deposit rejections) so subsequent background ticks
// skip re-verifying it unless the minimum deposit threshold is lowered.
func (s *Store) RecordRejectedTronDepositTx(ctx context.Context, accountID, txidLower, reason string, minDepositCredits int64, now time.Time) error {
	accountID = strings.TrimSpace(accountID)
	txidLower = strings.ToLower(strings.TrimSpace(txidLower))
	reason = strings.TrimSpace(reason)
	if accountID == "" || txidLower == "" || minDepositCredits < 0 {
		return ErrPrepaidInvalid
	}
	if reason == "" {
		reason = "rejected"
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO prepaid_tron_rejected_txs (account_id, txid, reason, min_deposit_credits, rejected_at_utc)
VALUES (?, ?, ?, ?, ?)
ON CONFLICT(account_id, txid) DO UPDATE SET
    reason = excluded.reason,
    min_deposit_credits = excluded.min_deposit_credits,
    rejected_at_utc = excluded.rejected_at_utc`,
		accountID, txidLower, reason, minDepositCredits, now.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return fmt.Errorf("prepaid: record rejected tron txid: %w", err)
	}
	return nil
}

// CreditTronDeposit atomically credits prepaid_balances idempotently keyed by
// ("tron_trc20", txid) inside a single immediate transaction, verifies the
// destination address belongs to accountID, and invokes the same referral
// first-deposit bonus + self-referral reconciliation hooks as Base USDC.
// Malibu Plans tier unlocks automatically read prepaid_balances.paid_credits.
func (s *Store) CreditTronDeposit(
	ctx context.Context,
	accountID, payerAddr, payToTronAddr, txidLower string,
	amountCredits int64,
	blockNumber uint64,
	blockTimestampMs int64,
	now time.Time,
) (int64, error) {
	accountID = strings.TrimSpace(accountID)
	payerKey := strings.ToLower(strings.TrimSpace(payerAddr))
	payToTronAddr = strings.TrimSpace(payToTronAddr)
	txidLower = strings.ToLower(strings.TrimSpace(txidLower))
	if accountID == "" || payerKey == "" || payToTronAddr == "" || txidLower == "" || amountCredits <= 0 {
		return 0, ErrPrepaidInvalid
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}

	txHashKey := tronTxHashKey(txidLower)
	nonce := tronTxNonceKey(txidLower)
	nowStamp := now.UTC().Format(time.RFC3339Nano)

	var bonusGranted int64
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		var assignedAddr string
		err := conn.QueryRowContext(ctx, `
SELECT tron_address FROM prepaid_tron_deposit_addresses WHERE account_id = ?`, accountID).Scan(&assignedAddr)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrTronDepositAddressNotFound
		}
		if err != nil {
			return fmt.Errorf("prepaid: verify tron address ownership: %w", err)
		}
		if assignedAddr != payToTronAddr {
			return ErrTronAddressMismatch
		}

		var existingAcct string
		err = conn.QueryRowContext(ctx, `
SELECT account_id FROM prepaid_payments WHERE tx_hash = ? LIMIT 1`, txHashKey).Scan(&existingAcct)
		if err == nil {
			return ErrDepositTxAlreadyUsed
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("prepaid: check tron txid: %w", err)
		}

		priorPurchase, err := hasPriorPurchaseTx(ctx, conn, accountID)
		if err != nil {
			return err
		}

		if _, err := conn.ExecContext(ctx, `
INSERT INTO prepaid_payments (
    payer, nonce, account_id, pay_to, amount_credits, from_block, valid_before,
    status, tx_hash, created_at_utc, checked_at_utc, closed_at_utc
) VALUES (?, ?, ?, ?, ?, ?, ?, 'credited', ?, ?, ?, ?)`,
			payerKey, nonce, accountID, payToTronAddr, amountCredits, int64(blockNumber), now.UTC().Unix(),
			txHashKey, nowStamp, nowStamp, nowStamp); err != nil {
			if strings.Contains(err.Error(), "UNIQUE constraint") {
				return ErrDepositTxAlreadyUsed
			}
			return fmt.Errorf("prepaid: insert tron payment: %w", err)
		}

		if _, err := conn.ExecContext(ctx, `
INSERT INTO prepaid_balances (account_id, paid_credits) VALUES (?, ?)
ON CONFLICT(account_id) DO UPDATE SET paid_credits = paid_credits + excluded.paid_credits`,
			accountID, amountCredits); err != nil {
			return fmt.Errorf("prepaid: tron balance credit: %w", err)
		}
		if err := creditCryptoHeadroomTx(ctx, conn, accountID, amountCredits); err != nil {
			return err
		}

		bonus, err := settleCryptoDepositBonusesTx(ctx, conn, s.AffiliateConfig(), accountID, PromoRailTronTRC20, payerAddr, txHashKey, amountCredits, blockNumber, blockTimestampMs, priorPurchase, now)
		if err != nil {
			return err
		}
		bonusGranted = bonus
		return reconcileAccountSelfReferralsTx(ctx, conn, accountID)
	})
	return bonusGranted, err
}
