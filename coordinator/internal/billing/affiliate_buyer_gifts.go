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

// The buyer gift of the limited-term affiliate program (SPEC-053-R003): a bonus
// on the first top-up of a referred account, given once, up to
// buyer_topup_bonus_cap_credits.
//
// taken_credits is unused gift credit removed after a refund or dispute.
// collected_credits is used gift credit charged to the paid balance or owed.
// payer_ref names a payer that several people can share (buyerGiftPayerQ).
// A crypto top-up has no payment_intent_id, as it is never returned.
const affiliateBuyerGiftSchema = `
CREATE TABLE IF NOT EXISTS affiliate_buyer_gifts (
    account_id TEXT PRIMARY KEY,
    credits INTEGER NOT NULL CHECK(credits > 0),
    rate_bps INTEGER NOT NULL DEFAULT 0 CHECK(rate_bps >= 0),
    payment_intent_id TEXT NOT NULL DEFAULT '',
    payer_ref TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL DEFAULT 'granted' CHECK(status IN ('granted','blocked')),
    taken_credits INTEGER NOT NULL DEFAULT 0 CHECK(taken_credits >= 0),
    collected_credits INTEGER NOT NULL DEFAULT 0 CHECK(collected_credits >= 0),
    returned_credits INTEGER NOT NULL DEFAULT 0 CHECK(returned_credits >= 0),
    returned_final INTEGER NOT NULL DEFAULT 1 CHECK(returned_final IN (0,1)),
    granted_at_utc TEXT NOT NULL,
    updated_at_utc TEXT NOT NULL,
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
-- When the GitHub user of an account signed up at GitHub.
CREATE TABLE IF NOT EXISTS account_github_ages (
    account_id TEXT PRIMARY KEY,
    github_user_id INTEGER NOT NULL,
    github_created_at_utc TEXT NOT NULL
);
`

// BuyerGift is the gift an account received. UsedCredits is the part already
// spent and not charged back.
type BuyerGift struct {
	Credits      int64  `json:"credits"`
	TakenCredits int64  `json:"taken_credits"`
	UsedCredits  int64  `json:"used_credits"`
	GrantedAtUTC string `json:"granted_at_utc"`
}

// BuyerGiftOffer is what the next top-up can still bring.
type BuyerGiftOffer struct {
	MaxCredits int64 `json:"max_credits"`
	CryptoBps  int64 `json:"crypto_bps,omitempty"`
	CardBps    int64 `json:"card_bps,omitempty"`
	// CryptoLocked says why a crypto top-up brings nothing yet, and
	// CryptoLockedBps what it would bring.
	CryptoLocked    string `json:"crypto_locked,omitempty"`
	CryptoLockedBps int64  `json:"crypto_locked_bps,omitempty"`
}

// A crypto payer can use a new wallet every time, so the crypto gift needs a GitHub
// sign-in that is at least this old.
const buyerGiftGitHubMinAge = 90 * 24 * time.Hour

const (
	buyerGiftGitHubMissing = "github_missing"
	buyerGiftGitHubUnknown = "github_age_unknown" // the next GitHub sign-in tells
	buyerGiftGitHubTooNew  = "github_too_new"
)

// SyncAccountGitHubAge records the verified GitHub user of an account and when that
// user signed up at GitHub.
func (s *Store) SyncAccountGitHubAge(ctx context.Context, accountID string, githubUserID int64, createdAt, now time.Time) error {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" || githubUserID <= 0 || createdAt.IsZero() {
		return nil
	}
	created := createdAt.UTC().Format(time.RFC3339)
	if known, err := hasRow(ctx, s.db, "github age", `
SELECT EXISTS(SELECT 1 FROM account_github_ages a JOIN account_github_links l ON l.account_id = a.account_id AND l.github_user_id = a.github_user_id
               WHERE a.account_id = ? AND a.github_user_id = ? AND a.github_created_at_utc = ?)`, accountID, githubUserID, created); err == nil && known {
		return nil // no write lock
	}
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if _, err := conn.ExecContext(ctx, `
INSERT INTO account_github_ages (account_id, github_user_id, github_created_at_utc) VALUES (?, ?, ?)
ON CONFLICT(account_id) DO UPDATE SET github_user_id = excluded.github_user_id, github_created_at_utc = excluded.github_created_at_utc`, accountID, githubUserID, created); err != nil {
			return fmt.Errorf("buyer gift: record github age: %w", err)
		}
		return syncAccountGitHubTx(ctx, conn, accountID, githubUserID, now)
	})
}

