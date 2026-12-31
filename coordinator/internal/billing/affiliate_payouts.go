package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

// Monthly Base USDC payouts of affiliate commission, sent by hand
// (SPEC-053-R008). Preparing one takes the commission out of the available
// balance, so it cannot be converted to credit or prepared again while the
// transfer is being sent. Nothing here moves money.
const affiliatePayoutSchema = `
CREATE TABLE IF NOT EXISTS affiliate_payouts (
    id TEXT PRIMARY KEY,
    account_id TEXT NOT NULL,
    month TEXT NOT NULL,
    amount_credits INTEGER NOT NULL CHECK(amount_credits > 0),
    wallet_address TEXT NOT NULL CHECK(wallet_address <> ''),
    status TEXT NOT NULL CHECK(status IN ('prepared','paid','cancelled')),
    tx_hash TEXT NOT NULL DEFAULT '',
    from_address TEXT NOT NULL DEFAULT '',
    prepared_by TEXT NOT NULL,
    closed_by TEXT NOT NULL DEFAULT '',
    note TEXT NOT NULL DEFAULT '',
    prepared_at_utc TEXT NOT NULL,
    closed_at_utc TEXT NOT NULL DEFAULT '',
    CHECK((status = 'paid') = (tx_hash <> ''))
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_affiliate_payouts_month ON affiliate_payouts(account_id, month) WHERE status <> 'cancelled';
CREATE INDEX IF NOT EXISTS idx_affiliate_payouts_cancelled ON affiliate_payouts(account_id, closed_at_utc) WHERE status = 'cancelled';
CREATE UNIQUE INDEX IF NOT EXISTS idx_affiliate_payouts_open ON affiliate_payouts(account_id) WHERE status = 'prepared';
CREATE UNIQUE INDEX IF NOT EXISTS idx_affiliate_payouts_tx ON affiliate_payouts(tx_hash, lower(wallet_address)) WHERE tx_hash <> '';
-- The commission of each payout by the referral that earned it. withheld_credits
-- is what a cancelled payout did not give back because the referral was blocked.
CREATE TABLE IF NOT EXISTS affiliate_payout_items (
    payout_id TEXT NOT NULL,
    referred_account_id TEXT NOT NULL,
    credits INTEGER NOT NULL CHECK(credits > 0),
    withheld_credits INTEGER NOT NULL DEFAULT 0 CHECK(withheld_credits BETWEEN 0 AND credits),
    PRIMARY KEY(payout_id, referred_account_id)
);
CREATE INDEX IF NOT EXISTS idx_affiliate_payout_items_withheld ON affiliate_payout_items(payout_id) WHERE withheld_credits > 0;
CREATE TRIGGER IF NOT EXISTS affiliate_payouts_closed
BEFORE UPDATE ON affiliate_payouts
WHEN OLD.status <> 'prepared' OR NEW.id <> OLD.id OR NEW.account_id <> OLD.account_id OR NEW.month <> OLD.month
  OR NEW.amount_credits <> OLD.amount_credits OR NEW.wallet_address <> OLD.wallet_address
BEGIN SELECT RAISE(ABORT, 'affiliate payout cannot be changed'); END;
CREATE TRIGGER IF NOT EXISTS affiliate_payouts_no_delete
BEFORE DELETE ON affiliate_payouts BEGIN SELECT RAISE(ABORT, 'affiliate_payouts cannot be deleted'); END;
`

const (
	AffiliatePayoutPrepared  = "prepared"
	AffiliatePayoutPaid      = "paid"
	AffiliatePayoutCancelled = "cancelled"

	// usdcCentCredits is one cent; payouts are whole cents.
	usdcCentCredits = 10_000
	// commissionPayoutReturn gives the commission of a cancelled payout back.
	commissionPayoutReturn = "payout_return"
)

var (
	ErrAffiliatePayoutInvalid     = errors.New("affiliate payout: invalid input")
	ErrAffiliatePayoutNotFound    = errors.New("affiliate payout: not found")
	ErrAffiliatePayoutNotDue      = errors.New("affiliate payout: account is not due a payout")
	ErrAffiliatePayoutClosed      = errors.New("affiliate payout: already paid or cancelled")
	ErrAffiliatePayoutTxUsed      = errors.New("affiliate payout: transfer already recorded for another payout")
	ErrAffiliatePayoutTxMismatch  = errors.New("affiliate payout: transfer does not match the payout")
	ErrAffiliatePayoutUnavailable = errors.New("affiliate payout: transfer could not be checked")
)

