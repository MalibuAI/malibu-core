package billing

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

// Buyer gifts of the limited-term affiliate program (SPEC-053-R003): one on the
// first paid Unlimited fee and one on the first top-up of a referred account.
// Each is given once, in either order, under one shared limit
// (first_deposit_bonus_cap_credits). The second must be paid for within
// buyer_gift_window_days of the first.
//
// taken_credits is unused gift credit removed after a refund or dispute.
// collected_credits is used gift credit charged to the paid balance or owed.
const affiliateBuyerGiftSchema = `
CREATE TABLE IF NOT EXISTS affiliate_buyer_gifts (
    account_id TEXT NOT NULL,
    kind TEXT NOT NULL CHECK(kind IN ('unlimited','topup')),
    credits INTEGER NOT NULL CHECK(credits > 0),
    rate_bps INTEGER NOT NULL DEFAULT 0 CHECK(rate_bps >= 0),
    charge_id INTEGER NOT NULL DEFAULT 0,
    payment_intent_id TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL DEFAULT 'granted' CHECK(status IN ('granted','blocked')),
    taken_credits INTEGER NOT NULL DEFAULT 0 CHECK(taken_credits >= 0),
    collected_credits INTEGER NOT NULL DEFAULT 0 CHECK(collected_credits >= 0),
    returned_credits INTEGER NOT NULL DEFAULT 0 CHECK(returned_credits >= 0),
    returned_final INTEGER NOT NULL DEFAULT 1 CHECK(returned_final IN (0,1)),
    paid_at_utc TEXT NOT NULL,
    granted_at_utc TEXT NOT NULL,
    updated_at_utc TEXT NOT NULL,
    PRIMARY KEY(account_id, kind),
    CHECK(taken_credits + collected_credits <= credits AND returned_credits <= credits)
);
`

const (
	buyerGiftUnlimited = "unlimited"
	buyerGiftTopup     = "topup"
)

// BuyerGift is one gift an account received.
type BuyerGift struct {
	Kind         string `json:"kind"`
	Credits      int64  `json:"credits"`
	TakenCredits int64  `json:"taken_credits"`
	GrantedAtUTC string `json:"granted_at_utc"`
}

// BuyerGiftOffer is a gift the account can still get.
type BuyerGiftOffer struct {
	Kind         string `json:"kind"`
	MaxCredits   int64  `json:"max_credits"`
	CryptoBps    int64  `json:"crypto_bps,omitempty"`
	CardBps      int64  `json:"card_bps,omitempty"`
	ExpiresAtUTC string `json:"expires_at_utc,omitempty"`
}

// BuyerGiftSummary is what a referred buyer sees. UsedCredits is the gift credit
// already spent, which a refund of the purchase must be reduced by.
type BuyerGiftSummary struct {
	LimitCredits int64            `json:"limit_credits"`
	UsedCredits  int64            `json:"used_credits"`
	Gifts        []BuyerGift      `json:"gifts"`
	Offers       []BuyerGiftOffer `json:"offers"`
}

// buyerGiftRoomQ returns how much of a gift of kind paid for at paidAt still
// fits under the shared limit, and when the offer ends. open is false when the
// gift was given before or its window has passed.
func buyerGiftRoomQ(ctx context.Context, q allowanceDB, cfg config.AffiliateConfig, accountID, kind string, paidAt time.Time) (room int64, expires time.Time, open bool, err error) {
	rows, err := q.QueryContext(ctx, `
SELECT kind, credits - taken_credits - collected_credits, paid_at_utc FROM affiliate_buyer_gifts WHERE account_id = ?`, accountID)
	if err != nil {
		return 0, time.Time{}, false, fmt.Errorf("buyer gift: room: %w", err)
	}
	room, open = cfg.FirstDepositBonusCap, true
	for rows.Next() {
		var k, paid string
		var kept int64
		if err := rows.Scan(&k, &kept, &paid); err != nil {
			_ = rows.Close()
			return 0, time.Time{}, false, err
		}
		first, ok := parseStamp(paid)
		if !ok || k == kind {
			open = false
			continue
		}
		room -= kept
		expires = first.AddDate(0, 0, cfg.BuyerGiftWindowDays)
		open = open && !paidAt.After(expires)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return 0, time.Time{}, false, fmt.Errorf("buyer gift: iterate room: %w", err)
	}
	return max(room, 0), expires, open, nil
}