// cryptoGiftLockQ returns why the account gets no crypto gift yet, or "".
func cryptoGiftLockQ(ctx context.Context, q allowanceDB, accountID string, now time.Time) (string, error) {
	var raw string
	err := q.QueryRowContext(ctx, `
SELECT COALESCE(a.github_created_at_utc, '') FROM account_github_links l
  LEFT JOIN account_github_ages a ON a.account_id = l.account_id AND a.github_user_id = l.github_user_id
 WHERE l.account_id = ? AND l.github_user_id > 0`, accountID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return buyerGiftGitHubMissing, nil
	}
	if err != nil {
		return "", fmt.Errorf("buyer gift: github age: %w", err)
	}
	created, err := time.Parse(time.RFC3339, raw)
	switch {
	case err != nil:
		return buyerGiftGitHubUnknown, nil
	case now.Sub(created) < buyerGiftGitHubMinAge:
		return buyerGiftGitHubTooNew, nil
	}
	return "", nil
}

// BuyerGiftSummary is what a referred buyer sees. Each part is null when there is
// none.
type BuyerGiftSummary struct {
	Gift  *BuyerGift      `json:"gift"`
	Offer *BuyerGiftOffer `json:"offer"`
}

func insertBuyerGiftTx(ctx context.Context, conn *sql.Conn, accountID string, credits, rateBps int64, paymentIntentID, payerRef string, now time.Time) error {
	stamp := now.UTC().Format(unlimTSFmt)
	if _, err := conn.ExecContext(ctx, `
INSERT INTO affiliate_buyer_gifts (account_id, credits, rate_bps, payment_intent_id, payer_ref, granted_at_utc, updated_at_utc)
VALUES (?, ?, ?, ?, ?, ?, ?)`, accountID, credits, rateBps, paymentIntentID, payerRef, stamp, stamp); err != nil {
		return fmt.Errorf("buyer gift: insert: %w", err)
	}
	return nil
}

const (
	// firstCardTopupSQL is the first Stripe payment of account ?1 that was not made
	// for an Unlimited period.
	firstCardTopupSQL = `
SELECT s2.payment_intent_id FROM prepaid_stripe_payments s2
 WHERE s2.account_id = ?1
   AND NOT EXISTS (SELECT 1 FROM plan_fee_charges c WHERE c.account_id = s2.account_id AND c.idempotency_key <> '' AND c.idempotency_key = '` + unlimitedPaymentKeyPrefix + `' || s2.payment_intent_id)
 ORDER BY s2.created_at_utc, s2.payment_intent_id LIMIT 1`

	buyerGiftTopupSQL = `
SELECT sp.account_id, aa.referrer_account_id, sp.credited_credits - sp.clawback_offset_credits
  FROM prepaid_stripe_payments sp JOIN affiliate_attributions aa ON aa.referred_account_id = sp.account_id
 WHERE sp.payment_intent_id = ?
   AND aa.attributed_at_utc >= ?
   AND aa.blocked_reason IN ('', '` + affiliateBlockedReferrerClosed + `')
   AND NOT EXISTS (SELECT 1 FROM partners pt WHERE pt.account_id = aa.referrer_account_id)
   AND aa.first_deposit_bonus_granted = 0
   AND sp.refunded_credits = 0
   AND NOT EXISTS (SELECT 1 FROM prepaid_stripe_disputes d WHERE d.account_id = sp.account_id AND d.payment_intent_id = sp.payment_intent_id)
   AND NOT EXISTS (SELECT 1 FROM pending_promo_grants pg WHERE pg.payment_intent_id = sp.payment_intent_id)`
)

