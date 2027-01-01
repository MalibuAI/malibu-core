package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Account closures (SPEC-005 §2.1i). A closure is the permanent counterpart
// of a freeze: the account can never spend or pay by card again.
// Contact, card and identity data is erased. Payment, usage and ledger rows
// stay, and so do the card fingerprints that stop repeat trials.

const (
	// Closure blockers: reasons the account cannot be closed yet.
	ClosureBlockerUnderReview       = "account_under_review"
	ClosureBlockerAffiliateEarnings = "affiliate_earnings_unpaid"
	ClosureBlockerSellerEarnings    = "seller_earnings_unpaid"
	ClosureBlockerPartner           = "partner_account"

	// affiliateBlockedReferrerClosed ends the commission of a closed referrer.
	// The referred customer keeps the first-deposit bonus.
	affiliateBlockedReferrerClosed = "referrer_closed"

	accountClosureRetryBase = time.Minute
	accountClosureRetryMax  = 6 * time.Hour
)

// The last trigger covers every writer of the card columns: a payment webhook
// that arrives after the closure must not store the card again.
// ensureAccountClosureLateWriteTriggers does the same for the other tables.
const accountClosureSchema = `
CREATE TABLE IF NOT EXISTS account_closures (
    account_id TEXT PRIMARY KEY CHECK(account_id <> ''),
    closed_at_utc TEXT NOT NULL CHECK(closed_at_utc <> ''),
    erased_at_utc TEXT NOT NULL DEFAULT '',
    stripe_done_at_utc TEXT NOT NULL DEFAULT '',
    attempts INTEGER NOT NULL DEFAULT 0 CHECK(attempts >= 0),
    next_attempt_at_ms INTEGER NOT NULL DEFAULT 0,
    last_error TEXT NOT NULL DEFAULT '',
    owned_provider INTEGER NOT NULL DEFAULT 0 CHECK(owned_provider IN (0, 1))
);
CREATE INDEX IF NOT EXISTS idx_account_closures_open ON account_closures(next_attempt_at_ms) WHERE erased_at_utc = '' OR stripe_done_at_utc = '' OR last_error <> '';
CREATE TABLE IF NOT EXISTS account_closure_self_dealing (
    role TEXT NOT NULL CHECK(role IN ('seller', 'partner')),
    payee_account_id TEXT NOT NULL,
    closed_account_id TEXT NOT NULL,
    PRIMARY KEY (role, payee_account_id, closed_account_id)
) WITHOUT ROWID;
CREATE TRIGGER IF NOT EXISTS account_closures_no_delete
BEFORE DELETE ON account_closures BEGIN SELECT RAISE(ABORT, 'account_closures rows are permanent'); END;
CREATE TRIGGER IF NOT EXISTS account_closures_permanent
BEFORE UPDATE ON account_closures
WHEN NEW.account_id <> OLD.account_id OR NEW.closed_at_utc <> OLD.closed_at_utc
  OR (OLD.erased_at_utc <> '' AND NEW.erased_at_utc <> OLD.erased_at_utc)
  OR (OLD.stripe_done_at_utc <> '' AND NEW.stripe_done_at_utc <> OLD.stripe_done_at_utc)
  OR (OLD.owned_provider = 1 AND NEW.owned_provider <> 1)
BEGIN SELECT RAISE(ABORT, 'account_closures cannot be reopened'); END;
CREATE TRIGGER IF NOT EXISTS account_closures_no_saved_card
AFTER UPDATE ON prepaid_stripe_customers
WHEN (NEW.default_payment_method_id <> '' OR NEW.card_brand <> '' OR NEW.card_last4 <> '')
  AND EXISTS (SELECT 1 FROM account_closures WHERE account_id = NEW.account_id AND erased_at_utc <> '')
BEGIN
    UPDATE prepaid_stripe_customers SET default_payment_method_id = '', card_brand = '', card_last4 = '' WHERE account_id = NEW.account_id;
END;
CREATE TRIGGER IF NOT EXISTS account_closures_no_saved_card_insert
AFTER INSERT ON prepaid_stripe_customers
WHEN (NEW.default_payment_method_id <> '' OR NEW.card_brand <> '' OR NEW.card_last4 <> '')
  AND EXISTS (SELECT 1 FROM account_closures WHERE account_id = NEW.account_id AND erased_at_utc <> '')
BEGIN
    UPDATE prepaid_stripe_customers SET default_payment_method_id = '', card_brand = '', card_last4 = '' WHERE account_id = NEW.account_id;
END;
`