// AffiliatePayout is one monthly payout.
type AffiliatePayout struct {
	ID            string `json:"id"`
	AccountID     string `json:"account_id"`
	Month         string `json:"month"`
	AmountCredits int64  `json:"amount_credits"`
	AmountUSDC    string `json:"amount_usdc"`
	WalletAddress string `json:"wallet_address"`
	Status        string `json:"status"`
	TxHash        string `json:"tx_hash,omitempty"`
	FromAddress   string `json:"from_address,omitempty"`
	PreparedBy    string `json:"prepared_by,omitempty"`
	ClosedBy      string `json:"closed_by,omitempty"`
	Note          string `json:"note,omitempty"`
	PreparedAtUTC string `json:"prepared_at_utc"`
	ClosedAtUTC   string `json:"closed_at_utc,omitempty"`
	// OwedCredits is commission returned after it was prepared or paid. On a
	// prepared payout it means: cancel it and prepare it again.
	OwedCredits int64 `json:"owed_credits,omitempty"`
	// BlockedCredits is commission of referrals blocked since it was prepared, and
	// UnderReview an account frozen since. Both mean on a prepared payout: do not
	// send it, cancel it.
	BlockedCredits int64 `json:"blocked_credits,omitempty"`
	UnderReview    bool  `json:"under_review,omitempty"`
}

// AffiliatePayoutCandidate is an account at or over the payout minimum.
type AffiliatePayoutCandidate struct {
	AccountID     string `json:"account_id"`
	AmountCredits int64  `json:"amount_credits"`
	AmountUSDC    string `json:"amount_usdc"`
	WalletAddress string `json:"wallet_address"`
	// WalletBoundAtUTC tells staff to ask the affiliate about a new wallet.
	WalletBoundAtUTC string `json:"wallet_bound_at_utc,omitempty"`
	// Reason is empty when the payout can be prepared, else one of no_wallet,
	// under_review, account_closed, open_payout, paid_this_month.
	Reason string `json:"reason,omitempty"`
	// Signals to look at before paying.
	Referrals           int64 `json:"referrals"`
	BlockedReferrals    int64 `json:"blocked_referrals"`
	SameWalletAccounts  int64 `json:"same_wallet_accounts"`
	PreviousPaidCredits int64 `json:"previous_paid_credits"`
}

// AffiliatePayoutList is what staff work from once a month.
type AffiliatePayoutList struct {
	Open       bool                       `json:"open"`
	Month      string                     `json:"month"`
	MinCredits int64                      `json:"min_credits"`
	Due        []AffiliatePayoutCandidate `json:"due"`
	Waiting    []AffiliatePayoutCandidate `json:"waiting"`
	Prepared   []AffiliatePayout          `json:"prepared"`
	Closed     []AffiliatePayout          `json:"closed"`
}

// affiliateMinPayout is the smallest payout shown to affiliates.
func affiliateMinPayout(cfg config.AffiliateConfig, now time.Time) int64 {
	if newTermsStarted(cfg, now) {
		return cfg.MinPayoutCredits
	}
	return cfg.MinWithdrawalCredits
}

func usdcCents(credits int64) string {
	return fmt.Sprintf("%d.%02d", credits/1_000_000, credits%1_000_000/usdcCentCredits)
}

const affiliatePayoutCols = `id, account_id, month, amount_credits, wallet_address, status, tx_hash, from_address, prepared_by, closed_by, note, prepared_at_utc, closed_at_utc,
       COALESCE((SELECT SUM(owed_credits) FROM affiliate_commission_ledger l WHERE l.referrer_account_id = affiliate_payouts.account_id AND l.owed_credits > 0), 0),
       COALESCE((SELECT SUM(i.credits) FROM affiliate_payout_items i JOIN affiliate_attributions aa ON aa.referred_account_id = i.referred_account_id
                  WHERE i.payout_id = affiliate_payouts.id AND aa.blocked_reason NOT IN ('', '` + affiliateBlockedReferrerClosed + `')), 0),
       EXISTS (SELECT 1 FROM account_freezes f WHERE f.account_id = affiliate_payouts.account_id AND f.released_at_utc = '')`

