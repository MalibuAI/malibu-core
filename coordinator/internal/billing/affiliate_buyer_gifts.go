package billing

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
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
// payer_ref names a payer that several people can share (buyerGiftPayerQ).
const affiliateBuyerGiftSchema = `
CREATE TABLE IF NOT EXISTS affiliate_buyer_gifts (
    account_id TEXT NOT NULL,
    kind TEXT NOT NULL CHECK(kind IN ('unlimited','topup')),
    credits INTEGER NOT NULL CHECK(credits > 0),
    rate_bps INTEGER NOT NULL DEFAULT 0 CHECK(rate_bps >= 0),
    charge_id INTEGER NOT NULL DEFAULT 0,
    payment_intent_id TEXT NOT NULL DEFAULT '',
    payer_ref TEXT NOT NULL DEFAULT '',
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
CREATE INDEX IF NOT EXISTS idx_affiliate_buyer_gifts_payer ON affiliate_buyer_gifts(payer_ref, granted_at_utc) WHERE payer_ref <> '';
-- Alipay and WeChat Pay accounts that paid for an account.
CREATE TABLE IF NOT EXISTS account_payer_wallets (
    account_id TEXT NOT NULL,
    wallet_key TEXT NOT NULL,
    updated_at_utc TEXT NOT NULL,
    PRIMARY KEY(account_id, wallet_key)
);
CREATE INDEX IF NOT EXISTS idx_account_payer_wallets_key ON account_payer_wallets(wallet_key);
`

const (
	buyerGiftUnlimited = "unlimited"
	buyerGiftTopup     = "topup"
)

// BuyerGift is one gift an account received. UsedCredits is the standalone part
// already spent (not covered by the current unused promo balance if this gift's
// purchase is refunded next); it is not additive across two active gifts.
type BuyerGift struct {
	Kind         string `json:"kind"`
	Credits      int64  `json:"credits"`
	TakenCredits int64  `json:"taken_credits"`
	UsedCredits  int64  `json:"used_credits"`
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

// BuyerGiftSummary is what a referred buyer sees.
type BuyerGiftSummary struct {
	LimitCredits int64            `json:"limit_credits"`
	Gifts        []BuyerGift      `json:"gifts"`
	Offers       []BuyerGiftOffer `json:"offers"`
}

// buyerGiftRoomQ returns how much of a gift of kind paid for at paidAt still
// fits under the shared limit, and when the offer ends. open is false when the
// gift was given before or its window has passed. A gift held back by an open
// dispute counts in full, as a won dispute gives it back.
func buyerGiftRoomQ(ctx context.Context, q allowanceDB, cfg config.AffiliateConfig, accountID, kind string, paidAt time.Time) (room int64, expires time.Time, open bool, err error) {
	rows, err := q.QueryContext(ctx, `
SELECT kind, CASE WHEN returned_final = 1 THEN credits - taken_credits - collected_credits ELSE credits END, paid_at_utc FROM affiliate_buyer_gifts WHERE account_id = ?`, accountID)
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
		if !ok {
			open = false
			room = 0
			continue
		}
		if k == kind {
			open = false
			continue
		}
		room -= kept
		expires = first.AddDate(0, 0, cfg.BuyerGiftWindowDays)
		open = open && !paidAt.After(expires) && !first.After(paidAt.AddDate(0, 0, cfg.BuyerGiftWindowDays))
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return 0, time.Time{}, false, fmt.Errorf("buyer gift: iterate room: %w", err)
	}
	return max(room, 0), expires, open, nil
}