// closureErasedTables hold rows that name the account's owner, by the column
// with the account ID. They are emptied at the erasure and stay empty: a
// request that was in flight then must not name the person again.
var closureErasedTables = [][2]string{
	{"account_github_links", "account_id"},
	{"account_github_ages", "account_id"},
	{"account_google_links", "account_id"},
	{"account_wallet_links", "account_id"},
	{"affiliate_profiles", "account_id"},
	{"affiliate_code_aliases", "account_id"},
	{"partner_applications", "account_id"},
	{"account_payout_wallets", "account_id"},
	{"seller_payout_wallets", "seller_account_id"},
	{"seller_payout_wallet_history", "seller_account_id"},
	{"ad_checkout_attributions", "account_id"},
	{"prepaid_balance_alerts", "account_id"},
	{"prepaid_key_spend_alerts", "account_id"},
	{"account_payout_wallet_nonces", "account_id"},
	{"pass_waitlist", "account_id"},
	{"pass_waitlist_notices", "account_id"},
}

// allowanceGrantClosureTriggers keep allowance_grants append-only, except that
// the GitHub user ID of a closed account's grants becomes 0, also in a grant
// written after the erasure. The first statement drops the guard that had no
// exception.
const allowanceGrantClosureTriggers = `
DROP TRIGGER IF EXISTS allowance_grants_append_only_update;
CREATE TRIGGER IF NOT EXISTS allowance_grants_update_guard
BEFORE UPDATE ON allowance_grants
WHEN NEW.github_user_id <> 0 OR NEW.account_id <> OLD.account_id OR NEW.day <> OLD.day
  OR NEW.stake_units <> OLD.stake_units OR NEW.raw_credits <> OLD.raw_credits
  OR NEW.granted_credits <> OLD.granted_credits OR NEW.created_at_utc <> OLD.created_at_utc
  OR NOT EXISTS (SELECT 1 FROM account_closures WHERE account_id = OLD.account_id)
BEGIN SELECT RAISE(ABORT, 'allowance_grants is append-only'); END;
CREATE TRIGGER IF NOT EXISTS account_closures_no_allowance_identity
AFTER INSERT ON allowance_grants
WHEN NEW.github_user_id <> 0 AND EXISTS (SELECT 1 FROM account_closures WHERE account_id = NEW.account_id AND erased_at_utc <> '')
BEGIN UPDATE allowance_grants SET github_user_id = 0 WHERE account_id = NEW.account_id AND day = NEW.day; END;
`

// closureClearedColumnTriggers do the same as the erasure of closureEraseSQL
// for the rows that stay: a spend-alert webhook or an ad conversion that a
// request in flight still wrote.
const closureClearedColumnTriggers = `
CREATE TRIGGER IF NOT EXISTS account_closures_no_spend_webhook_insert
AFTER INSERT ON prepaid_key_budgets
WHEN (NEW.spend_alert_webhook_url <> '' OR NEW.spend_alert_signing_secret <> '')
  AND EXISTS (SELECT 1 FROM account_closures WHERE account_id = NEW.account_id AND erased_at_utc <> '')
BEGIN UPDATE prepaid_key_budgets SET spend_alert_webhook_url = '', spend_alert_signing_secret = '', spend_alert_thresholds_json = '[]' WHERE account_id = NEW.account_id AND key_id = NEW.key_id; END;
CREATE TRIGGER IF NOT EXISTS account_closures_no_spend_webhook_update
AFTER UPDATE ON prepaid_key_budgets
WHEN (NEW.spend_alert_webhook_url <> '' OR NEW.spend_alert_signing_secret <> '')
  AND EXISTS (SELECT 1 FROM account_closures WHERE account_id = NEW.account_id AND erased_at_utc <> '')
BEGIN UPDATE prepaid_key_budgets SET spend_alert_webhook_url = '', spend_alert_signing_secret = '', spend_alert_thresholds_json = '[]' WHERE account_id = NEW.account_id AND key_id = NEW.key_id; END;
CREATE TRIGGER IF NOT EXISTS account_closures_no_ad_conversion
AFTER INSERT ON ad_conversion_outbox
WHEN EXISTS (SELECT 1 FROM account_closures WHERE account_id = NEW.account_id AND erased_at_utc <> '')
BEGIN UPDATE ad_conversion_outbox SET payload_json = '{}', status = 'dead' WHERE id = NEW.id; END;
`