func scanAffiliatePayout(scan func(...any) error) (AffiliatePayout, error) {
	var p AffiliatePayout
	err := scan(&p.ID, &p.AccountID, &p.Month, &p.AmountCredits, &p.WalletAddress, &p.Status, &p.TxHash, &p.FromAddress,
		&p.PreparedBy, &p.ClosedBy, &p.Note, &p.PreparedAtUTC, &p.ClosedAtUTC, &p.OwedCredits, &p.BlockedCredits, &p.UnderReview)
	p.AmountUSDC = usdcCents(p.AmountCredits)
	return p, err
}

func affiliatePayoutQ(ctx context.Context, q allowanceDB, id string) (AffiliatePayout, error) {
	p, err := scanAffiliatePayout(q.QueryRowContext(ctx, `SELECT `+affiliatePayoutCols+` FROM affiliate_payouts WHERE id = ?`, id).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return p, ErrAffiliatePayoutNotFound
	}
	if err != nil {
		return p, fmt.Errorf("affiliate payout: lookup: %w", err)
	}
	return p, nil
}

func affiliatePayoutsQ(ctx context.Context, q allowanceDB, where string, args ...any) ([]AffiliatePayout, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+affiliatePayoutCols+` FROM affiliate_payouts WHERE `+where, args...)
	if err != nil {
		return nil, fmt.Errorf("affiliate payout: list: %w", err)
	}
	out := []AffiliatePayout{}
	for rows.Next() {
		p, err := scanAffiliatePayout(rows.Scan)
		if err != nil {
			_ = rows.Close()
			return nil, err
		}
		out = append(out, p)
	}
	return out, errors.Join(rows.Err(), rows.Close())
}

// affiliatePayoutBalancesSQL lists available and owed commission; one limits it
// to a single affiliate.
func affiliatePayoutBalancesSQL(one string) string {
	return `
WITH bal AS (
    SELECT referrer_account_id AS account_id, commission_credits - settled_credits AS credits
      FROM affiliate_ledger WHERE status = 'available'` + one + `
    UNION ALL
    SELECT referrer_account_id, commission_credits - settled_credits
      FROM affiliate_commission_ledger WHERE status = 'available'` + one + `
    UNION ALL
    SELECT referrer_account_id, -owed_credits
      FROM affiliate_commission_ledger WHERE owed_credits > 0` + one + `
`
}

// affiliatePayoutCandidatesQ lists accounts whose available commission, less
// what they owe back, reaches the minimum. An empty accountID means all.
func affiliatePayoutCandidatesQ(ctx context.Context, q allowanceDB, cfg config.AffiliateConfig, accountID, month string) ([]AffiliatePayoutCandidate, error) {
	one := ""
	if accountID != "" {
		one = " AND referrer_account_id = ?1"
	}
	rows, err := q.QueryContext(ctx, affiliatePayoutBalancesSQL(one)+`), due AS (
    SELECT account_id, SUM(credits) AS credits FROM bal GROUP BY account_id HAVING SUM(credits) >= ?2
)
SELECT d.account_id, d.credits, COALESCE(w.wallet_address, ''), COALESCE(w.bound_at_utc, ''),
       EXISTS (SELECT 1 FROM account_closures x WHERE x.account_id = d.account_id),
       EXISTS (SELECT 1 FROM account_freezes f WHERE f.account_id = d.account_id AND f.released_at_utc = ''),
       EXISTS (SELECT 1 FROM affiliate_payouts p WHERE p.account_id = d.account_id AND p.status = 'prepared'),
       EXISTS (SELECT 1 FROM affiliate_payouts p WHERE p.account_id = d.account_id AND p.status = 'paid' AND p.month = ?3),
       (SELECT COUNT(*) FROM affiliate_attributions aa WHERE aa.referrer_account_id = d.account_id AND aa.blocked_reason = ''),
       (SELECT COUNT(*) FROM affiliate_attributions aa WHERE aa.referrer_account_id = d.account_id AND aa.blocked_reason <> ''),
       (SELECT COUNT(DISTINCT l.account_id) FROM account_wallet_links l WHERE l.chain = 'evm' AND l.wallet_key = lower(w.wallet_address) AND l.account_id <> d.account_id),
       COALESCE((SELECT SUM(p.amount_credits) FROM affiliate_payouts p WHERE p.account_id = d.account_id AND p.status = 'paid'), 0)
  FROM due d LEFT JOIN account_payout_wallets w ON w.account_id = d.account_id
 ORDER BY d.credits DESC, d.account_id`, accountID, cfg.MinPayoutCredits, month)
	if err != nil {
		return nil, fmt.Errorf("affiliate payout: candidates: %w", err)
	}
	var out []AffiliatePayoutCandidate
	for rows.Next() {
		var c AffiliatePayoutCandidate
		var closed, frozen, open, paid bool
		if err := rows.Scan(&c.AccountID, &c.AmountCredits, &c.WalletAddress, &c.WalletBoundAtUTC, &closed, &frozen, &open, &paid,
			&c.Referrals, &c.BlockedReferrals, &c.SameWalletAccounts, &c.PreviousPaidCredits); err != nil {
			_ = rows.Close()
			return nil, err
		}
		c.AmountCredits -= c.AmountCredits % usdcCentCredits
		c.AmountUSDC = usdcCents(c.AmountCredits)
		c.WalletAddress = strings.TrimSpace(c.WalletAddress)
		switch {
		case frozen:
			c.Reason = "under_review"
		case closed:
			c.Reason = "account_closed"
		case open:
			c.Reason = "open_payout"
		case paid:
			c.Reason = "paid_this_month"
		case c.WalletAddress == "":
			c.Reason = "no_wallet"
		}
		out = append(out, c)
	}
	return out, errors.Join(rows.Err(), rows.Close())
}