func insertBuyerGiftTx(ctx context.Context, conn *sql.Conn, accountID, kind string, credits, rateBps, chargeID int64, paymentIntentID string, paidAt, now time.Time) error {
	stamp := now.UTC().Format(unlimTSFmt)
	if _, err := conn.ExecContext(ctx, `
INSERT INTO affiliate_buyer_gifts (account_id, kind, credits, rate_bps, charge_id, payment_intent_id, paid_at_utc, granted_at_utc, updated_at_utc)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`, accountID, kind, credits, rateBps, chargeID, paymentIntentID, paidAt.UTC().Format(unlimTSFmt), stamp, stamp); err != nil {
		return fmt.Errorf("buyer gift: insert: %w", err)
	}
	return nil
}

type buyerGiftPurchase struct {
	account, referrer, kind, ref string
	amount, chargeID             int64
	paidAt                       time.Time
}

// settleBuyerGiftsTx takes back gifts whose payment was returned, then gives the
// gifts of new Unlimited fees and card top-ups. Crypto top-ups get theirs when
// they are credited (previewReferralFirstDepositBonusTx).
func settleBuyerGiftsTx(ctx context.Context, conn *sql.Conn, cfg config.AffiliateConfig, now time.Time) error {
	if err := returnBuyerGiftsTx(ctx, conn, now); err != nil {
		return err
	}
	if !cfg.Enabled || strings.TrimSpace(cfg.NewTermsSinceUTC) == "" || cfg.FirstDepositBonusCap <= 0 {
		return nil
	}
	since, ok := parseStamp(cfg.NewTermsSinceUTC)
	if !ok {
		return errors.New("buyer gift: invalid new_terms_since_utc")
	}
	var purchases []buyerGiftPurchase
	load := func(kind, query string, args ...any) error {
		rows, err := conn.QueryContext(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("buyer gift: list %s: %w", kind, err)
		}
		seen := map[string]bool{}
		for rows.Next() {
			p := buyerGiftPurchase{kind: kind}
			var paid string
			if err := rows.Scan(&p.account, &p.referrer, &p.chargeID, &p.ref, &p.amount, &paid); err != nil {
				_ = rows.Close()
				return err
			}
			if p.paidAt, ok = parseStamp(paid); ok && !seen[p.account] {
				seen[p.account] = true
				purchases = append(purchases, p)
			}
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return fmt.Errorf("buyer gift: iterate %s: %w", kind, err)
		}
		return nil
	}
	const referred = `
   AND aa.attributed_at_utc >= ?
   AND aa.blocked_reason IN ('', '` + affiliateBlockedReferrerClosed + `')
   AND NOT EXISTS (SELECT 1 FROM partners pt WHERE pt.account_id = aa.referrer_account_id)`
	sinceArg := since.Format(affiliateSinceLayout)
	if cfg.BuyerUnlimitedGiftCredits > 0 {
		if err := load(buyerGiftUnlimited, `
SELECT p.account_id, aa.referrer_account_id, p.id, '', p.price_credits, p.created_at_utc
  FROM affiliate_attributions aa JOIN plan_fee_charges p ON p.account_id = aa.referred_account_id
 WHERE p.funding <> 'operator_grant' AND instr(p.idempotency_key, ':seat:') = 0`+referred+`
   AND NOT EXISTS (SELECT 1 FROM affiliate_buyer_gifts g WHERE g.account_id = p.account_id AND g.kind = 'unlimited')
   AND NOT EXISTS (SELECT 1 FROM plan_fee_revocations r WHERE r.charge_id = p.id)
   AND NOT EXISTS (SELECT 1 FROM unlimited_subscription_invoices i WHERE `+unlimitedTrialInvoiceMatchSQL+`)
   AND NOT (`+unlimitedChargePaymentVoidSQL+`)
 ORDER BY p.period_start_ms, p.id`, sinceArg, UnlimitedTrialFeeCents); err != nil {
			return err
		}
	}
	if cfg.BuyerCardTopupBps > 0 {
		// Only the first top-up counts, and not one whose promo code is in play:
		// the two are never stacked. A payment for an Unlimited period is no top-up.
		if err := load(buyerGiftTopup, `
SELECT sp.account_id, aa.referrer_account_id, 0, sp.payment_intent_id, sp.credited_credits - sp.clawback_offset_credits, sp.created_at_utc
  FROM affiliate_attributions aa JOIN prepaid_stripe_payments sp ON sp.account_id = aa.referred_account_id
 WHERE aa.first_deposit_bonus_granted = 0`+referred+`
   AND sp.payment_intent_id = (
       SELECT s2.payment_intent_id FROM prepaid_stripe_payments s2
        WHERE s2.account_id = sp.account_id
          AND NOT EXISTS (SELECT 1 FROM plan_fee_charges p WHERE p.account_id = s2.account_id AND p.idempotency_key = '`+unlimitedPaymentKeyPrefix+`' || s2.payment_intent_id)
        ORDER BY s2.created_at_utc, s2.payment_intent_id LIMIT 1)
   AND sp.refunded_credits = 0
   AND NOT EXISTS (SELECT 1 FROM prepaid_stripe_disputes d WHERE d.payment_intent_id = sp.payment_intent_id)
   AND NOT EXISTS (SELECT 1 FROM pending_promo_grants pg WHERE pg.payment_intent_id = sp.payment_intent_id)`, sinceArg); err != nil {
			return err
		}
	}
	sort.SliceStable(purchases, func(i, j int) bool { return purchases[i].paidAt.Before(purchases[j].paidAt) })
	for _, p := range purchases {
		if err := grantBuyerGiftTx(ctx, conn, cfg, p, now); err != nil {
			return err
		}
	}
	return nil
}