// settleBuyerGiftTx decides the gift of one card top-up from affiliate_queue. retry
// asks for another try later. Crypto top-ups get theirs when they are credited
// (previewReferralFirstDepositBonusTx).
func settleBuyerGiftTx(ctx context.Context, conn *sql.Conn, cfg config.AffiliateConfig, paymentIntentID string, since, now time.Time) (retry bool, err error) {
	var account, referrer string
	var amount int64
	err = conn.QueryRowContext(ctx, buyerGiftTopupSQL, paymentIntentID, since.Format(affiliateSinceLayout)).Scan(&account, &referrer, &amount)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("buyer gift: load top-up: %w", err)
	}
	// Only the first top-up counts, and not one whose promo code is in play: the
	// two are never stacked. A payment for an Unlimited period is no top-up.
	if first, err := firstCardTopupQ(ctx, conn, account); err != nil || first != paymentIntentID {
		return false, err
	}
	if reseller, err := isResellerAccountTx(ctx, conn, account); err != nil || reseller {
		return false, err
	}
	gift := min(mulDivInt64(amount, cfg.BuyerCardTopupBps, 10_000), cfg.BuyerTopupBonusCap)
	if gift <= 0 {
		return false, nil
	}
	if bal, err := prepaidBalance(ctx, conn, account); err != nil || bal.StripeBlocked() {
		return err == nil, err
	}
	if reason, err := checkSelfReferralTx(ctx, conn, referrer, account); err != nil {
		return false, err
	} else if reason != "" {
		return false, blockAttributionTx(ctx, conn, account, reason)
	}
	payer, err := buyerGiftPayerQ(ctx, conn, account, referrer, now)
	if err != nil || payer.unknown || payer.refused {
		return payer.unknown, err
	}
	meta, _ := json.Marshal(map[string]any{"affiliate_gift": "topup", "payment_intent_id": paymentIntentID})
	// The key of the crypto first-deposit bonus, so an account gets one of them.
	added, err := grantPromoCreditsTx(ctx, conn, account, "referral_first_deposit", gift, "ref_first_deposit:"+account, string(meta), now)
	if err != nil || !added {
		return false, err
	}
	if _, err := conn.ExecContext(ctx, `UPDATE affiliate_attributions SET first_deposit_bonus_granted = 1 WHERE referred_account_id = ?`, account); err != nil {
		return false, fmt.Errorf("buyer gift: mark given: %w", err)
	}
	return false, insertBuyerGiftTx(ctx, conn, account, gift, cfg.BuyerCardTopupBps, paymentIntentID, payer.sharedRef, now)
}

func firstCardTopupQ(ctx context.Context, q allowanceDB, accountID string) (string, error) {
	var first string
	if err := q.QueryRowContext(ctx, firstCardTopupSQL, accountID).Scan(&first); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("buyer gift: first top-up: %w", err)
	}
	return first, nil
}