// ensureAccountClosureLateWriteTriggers runs once every table these triggers
// watch exists.
func (s *Store) ensureAccountClosureLateWriteTriggers(ctx context.Context) error {
	var b strings.Builder
	for _, t := range closureErasedTables {
		fmt.Fprintf(&b, `
CREATE TRIGGER IF NOT EXISTS account_closures_no_%[1]s
AFTER INSERT ON %[1]s
WHEN EXISTS (SELECT 1 FROM account_closures WHERE account_id = NEW.%[2]s AND erased_at_utc <> '')
BEGIN DELETE FROM %[1]s WHERE %[2]s = NEW.%[2]s; END;`, t[0], t[1])
	}
	b.WriteString(closureClearedColumnTriggers)
	b.WriteString(allowanceGrantClosureTriggers)
	b.WriteString(`
CREATE INDEX IF NOT EXISTS idx_ad_conversion_outbox_account ON ad_conversion_outbox(account_id);
CREATE INDEX IF NOT EXISTS idx_card_topup_res_pm ON card_topup_reservations(account_id) WHERE payment_method_id <> '';
`)
	if _, err := s.db.ExecContext(ctx, b.String()); err != nil {
		return fmt.Errorf("account closure triggers: %w", err)
	}
	return nil
}

// AccountClosure is the state of a closed account.
type AccountClosure struct {
	AccountID   string
	ClosedAtUTC string
	// Erased reports that contact, card and identity data is gone here.
	Erased bool
	// StripeDone reports that the Stripe customers are deleted.
	StripeDone bool
	// RecordsHeld reports an open card dispute, which defers the erasure.
	RecordsHeld bool
	Attempts    int
}

// AccountClosurePreview is what closing the account would end.
type AccountClosurePreview struct {
	Closed             bool
	UnspentPaidCredits int64
	// UnspentCryptoCredits is the part of UnspentPaidCredits that came from
	// crypto deposits, some of which older Terms let the buyer withdraw.
	UnspentCryptoCredits   int64
	PromoCredits           int64
	AffiliateUnpaidCredits int64
	SellerUnpaidCredits    int64
	// ClawbackOwedCredits is what the account owes after refunds or disputes.
	ClawbackOwedCredits int64
	// PlanActive reports a live card subscription, or a plan period paid from
	// the balance; PlanEndsMs is the end of the paid time.
	PlanActive  bool
	PlanEndsMs  int64
	OpenDispute bool
	Blockers    []string
}

func (s *Store) ensureAccountClosureTables(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, accountClosureSchema); err != nil {
		return fmt.Errorf("account closure schema: %w", err)
	}
	return nil
}

func accountClosedQ(ctx context.Context, q allowanceDB, accountID string) (bool, error) {
	return hasRow(ctx, q, "account closure lookup", `SELECT EXISTS(SELECT 1 FROM account_closures WHERE account_id = ?)`, accountID)
}

func openCardDisputeQ(ctx context.Context, q allowanceDB, accountID string) (bool, error) {
	return hasRow(ctx, q, "account closure dispute", `SELECT EXISTS(SELECT 1 FROM prepaid_stripe_disputes WHERE account_id = ? AND status = 'open')`, accountID)
}

// AccountClosureBlockedError is returned by CloseAccount when an account that
// is not yet closed has one or more active closure blockers.
type AccountClosureBlockedError struct {
	Blockers []string
}

func (e *AccountClosureBlockedError) Error() string {
	return "account closure blocked: " + strings.Join(e.Blockers, ", ")
}

// CloseAccountOptions configures CloseAccount.
type CloseAccountOptions struct {
	// WaiveReferralEarnings allows closing an account with unpaid affiliate
	// earnings when the operator explicitly recorded the waiver.
	WaiveReferralEarnings bool
	// MaxWaivedReferralCredits bounds the unpaid affiliate earnings that
	// WaiveReferralEarnings may waive so commissions accrued after preview
	// are rejected instead of silently waived.
	MaxWaivedReferralCredits *int64
	// WholesaleAccount reports that gateway policy currently marks this
	// account as a wholesale partner even without a row in partners.
	WholesaleAccount bool
}