func grantBuyerGiftTx(ctx context.Context, conn *sql.Conn, cfg config.AffiliateConfig, p buyerGiftPurchase, now time.Time) error {
	if reseller, err := isResellerAccountTx(ctx, conn, p.account); err != nil || reseller {
		return err
	}
	room, _, open, err := buyerGiftRoomQ(ctx, conn, cfg, p.account, p.kind, p.paidAt)
	if err != nil || !open {
		return err
	}
	gift, bps := cfg.BuyerUnlimitedGiftCredits, int64(0)
	source, key := promoCreditSourcePromoCode, "affiliate_gift:unlimited:"+p.account
	if p.kind == buyerGiftTopup {
		bps = cfg.BuyerCardTopupBps
		gift = mulDivInt64(p.amount, bps, 10_000)
		// The key of the crypto first-deposit bonus, so an account gets one of them.
		source, key = "referral_first_deposit", "ref_first_deposit:"+p.account
	}
	if gift = min(gift, room); gift <= 0 {
		return nil
	}
	if bal, err := prepaidBalance(ctx, conn, p.account); err != nil || bal.StripeBlocked() {
		return err
	}
	if reason, err := checkSelfReferralTx(ctx, conn, p.referrer, p.account); err != nil {
		return err
	} else if reason != "" {
		return blockAttributionTx(ctx, conn, p.account, reason)
	}
	if reused, err := buyerGiftCardReusedTx(ctx, conn, p.account, p.kind); err != nil || reused {
		return err
	}
	meta, _ := json.Marshal(map[string]any{"affiliate_gift": p.kind, "payment_intent_id": p.ref, "charge_id": p.chargeID})
	added, err := grantPromoCreditsTx(ctx, conn, p.account, source, gift, key, string(meta), now)
	if err != nil || !added {
		return err
	}
	if p.kind == buyerGiftTopup {
		if _, err := conn.ExecContext(ctx, `UPDATE affiliate_attributions SET first_deposit_bonus_granted = 1 WHERE referred_account_id = ?`, p.account); err != nil {
			return fmt.Errorf("buyer gift: mark top-up gift: %w", err)
		}
	}
	return insertBuyerGiftTx(ctx, conn, p.account, p.kind, gift, bps, p.chargeID, p.ref, p.paidAt, now)
}