// ListAffiliatePayouts returns the accounts to pay this month, the prepared
// payouts, and the latest closed ones.
func (s *Store) ListAffiliatePayouts(ctx context.Context, now time.Time) (AffiliatePayoutList, error) {
	now = utcNow(now)
	cfg := s.AffiliateConfig()
	if err := s.ensureAffiliateTables(ctx); err != nil {
		return AffiliatePayoutList{}, err
	}
	out := AffiliatePayoutList{
		Open: cfg.Enabled && newTermsStarted(cfg, now), Month: now.Format(partnerMonthFmt), MinCredits: cfg.MinPayoutCredits,
		Due: []AffiliatePayoutCandidate{}, Waiting: []AffiliatePayoutCandidate{},
	}
	cands, err := affiliatePayoutCandidatesQ(ctx, s.db, cfg, "", out.Month)
	if err != nil {
		return out, err
	}
	for _, c := range cands {
		if c.Reason == "" {
			out.Due = append(out.Due, c)
		} else {
			out.Waiting = append(out.Waiting, c)
		}
	}
	if out.Prepared, err = affiliatePayoutsQ(ctx, s.db, `status = 'prepared' ORDER BY prepared_at_utc, id`); err != nil {
		return out, err
	}
	out.Closed, err = affiliatePayoutsQ(ctx, s.db, `status <> 'prepared' ORDER BY closed_at_utc DESC, id LIMIT 100`)
	return out, err
}

func validPayoutText(v string, maxLen int) bool {
	return v != "" && utf8.ValidString(v) && utf8.RuneCountInString(v) <= maxLen && !strings.ContainsAny(v, "\r\n\x00")
}