func accountClosureBlockersTx(ctx context.Context, conn *sql.Conn, accountID string, now time.Time) (affiliateUnpaid, sellerUnpaid int64, blockers []string, err error) {
	if err = conn.QueryRowContext(ctx, `
SELECT COALESCE((SELECT SUM(commission_credits - settled_credits) FROM affiliate_ledger
                  WHERE referrer_account_id = ?1 AND status IN ('pending', 'available')), 0)
     + COALESCE((SELECT SUM(commission_credits - settled_credits) FROM affiliate_commission_ledger
                  WHERE referrer_account_id = ?1 AND status IN ('pending', 'available')), 0)`, accountID).Scan(&affiliateUnpaid); err != nil {
		return 0, 0, nil, fmt.Errorf("account closure: affiliate balance: %w", err)
	}
	seller, err := sellerBalancesFullTx(ctx, conn, accountID, now)
	if err != nil {
		return 0, 0, nil, err
	}
	sellerUnpaid = seller.Pending + seller.Available + seller.InFlight
	frozen, err := hasRow(ctx, conn, "account closure freeze", `SELECT EXISTS(SELECT 1 FROM account_freezes WHERE account_id = ? AND released_at_utc = '')`, accountID)
	if err != nil {
		return 0, 0, nil, err
	}
	if frozen {
		blockers = append(blockers, ClosureBlockerUnderReview)
	}
	if affiliateUnpaid > 0 {
		blockers = append(blockers, ClosureBlockerAffiliateEarnings)
	}
	if sellerUnpaid > 0 {
		blockers = append(blockers, ClosureBlockerSellerEarnings)
	}
	partner, err := hasRow(ctx, conn, "account closure partner", `SELECT EXISTS(SELECT 1 FROM partners WHERE account_id = ?)`, accountID)
	if err != nil {
		return 0, 0, nil, err
	}
	if partner {
		blockers = append(blockers, ClosureBlockerPartner)
	}
	return affiliateUnpaid, sellerUnpaid, blockers, nil
}

// PreviewAccountClosure reads what closing the account would end and what
// stands in the way. It changes nothing.
func (s *Store) PreviewAccountClosure(ctx context.Context, accountID string, now time.Time) (AccountClosurePreview, error) {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return AccountClosurePreview{}, ErrPrepaidInvalid
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return AccountClosurePreview{}, err
	}
	defer func() { _ = conn.Close() }()

	var out AccountClosurePreview
	if out.Closed, err = accountClosedQ(ctx, conn, accountID); err != nil {
		return AccountClosurePreview{}, err
	}
	bal, err := prepaidBalance(ctx, conn, accountID)
	if err != nil {
		return AccountClosurePreview{}, fmt.Errorf("account closure: balance: %w", err)
	}
	out.UnspentPaidCredits, out.PromoCredits = bal.RawUSDCAvailable(), bal.PromoAvailable()
	headroom, err := readCryptoHeadroomTx(ctx, conn, accountID, bal)
	if err != nil {
		return AccountClosurePreview{}, err
	}
	out.UnspentCryptoCredits = min(headroom, out.UnspentPaidCredits)
	if err := conn.QueryRowContext(ctx, `
SELECT COALESCE(SUM(clawback_owed_credits), 0) FROM prepaid_stripe_customers WHERE account_id = ?`, accountID).Scan(&out.ClawbackOwedCredits); err != nil {
		return AccountClosurePreview{}, fmt.Errorf("account closure: amount owed: %w", err)
	}

	out.AffiliateUnpaidCredits, out.SellerUnpaidCredits, out.Blockers, err = accountClosureBlockersTx(ctx, conn, accountID, now)
	if err != nil {
		return AccountClosurePreview{}, err
	}

	err = conn.QueryRowContext(ctx, `
SELECT current_period_end_ms FROM unlimited_subscriptions
 WHERE account_id = ? AND status IN (`+unlimitedLiveStatusSQL+`) ORDER BY id DESC LIMIT 1`, accountID).Scan(&out.PlanEndsMs)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return AccountClosurePreview{}, fmt.Errorf("account closure: subscription: %w", err)
	}
	out.PlanActive = err == nil
	_, _, paidThroughMs, err := currentUnlimitedPeriodTx(ctx, conn, accountID, now.UnixMilli())
	if err != nil {
		return AccountClosurePreview{}, err
	}
	if paidThroughMs > now.UnixMilli() {
		out.PlanActive, out.PlanEndsMs = true, max(out.PlanEndsMs, paidThroughMs)
	}
	var tierEndsUTC string
	err = conn.QueryRowContext(ctx, `SELECT expires_at_utc FROM plan_subscriptions WHERE account_id = ? AND status = 'active'`, accountID).Scan(&tierEndsUTC)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return AccountClosurePreview{}, fmt.Errorf("account closure: plan: %w", err)
	}
	if ends, perr := time.Parse(time.RFC3339Nano, tierEndsUTC); perr == nil && ends.After(now) {
		out.PlanActive, out.PlanEndsMs = true, max(out.PlanEndsMs, ends.UnixMilli())
	}
	if out.OpenDispute, err = openCardDisputeQ(ctx, conn, accountID); err != nil {
		return AccountClosurePreview{}, err
	}
	return out, nil
}