func insertBuyerGiftTx(ctx context.Context, conn *sql.Conn, accountID, kind string, credits, rateBps, chargeID int64, paymentIntentID, payerRef string, paidAt, now time.Time) error {
	stamp := now.UTC().Format(unlimTSFmt)
	if _, err := conn.ExecContext(ctx, `
INSERT INTO affiliate_buyer_gifts (account_id, kind, credits, rate_bps, charge_id, payment_intent_id, payer_ref, paid_at_utc, granted_at_utc, updated_at_utc)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, accountID, kind, credits, rateBps, chargeID, paymentIntentID, payerRef, paidAt.UTC().Format(unlimTSFmt), stamp, stamp); err != nil {
		return fmt.Errorf("buyer gift: insert: %w", err)
	}
	return nil
}

type buyerGiftPurchase struct {
	account, referrer, kind, ref string
	amount, chargeID             int64
	paidAt                       time.Time
}

const (
	// buyerGiftUnlimitedSQL leaves out fees of a discounted invoice: a gift is never
	// stacked with a promo code. The first later fee at full price brings the gift.
	buyerGiftReferredSQL = `
   AND aa.attributed_at_utc >= ?
   AND aa.blocked_reason IN ('', '` + affiliateBlockedReferrerClosed + `')
   AND NOT EXISTS (SELECT 1 FROM partners pt WHERE pt.account_id = aa.referrer_account_id)`

	buyerGiftUnlimitedSQL = `
SELECT p.account_id, aa.referrer_account_id, p.id, '', p.price_credits, p.created_at_utc
  FROM plan_fee_charges p JOIN affiliate_attributions aa ON aa.referred_account_id = p.account_id
 WHERE p.id = ?` + buyerGiftReferredSQL + `
   AND NOT EXISTS (SELECT 1 FROM plan_fee_revocations r WHERE r.charge_id = p.id)
   AND NOT EXISTS (SELECT 1 FROM unlimited_subscription_invoices i WHERE ` + unlimitedTrialInvoiceMatchSQL + `)
   AND NOT EXISTS (SELECT 1 FROM unlimited_subscription_invoices v
                    WHERE v.account_id = p.account_id AND (v.promo_code <> '' OR v.discount_cents > 0)
                      AND (v.charge_id = p.id OR p.idempotency_key = 'stripe:' || v.stripe_invoice_id
                           OR substr(p.idempotency_key, 1, length(v.stripe_invoice_id) + 8) = 'stripe:' || v.stripe_invoice_id || ':'))
   AND NOT (` + unlimitedChargePaymentVoidSQL + `)`

	// firstCardTopupSQL is the first Stripe payment of account ?1 that was not made
	// for an Unlimited period.
	firstCardTopupSQL = `
SELECT s2.payment_intent_id FROM prepaid_stripe_payments s2
 WHERE s2.account_id = ?1
   AND NOT EXISTS (SELECT 1 FROM plan_fee_charges c WHERE c.account_id = s2.account_id AND c.idempotency_key <> '' AND c.idempotency_key = '` + unlimitedPaymentKeyPrefix + `' || s2.payment_intent_id)
 ORDER BY s2.created_at_utc, s2.payment_intent_id LIMIT 1`

	buyerGiftTopupSQL = `
SELECT sp.account_id, aa.referrer_account_id, 0, sp.payment_intent_id, sp.credited_credits - sp.clawback_offset_credits, sp.created_at_utc
  FROM prepaid_stripe_payments sp JOIN affiliate_attributions aa ON aa.referred_account_id = sp.account_id
 WHERE sp.payment_intent_id = ?` + buyerGiftReferredSQL + `
   AND aa.first_deposit_bonus_granted = 0
   AND sp.refunded_credits = 0
   AND NOT EXISTS (SELECT 1 FROM prepaid_stripe_disputes d WHERE d.account_id = sp.account_id AND d.payment_intent_id = sp.payment_intent_id)
   AND NOT EXISTS (SELECT 1 FROM pending_promo_grants pg WHERE pg.payment_intent_id = sp.payment_intent_id)`
)

// settleBuyerGiftTx decides the gift of one purchase from affiliate_queue. retry
// asks for another try later. Crypto top-ups get theirs when they are credited
// (previewReferralFirstDepositBonusTx).
func settleBuyerGiftTx(ctx context.Context, conn *sql.Conn, cfg config.AffiliateConfig, queueKind, ref string, since, now time.Time) (retry bool, err error) {
	if cfg.FirstDepositBonusCap <= 0 {
		return false, nil
	}
	p := buyerGiftPurchase{kind: buyerGiftUnlimited}
	query, args := buyerGiftUnlimitedSQL, []any{ref, since.Format(affiliateSinceLayout), UnlimitedTrialFeeCents}
	if queueKind == affiliateQueueGiftTopup {
		p.kind, query, args = buyerGiftTopup, buyerGiftTopupSQL, args[:2]
	}
	var paid string
	err = conn.QueryRowContext(ctx, query, args...).Scan(&p.account, &p.referrer, &p.chargeID, &p.ref, &p.amount, &paid)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("buyer gift: load %s: %w", queueKind, err)
	}
	var ok bool
	if p.paidAt, ok = parseStamp(paid); !ok {
		return false, nil
	}
	if p.kind == buyerGiftTopup {
		// Only the first top-up counts, and not one whose promo code is in play:
		// the two are never stacked. A payment for an Unlimited period is no top-up.
		if first, err := firstCardTopupQ(ctx, conn, p.account); err != nil || first != p.ref {
			return false, err
		}
	}
	return grantBuyerGiftTx(ctx, conn, cfg, p, now)
}

func firstCardTopupQ(ctx context.Context, q allowanceDB, accountID string) (string, error) {
	var first string
	if err := q.QueryRowContext(ctx, firstCardTopupSQL, accountID).Scan(&first); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("buyer gift: first top-up: %w", err)
	}
	return first, nil
}

func grantBuyerGiftTx(ctx context.Context, conn *sql.Conn, cfg config.AffiliateConfig, p buyerGiftPurchase, now time.Time) (retry bool, err error) {
	if reseller, err := isResellerAccountTx(ctx, conn, p.account); err != nil || reseller {
		return false, err
	}
	room, _, open, err := buyerGiftRoomQ(ctx, conn, cfg, p.account, p.kind, p.paidAt)
	if err != nil || !open {
		return false, err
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
		return false, nil
	}
	if bal, err := prepaidBalance(ctx, conn, p.account); err != nil || bal.StripeBlocked() {
		return err == nil, err
	}
	if reason, err := checkSelfReferralTx(ctx, conn, p.referrer, p.account); err != nil {
		return false, err
	} else if reason != "" {
		return false, blockAttributionTx(ctx, conn, p.account, reason)
	}
	payer, err := buyerGiftPayerQ(ctx, conn, p.account, p.referrer, p.kind, now)
	if err != nil || payer.unknown || payer.refused {
		return payer.unknown, err
	}
	meta, _ := json.Marshal(map[string]any{"affiliate_gift": p.kind, "payment_intent_id": p.ref, "charge_id": p.chargeID})
	added, err := grantPromoCreditsTx(ctx, conn, p.account, source, gift, key, string(meta), now)
	if err != nil || !added {
		return false, err
	}
	if p.kind == buyerGiftTopup {
		if _, err := conn.ExecContext(ctx, `UPDATE affiliate_attributions SET first_deposit_bonus_granted = 1 WHERE referred_account_id = ?`, p.account); err != nil {
			return false, fmt.Errorf("buyer gift: mark top-up gift: %w", err)
		}
	}
	return false, insertBuyerGiftTx(ctx, conn, p.account, p.kind, gift, bps, p.chargeID, p.ref, payer.sharedRef, p.paidAt, now)
}

const (
	// A payer that several people can share, such as an exchange, or that is not
	// known at all, brings at most this many gifts of a kind to the buyers of one
	// affiliate within buyerGiftSharedPayerDays.
	buyerGiftSharedPayerLimit = 5
	buyerGiftSharedPayerDays  = 30
	buyerGiftUnknownPayer     = "unknown"
)

type buyerGiftPayer struct {
	refused   bool   // another account with the same payer got this gift
	unknown   bool   // the card or wallet of a payment may still become known
	sharedRef string // set when the limit for shared payers applies
}

const buyerGiftPayerOthersCTE = `
    WITH mine(k) AS (SELECT value FROM json_each(?2)),
    others(account_id) AS (
        SELECT f.account_id FROM mine CROSS JOIN account_card_fingerprints f ON f.card_fingerprint = mine.k
        UNION SELECT f.account_id FROM mine CROSS JOIN unlimited_trial_fingerprints f ON f.card_fingerprint = mine.k AND f.card_fingerprint <> ''
        UNION SELECT w.account_id FROM mine CROSS JOIN account_payer_wallets w ON w.wallet_key = mine.k
        UNION SELECT w.account_id FROM mine CROSS JOIN account_payout_wallets w ON lower(w.wallet_address) = mine.k
        UNION SELECT w.account_id FROM mine CROSS JOIN account_wallet_links w ON lower(w.wallet_key) = mine.k
        UNION SELECT pp.account_id FROM mine CROSS JOIN prepaid_payments pp ON lower(pp.payer) = mine.k
               WHERE pp.nonce NOT LIKE 'tx:base_hd:%' AND pp.nonce NOT LIKE 'tx:tron_trc20:%')`

const buyerGiftPayerReusedSQL = `
SELECT EXISTS(` + buyerGiftPayerOthersCTE + `
    SELECT 1 FROM others CROSS JOIN affiliate_buyer_gifts g ON g.account_id = others.account_id AND g.kind = ?3
     WHERE others.account_id <> ?1)`

const buyerGiftPayerReusedEarlierSQL = `
SELECT EXISTS(` + buyerGiftPayerOthersCTE + `
    SELECT 1 FROM others CROSS JOIN affiliate_buyer_gifts g ON g.account_id = others.account_id AND g.kind = ?3
     WHERE others.account_id <> ?1
       AND (g.granted_at_utc < ?4 OR (g.granted_at_utc = ?4 AND g.account_id < ?1)))`

const buyerGiftPayerReusedLaterSQL = `
` + buyerGiftPayerOthersCTE + `
SELECT DISTINCT g.account_id, g.credits - g.taken_credits - g.collected_credits
  FROM others CROSS JOIN affiliate_buyer_gifts g ON g.account_id = others.account_id AND g.kind = ?3
 WHERE others.account_id <> ?1
   AND g.status = 'granted'
   AND (g.granted_at_utc > ?4 OR (g.granted_at_utc = ?4 AND g.account_id > ?1))
 ORDER BY g.account_id`

// buyerGiftUnnamedPayerSQL reports whether a payment of the account names nobody.
// A wallet that is only linked to the account paid for nothing, so it does not
// count. ?2 is whether a card is known.
const buyerGiftUnnamedPayerSQL = `
SELECT NOT EXISTS (SELECT 1 FROM account_payer_wallets WHERE account_id = ?1)
   AND (EXISTS (SELECT 1 FROM prepaid_stripe_payments WHERE account_id = ?1 AND card_fingerprint = '')
        OR (NOT ?2 AND NOT EXISTS (SELECT 1 FROM prepaid_payments
                                    WHERE account_id = ?1 AND COALESCE(payer, '') <> '' AND lower(payer) <> 'stripe' AND status = 'credited')))`

const buyerGiftSharedPayersSQL = `
SELECT lower(payer) FROM prepaid_payments
 WHERE account_id = ? AND COALESCE(payer, '') <> '' AND status = 'credited'
   AND (nonce LIKE 'tx:base_hd:%' OR nonce LIKE 'tx:tron_trc20:%')
 GROUP BY lower(payer)
 ORDER BY SUM(amount_credits) DESC, lower(payer)`

func buyerGiftPayerKeysQ(ctx context.Context, q allowanceDB, accountID string) (string, bool, error) {
	known, err := accountCardFingerprintsTx(ctx, q, accountID)
	if err != nil {
		return "", false, err
	}
	wallets, err := accountVerifiedWalletsTx(ctx, q, accountID)
	if err != nil {
		return "", false, err
	}
	keys := make([]string, 0, len(known)+len(wallets))
	for k := range known {
		keys = append(keys, k)
	}
	for k := range wallets {
		keys = append(keys, strings.ToLower(k))
	}
	list, err := json.Marshal(keys)
	if err != nil {
		return "", false, err
	}
	return string(list), len(known) > 0, nil
}

// buyerGiftPayerQ checks who paid. A card, Alipay or WeChat Pay account or wallet
// brings each gift to one account only. The sender of a deposit to a personal
// address can be an exchange that many buyers use, so those are only limited.
func buyerGiftPayerQ(ctx context.Context, q allowanceDB, accountID, referrerID, kind string, now time.Time) (buyerGiftPayer, error) {
	var out buyerGiftPayer
	list, hasCard, err := buyerGiftPayerKeysQ(ctx, q, accountID)
	if err != nil {
		return out, err
	}
	if out.refused, err = hasRow(ctx, q, "buyer gift payer", buyerGiftPayerReusedSQL, accountID, list, kind); err != nil || out.refused {
		return out, err
	}
	if out.unknown, err = hasRow(ctx, q, "buyer gift payer lookup", `
SELECT EXISTS(SELECT 1 FROM prepaid_stripe_payments WHERE account_id = ? AND card_fingerprint = ''
               AND ((card_lookup_method_id <> '' AND card_lookup_tries < ?) OR created_at_utc > ?))`,
		accountID, StripeCardLookupMaxTries, now.UTC().Add(-affiliateGiftRetry).Format(affiliateSinceLayout)); err != nil {
		return out, err
	}
	// The limit below also holds while a payer is unknown: a crypto top-up gets its
	// gift at once and does not wait for the card of another payment.
	rows, err := q.QueryContext(ctx, buyerGiftSharedPayersSQL, accountID)
	if err != nil {
		return out, fmt.Errorf("buyer gift: shared payer: %w", err)
	}
	var sharedRefs []string
	unnamed, err := hasRow(ctx, q, "buyer gift unnamed payer", buyerGiftUnnamedPayerSQL, accountID, hasCard)
	if err != nil {
		return out, err
	}
	if unnamed {
		sharedRefs = append(sharedRefs, buyerGiftUnknownPayer)
	}
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			_ = rows.Close()
			return out, fmt.Errorf("buyer gift: scan shared payer: %w", err)
		}
		if p != "" {
			sharedRefs = append(sharedRefs, "shared:"+p)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return out, fmt.Errorf("buyer gift: iterate shared payer: %w", err)
	}
	if len(sharedRefs) == 0 {
		return out, nil
	}
	since := now.UTC().AddDate(0, 0, -buyerGiftSharedPayerDays).Format(affiliateSinceLayout)
	bestCount := -1
	for _, ref := range sharedRefs {
		var n int
		if err := q.QueryRowContext(ctx, `
SELECT COUNT(*) FROM affiliate_buyer_gifts g JOIN affiliate_attributions aa ON aa.referred_account_id = g.account_id
 WHERE g.payer_ref = ?1 AND g.payer_ref <> '' AND g.granted_at_utc >= ?2 AND g.kind = ?3 AND aa.referrer_account_id = ?4 AND g.account_id <> ?5`,
			ref, since, kind, referrerID, accountID).Scan(&n); err != nil {
			return out, fmt.Errorf("buyer gift: count shared payer: %w", err)
		}
		if n >= buyerGiftSharedPayerLimit {
			out.sharedRef = ref
			out.refused = true
			return out, nil
		}
		if n > bestCount {
			bestCount = n
			out.sharedRef = ref
		}
	}
	return out, nil
}

func reclaimOneBuyerGiftTx(ctx context.Context, conn *sql.Conn, accountID, kind string, kept int64, stamp string) error {
	take := int64(0)
	if kept > 0 {
		bal, err := promoBalance(ctx, conn, accountID)
		if err != nil {
			return err
		}
		want := min(kept, bal.Available())
		if want > 0 {
			res, err := conn.ExecContext(ctx, `UPDATE promo_credit_balances SET granted_credits = granted_credits - ? WHERE account_id = ? AND granted_credits >= spent_credits + ?`, want, accountID, want)
			if err != nil {
				return fmt.Errorf("buyer gift: reclaim duplicate promo: %w", err)
			}
			if n, err := res.RowsAffected(); err != nil {
				return err
			} else if n > 0 {
				take = want
			}
		}
	}
	if _, err := conn.ExecContext(ctx, `
UPDATE affiliate_buyer_gifts SET status = 'blocked', taken_credits = taken_credits + ?, updated_at_utc = ? WHERE account_id = ? AND kind = ?`, take, stamp, accountID, kind); err != nil {
		return fmt.Errorf("buyer gift: block duplicate: %w", err)
	}
	return nil
}

// reclaimDuplicateBuyerGiftsTx removes unused credit from duplicate gifts when
// a late card or payer-wallet lookup links accounts that share a payer.
func reclaimDuplicateBuyerGiftsTx(ctx context.Context, conn *sql.Conn, accountID string, now time.Time) error {
	rows, err := conn.QueryContext(ctx, `
SELECT kind, credits - taken_credits - collected_credits, granted_at_utc FROM affiliate_buyer_gifts WHERE account_id = ? AND status = 'granted'`, accountID)
	if err != nil {
		return fmt.Errorf("buyer gift: list granted for dedupe: %w", err)
	}
	type gift struct {
		kind, granted string
		kept          int64
	}
	var gifts []gift
	for rows.Next() {
		var g gift
		if err := rows.Scan(&g.kind, &g.kept, &g.granted); err != nil {
			_ = rows.Close()
			return err
		}
		gifts = append(gifts, g)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return fmt.Errorf("buyer gift: iterate granted for dedupe: %w", err)
	}
	if len(gifts) == 0 {
		return nil
	}
	list, _, err := buyerGiftPayerKeysQ(ctx, conn, accountID)
	if err != nil {
		return err
	}
	stamp := now.UTC().Format(unlimTSFmt)
	for _, g := range gifts {
		reused, err := hasRow(ctx, conn, "buyer gift payer reused earlier", buyerGiftPayerReusedEarlierSQL, accountID, list, g.kind, g.granted)
		if err != nil {
			return err
		}
		if reused {
			if err := reclaimOneBuyerGiftTx(ctx, conn, accountID, g.kind, g.kept, stamp); err != nil {
				return err
			}
			continue
		}
		laterRows, err := conn.QueryContext(ctx, buyerGiftPayerReusedLaterSQL, accountID, list, g.kind, g.granted)
		if err != nil {
			return fmt.Errorf("buyer gift: list later duplicates: %w", err)
		}
		type later struct {
			account string
			kept    int64
		}
		var dupes []later
		for laterRows.Next() {
			var d later
			if err := laterRows.Scan(&d.account, &d.kept); err != nil {
				_ = laterRows.Close()
				return err
			}
			dupes = append(dupes, d)
		}
		if err := errors.Join(laterRows.Err(), laterRows.Close()); err != nil {
			return fmt.Errorf("buyer gift: iterate later duplicates: %w", err)
		}
		for _, d := range dupes {
			if err := reclaimOneBuyerGiftTx(ctx, conn, d.account, g.kind, d.kept, stamp); err != nil {
				return err
			}
		}
	}
	return nil
}

// RecordStripePayerWallet notes the Alipay or WeChat Pay account behind a payment.
func (s *Store) RecordStripePayerWallet(ctx context.Context, paymentIntentID, walletKey string, now time.Time) error {
	walletKey = strings.ToLower(strings.TrimSpace(walletKey))
	if !cardFingerprintPattern.MatchString(walletKey) || strings.TrimSpace(s.AffiliateConfig().NewTermsSinceUTC) == "" {
		return nil
	}
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		var accountID string
		if err := conn.QueryRowContext(ctx, `SELECT account_id FROM prepaid_stripe_payments WHERE payment_intent_id = ?`, paymentIntentID).Scan(&accountID); err != nil {
			return fmt.Errorf("buyer gift: payer wallet payment: %w", err)
		}
		res, err := conn.ExecContext(ctx, `
INSERT OR IGNORE INTO account_payer_wallets (account_id, wallet_key, updated_at_utc) VALUES (?, ?, ?)`, accountID, walletKey, now.UTC().Format(unlimTSFmt))
		if err != nil {
			return fmt.Errorf("buyer gift: record payer wallet: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil
		}
		if err := reconcileAccountSelfReferralsTx(ctx, conn, accountID); err != nil {
			return err
		}
		return reclaimDuplicateBuyerGiftsTx(ctx, conn, accountID, now)
	})
}

const buyerGiftReturnsSQL = `
SELECT g.rowid, g.account_id, g.kind, g.status = 'blocked', g.credits, g.rate_bps, g.taken_credits, g.collected_credits, g.returned_credits, g.returned_final,
       g.charge_id > 0 AND (EXISTS (SELECT 1 FROM plan_fee_revocations r WHERE r.charge_id = g.charge_id) OR (` + unlimitedChargePaymentVoidSQL + `)),
       COALESCE(pay.credited_credits - pay.clawback_offset_credits, 0), COALESCE(pay.refunded_credits, 0),
       EXISTS (SELECT 1 FROM prepaid_stripe_disputes d WHERE d.account_id = g.account_id AND g.payment_intent_id <> '' AND d.payment_intent_id = g.payment_intent_id AND d.status = 'open'),
       EXISTS (SELECT 1 FROM prepaid_stripe_disputes d WHERE d.account_id = g.account_id AND g.payment_intent_id <> '' AND d.payment_intent_id = g.payment_intent_id AND d.status = 'lost')
  FROM affiliate_buyer_gifts g
  LEFT JOIN plan_fee_charges p ON p.id = g.charge_id
  LEFT JOIN prepaid_stripe_payments pay ON g.payment_intent_id <> '' AND pay.payment_intent_id = g.payment_intent_id
 WHERE g.rowid > ?
 ORDER BY g.rowid LIMIT ?`

// returnBuyerGiftsTx moves each gift to what its payment still earns. Unused
// credit is removed. Used credit of a top-up gift is charged to the paid balance
// and then owed, once the refund or lost dispute is final. Used credit of an
// Unlimited gift is not charged here: the refund itself is reduced by it. A won
// dispute gives a top-up gift back. A blocked gift lost its unused credit when it
// was blocked, so only its used credit is still settled. It checks the next batch
// of gifts.
func returnBuyerGiftsTx(ctx context.Context, conn *sql.Conn, now time.Time) error {
	after, err := affiliateCursorTx(ctx, conn, affiliateCursorGifts)
	if err != nil {
		return err
	}
	rows, err := conn.QueryContext(ctx, buyerGiftReturnsSQL, after, affiliateBatchRows)
	if err != nil {
		return fmt.Errorf("buyer gift: list returns: %w", err)
	}
	type change struct {
		account, kind            string
		taken, collected, target int64
		final, blocked           bool
	}
	var changes []change
	var last int64
	n := 0
	for rows.Next() {
		var c change
		var credits, bps, returned, paid, refunded int64
		var wasFinal, feeReturned, open, lost bool
		if err := rows.Scan(&last, &c.account, &c.kind, &c.blocked, &credits, &bps, &c.taken, &c.collected, &returned, &wasFinal, &feeReturned, &paid, &refunded, &open, &lost); err != nil {
			_ = rows.Close()
			return err
		}
		n++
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
	if n < affiliateBatchRows {
		last = 0 // start over
	}
	if err := setAffiliateCursorTx(ctx, conn, affiliateCursorGifts, after, last); err != nil {
		return err
	}
	for _, c := range changes {
		promoDelta := int64(0)
		recordedTarget, recordedFinal := c.target, c.final
		if have := c.taken + c.collected; have > c.target {
			if !c.blocked {
				promoDelta = min(c.taken, have-c.target)
				c.taken -= promoDelta
			}
		} else if due := c.target - have; due > 0 {
			take := int64(0)
			if !c.blocked {
				bal, err := promoBalance(ctx, conn, c.account)
				if err != nil {
					return err
				}
				take = min(due, bal.Available())
			}
			promoDelta = -take
			c.taken += take
			if used := due - take; used > 0 && c.final && c.kind == buyerGiftTopup {
				got, settled, err := collectUsedGiftTx(ctx, conn, c.account, used, now)
				if err != nil {
					return err
				}
				c.collected += got
				if !settled {
					recordedTarget, recordedFinal = c.taken+c.collected, false
				}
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
 WHERE account_id = ? AND kind = ?`, c.taken, c.collected, recordedTarget, recordedFinal, now.UTC().Format(unlimTSFmt), c.account, c.kind); err != nil {
			return fmt.Errorf("buyer gift: record return: %w", err)
		}
	}
	return nil
}