// PrepareAffiliatePayout sets this month's payout of an account aside. The
// amount is its whole available commission, rounded down to a cent.
func (s *Store) PrepareAffiliatePayout(ctx context.Context, accountID, by string, now time.Time) (AffiliatePayout, error) {
	now = utcNow(now)
	cfg := s.AffiliateConfig()
	accountID, by = strings.TrimSpace(accountID), strings.TrimSpace(by)
	if accountID == "" || !validPayoutText(by, 64) {
		return AffiliatePayout{}, ErrAffiliatePayoutInvalid
	}
	if !cfg.Enabled || !newTermsStarted(cfg, now) {
		return AffiliatePayout{}, ErrAffiliateDisabled
	}
	if err := s.ensureAffiliateTables(ctx); err != nil {
		return AffiliatePayout{}, err
	}
	var out AffiliatePayout
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		// Settle returned payments first, so none of their commission is paid out.
		if err := reverseReferrerCommissionsTx(ctx, conn, accountID, now); err != nil {
			return err
		}
		if err := collectAffiliateDebtTx(ctx, conn, accountID, now); err != nil {
			return err
		}
		month := now.Format(partnerMonthFmt)
		cands, err := affiliatePayoutCandidatesQ(ctx, conn, cfg, accountID, month)
		if err != nil {
			return err
		}
		if len(cands) != 1 || cands[0].Reason != "" {
			return ErrAffiliatePayoutNotDue
		}
		id, err := generateRandomID("apo_")
		if err != nil {
			return fmt.Errorf("affiliate payout: id: %w", err)
		}
		_, allocs, err := consumeAvailableCommissionsTx(ctx, conn, accountID, "", cands[0].AmountCredits, "converted", "payout:"+id, now)
		if err != nil {
			return err
		}
		for _, a := range allocs {
			if _, err := conn.ExecContext(ctx, `
INSERT INTO affiliate_payout_items (payout_id, referred_account_id, credits) VALUES (?, ?, ?)
ON CONFLICT(payout_id, referred_account_id) DO UPDATE SET credits = credits + excluded.credits`, id, a.referred, a.amount); err != nil {
				return fmt.Errorf("affiliate payout: record source: %w", err)
			}
		}
		if _, err := conn.ExecContext(ctx, `
INSERT INTO affiliate_payouts (id, account_id, month, amount_credits, wallet_address, status, prepared_by, prepared_at_utc)
VALUES (?, ?, ?, ?, ?, 'prepared', ?, ?)`, id, accountID, month, cands[0].AmountCredits, cands[0].WalletAddress, by, now.Format(unlimTSFmt)); err != nil {
			return fmt.Errorf("affiliate payout: prepare: %w", err)
		}
		out, err = affiliatePayoutQ(ctx, conn, id)
		return err
	})
	return out, err
}

// MarkAffiliatePayoutPaid records the transfer that paid a prepared payout,
// after checking on chain that it sent the exact amount to the wallet.
func (s *Store) MarkAffiliatePayoutPaid(ctx context.Context, id, txHash, fromAddress, by string, verifier BaseTransferVerifier, now time.Time) (AffiliatePayout, error) {
	now = utcNow(now)
	id, by, fromAddress = strings.TrimSpace(id), strings.TrimSpace(by), strings.ToLower(strings.TrimSpace(fromAddress))
	hash, err := validateTxHashHex(txHash)
	if err != nil || id == "" || !validPayoutText(by, 64) || !strings.HasPrefix(fromAddress, "0x") || len(fromAddress) != 42 {
		return AffiliatePayout{}, ErrAffiliatePayoutInvalid
	}
	if err := s.ensureAffiliateTables(ctx); err != nil {
		return AffiliatePayout{}, err
	}
	p, err := affiliatePayoutQ(ctx, s.db, id)
	if err != nil {
		return AffiliatePayout{}, err
	}
	if p.Status == AffiliatePayoutPaid && p.TxHash == hash {
		return p, nil
	}
	if p.Status != AffiliatePayoutPrepared {
		return AffiliatePayout{}, ErrAffiliatePayoutClosed
	}
	if verifier == nil {
		return AffiliatePayout{}, ErrAffiliatePayoutUnavailable
	}
	match, err := verifier.VerifyBaseUSDCTransfer(ctx, hash, fromAddress, p.WalletAddress, p.AmountCredits, 1)
	if err != nil {
		return AffiliatePayout{}, fmt.Errorf("%w: %v", ErrAffiliatePayoutUnavailable, err)
	}
	if !match {
		return AffiliatePayout{}, ErrAffiliatePayoutTxMismatch
	}
	err = s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		used, err := hasRow(ctx, conn, "affiliate payout transfer", `
SELECT EXISTS(SELECT 1 FROM affiliate_payouts WHERE tx_hash = ? AND lower(wallet_address) = lower(?) AND id <> ?)`, hash, p.WalletAddress, id)
		if err != nil {
			return err
		}
		if !used {
			// The same transfer may already have paid the account as a seller.
			var sellers bool
			if sellers, err = tableExistsTx(ctx, conn, "seller_payout_tx_attempts"); err == nil && sellers {
				used, err = hasRow(ctx, conn, "seller payout transfer", `
SELECT EXISTS(SELECT 1 FROM seller_payout_tx_attempts a JOIN seller_payouts sp ON sp.payout_id = a.payout_id
               WHERE lower(a.tx_hash) = ? AND lower(sp.payout_address) = lower(?))`, hash, p.WalletAddress)
			}
			if err != nil {
				return err
			}
		}
		if used {
			return ErrAffiliatePayoutTxUsed
		}
		res, err := conn.ExecContext(ctx, `
UPDATE affiliate_payouts SET status = 'paid', tx_hash = ?, from_address = ?, closed_by = ?, closed_at_utc = ?
 WHERE id = ? AND status = 'prepared'`, hash, fromAddress, by, now.Format(unlimTSFmt), id)
		if err != nil {
			return fmt.Errorf("affiliate payout: mark paid: %w", err)
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return ErrAffiliatePayoutClosed
		}
		p, err = affiliatePayoutQ(ctx, conn, id)
		return err
	})
	if err != nil {
		return AffiliatePayout{}, err
	}
	return p, nil
}