// CloseAccount closes the account for good and stops its renewals. It is
// idempotent and refuses to close an account that still has active blockers.
// The caller then runs EraseClosedAccount and the Stripe steps;
// DueAccountClosures finds closures where either is still missing.
func (s *Store) CloseAccount(ctx context.Context, accountID string, now time.Time) (AccountClosure, error) {
	return s.CloseAccountWithOptions(ctx, accountID, now, CloseAccountOptions{})
}

// CloseAccountWithOptions closes the account for good after re-checking
// blockers atomically inside the write transaction. Already-closed accounts
// bypass blocker checks so retries and post-restore replays remain idempotent.
func (s *Store) CloseAccountWithOptions(ctx context.Context, accountID string, now time.Time, opts CloseAccountOptions) (AccountClosure, error) {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return AccountClosure{}, ErrPrepaidInvalid
	}
	stamp := now.UTC().Format(time.RFC3339Nano)
	var out AccountClosure
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		closed, err := accountClosedQ(ctx, conn, accountID)
		if err != nil {
			return err
		}
		if !closed {
			affiliateUnpaid, _, blockers, err := accountClosureBlockersTx(ctx, conn, accountID, now)
			if err != nil {
				return err
			}
			if opts.WholesaleAccount && !slices.Contains(blockers, ClosureBlockerPartner) {
				blockers = append(blockers, ClosureBlockerPartner)
			}
			if opts.WaiveReferralEarnings && (opts.MaxWaivedReferralCredits == nil || affiliateUnpaid <= *opts.MaxWaivedReferralCredits) {
				blockers = slices.DeleteFunc(blockers, func(b string) bool { return b == ClosureBlockerAffiliateEarnings })
			}
			if len(blockers) > 0 {
				return &AccountClosureBlockedError{Blockers: blockers}
			}
		}
		if err := txExec(ctx, conn, "close account", `
INSERT INTO account_closures (account_id, closed_at_utc) VALUES (?, ?) ON CONFLICT(account_id) DO NOTHING`, accountID, stamp); err != nil {
			return err
		}
		if err := txExec(ctx, conn, "close auto-recharge", `
UPDATE prepaid_stripe_auto_recharge SET enabled = 0, updated_at_utc = ? WHERE account_id = ? AND enabled = 1`, stamp, accountID); err != nil {
			return err
		}
		if err := txExec(ctx, conn, "close plan renewal", `
UPDATE plan_subscriptions SET auto_renew = 0, updated_at_utc = ? WHERE account_id = ? AND auto_renew = 1`, stamp, accountID); err != nil {
			return err
		}
		// Referred spend must not earn a commission nobody can collect.
		if err := txExec(ctx, conn, "close referrals", `
UPDATE affiliate_attributions SET blocked_reason = ? WHERE referrer_account_id = ? AND blocked_reason = ''`, affiliateBlockedReferrerClosed, accountID); err != nil {
			return err
		}
		out, err = accountClosureQ(ctx, conn, accountID)
		return err
	})
	return out, err
}

func accountClosureQ(ctx context.Context, q allowanceDB, accountID string) (AccountClosure, error) {
	out := AccountClosure{AccountID: accountID}
	if err := q.QueryRowContext(ctx, `
SELECT closed_at_utc, erased_at_utc <> '', stripe_done_at_utc <> '', attempts FROM account_closures WHERE account_id = ?`, accountID).
		Scan(&out.ClosedAtUTC, &out.Erased, &out.StripeDone, &out.Attempts); err != nil {
		return AccountClosure{}, fmt.Errorf("account closure: load: %w", err)
	}
	if out.Erased {
		return out, nil
	}
	var err error
	out.RecordsHeld, err = openCardDisputeQ(ctx, q, accountID)
	return out, err
}