const (
	// A payer that several people can share, such as an exchange, or that is not
	// known at all, brings at most this many gifts to the buyers of one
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
        UNION SELECT f.account_id FROM mine CROSS JOIN pass_subscription_invoices f ON f.card_fingerprint = mine.k AND f.card_fingerprint <> ''
        UNION SELECT w.account_id FROM mine CROSS JOIN account_payer_wallets w ON w.wallet_key = mine.k
        UNION SELECT w.account_id FROM mine CROSS JOIN account_payout_wallets w ON lower(w.wallet_address) = mine.k
        UNION SELECT w.account_id FROM mine CROSS JOIN account_wallet_links w ON lower(w.wallet_key) = mine.k
        UNION SELECT b.account_id FROM account_github_links a CROSS JOIN account_github_links b ON b.github_user_id = a.github_user_id WHERE a.account_id = ?1 AND a.github_user_id > 0
        UNION SELECT b.account_id FROM account_google_links a CROSS JOIN account_google_links b ON b.google_user_id = a.google_user_id WHERE a.account_id = ?1 AND a.google_user_id <> ''
        UNION SELECT pp.account_id FROM mine CROSS JOIN prepaid_payments pp ON lower(pp.payer) = mine.k
               WHERE pp.nonce NOT LIKE 'tx:base_hd:%' AND pp.nonce NOT LIKE 'tx:tron_trc20:%')`

const buyerGiftPayerReusedSQL = `
SELECT EXISTS(` + buyerGiftPayerOthersCTE + `
    SELECT 1 FROM others CROSS JOIN affiliate_buyer_gifts g ON g.account_id = others.account_id
     WHERE others.account_id <> ?1)`

const buyerGiftPayerReusedEarlierSQL = `
SELECT EXISTS(` + buyerGiftPayerOthersCTE + `
    SELECT 1 FROM others CROSS JOIN affiliate_buyer_gifts g ON g.account_id = others.account_id
     WHERE others.account_id <> ?1
       AND (g.granted_at_utc < ?3 OR (g.granted_at_utc = ?3 AND g.account_id < ?1)))`

const buyerGiftPayerReusedLaterSQL = `
` + buyerGiftPayerOthersCTE + `
SELECT DISTINCT g.account_id, g.credits - g.taken_credits - g.collected_credits
  FROM others CROSS JOIN affiliate_buyer_gifts g ON g.account_id = others.account_id
 WHERE others.account_id <> ?1
   AND g.status = 'granted'
   AND (g.granted_at_utc > ?3 OR (g.granted_at_utc = ?3 AND g.account_id > ?1))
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