// CancelAffiliatePayout gives a prepared payout that was never sent back to the
// affiliate's available balance, except commission of referrals blocked since.
func (s *Store) CancelAffiliatePayout(ctx context.Context, id, by, note string, now time.Time) (AffiliatePayout, error) {
	now = utcNow(now)
	id, by, note = strings.TrimSpace(id), strings.TrimSpace(by), strings.TrimSpace(note)
	if id == "" || !validPayoutText(by, 64) || !validPayoutText(note, 500) {
		return AffiliatePayout{}, ErrAffiliatePayoutInvalid
	}
	if err := s.ensureAffiliateTables(ctx); err != nil {
		return AffiliatePayout{}, err
	}
	var out AffiliatePayout
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		p, err := affiliatePayoutQ(ctx, conn, id)
		if err != nil {
			return err
		}
		if p.Status == AffiliatePayoutCancelled {
			out = p
			return nil
		}
		if p.Status != AffiliatePayoutPrepared {
			return ErrAffiliatePayoutClosed
		}
		stamp := now.Format(unlimTSFmt)
		if _, err := conn.ExecContext(ctx, `
UPDATE affiliate_payouts SET status = 'cancelled', closed_by = ?, note = ?, closed_at_utc = ? WHERE id = ?`, by, note, stamp, id); err != nil {
			return fmt.Errorf("affiliate payout: cancel: %w", err)
		}
		if err := returnPayoutItemsTx(ctx, conn, p.AccountID, id, stamp); err != nil {
			return err
		}
		// A payment returned in the meantime is taken off first.
		if err := collectAffiliateDebtTx(ctx, conn, p.AccountID, now); err != nil {
			return err
		}
		out, err = affiliatePayoutQ(ctx, conn, id)
		return err
	})
	return out, err
}

// returnPayoutItemsTx gives each referral's part of a cancelled payout back to
// the available balance. The part of a blocked referral is withheld.
func returnPayoutItemsTx(ctx context.Context, conn *sql.Conn, accountID, payoutID, stamp string) error {
	if _, err := conn.ExecContext(ctx, `
UPDATE affiliate_payout_items SET withheld_credits = credits
 WHERE payout_id = ? AND EXISTS (SELECT 1 FROM affiliate_attributions aa
        WHERE aa.referred_account_id = affiliate_payout_items.referred_account_id AND aa.blocked_reason NOT IN ('', '`+affiliateBlockedReferrerClosed+`'))`, payoutID); err != nil {
		return fmt.Errorf("affiliate payout: withhold blocked commission: %w", err)
	}
	if _, err := conn.ExecContext(ctx, `
INSERT INTO affiliate_commission_ledger (kind, referrer_account_id, referred_account_id, spend_credits, rate_bps, commission_credits, status, accrued_at_utc, mature_at_utc, settlement_ref)
SELECT '`+commissionPayoutReturn+`', ?1, referred_account_id, 0, 0, credits, 'available', ?2, ?2, 'payout:' || ?3
  FROM affiliate_payout_items WHERE payout_id = ?3 AND withheld_credits = 0`, accountID, stamp, payoutID); err != nil {
		return fmt.Errorf("affiliate payout: return commission: %w", err)
	}
	return nil
}