// buyerGiftCardReusedTx reports whether another account that uses one of the
// account's cards already got this gift.
func buyerGiftCardReusedTx(ctx context.Context, conn *sql.Conn, accountID, kind string) (bool, error) {
	return hasRow(ctx, conn, "buyer gift card", `
SELECT EXISTS(
    WITH cards(account_id, fp) AS (
        SELECT account_id, card_fingerprint FROM account_card_fingerprints WHERE card_fingerprint <> ''
        UNION SELECT account_id, card_fingerprint FROM unlimited_trial_fingerprints WHERE card_fingerprint <> '')
    SELECT 1 FROM cards mine
      JOIN cards other ON other.fp = mine.fp AND other.account_id <> mine.account_id
      JOIN affiliate_buyer_gifts g ON g.account_id = other.account_id AND g.kind = ?2
     WHERE mine.account_id = ?1)`, accountID, kind)
}

// returnBuyerGiftsTx moves each gift to what its payment still earns. Unused
// credit is removed. Used credit of a top-up gift is charged to the paid balance
// and then owed, once the refund or lost dispute is final. Used credit of an
// Unlimited gift is not charged here: the refund itself is reduced by it. A won
// dispute gives a top-up gift back.
func returnBuyerGiftsTx(ctx context.Context, conn *sql.Conn, now time.Time) error {
	rows, err := conn.QueryContext(ctx, `
SELECT g.account_id, g.kind, g.credits, g.rate_bps, g.taken_credits, g.collected_credits, g.returned_credits, g.returned_final,
       g.charge_id > 0 AND (EXISTS (SELECT 1 FROM plan_fee_revocations r WHERE r.charge_id = g.charge_id) OR (`+unlimitedChargePaymentVoidSQL+`)),
       COALESCE(pay.credited_credits - pay.clawback_offset_credits, 0), COALESCE(pay.refunded_credits, 0),
       EXISTS (SELECT 1 FROM prepaid_stripe_disputes d WHERE g.payment_intent_id <> '' AND d.payment_intent_id = g.payment_intent_id AND d.status = 'open'),
       EXISTS (SELECT 1 FROM prepaid_stripe_disputes d WHERE g.payment_intent_id <> '' AND d.payment_intent_id = g.payment_intent_id AND d.status = 'lost')
  FROM affiliate_buyer_gifts g
  LEFT JOIN plan_fee_charges p ON p.id = g.charge_id
  LEFT JOIN prepaid_stripe_payments pay ON pay.payment_intent_id = g.payment_intent_id
 WHERE g.status = 'granted'`)
	if err != nil {
		return fmt.Errorf("buyer gift: list returns: %w", err)
	}
	type change struct {
		account, kind            string
		taken, collected, target int64
		final                    bool
	}
	var changes []change
	for rows.Next() {
		var c change
		var credits, bps, returned, paid, refunded int64
		var wasFinal, feeReturned, open, lost bool
		if err := rows.Scan(&c.account, &c.kind, &credits, &bps, &c.taken, &c.collected, &returned, &wasFinal, &feeReturned, &paid, &refunded, &open, &lost); err != nil {
			_ = rows.Close()
			return err
		}
		c.final = !open
		switch {
		case feeReturned || open || lost:
			c.target = credits
		case refunded > 0:
			c.target = credits - min(credits, mulDivInt64(max(paid-refunded, 0), bps, 10_000))
		}
		if c.target != returned || c.final != wasFinal {
			changes = append(changes, c)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return fmt.Errorf("buyer gift: iterate returns: %w", err)
	}
	for _, c := range changes {
		promoDelta := int64(0)
		if have := c.taken + c.collected; have > c.target {
			promoDelta = min(c.taken, have-c.target)
			c.taken -= promoDelta
		} else if due := c.target - have; due > 0 {
			bal, err := promoBalance(ctx, conn, c.account)
			if err != nil {
				return err
			}
			take := min(due, bal.Available())
			promoDelta = -take
			c.taken += take
			if used := due - take; used > 0 && c.final && c.kind == buyerGiftTopup {
				got, err := collectUsedGiftTx(ctx, conn, c.account, used, now)
				if err != nil {
					return err
				}
				c.collected += got
			}
		}
		if promoDelta != 0 {
			if _, err := conn.ExecContext(ctx, `UPDATE promo_credit_balances SET granted_credits = granted_credits + ? WHERE account_id = ?`, promoDelta, c.account); err != nil {
				return fmt.Errorf("buyer gift: change promo balance: %w", err)
			}
		}
		if _, err := conn.ExecContext(ctx, `
UPDATE affiliate_buyer_gifts
   SET taken_credits = ?, collected_credits = ?, returned_credits = ?, returned_final = ?, updated_at_utc = ?
 WHERE account_id = ? AND kind = ?`, c.taken, c.collected, c.target, c.final, now.UTC().Format(unlimTSFmt), c.account, c.kind); err != nil {
			return fmt.Errorf("buyer gift: record return: %w", err)
		}
	}
	return nil
}

// collectUsedGiftTx charges used gift credit to the paid balance and records the
// rest as owed, and returns the amount it could book.
func collectUsedGiftTx(ctx context.Context, conn *sql.Conn, accountID string, used int64, now time.Time) (int64, error) {
	bal, err := prepaidBalance(ctx, conn, accountID)
	if err != nil {
		return 0, err
	}
	paid := min(used, bal.RawUSDCAvailable())
	if paid > 0 {
		if _, err := conn.ExecContext(ctx, `UPDATE prepaid_balances SET paid_credits = paid_credits - ? WHERE account_id = ?`, paid, accountID); err != nil {
			return 0, fmt.Errorf("buyer gift: charge paid balance: %w", err)
		}
	}
	owed := used - paid
	if owed <= 0 {
		return paid, nil
	}
	stamp := now.UTC().Format(time.RFC3339Nano)
	res, err := conn.ExecContext(ctx, `
UPDATE prepaid_stripe_customers SET clawback_owed_credits = clawback_owed_credits + ?, updated_at_utc = ? WHERE account_id = ?`, owed, stamp, accountID)
	if err != nil {
		return 0, fmt.Errorf("buyer gift: record owed: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return paid, err
	}
	if _, err := conn.ExecContext(ctx, `
UPDATE prepaid_stripe_auto_recharge SET enabled = 0, last_error_code = 'promo_clawback', updated_at_utc = ? WHERE account_id = ?`, stamp, accountID); err != nil {
		return 0, fmt.Errorf("buyer gift: disable auto-recharge: %w", err)
	}
	return used, nil
}

// BuyerGiftsFor returns the gifts an account got and can still get.
func (s *Store) BuyerGiftsFor(ctx context.Context, accountID string, now time.Time) (BuyerGiftSummary, error) {
	if accountID = strings.TrimSpace(accountID); accountID == "" {
		return BuyerGiftSummary{}, ErrPrepaidInvalid
	}
	if err := s.ensureAffiliateTables(ctx); err != nil {
		return BuyerGiftSummary{}, err
	}
	return loadBuyerGiftSummary(ctx, s.db, s.AffiliateConfig(), accountID, utcNow(now))
}

// scanBuyerGiftEvents lists accounts whose first gift is recent. The second gift
// sends no email: the first one already told the buyer about it.
func (s *Store) scanBuyerGiftEvents(ctx context.Context, db allowanceDB, sqlCutoff, sqlUpper string, now time.Time, accept acceptFn) ([]RecentPaymentEvent, bool, time.Time, error) {
	fail := func(err error) ([]RecentPaymentEvent, bool, time.Time, error) {
		return nil, false, time.Time{}, fmt.Errorf("payment emails: buyer gifts: %w", err)
	}
	const maxRows = 200
	rows, err := db.QueryContext(ctx, `
SELECT account_id, MIN(granted_at_utc) AS first_at FROM affiliate_buyer_gifts
 GROUP BY account_id
HAVING first_at >= ? AND first_at <= ? AND SUM(status <> 'granted' OR returned_credits > 0) = 0
 ORDER BY first_at, account_id LIMIT ?`, sqlCutoff, sqlUpper, maxRows)
	if err != nil {
		return fail(err)
	}
	var out []RecentPaymentEvent
	n := 0
	for rows.Next() {
		var acct, at string
		if err := rows.Scan(&acct, &at); err != nil {
			_ = rows.Close()
			return fail(err)
		}
		n++
		if ts, ok := accept(at, acct, "gift:"+acct, 1); ok {
			out = append(out, RecentPaymentEvent{EventID: "gift:" + acct, Kind: PaymentEventKindBuyerGift, AccountID: acct,
				Rail: PaymentRailGift, Reference: "Welcome gift", OccurredAtUTC: ts.Format(time.RFC3339Nano), occurredAt: ts})
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return fail(err)
	}
	cfg := s.AffiliateConfig()
	for i := range out {
		sum, err := loadBuyerGiftSummary(ctx, db, cfg, out[i].AccountID, now)
		if err != nil {
			return fail(err)
		}
		for _, g := range sum.Gifts {
			out[i].AmountCredits += g.Credits
		}
		if len(sum.Offers) > 0 {
			out[i].GiftOffer = &sum.Offers[0]
		}
	}
	return out, n == maxRows && len(out) > 0, cappedFloor(out), nil
}

func loadBuyerGiftSummary(ctx context.Context, q allowanceDB, cfg config.AffiliateConfig, accountID string, now time.Time) (BuyerGiftSummary, error) {
	out := BuyerGiftSummary{LimitCredits: cfg.FirstDepositBonusCap, Gifts: []BuyerGift{}, Offers: []BuyerGiftOffer{}}
	rows, err := q.QueryContext(ctx, `
SELECT kind, credits, taken_credits, collected_credits, status = 'granted' AND returned_credits < credits, granted_at_utc FROM affiliate_buyer_gifts WHERE account_id = ? ORDER BY granted_at_utc, kind`, accountID)
	if err != nil {
		return out, fmt.Errorf("buyer gift: summary: %w", err)
	}
	for rows.Next() {
		var g BuyerGift
		var collected int64
		var active bool
		if err := rows.Scan(&g.Kind, &g.Credits, &g.TakenCredits, &collected, &active, &g.GrantedAtUTC); err != nil {
			_ = rows.Close()
			return out, err
		}
		out.Gifts = append(out.Gifts, g)
		if active {
			out.UsedCredits += g.Credits - g.TakenCredits - collected
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return out, fmt.Errorf("buyer gift: iterate summary: %w", err)
	}
	if out.UsedCredits > 0 {
		bal, err := promoBalance(ctx, q, accountID)
		if err != nil {
			return out, err
		}
		out.UsedCredits = max(out.UsedCredits-bal.Available(), 0)
	}
	if !cfg.Enabled {
		return out, nil
	}
	var referrer, blocked, attributed string
	var topupDone bool
	err = q.QueryRowContext(ctx, `
SELECT referrer_account_id, blocked_reason, attributed_at_utc, first_deposit_bonus_granted FROM affiliate_attributions WHERE referred_account_id = ?`, accountID).
		Scan(&referrer, &blocked, &attributed, &topupDone)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && blocked != "" && blocked != affiliateBlockedReferrerClosed) {
		return out, nil
	}
	if err != nil {
		return out, fmt.Errorf("buyer gift: attribution: %w", err)
	}
	if newTerms, _, err := affiliateNewTermsTx(ctx, q, cfg, referrer, accountID, attributed, now.UTC()); err != nil || !newTerms {
		return out, err
	}
	for _, kind := range []string{buyerGiftUnlimited, buyerGiftTopup} {
		room, expires, open, err := buyerGiftRoomQ(ctx, q, cfg, accountID, kind, now.UTC())
		if err != nil {
			return out, err
		}
		o := BuyerGiftOffer{Kind: kind, MaxCredits: room}
		if kind == buyerGiftUnlimited {
			o.MaxCredits = min(room, cfg.BuyerUnlimitedGiftCredits)
		} else {
			o.CryptoBps, o.CardBps = cfg.FirstDepositBonusBps, cfg.BuyerCardTopupBps
			open = open && !topupDone && o.CryptoBps+o.CardBps > 0
		}
		if !open || o.MaxCredits <= 0 {
			continue
		}
		if !expires.IsZero() {
			o.ExpiresAtUTC = expires.Format(time.RFC3339)
		}
		out.Offers = append(out.Offers, o)
	}
	return out, nil
}