func passCardFingerprintsQ(ctx context.Context, q allowanceDB, accountID string) ([]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT DISTINCT card_fingerprint FROM pass_subscription_invoices WHERE account_id = ? AND card_fingerprint <> ''`, accountID)
	if err != nil {
		return nil, fmt.Errorf("buyer gift: pass cards: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var fp string
		if err := rows.Scan(&fp); err != nil {
			return nil, fmt.Errorf("buyer gift: scan pass card: %w", err)
		}
		out = append(out, fp)
	}
	return out, rows.Err()
}

func buyerGiftPayerKeysQ(ctx context.Context, q allowanceDB, accountID string) (string, bool, error) {
	known, err := accountCardFingerprintsTx(ctx, q, accountID)
	if err != nil {
		return "", false, err
	}
	wallets, err := accountVerifiedWalletsTx(ctx, q, accountID)
	if err != nil {
		return "", false, err
	}
	// The card of a Malibu Pass is kept apart and pays for no top-up. The invoices
	// keep every account a card paid for.
	passCards, err := passCardFingerprintsQ(ctx, q, accountID)
	if err != nil {
		return "", false, err
	}
	keys := append(make([]string, 0, len(known)+len(wallets)+len(passCards)), passCards...)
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

// buyerGiftPayerQ checks who paid. A card, Alipay or WeChat Pay account, wallet, or
// GitHub or Google sign-in brings the gift to one account only. The sender of a
// deposit to a personal address can be an exchange that many buyers use, so those
// are only limited.
func buyerGiftPayerQ(ctx context.Context, q allowanceDB, accountID, referrerID string, now time.Time) (buyerGiftPayer, error) {
	var out buyerGiftPayer
	list, hasCard, err := buyerGiftPayerKeysQ(ctx, q, accountID)
	if err != nil {
		return out, err
	}
	if out.refused, err = hasRow(ctx, q, "buyer gift payer", buyerGiftPayerReusedSQL, accountID, list); err != nil || out.refused {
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
	var sharedRefs []string
	unnamed, err := hasRow(ctx, q, "buyer gift unnamed payer", buyerGiftUnnamedPayerSQL, accountID, hasCard)
	if err != nil {
		return out, err
	}
	if unnamed {
		sharedRefs = append(sharedRefs, buyerGiftUnknownPayer)
	}
	rows, err := q.QueryContext(ctx, buyerGiftSharedPayersSQL, accountID)
	if err != nil {
		return out, fmt.Errorf("buyer gift: shared payer: %w", err)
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
 WHERE g.payer_ref = ?1 AND g.payer_ref <> '' AND g.granted_at_utc >= ?2 AND aa.referrer_account_id = ?3 AND g.account_id <> ?4`,
			ref, since, referrerID, accountID).Scan(&n); err != nil {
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

// laterPromoCreditSQL is the promo credit given after the gift of account ?1, less
// what refunds and disputes took back of it.
const laterPromoCreditSQL = `
WITH gift(id) AS (SELECT id FROM promo_credit_events WHERE idempotency_key = 'ref_first_deposit:' || ?1)
SELECT COALESCE((SELECT SUM(e.amount_credits) FROM promo_credit_events e WHERE e.account_id = ?1 AND e.id > (SELECT id FROM gift)), 0)
     - COALESCE((SELECT SUM(c.clawed_back_promo_credits) FROM promo_credit_clawbacks c
                   JOIN promo_credit_events e ON e.idempotency_key = 'promo_stripe_payg:' || c.payment_intent_id
                  WHERE c.account_id = ?1 AND e.id > (SELECT id FROM gift)), 0)`

// unspentBuyerGiftQ gives the part of a gift that is not spent yet. Credit is
// spent in the order it was given, so what came after the gift is not part of it.
func unspentBuyerGiftQ(ctx context.Context, q allowanceDB, accountID string, kept int64) (int64, error) {
	bal, err := promoBalance(ctx, q, accountID)
	if err != nil {
		return 0, err
	}
	var later int64
	if err := q.QueryRowContext(ctx, laterPromoCreditSQL, accountID).Scan(&later); err != nil {
		return 0, fmt.Errorf("buyer gift: later promo credit: %w", err)
	}
	return max(min(kept, bal.Available()-max(later, 0)), 0), nil
}

func reclaimOneBuyerGiftTx(ctx context.Context, conn *sql.Conn, accountID string, kept int64) error {
	take, err := unspentBuyerGiftQ(ctx, conn, accountID, kept)
	if err != nil {
		return err
	}
	if take > 0 {
		res, err := conn.ExecContext(ctx, `UPDATE promo_credit_balances SET granted_credits = granted_credits - ? WHERE account_id = ? AND granted_credits - spent_credits >= ?`, take, accountID, take)
		if err != nil {
			return fmt.Errorf("buyer gift: reclaim duplicate promo: %w", err)
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return fmt.Errorf("buyer gift: reclaim duplicate promo rows=%d: %w", n, errors.Join(err, ErrPrepaidInvalid))
		}
	}
	return blockBuyerGiftTx(ctx, conn, accountID, take)
}

// reclaimDuplicateBuyerGiftsTx runs whenever a card, wallet or sign-in of an account
// becomes known. Accounts that share one are one person, who keeps the earliest gift
// only. The unspent credit of the others is taken back.
func reclaimDuplicateBuyerGiftsTx(ctx context.Context, conn *sql.Conn, accountID string) error {
	var granted string
	var kept int64
	var active bool
	err := conn.QueryRowContext(ctx, `
SELECT credits - taken_credits - collected_credits, granted_at_utc, status = 'granted' FROM affiliate_buyer_gifts WHERE account_id = ?`, accountID).Scan(&kept, &granted, &active)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("buyer gift: load for dedupe: %w", err)
	}
	list, _, err := buyerGiftPayerKeysQ(ctx, conn, accountID)
	if err != nil {
		return err
	}
	if active {
		if reused, err := hasRow(ctx, conn, "buyer gift payer reused earlier", buyerGiftPayerReusedEarlierSQL, accountID, list, granted); err != nil {
			return err
		} else if reused {
			return reclaimOneBuyerGiftTx(ctx, conn, accountID, kept)
		}
	}
	rows, err := conn.QueryContext(ctx, buyerGiftPayerReusedLaterSQL, accountID, list, granted)
	if err != nil {
		return fmt.Errorf("buyer gift: list later duplicates: %w", err)
	}
	type later struct {
		account string
		kept    int64
	}
	var dupes []later
	for rows.Next() {
		var d later
		if err := rows.Scan(&d.account, &d.kept); err != nil {
			_ = rows.Close()
			return err
		}
		dupes = append(dupes, d)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return fmt.Errorf("buyer gift: iterate later duplicates: %w", err)
	}
	for _, d := range dupes {
		if err := reclaimOneBuyerGiftTx(ctx, conn, d.account, d.kept); err != nil {
			return err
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
		return reconcileAccountSelfReferralsTx(ctx, conn, accountID)
	})
}