// blockBuyerGiftsTx ends the gifts of a blocked referral and notes the unused
// credit that was removed, so a later refund settles only what was used.
func blockBuyerGiftsTx(ctx context.Context, conn *sql.Conn, accountID string, removed int64) error {
	for _, kind := range []string{buyerGiftTopup, buyerGiftUnlimited} {
		var kept int64
		err := conn.QueryRowContext(ctx, `
SELECT credits - taken_credits - collected_credits FROM affiliate_buyer_gifts WHERE account_id = ? AND kind = ?`, accountID, kind).Scan(&kept)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return fmt.Errorf("buyer gift: load blocked: %w", err)
		}
		part := min(removed, kept)
		removed -= part
		if _, err := conn.ExecContext(ctx, `
UPDATE affiliate_buyer_gifts SET status = 'blocked', taken_credits = taken_credits + ? WHERE account_id = ? AND kind = ?`, part, accountID, kind); err != nil {
			return fmt.Errorf("buyer gift: block: %w", err)
		}
	}
	return nil
}

// collectUsedGiftTx charges used gift credit to the paid balance and records the
// rest as owed. settled is false when owed could not be booked because the
// Stripe customer row is missing, so the caller retries instead of forgiving it.
func collectUsedGiftTx(ctx context.Context, conn *sql.Conn, accountID string, used int64, now time.Time) (int64, bool, error) {
	bal, err := prepaidBalance(ctx, conn, accountID)
	if err != nil {
		return 0, false, err
	}
	paid := min(used, bal.RawUSDCAvailable())
	if paid > 0 {
		if _, err := conn.ExecContext(ctx, `UPDATE prepaid_balances SET paid_credits = paid_credits - ? WHERE account_id = ?`, paid, accountID); err != nil {
			return 0, false, fmt.Errorf("buyer gift: charge paid balance: %w", err)
		}
	}
	owed := used - paid
	if owed <= 0 {
		return paid, true, nil
	}
	stamp := now.UTC().Format(time.RFC3339Nano)
	res, err := conn.ExecContext(ctx, `
UPDATE prepaid_stripe_customers SET clawback_owed_credits = clawback_owed_credits + ?, updated_at_utc = ? WHERE account_id = ?`, owed, stamp, accountID)
	if err != nil {
		return 0, false, fmt.Errorf("buyer gift: record owed: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return 0, false, err
	} else if n == 0 {
		return paid, false, nil
	}
	if _, err := conn.ExecContext(ctx, `
UPDATE prepaid_stripe_auto_recharge SET enabled = 0, last_error_code = 'promo_clawback', updated_at_utc = ? WHERE account_id = ?`, stamp, accountID); err != nil {
		return 0, false, fmt.Errorf("buyer gift: disable auto-recharge: %w", err)
	}
	return used, true, nil
}

// BuyerGiftsFor returns the gifts an account got and can still get.
func (s *Store) BuyerGiftsFor(ctx context.Context, accountID string, now time.Time) (BuyerGiftSummary, error) {
	if accountID = strings.TrimSpace(accountID); accountID == "" {
		return BuyerGiftSummary{}, ErrPrepaidInvalid
	}
	return loadBuyerGiftSummary(ctx, s.db, s.AffiliateConfig(), accountID, utcNow(now))
}

func loadBuyerGiftSummary(ctx context.Context, q allowanceDB, cfg config.AffiliateConfig, accountID string, now time.Time) (BuyerGiftSummary, error) {
	out := BuyerGiftSummary{LimitCredits: cfg.FirstDepositBonusCap, Gifts: []BuyerGift{}, Offers: []BuyerGiftOffer{}}
	rows, err := q.QueryContext(ctx, `
SELECT kind, credits, taken_credits, collected_credits, status = 'granted' AND returned_credits < credits, granted_at_utc FROM affiliate_buyer_gifts WHERE account_id = ? ORDER BY granted_at_utc, kind`, accountID)
	if err != nil {
		return out, fmt.Errorf("buyer gift: summary: %w", err)
	}
	var held []int64 // of gifts that may still have unused credit
	for rows.Next() {
		var g BuyerGift
		var collected int64
		var active bool
		if err := rows.Scan(&g.Kind, &g.Credits, &g.TakenCredits, &collected, &active, &g.GrantedAtUTC); err != nil {
			_ = rows.Close()
			return out, err
		}
		// What was not taken back from a returned or blocked gift was used.
		g.UsedCredits = g.Credits - g.TakenCredits - collected
		open := int64(0)
		if active {
			open = g.UsedCredits
		}
		held = append(held, open)
		out.Gifts = append(out.Gifts, g)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return out, fmt.Errorf("buyer gift: iterate summary: %w", err)
	}
	if len(held) > 0 {
		bal, err := promoBalance(ctx, q, accountID)
		if err != nil {
			return out, err
		}
		// A refund takes the unused credit first, so only the rest was used.
		for i, open := range held {
			if open > 0 {
				out.Gifts[i].UsedCredits = max(open-bal.Available(), 0)
			}
		}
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
	// Offer only what the next purchase would really bring.
	if bal, err := prepaidBalance(ctx, q, accountID); err != nil || bal.StripeBlocked() {
		return out, err
	}
	if reseller, err := isResellerAccountTx(ctx, q, accountID); err != nil || reseller {
		return out, err
	}
	cryptoBps, cardBps, err := topupGiftRatesQ(ctx, q, cfg, accountID)
	if err != nil {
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
			o.CryptoBps, o.CardBps = cryptoBps, cardBps
			open = open && !topupDone && o.CryptoBps+o.CardBps > 0
		}
		if !open || o.MaxCredits <= 0 {
			continue
		}
		if payer, err := buyerGiftPayerQ(ctx, q, accountID, referrer, kind, now.UTC()); err != nil {
			return out, err
		} else if payer.refused {
			continue
		}
		if !expires.IsZero() {
			o.ExpiresAtUTC = expires.Format(time.RFC3339)
		}
		out.Offers = append(out.Offers, o)
	}
	return out, nil
}

// topupGiftRatesQ gives the gift rates a next top-up can still get. The card
// gift is for the first card top-up only. While that one is being decided, or
// its promo code is on hold, there is nothing to offer.
func topupGiftRatesQ(ctx context.Context, q allowanceDB, cfg config.AffiliateConfig, accountID string) (cryptoBps, cardBps int64, err error) {
	waiting, err := hasRow(ctx, q, "buyer gift waiting", `
SELECT EXISTS(SELECT 1 FROM affiliate_queue WHERE account_id = ?1 AND kind = '`+affiliateQueueGiftTopup+`')
    OR EXISTS(SELECT 1 FROM pending_promo_grants WHERE account_id = ?1 AND status = 'pending' AND is_first_purchase = 1)`, accountID)
	if err != nil || waiting {
		return 0, 0, err
	}
	first, err := firstCardTopupQ(ctx, q, accountID)
	if err != nil {
		return 0, 0, err
	}
	if first == "" {
		cardBps = cfg.BuyerCardTopupBps
	}
	return cfg.FirstDepositBonusBps, cardBps, nil
}