// withholdReturnedPayoutTx notes what a block takes back from commission that a
// cancelled payout gave back before, as if the block had come first.
func withholdReturnedPayoutTx(ctx context.Context, conn *sql.Conn, ledgerID int64) error {
	if _, err := conn.ExecContext(ctx, `
UPDATE affiliate_payout_items
   SET withheld_credits = MIN(credits, withheld_credits + (SELECT commission_credits - settled_credits FROM affiliate_commission_ledger WHERE id = ?1))
 WHERE rowid = (SELECT i.rowid FROM affiliate_commission_ledger l
                 CROSS JOIN affiliate_payouts p ON p.account_id = l.referrer_account_id AND p.status = 'cancelled'
                 CROSS JOIN affiliate_payout_items i ON i.payout_id = p.id AND i.referred_account_id = l.referred_account_id
                 WHERE l.id = ?1 AND l.kind = '`+commissionPayoutReturn+`'
                 ORDER BY p.closed_at_utc DESC LIMIT 1)`, ledgerID); err != nil {
		return fmt.Errorf("affiliate payout: withhold returned commission: %w", err)
	}
	return nil
}

const affiliateWithheldDebtSQL = `
SELECT l.id, l.owed_credits, i.rowid, i.withheld_credits
  FROM affiliate_payout_items i INDEXED BY idx_affiliate_payout_items_withheld
  CROSS JOIN affiliate_payouts p ON p.id = i.payout_id
  CROSS JOIN affiliate_commission_ledger l INDEXED BY idx_acl_owed ON l.referrer_account_id = p.account_id AND l.referred_account_id = i.referred_account_id AND l.owed_credits > 0
 WHERE i.withheld_credits > 0
 ORDER BY l.id LIMIT ?`

// settleWithheldDebtsTx takes a blocked referral's debt out of the commission
// that was withheld for that same referral, because it was never paid out.
func settleWithheldDebtsTx(ctx context.Context, conn *sql.Conn) error {
	rows, err := conn.QueryContext(ctx, affiliateWithheldDebtSQL, affiliateBatchRows)
	if err != nil {
		return fmt.Errorf("affiliate payout: withheld debts: %w", err)
	}
	type pair struct{ debt, item int64 }
	var pairs []pair
	owed, withheld := map[int64]int64{}, map[int64]int64{}
	for rows.Next() {
		var p pair
		var o, w int64
		if err := rows.Scan(&p.debt, &o, &p.item, &w); err != nil {
			_ = rows.Close()
			return err
		}
		pairs = append(pairs, p)
		owed[p.debt], withheld[p.item] = o, w
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, p := range pairs {
		take := min(owed[p.debt], withheld[p.item])
		if take <= 0 {
			continue
		}
		owed[p.debt] -= take
		withheld[p.item] -= take
		if _, err := conn.ExecContext(ctx, `UPDATE affiliate_commission_ledger SET owed_credits = owed_credits - ? WHERE id = ?`, take, p.debt); err != nil {
			return fmt.Errorf("affiliate payout: settle blocked debt: %w", err)
		}
		if _, err := conn.ExecContext(ctx, `UPDATE affiliate_payout_items SET withheld_credits = withheld_credits - ? WHERE rowid = ?`, take, p.item); err != nil {
			return fmt.Errorf("affiliate payout: use withheld commission: %w", err)
		}
	}
	return nil
}

// loadAffiliatePayoutsQ returns what an affiliate sees of its own payouts.
func loadAffiliatePayoutsQ(ctx context.Context, q allowanceDB, accountID string) (paid, prepared int64, list []AffiliatePayout, err error) {
	if err := q.QueryRowContext(ctx, `
SELECT COALESCE(SUM(CASE WHEN status = 'paid' THEN amount_credits ELSE 0 END), 0),
       COALESCE(SUM(CASE WHEN status = 'prepared' THEN amount_credits ELSE 0 END), 0)
  FROM affiliate_payouts WHERE account_id = ?`, accountID).Scan(&paid, &prepared); err != nil {
		return 0, 0, nil, fmt.Errorf("affiliate payout: totals: %w", err)
	}
	list, err = affiliatePayoutsQ(ctx, q, `account_id = ? AND status <> 'cancelled' ORDER BY prepared_at_utc DESC, id LIMIT 24`, accountID)
	for i := range list {
		list[i].PreparedBy, list[i].ClosedBy, list[i].Note, list[i].OwedCredits = "", "", "", 0
		list[i].BlockedCredits, list[i].UnderReview = 0, false
	}
	return paid, prepared, list, err
}