const buyerGiftReturnsSQL = `
SELECT g.rowid, g.account_id, g.status = 'blocked', g.credits, g.rate_bps, g.taken_credits, g.collected_credits, g.returned_credits, g.returned_final,
       COALESCE(pay.credited_credits - pay.clawback_offset_credits, 0), COALESCE(pay.refunded_credits, 0),
       EXISTS (SELECT 1 FROM prepaid_stripe_disputes d WHERE d.account_id = g.account_id AND g.payment_intent_id <> '' AND d.payment_intent_id = g.payment_intent_id AND d.status = 'open'),
       EXISTS (SELECT 1 FROM prepaid_stripe_disputes d WHERE d.account_id = g.account_id AND g.payment_intent_id <> '' AND d.payment_intent_id = g.payment_intent_id AND d.status = 'lost')
  FROM affiliate_buyer_gifts g
  LEFT JOIN prepaid_stripe_payments pay ON g.payment_intent_id <> '' AND pay.payment_intent_id = g.payment_intent_id
 WHERE g.rowid > ?
 ORDER BY g.rowid LIMIT ?`

// returnBuyerGiftsTx moves each gift to what its top-up still earns. Unused credit
// is removed. Used credit is charged to the paid balance and then owed, once the
// refund or lost dispute is final. A won dispute gives the gift back. A blocked
// gift lost its unused credit when it was blocked, so only its used credit is
// still settled. It checks the next batch of gifts.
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
		account                  string
		taken, collected, target int64
		final, blocked           bool
	}
	var changes []change
	var last int64
	n := 0
	for rows.Next() {
		var c change
		var credits, bps, returned, paid, refunded int64
		var wasFinal, open, lost bool
		if err := rows.Scan(&last, &c.account, &c.blocked, &credits, &bps, &c.taken, &c.collected, &returned, &wasFinal, &paid, &refunded, &open, &lost); err != nil {
			_ = rows.Close()
			return err
		}
		n++
		c.final = !open
		switch {
		case open || lost:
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
			if used := due - take; used > 0 && c.final {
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
 WHERE account_id = ?`, c.taken, c.collected, recordedTarget, recordedFinal, now.UTC().Format(unlimTSFmt), c.account); err != nil {
			return fmt.Errorf("buyer gift: record return: %w", err)
		}
	}
	return nil
}

// blockBuyerGiftTx ends the gift of a blocked referral and notes the unused credit
// that was removed, so a later refund settles only what was used.
func blockBuyerGiftTx(ctx context.Context, conn *sql.Conn, accountID string, removed int64) error {
	if _, err := conn.ExecContext(ctx, `
UPDATE affiliate_buyer_gifts
   SET status = 'blocked', taken_credits = taken_credits + MIN(?1, credits - taken_credits - collected_credits)
 WHERE account_id = ?2`, removed, accountID); err != nil {
		return fmt.Errorf("buyer gift: block: %w", err)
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

// BuyerGiftsFor returns the gift an account got and what it can still get.
func (s *Store) BuyerGiftsFor(ctx context.Context, accountID string, now time.Time) (BuyerGiftSummary, error) {
	if accountID = strings.TrimSpace(accountID); accountID == "" {
		return BuyerGiftSummary{}, ErrPrepaidInvalid
	}
	return loadBuyerGiftSummary(ctx, s.db, s.AffiliateConfig(), accountID, utcNow(now))
}

func loadBuyerGiftSummary(ctx context.Context, q allowanceDB, cfg config.AffiliateConfig, accountID string, now time.Time) (BuyerGiftSummary, error) {
	var out BuyerGiftSummary
	var g BuyerGift
	var collected int64
	var active bool
	err := q.QueryRowContext(ctx, `
SELECT credits, taken_credits, collected_credits, status = 'granted' AND returned_credits < credits, granted_at_utc FROM affiliate_buyer_gifts WHERE account_id = ?`, accountID).
		Scan(&g.Credits, &g.TakenCredits, &collected, &active, &g.GrantedAtUTC)
	if err == nil {
		// What was not taken back from a returned or blocked gift was used.
		g.UsedCredits = g.Credits - g.TakenCredits - collected
		if active {
			unspent, err := unspentBuyerGiftQ(ctx, q, accountID, g.UsedCredits)
			if err != nil {
				return out, err
			}
			g.UsedCredits -= unspent
		}
		out.Gift = &g
		return out, nil // given once
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return out, fmt.Errorf("buyer gift: summary: %w", err)
	}
	if !cfg.Enabled {
		return out, nil
	}
	var referrer, blocked, attributed string
	var given bool
	err = q.QueryRowContext(ctx, `
SELECT referrer_account_id, blocked_reason, attributed_at_utc, first_deposit_bonus_granted FROM affiliate_attributions WHERE referred_account_id = ?`, accountID).
		Scan(&referrer, &blocked, &attributed, &given)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && (given || (blocked != "" && blocked != affiliateBlockedReferrerClosed))) {
		return out, nil
	}
	if err != nil {
		return out, fmt.Errorf("buyer gift: attribution: %w", err)
	}
	if newTerms, _, err := affiliateNewTermsTx(ctx, q, cfg, referrer, accountID, attributed, now.UTC()); err != nil || !newTerms {
		return out, err
	}
	// Offer only what the next top-up would really bring.
	if bal, err := prepaidBalance(ctx, q, accountID); err != nil || bal.StripeBlocked() {
		return out, err
	}
	if reseller, err := isResellerAccountTx(ctx, q, accountID); err != nil || reseller {
		return out, err
	}
	if reason, err := checkSelfReferralTx(ctx, q, referrer, accountID); err != nil || reason != "" {
		return out, err
	}
	offer := BuyerGiftOffer{MaxCredits: cfg.BuyerTopupBonusCap}
	if offer.CryptoBps, offer.CardBps, err = topupGiftRatesQ(ctx, q, cfg, accountID); err != nil {
		return out, err
	}
	if offer.MaxCredits <= 0 || offer.CryptoBps+offer.CardBps <= 0 {
		return out, nil
	}
	if offer.CryptoBps > 0 {
		if offer.CryptoLocked, err = cryptoGiftLockQ(ctx, q, accountID, now); err != nil {
			return out, err
		}
		if offer.CryptoLocked != "" {
			offer.CryptoLockedBps, offer.CryptoBps = offer.CryptoBps, 0
		}
	}
	if payer, err := buyerGiftPayerQ(ctx, q, accountID, referrer, now.UTC()); err != nil || payer.refused {
		return out, err
	}
	out.Offer = &offer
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