// closureEraseSQL clears the closed account's contact, card and marketing
// data, next to closureErasedTables. Each statement takes the account ID as its
// only argument.
var closureEraseSQL = []string{
	`UPDATE prepaid_key_budgets SET spend_alert_webhook_url = '', spend_alert_signing_secret = '', spend_alert_thresholds_json = '[]' WHERE account_id = ?`,
	`UPDATE ad_conversion_outbox SET payload_json = '{}', lease_token = '', status = CASE WHEN status = 'sent' THEN 'sent' ELSE 'dead' END WHERE account_id = ?`,
	`UPDATE prepaid_stripe_customers SET default_payment_method_id = '', card_brand = '', card_last4 = '' WHERE account_id = ?`,
	`UPDATE card_topup_reservations SET payment_method_id = '' WHERE account_id = ? AND payment_method_id <> ''`,
	`UPDATE allowance_grants SET github_user_id = 0 WHERE account_id = ? AND github_user_id <> 0`,
	// A lookup still under way needs the reference; FinishStripeCardLookup
	// clears it at the end.
	`UPDATE prepaid_stripe_payments SET card_lookup_method_id = '' WHERE account_id = ? AND card_lookup_method_id <> '' AND card_lookup_tries >= ` + strconv.Itoa(StripeCardLookupMaxTries),
}

// EraseClosedAccount erases a closed account's personal data in one
// transaction. While a card dispute is open it erases nothing and reports
// RecordsHeld. It is idempotent and does all of it every time: an operator
// repeats it to remove what a late write left.
func (s *Store) EraseClosedAccount(ctx context.Context, accountID string, now time.Time) (AccountClosure, error) {
	accountID = strings.TrimSpace(accountID)
	var out AccountClosure
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		var err error
		if out, err = accountClosureQ(ctx, conn, accountID); err != nil || out.RecordsHeld {
			return err
		}
		if !out.Erased {
			if err := markClosedProviderOwnerTx(ctx, conn, accountID); err != nil {
				return err
			}
			// A subscription ban outlives the account, and so does a non-renewal.
			if err := refreshBanCardsTx(ctx, conn, accountID, now.UTC().Format(time.RFC3339Nano)); err != nil {
				return err
			}
			if err := refreshPlanLockMatchesForAccountTx(ctx, conn, accountID, now); err != nil {
				return err
			}
			if err := recordClosedSelfDealingTx(ctx, conn, accountID); err != nil {
				return err
			}
		}
		statements := slices.Clone(closureEraseSQL)
		if hasTerms, err := tableExistsTx(ctx, conn, "partner_application_terms"); err != nil {
			return err
		} else if hasTerms {
			statements = append(statements, `DELETE FROM partner_application_terms WHERE application_id IN (SELECT id FROM partner_applications WHERE account_id = ?)`)
		}
		for _, t := range closureErasedTables {
			statements = append(statements, `DELETE FROM `+t[0]+` WHERE `+t[1]+` = ?`)
		}
		for _, stmt := range statements {
			if err := txExec(ctx, conn, "erase closed account", stmt, accountID); err != nil {
				return err
			}
		}
		out.Erased = true
		return txExec(ctx, conn, "mark erased", `UPDATE account_closures SET erased_at_utc = ? WHERE account_id = ? AND erased_at_utc = ''`, now.UTC().Format(time.RFC3339Nano), accountID)
	})
	return out, err
}

// markClosedProviderOwnerTx records, before the GitHub user ID goes, that it
// owned a provider. Without the ID nobody can tell whether past traffic of the
// account was self-dealt, so Genesis credits then leave all of it out.
func markClosedProviderOwnerTx(ctx context.Context, conn *sql.Conn, accountID string) error {
	present, err := tableExistsTx(ctx, conn, "provider_ownership")
	if err != nil || !present {
		return err
	}
	return txExec(ctx, conn, "mark closed provider owner", `
UPDATE account_closures SET owned_provider = 1
 WHERE account_id = ?1 AND EXISTS (
    SELECT 1 FROM provider_ownership WHERE github_user_id > 0 AND github_user_id IN (
        SELECT github_user_id FROM account_github_links WHERE account_id = ?1
        UNION SELECT github_user_id FROM allowance_grants WHERE account_id = ?1))`, accountID)
}

// closureChargeSellersSQL finds the sellers paid from the account's routed
// charges; closureRoutedSellersSQL adds those bound to its routed holds (open
// or closed) and, through the charge, to a closed hold that routed hold
// retention deleted (its seller record stays).
const (
	closureChargeSellersSQL = `
SELECT DISTINCT se.seller_account_id
  FROM routed_billing_charges rbc
  JOIN seller_earnings se ON se.charge_id = rbc.charge_id
 WHERE rbc.account_id = ?1`
	closureRoutedSellersSQL = closureChargeSellersSQL + `
UNION SELECT DISTINCT rhs.seller_account_id
  FROM routed_holds rh
  JOIN routed_hold_sellers rhs ON rhs.hold_id = rh.hold_id
 WHERE rh.account_id = ?1 AND rhs.seller_account_id <> ''
UNION SELECT DISTINCT rhs.seller_account_id
  FROM routed_billing_charges rbc
  JOIN routed_hold_sellers rhs ON rhs.hold_id = rbc.hold_id
 WHERE rbc.account_id = ?1 AND rhs.seller_account_id <> ''`
)

// recordClosedSelfDealingTx records, before the links that show it go, which
// sellers and partners the account belongs with. Their payouts compare the
// links again each time, and would otherwise be allowed after the erasure. It
// keeps the account IDs, not the reason.
func recordClosedSelfDealingTx(ctx context.Context, conn *sql.Conn, accountID string) error {
	record := func(role, payee string) error {
		return txExec(ctx, conn, "record self-dealing", `INSERT OR IGNORE INTO account_closure_self_dealing (role, payee_account_id, closed_account_id) VALUES (?, ?, ?)`, role, payee, accountID)
	}
	sellerQuery := closureChargeSellersSQL
	hasHolds, err := tableExistsTx(ctx, conn, "routed_holds")
	if err != nil {
		return err
	}
	hasHoldSellers, err := tableExistsTx(ctx, conn, "routed_hold_sellers")
	if err != nil {
		return err
	}
	if hasHolds && hasHoldSellers {
		sellerQuery = closureRoutedSellersSQL
	}
	sellers, err := closurePayeesTx(ctx, conn, sellerQuery, accountID)
	if err != nil {
		return err
	}
	for _, seller := range sellers {
		err := sellerBuyersSelfDealTx(ctx, conn, seller, "", `SELECT ? AS account_id`, accountID)
		if errors.Is(err, ErrSellerPayoutSelfDealing) {
			err = record("seller", seller)
		}
		if err != nil {
			return err
		}
	}
	partnerQuery := `SELECT account_id FROM partners WHERE account_id <> ?1`
	if hasApps, err := tableExistsTx(ctx, conn, "partner_applications"); err != nil {
		return err
	} else if hasApps {
		partnerQuery += ` UNION SELECT account_id FROM partner_applications WHERE account_id <> ?1`
	}
	partners, err := closurePayeesTx(ctx, conn, partnerQuery, accountID)
	if err != nil {
		return err
	}
	for _, partner := range partners {
		same, err := loadPartnerSelfRefSetTx(ctx, conn, partner)
		if err != nil {
			return err
		}
		if same[accountID] {
			if err := record("partner", partner); err != nil {
				return err
			}
		}
	}
	return nil
}

func closurePayeesTx(ctx context.Context, conn *sql.Conn, query, accountID string) ([]string, error) {
	rows, err := conn.QueryContext(ctx, query, accountID)
	if err != nil {
		return nil, fmt.Errorf("account closure: payees: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("account closure: scan payee: %w", err)
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// accountClosedAtQ returns when the account was closed for good.
func accountClosedAtQ(ctx context.Context, q allowanceDB, accountID string) (time.Time, bool, error) {
	var raw string
	err := q.QueryRowContext(ctx, `SELECT closed_at_utc FROM account_closures WHERE account_id = ?`, accountID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, fmt.Errorf("account closure: closed at: %w", err)
	}
	at, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("account closure: closed at: %w", err)
	}
	return at, true, nil
}

// AccountClosed reports whether the account was closed for good.
func (s *Store) AccountClosed(ctx context.Context, accountID string) (bool, error) {
	return accountClosedQ(ctx, s.db, accountID)
}

// ClosureStripeObjects lists the Stripe customers of the account and its
// subscriptions that the ledger still holds live.
func (s *Store) ClosureStripeObjects(ctx context.Context, accountID string) (customers, liveSubscriptions []string, err error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT 'customer', stripe_customer_id FROM prepaid_stripe_customers WHERE account_id = ?1
UNION SELECT 'customer', stripe_customer_id FROM unlimited_subscriptions WHERE account_id = ?1
UNION SELECT 'subscription', stripe_subscription_id FROM unlimited_subscriptions WHERE account_id = ?1 AND status IN (`+unlimitedLiveStatusSQL+`)`, accountID)
	if err != nil {
		return nil, nil, fmt.Errorf("account closure: stripe objects: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var kind, id string
		if err := rows.Scan(&kind, &id); err != nil {
			return nil, nil, fmt.Errorf("account closure: scan stripe object: %w", err)
		}
		switch {
		case id == "":
		case kind == "customer":
			customers = append(customers, id)
		default:
			liveSubscriptions = append(liveSubscriptions, id)
		}
	}
	return customers, liveSubscriptions, rows.Err()
}

// GetAccountClosure loads the current closure state of an account.
func (s *Store) GetAccountClosure(ctx context.Context, accountID string) (AccountClosure, error) {
	return accountClosureQ(ctx, s.db, accountID)
}

// MarkClosureStripeDone records that the account's Stripe customers are gone
// and that no error is left. It keeps the time of the first call.
func (s *Store) MarkClosureStripeDone(ctx context.Context, accountID string, now time.Time) error {
	return txExecSingle(ctx, s.db, "closure stripe done", `
UPDATE account_closures SET stripe_done_at_utc = CASE stripe_done_at_utc WHEN '' THEN ? ELSE stripe_done_at_utc END, last_error = '' WHERE account_id = ?`, now.UTC().Format(time.RFC3339Nano), accountID)
}

// MarkClosureStripeDoneIfAttempt records completion only if no concurrent
// DeferAccountClosure incremented attempts while the closure steps ran.
func (s *Store) MarkClosureStripeDoneIfAttempt(ctx context.Context, accountID string, expectedAttempts int, now time.Time) (bool, error) {
	res, err := s.db.ExecContext(ctx, `
UPDATE account_closures SET stripe_done_at_utc = CASE stripe_done_at_utc WHEN '' THEN ? ELSE stripe_done_at_utc END, last_error = ''
 WHERE account_id = ? AND attempts = ?`, now.UTC().Format(time.RFC3339Nano), accountID, expectedAttempts)
	if err != nil {
		return false, fmt.Errorf("closure stripe done: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("closure stripe done: %w", err)
	}
	return n == 1, nil
}

// DeferAccountClosure schedules the next attempt with exponential backoff.
// lastError is a short code, never a provider message. Non-closed accounts are
// ignored so callers checking AccountClosed concurrently stay clean.
func (s *Store) DeferAccountClosure(ctx context.Context, accountID, lastError string, now time.Time) error {
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		c, err := accountClosureQ(ctx, conn, accountID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		wait := min(accountClosureRetryBase<<min(c.Attempts, 10), accountClosureRetryMax)
		return txExec(ctx, conn, "defer closure", `
UPDATE account_closures SET attempts = attempts + 1, next_attempt_at_ms = ?, last_error = ? WHERE account_id = ?`, now.Add(wait).UnixMilli(), lastError, accountID)
	})
}

// DueAccountClosures lists closed accounts whose erasure or Stripe clean-up
// is unfinished, or whose last run failed, and that are due for another
// attempt, oldest first.
func (s *Store) DueAccountClosures(ctx context.Context, now time.Time, limit int) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT account_id FROM account_closures
 WHERE (erased_at_utc = '' OR stripe_done_at_utc = '' OR last_error <> '') AND next_attempt_at_ms <= ?
 ORDER BY next_attempt_at_ms, account_id LIMIT ?`, now.UnixMilli(), limit)
	if err != nil {
		return nil, fmt.Errorf("account closure: due: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("account closure: scan due: %w", err)
		}
		out = append(out, id)
	}
	return slices.Clip(out), rows.Err()
}
