package billing

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

func closureCount(t *testing.T, s *Store, query string, args ...any) int {
	t.Helper()
	var n int
	if err := s.db.QueryRowContext(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

func TestCloseAccountStopsSpendAndErasesPersonalData(t *testing.T) {
	s := newTestStripeBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	freezeDeposit(t, s, "acct_c", "cus_c", "pi_c", 20_000_000, now)
	freezeDeposit(t, s, "acct_other", "cus_o", "pi_o", 20_000_000, now)
	for _, a := range []string{"acct_c", "acct_other"} {
		mx(t, s, `INSERT INTO account_github_links VALUES (?, ?, 'x')`, a, len(a))
		mx(t, s, `INSERT INTO account_google_links VALUES (?, ?, 'x')`, a, "g-"+a)
		mx(t, s, `INSERT INTO account_wallet_links VALUES (?, 'evm', ?, ?, 'x')`, a, "0x"+a, "0x"+a)
		mx(t, s, `INSERT INTO account_payout_wallets (account_id, wallet_address, nonce, sig_hex, digest_hex, bound_at_utc) VALUES (?, '0x1', 'n', 's', 'd', 'x')`, a)
		mx(t, s, `INSERT INTO seller_payout_wallets VALUES (?, ?, 'x')`, a, "0xpay"+a)
		mx(t, s, `INSERT INTO seller_payout_wallet_history VALUES (?, ?, 'x')`, a, "0xpay"+a)
		mx(t, s, `INSERT INTO prepaid_balance_alerts (account_id, threshold_credits, webhook_url, signing_secret, updated_at_utc) VALUES (?, 1, 'https://hook', 'sec', 'x')`, a)
		mx(t, s, `INSERT INTO prepaid_key_budgets (account_id, key_id, spend_alert_webhook_url, spend_alert_signing_secret, updated_at_utc) VALUES (?, 'k', 'https://hook', 'sec', 'x')`, a)
		mx(t, s, `INSERT INTO account_card_fingerprints VALUES (?, ?, 'unlimited_paid', 'x')`, a, "fp-"+a)
		mx(t, s, `INSERT INTO ad_checkout_attributions (checkout_session_id, account_id, client_ip, created_at_utc, updated_at_utc) VALUES (?, ?, '192.0.2.1', 'x', 'x')`, "cs_"+a, a)
		mx(t, s, `INSERT OR IGNORE INTO allowance_refresh_runs VALUES ('2026-12-21', 0, 0, 0, 'x', 0, 0, 0, 0, 2, 'x')`)
		mx(t, s, `INSERT INTO allowance_grants VALUES (?, '2026-12-21', 77, 5, 0, 0, 'x')`, a)
		if _, err := s.PatchAutoRechargeSettings(ctx, a, AutoRechargePatch{Enabled: new(true)}, AutoRechargeLimits{MinTopUpCredits: 1_000_000, MaxTopUpCredits: 500_000_000, MaxMonthlyCapCredit: 10_000_000_000}, now); err != nil {
			t.Fatal(err)
		}
	}
	mx(t, s, `INSERT INTO affiliate_attributions (referred_account_id, referrer_account_id, referral_code, attributed_at_utc, expires_at_utc) VALUES ('acct_other', 'acct_c', 'code', 'x', 'x')`)

	p, err := s.PreviewAccountClosure(ctx, "acct_c", now)
	if err != nil || p.Closed || p.UnspentPaidCredits != 20_000_000 || p.UnspentCryptoCredits != 0 || len(p.Blockers) != 0 {
		t.Fatalf("preview %+v err=%v", p, err)
	}
	for range 2 { // idempotent
		c, err := s.CloseAccount(ctx, "acct_c", now)
		if err != nil || c.RecordsHeld || c.ClosedAtUTC == "" {
			t.Fatalf("close %+v err=%v", c, err)
		}
	}
	bal, err := s.PrepaidBalanceFor(ctx, "acct_c")
	if err != nil || !bal.AccountFrozen || bal.Available() != 0 || bal.RawUSDCAvailable() != 20_000_000 {
		t.Fatalf("closed balance %+v err=%v", bal, err)
	}
	if n, err := s.UnfreezeAccount(ctx, "acct_c", "try", 0, now); err != nil || n != 0 {
		t.Fatalf("unfreeze must not reopen: %d %v", n, err)
	}
	if st, err := s.AccountFreezeStatusFor(ctx, "acct_c"); err != nil || !st.Closed || !st.Frozen {
		t.Fatalf("operator status %+v err=%v", st, err)
	}
	if st, err := s.AccountCardBlockStatusFor(ctx, "acct_c"); err != nil || !st.Closed {
		t.Fatalf("card block status %+v err=%v", st, err)
	}
	if frozen, err := s.AccountFrozen(ctx, "acct_c"); err != nil || !frozen {
		t.Fatalf("card payments must be refused as for a freeze: %v %v", frozen, err)
	}
	c, err := s.EraseClosedAccount(ctx, "acct_c", now)
	if err != nil || !c.Erased {
		t.Fatalf("erase %+v err=%v", c, err)
	}
	for _, q := range []string{
		`SELECT COUNT(*) FROM account_github_links WHERE account_id = ?`,
		`SELECT COUNT(*) FROM account_google_links WHERE account_id = ?`,
		`SELECT COUNT(*) FROM account_wallet_links WHERE account_id = ?`,
		`SELECT COUNT(*) FROM account_payout_wallets WHERE account_id = ?`,
		`SELECT COUNT(*) FROM seller_payout_wallets WHERE seller_account_id = ?`,
		`SELECT COUNT(*) FROM seller_payout_wallet_history WHERE seller_account_id = ?`,
		`SELECT COUNT(*) FROM prepaid_balance_alerts WHERE account_id = ?`,
		`SELECT COUNT(*) FROM ad_checkout_attributions WHERE account_id = ?`,
		`SELECT COUNT(*) FROM prepaid_key_budgets WHERE account_id = ? AND (spend_alert_webhook_url <> '' OR spend_alert_signing_secret <> '')`,
		`SELECT COUNT(*) FROM prepaid_stripe_customers WHERE account_id = ? AND (card_last4 <> '' OR card_brand <> '' OR default_payment_method_id <> '')`,
		`SELECT COUNT(*) FROM prepaid_stripe_auto_recharge WHERE account_id = ? AND enabled = 1`,
		`SELECT COUNT(*) FROM allowance_grants WHERE account_id = ? AND github_user_id <> 0`,
	} {
		if n := closureCount(t, s, q, "acct_c"); n != 0 {
			t.Errorf("left %d after erase: %s", n, q)
		}
		if n := closureCount(t, s, q, "acct_other"); n != 1 {
			t.Errorf("another account was touched (%d): %s", n, q)
		}
	}
	for _, q := range []string{
		`SELECT COUNT(*) FROM prepaid_stripe_payments WHERE account_id = ?`,
		`SELECT COUNT(*) FROM account_card_fingerprints WHERE account_id = ?`,
	} {
		if n := closureCount(t, s, q, "acct_c"); n != 1 {
			t.Errorf("record not kept (%d): %s", n, q)
		}
	}
	if n := closureCount(t, s, `SELECT COUNT(*) FROM affiliate_attributions WHERE referrer_account_id = 'acct_c' AND blocked_reason = ''`); n != 0 {
		t.Error("a closed account still earns commission")
	}
	// A late payment webhook must not store the card again, and the row is permanent.
	mx(t, s, `UPDATE prepaid_stripe_customers SET card_last4 = '4242', card_brand = 'visa', default_payment_method_id = 'pm_2' WHERE account_id = 'acct_c'`)
	if n := closureCount(t, s, `SELECT COUNT(*) FROM prepaid_stripe_customers WHERE account_id = 'acct_c' AND card_last4 <> ''`); n != 0 {
		t.Error("late webhook stored the card of a closed account")
	}
	// Nor may a sign-in that was in flight link the person again.
	mx(t, s, `INSERT INTO account_github_links VALUES ('acct_c', 6, 'y')`)
	mx(t, s, `INSERT INTO seller_payout_wallets VALUES ('acct_c', '0xpayacct_c', 'y')`)
	mx(t, s, `INSERT INTO ad_checkout_attributions (checkout_session_id, account_id, client_ip, created_at_utc, updated_at_utc) VALUES ('cs_late', 'acct_c', '192.0.2.1', 'x', 'x')`)
	if n := closureCount(t, s, `SELECT (SELECT COUNT(*) FROM account_github_links WHERE account_id = 'acct_c') + (SELECT COUNT(*) FROM seller_payout_wallets WHERE seller_account_id = 'acct_c') + (SELECT COUNT(*) FROM ad_checkout_attributions WHERE account_id = 'acct_c')`); n != 0 {
		t.Error("a late write linked a closed account again")
	}
	mx(t, s, `INSERT INTO prepaid_balance_alerts (account_id, threshold_credits, webhook_url, signing_secret, updated_at_utc) VALUES ('acct_c', 1, 'https://hook', 'sec', 'x')`)
	if n := closureCount(t, s, `SELECT COUNT(*) FROM prepaid_balance_alerts WHERE account_id = 'acct_c'`); n != 0 {
		t.Error("a late balance alert was kept")
	}
	mx(t, s, `UPDATE prepaid_key_budgets SET spend_alert_webhook_url = 'https://late' WHERE account_id = 'acct_c'`)
	mx(t, s, `INSERT INTO prepaid_key_budgets (account_id, key_id, spend_alert_signing_secret, updated_at_utc) VALUES ('acct_c', 'k_late', 'sec', 'x')`)
	if n := closureCount(t, s, `SELECT COUNT(*) FROM prepaid_key_budgets WHERE account_id = 'acct_c' AND (spend_alert_webhook_url <> '' OR spend_alert_signing_secret <> '')`); n != 0 {
		t.Error("a late spend-alert webhook was kept")
	}
	mx(t, s, `INSERT INTO ad_conversion_outbox (event_key, provider, event_name, event_id, account_id, amount_cents, event_time_sec, payload_json, next_attempt_at_utc, created_at_utc) VALUES ('late', 'p', 'n', 'e', 'acct_c', 1, 1, '{"ip":"192.0.2.1"}', 'x', 'x')`)
	if n := closureCount(t, s, `SELECT COUNT(*) FROM ad_conversion_outbox WHERE account_id = 'acct_c' AND status = 'dead' AND payload_json = '{}'`); n != 1 {
		t.Error("a late ad conversion was kept")
	}
	// What no trigger covers goes when the erasure is repeated.
	mx(t, s, `UPDATE ad_conversion_outbox SET payload_json = '{"ip":"192.0.2.1"}', lease_token = 'l' WHERE event_key = 'late'`)
	if c, err := s.EraseClosedAccount(ctx, "acct_c", now.Add(time.Hour)); err != nil || !c.Erased {
		t.Fatalf("repeated erasure %+v err=%v", c, err)
	}
	if n := closureCount(t, s, `SELECT COUNT(*) FROM ad_conversion_outbox WHERE account_id = 'acct_c' AND (payload_json <> '{}' OR lease_token <> '')`); n != 0 {
		t.Error("a late ad conversion survived a repeated erasure")
	}
	mx(t, s, `INSERT INTO allowance_refresh_runs VALUES ('2026-12-22', 0, 0, 0, 'x', 0, 0, 0, 0, 1, 'x')`)
	mx(t, s, `INSERT INTO allowance_grants VALUES ('acct_c', '2026-12-22', 77, 5, 0, 0, 'x')`)
	if n := closureCount(t, s, `SELECT COUNT(*) FROM allowance_grants WHERE account_id = 'acct_c' AND github_user_id = 0 AND stake_units = 5`); n != 2 {
		t.Errorf("allowance grants without an identity: %d, want 2", n)
	}
	// Apart from that, grants stay append-only.
	for _, q := range []string{
		`UPDATE allowance_grants SET github_user_id = 0 WHERE account_id = 'acct_other'`,
		`UPDATE allowance_grants SET github_user_id = 8 WHERE account_id = 'acct_c'`,
		`UPDATE allowance_grants SET stake_units = 6 WHERE account_id = 'acct_c'`,
	} {
		if _, err := s.db.ExecContext(ctx, q); err == nil {
			t.Errorf("not refused: %s", q)
		}
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM account_closures`); err == nil {
		t.Error("a closure row was deleted")
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE account_closures SET erased_at_utc = ''`); err == nil {
		t.Error("a closure was reopened")
	}
}

func TestCloseAccountRefusesNewStripeCustomer(t *testing.T) {
	s := newTestStripeBillingStore(t)
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	if _, err := s.CloseAccount(context.Background(), "acct_n", now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.BindStripeCustomer(context.Background(), "acct_n", "cus_n", now); !errors.Is(err, ErrStripeAccountFrozen) {
		t.Fatalf("bind after closure: %v", err)
	}
}

func TestEraseClosedAccountWaitsForOpenDispute(t *testing.T) {
	s := newTestStripeBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	freezeDeposit(t, s, "acct_d", "cus_d", "pi_d", 20_000_000, now)
	mx(t, s, `INSERT INTO account_github_links VALUES ('acct_d', 7, 'x')`)
	if _, err := s.ApplyStripeDisputeCreated(ctx, "evt_dc", "dp_1", "pi_d", 20_000_000, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CloseAccount(ctx, "acct_d", now); err != nil {
		t.Fatal(err)
	}
	if c, err := s.EraseClosedAccount(ctx, "acct_d", now); err != nil || c.Erased || !c.RecordsHeld {
		t.Fatalf("erase with an open dispute: %+v %v", c, err)
	}
	if err := s.DeferAccountClosure(ctx, "acct_d", "open_dispute", now); err != nil {
		t.Fatal(err)
	}
	if due, err := s.DueAccountClosures(ctx, now, 5); err != nil || len(due) != 0 {
		t.Fatalf("deferred closure is due: %v %v", due, err)
	}
	if _, err := s.ApplyStripeDisputeClosed(ctx, "evt_dl", "dp_1", "lost", now); err != nil {
		t.Fatal(err)
	}
	if due, err := s.DueAccountClosures(ctx, now.Add(time.Hour), 5); err != nil || !slices.Equal(due, []string{"acct_d"}) {
		t.Fatalf("due: %v %v", due, err)
	}
	if c, err := s.EraseClosedAccount(ctx, "acct_d", now); err != nil || !c.Erased || c.RecordsHeld {
		t.Fatalf("erase after the dispute: %+v %v", c, err)
	}
	if n := closureCount(t, s, `SELECT COUNT(*) FROM account_github_links`); n != 0 {
		t.Fatal("identity link left")
	}
}

func TestPreviewAccountClosureBlockers(t *testing.T) {
	s := newTestStripeBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	seedPrepaidAccount(t, s, "acct_b", 5_000_000)
	mx(t, s, `INSERT INTO affiliate_ledger (referrer_account_id, referred_account_id, source_type, source_ref_id, paid_spend_credits, net_margin_credits, rate_bps, commission_credits, settled_credits, tier_at_accrual, status, accrued_at_utc, mature_at_utc) VALUES ('acct_b', 'r', 'fleet', 'ref1', 100, 10, 10, 9, 2, 'starter', 'pending', 'x', 'x')`)
	seedSellerEarningRow(t, s, 1, "acct_b", "of", 300, now.Add(-time.Hour), now.Add(time.Hour))
	if _, err := s.FreezeAccount(ctx, "acct_b", "review", now); err != nil {
		t.Fatal(err)
	}
	p, err := s.PreviewAccountClosure(ctx, "acct_b", now)
	want := []string{ClosureBlockerUnderReview, ClosureBlockerAffiliateEarnings, ClosureBlockerSellerEarnings}
	if err != nil || !slices.Equal(p.Blockers, want) || p.AffiliateUnpaidCredits != 7 || p.SellerUnpaidCredits != 300 || p.UnspentCryptoCredits != 5_000_000 {
		t.Fatalf("preview %+v err=%v", p, err)
	}
	if n := closureCount(t, s, `SELECT COUNT(*) FROM prepaid_crypto_headroom WHERE account_id = 'acct_b' AND remaining_credits <> 5000000`); n != 0 {
		t.Fatal("preview changed the crypto headroom")
	}
}

func TestPreviewAccountClosureShowsUnlimitedPaidFromBalance(t *testing.T) {
	s := newTestStripeBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	fee := func(start, end time.Time) {
		mx(t, s, `INSERT INTO plan_fee_charges (account_id, tier, event_type, model, price_credits, period_start_ms, period_end_ms, created_at_utc) VALUES ('acct_u', 'unlimited', 'subscribe', 'm', 1, ?, ?, 'x')`, start.UnixMilli(), end.UnixMilli())
	}
	fee(now.AddDate(0, -2, 0), now.AddDate(0, -1, 0))
	if p, err := s.PreviewAccountClosure(ctx, "acct_u", now); err != nil || p.PlanActive || p.PlanEndsMs != 0 {
		t.Fatalf("ended period: %+v %v", p, err)
	}
	end := now.AddDate(0, 1, 0)
	fee(now.Add(-time.Hour), end)
	if p, err := s.PreviewAccountClosure(ctx, "acct_u", now); err != nil || !p.PlanActive || p.PlanEndsMs != end.UnixMilli() {
		t.Fatalf("paid period: %+v %v", p, err)
	}
}

func TestClosedReferrerKeepsReferredCustomersBonus(t *testing.T) {
	s := newTestStripeBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	seedPrepaidAccount(t, s, "acct_ref", 1_000_000)
	for _, a := range []string{"acct_new", "acct_blocked"} {
		mx(t, s, `INSERT INTO affiliate_attributions (referred_account_id, referrer_account_id, referral_code, attributed_at_utc, expires_at_utc) VALUES (?, 'acct_ref', 'code', 'x', 'x')`, a)
	}
	mx(t, s, `UPDATE affiliate_attributions SET blocked_reason = 'shared_github' WHERE referred_account_id = 'acct_blocked'`)
	if _, err := s.CloseAccount(ctx, "acct_ref", now); err != nil {
		t.Fatal(err)
	}
	cfg := config.AffiliateConfig{Enabled: true, FirstDepositBonusBps: 1000, FirstDepositBonusCap: 5_000_000}
	for account, want := range map[string]int64{"acct_new": 2_000_000, "acct_blocked": 0} {
		if err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
			for _, pay := range []int64{want, 0} { // once only
				got, err := maybeGrantReferralFirstDepositBonusTx(ctx, conn, cfg, account, "", 20_000_000, now)
				if err != nil || got != pay {
					t.Errorf("%s: bonus %d err=%v, want %d", account, got, err, pay)
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}

// The code of a closed referrer stops at once, also while a dispute holds the
// erasure of its profile.
func TestClosedReferrerCodeAttributesNobody(t *testing.T) {
	s := newTestStripeBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	s.SetAffiliateConfig(config.AffiliateConfig{Enabled: true})
	mx(t, s, `INSERT INTO affiliate_profiles (account_id, code, created_at_utc, updated_at_utc) VALUES ('acct_ref', 'closedcode', 'x', 'x')`)
	if _, err := s.CloseAccount(ctx, "acct_ref", now); err != nil {
		t.Fatal(err)
	}
	if _, added, err := s.AttributeReferral(ctx, "acct_new", 0, "closedcode", now, "link", now); added || !errors.Is(err, ErrAffiliateNotFound) {
		t.Fatalf("attributed=%v err=%v", added, err)
	}
}

// Erasing the GitHub user must not turn self-dealt traffic into Genesis credits.
func TestErasedProviderOwnerEarnsNoGenesisCredits(t *testing.T) {
	s := newTestStripeBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	mx(t, s, `CREATE TABLE IF NOT EXISTS provider_ownership (provider_id TEXT PRIMARY KEY, github_user_id INTEGER NOT NULL, claimed_at TEXT NOT NULL DEFAULT '')`)
	mx(t, s, `CREATE TABLE IF NOT EXISTS provider_payout_addresses (provider_id TEXT NOT NULL, chain TEXT NOT NULL, address TEXT NOT NULL)`)
	mx(t, s, `CREATE TABLE IF NOT EXISTS referral_issuers (issuer_id TEXT NOT NULL, provider_id TEXT, code_type TEXT NOT NULL)`)
	mx(t, s, `CREATE TABLE IF NOT EXISTS referral_redemptions (issuer_id TEXT NOT NULL, provider_id TEXT NOT NULL)`)
	mx(t, s, `INSERT INTO provider_ownership (provider_id, github_user_id) VALUES ('p_own', 7)`)
	mx(t, s, `INSERT INTO account_github_links VALUES ('acct_owner', 7, 'x'), ('acct_buyer', 8, 'x')`)
	for _, a := range []string{"acct_owner", "acct_buyer"} {
		if _, err := s.CloseAccount(ctx, a, now); err != nil {
			t.Fatal(err)
		}
		if c, err := s.EraseClosedAccount(ctx, a, now); err != nil || !c.Erased {
			t.Fatalf("erase %s: %+v %v", a, c, err)
		}
	}
	flags, err := inspectGenesisBillingTables(ctx, s.db)
	if err != nil {
		t.Fatal(err)
	}
	sd, err := loadGenesisSelfDealContext(ctx, s.db, flags)
	if err != nil {
		t.Fatal(err)
	}
	if !isGenesisBuyerSelfDealingInMem("p_own", "acct_owner", sd, map[selfDealKey]bool{}) {
		t.Error("traffic of the erased owner counts")
	}
	if isGenesisBuyerSelfDealingInMem("p_own", "acct_buyer", sd, map[selfDealKey]bool{}) {
		t.Error("traffic of an erased buyer without a provider must still count")
	}
}

func closeAndErase(t *testing.T, s *Store, account string, now time.Time) {
	t.Helper()
	if _, err := s.CloseAccount(context.Background(), account, now); err != nil {
		t.Fatal(err)
	}
	if c, err := s.EraseClosedAccount(context.Background(), account, now); err != nil || !c.Erased {
		t.Fatalf("erase %s: %+v %v", account, c, err)
	}
}

// A seller whose payout is refused because a buyer is the same person stays
// refused after that buyer's erasure. A stranger's erasure changes nothing.
func TestErasedBuyerKeepsSellerPayoutRefused(t *testing.T) {
	ctx, t0 := context.Background(), allowanceTestNow
	sellerWallet, otherWallet := tA("5"), tA("6")
	for name, tc := range map[string]struct {
		link string
		want error
	}{
		"github":        {`INSERT INTO account_github_links VALUES ('s-a', 7, 'x'), ('b3', 7, 'x')`, ErrSellerPayoutSelfDealing},
		"payout wallet": {`INSERT INTO seller_payout_wallet_history (seller_account_id, payout_address_lower, recorded_at_utc) VALUES ('b3', lower('` + sellerWallet + `'), 'x')`, ErrSellerPayoutSelfDealing},
		"stranger":      {`INSERT INTO account_github_links VALUES ('s-a', 7, 'x'), ('b3', 8, 'x')`, nil},
	} {
		t.Run(name, func(t *testing.T) {
			s := openSL(t, true)
			fundBC(t, s, otherWallet, "0xn3", "b3", tX("a"), t0)
			settleSH(t, s, "b3", "r3-0", "o3-0", "s-a", sellerWallet, 9_500_000, t0)
			mb(t, s, "s-a", sellerWallet, t0)
			mx(t, s, tc.link)
			request := func() error {
				_, err := s.RequestSellerPayout(ctx, SellerPayoutRequest{SellerAccountID: "s-a", TreasuryAddress: testTr, Mode: "self_submit", Verifier: &stubSTV{block: 100}, Now: t0})
				return err
			}
			if tc.want != nil {
				we(t, request(), tc.want)
			}
			closeAndErase(t, s, "b3", t0)
			if err := request(); !errors.Is(err, tc.want) {
				t.Fatalf("payout after the erasure: %v, want %v", err, tc.want)
			}
		})
	}
}

func TestErasedCustomerKeepsPartnerShareRefused(t *testing.T) {
	s, ctx, now := pSetup(t)
	pCreate(t, s, "botco", "pa", 2000, 365, now)
	for _, a := range []string{"u1", "u2"} {
		pSubRef(t, s, a, "s_"+a, "botco", now)
		uMint(t, s, uInv("i_"+a, "s_"+a, a, "p_"+a, now), uMn(now, 1))
	}
	pRec(t, s, uMn(now, 2))
	ok(t, s.SyncAccountGitHub(ctx, "pa", 7777, uMn(now, 4)))
	ok(t, s.SyncAccountGitHub(ctx, "u1", 7777, uMn(now, 4)))
	payDay := time.Date(2027, 3, 3, 0, 0, 0, 0, time.UTC)
	before := pStmt(t, s, "botco", payDay)
	closeAndErase(t, s, "u1", uMn(now, 5))
	closeAndErase(t, s, "u2", uMn(now, 5))
	after := pStmt(t, s, "botco", payDay)
	if before.BalanceDueCents != 580 || after.BalanceDueCents != 580 || after.Funnel.Attributed != 1 {
		t.Fatalf("balance %d, after the erasure %d, funnel %+v", before.BalanceDueCents, after.BalanceDueCents, after.Funnel)
	}
}

// A run that fails after the closure was finished is repeated, and a run that
// succeeds clears the error.
func TestFinishedClosureIsRetriedAfterAFailure(t *testing.T) {
	s := newTestStripeBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	closeAndErase(t, s, "acct_f", now)
	for _, step := range []struct {
		run  func() error
		want int
	}{
		{func() error { return s.MarkClosureStripeDone(ctx, "acct_f", now) }, 0},
		{func() error { return s.DeferAccountClosure(ctx, "acct_f", "stake", now) }, 1},
		{func() error { return s.MarkClosureStripeDone(ctx, "acct_f", now.Add(time.Hour)) }, 0},
	} {
		if err := step.run(); err != nil {
			t.Fatal(err)
		}
		if due, err := s.DueAccountClosures(ctx, now.Add(time.Hour), 5); err != nil || len(due) != step.want {
			t.Fatalf("due %v err=%v, want %d", due, err, step.want)
		}
	}
}

// A checkout that was started before the closure must not become payable after
// it, and the saved card of a started charge is erased with the others.
func TestClosedAccountGetsNoTopUpCheckout(t *testing.T) {
	s := newTestStripeBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	freezeDeposit(t, s, "acct_t", "cus_t", "pi_t", 20_000_000, now)
	for _, id := range []string{"attached", "in_flight"} {
		if _, err := s.ReserveCardTopUp(ctx, id, "acct_t", "", 20_000_000, CardTopUpLimits{}, now); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.AttachCardTopUpSession(ctx, "attached", "cs_1", CardTopUpLimits{}, now); err != nil {
		t.Fatal(err)
	}
	mx(t, s, `UPDATE card_topup_reservations SET payment_method_id = 'pm_1' WHERE account_id = ?`, "acct_t")
	closeAndErase(t, s, "acct_t", now)
	if err := s.AttachCardTopUpSession(ctx, "in_flight", "cs_2", CardTopUpLimits{}, now); !errors.Is(err, ErrStripeAccountFrozen) {
		t.Fatalf("attach after the closure: %v", err)
	}
	for _, id := range []string{"attached", "new"} {
		if _, err := s.ReserveCardTopUp(ctx, id, "acct_t", "", 20_000_000, CardTopUpLimits{}, now); !errors.Is(err, ErrStripeAccountFrozen) {
			t.Fatalf("reserve %s after the closure: %v", id, err)
		}
	}
	if n := closureCount(t, s, `SELECT COUNT(*) FROM card_topup_reservations WHERE payment_method_id <> ''`); n != 0 {
		t.Fatalf("%d started charges still name the card", n)
	}
}

// Stripe may collect a renewal or a seat change before the closure has
// canceled the subscription. Neither grants, so the webhook refunds it.
func TestClosedAccountInvoicesGrantNothing(t *testing.T) {
	s, ctx, now := uSetup(t)
	uMint(t, s, uInv("ix1", "sx1", "ax", "px1", now), now)
	if _, err := s.CloseAccount(ctx, "ax", now); err != nil {
		t.Fatal(err)
	}
	renewal := uInv("ix2", "sx1", "ax", "px2", uDy(now, 30))
	ok(t, e2(s.MintUnlimitedSubscriptionInvoice(ctx, renewal, uDy(now, 29))))
	ok(t, e2(s.MintUnlimitedSeatInvoice(ctx, uSeatInv("ix3", "sx1", "ax", "px3", 5, 100), uDy(now, 1))))
	for inv, granted := range map[string]bool{"ix1": true, "ix2": false, "ix3": false} {
		if g, err := s.GetUnlimitedInvoiceGrant(ctx, inv); err != nil || !g.Found || g.Granted != granted {
			t.Fatalf("%s: %+v err=%v", inv, g, err)
		}
	}
}

// The payment method of a payment whose card was never found goes with the
// account, whether the lookup was given up before or after the closure.
func TestClosedAccountDropsGivenUpCardLookup(t *testing.T) {
	s := newTestStripeBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	for _, p := range []struct {
		account, payment string
		tries            int
	}{{"acct_l", "pi_given_up", StripeCardLookupMaxTries}, {"acct_l", "pi_last_try", StripeCardLookupMaxTries - 1}, {"acct_open", "pi_open", StripeCardLookupMaxTries - 1}} {
		freezeDeposit(t, s, p.account, "cus_"+p.account, p.payment, 20_000_000, now)
		mx(t, s, `UPDATE prepaid_stripe_payments SET card_lookup_method_id = 'pm_1', card_lookup_tries = ? WHERE payment_intent_id = ?`, p.tries, p.payment)
	}
	closeAndErase(t, s, "acct_l", now)
	left := func() int {
		return closureCount(t, s, `SELECT COUNT(*) FROM prepaid_stripe_payments WHERE card_lookup_method_id <> ''`)
	}
	if n := left(); n != 2 {
		t.Fatalf("%d references after the erasure, want the two still looked up", n)
	}
	for _, id := range []string{"pi_last_try", "pi_open"} {
		if err := s.FinishStripeCardLookup(ctx, id, "", false, now); err != nil {
			t.Fatal(err)
		}
	}
	if n := left(); n != 1 {
		t.Fatalf("%d references after the last try, want the open account's", n)
	}
}

func TestCloseAccountRechecksBlockersAtomically(t *testing.T) {
	s := newTestStripeBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

	seedPrepaidAccount(t, s, "acct_race", 5_000_000)
	mx(t, s, `INSERT INTO affiliate_ledger (referrer_account_id, referred_account_id, source_type, source_ref_id, paid_spend_credits, net_margin_credits, rate_bps, commission_credits, settled_credits, tier_at_accrual, status, accrued_at_utc, mature_at_utc) VALUES ('acct_race', 'r', 'fleet', 'ref1', 100, 10, 10, 9, 2, 'starter', 'pending', 'x', 'x')`)
	seedSellerEarningRow(t, s, 1, "acct_race", "of", 300, now.Add(-time.Hour), now.Add(time.Hour))
	if _, err := s.FreezeAccount(ctx, "acct_race", "review", now); err != nil {
		t.Fatal(err)
	}
	mx(t, s, `INSERT INTO partners (code, account_id, unlimited_share_bps, attribution_term_days, created_at_utc, updated_at_utc) VALUES ('p1', 'acct_race', 1000, 30, 'x', 'x')`)

	var blocked *AccountClosureBlockedError
	if _, err := s.CloseAccount(ctx, "acct_race", now); !errors.As(err, &blocked) {
		t.Fatalf("expected AccountClosureBlockedError, got %v", err)
	}
	wantAll := []string{ClosureBlockerUnderReview, ClosureBlockerAffiliateEarnings, ClosureBlockerSellerEarnings, ClosureBlockerPartner}
	if !slices.Equal(blocked.Blockers, wantAll) {
		t.Fatalf("blockers = %v, want %v", blocked.Blockers, wantAll)
	}
	if closed, err := s.AccountClosed(ctx, "acct_race"); err != nil || closed {
		t.Fatalf("blocked account must not be closed: closed=%v err=%v", closed, err)
	}

	// WaiveReferralEarnings only waives affiliate earnings.
	if _, err := s.CloseAccountWithOptions(ctx, "acct_race", now, CloseAccountOptions{WaiveReferralEarnings: true}); !errors.As(err, &blocked) {
		t.Fatalf("expected AccountClosureBlockedError with waive, got %v", err)
	}
	wantNoAff := []string{ClosureBlockerUnderReview, ClosureBlockerSellerEarnings, ClosureBlockerPartner}
	if !slices.Equal(blocked.Blockers, wantNoAff) {
		t.Fatalf("blockers with waive = %v, want %v", blocked.Blockers, wantNoAff)
	}

	// Affiliate-only account can be closed when waived, not otherwise.
	seedPrepaidAccount(t, s, "acct_aff", 5_000_000)
	mx(t, s, `INSERT INTO affiliate_ledger (referrer_account_id, referred_account_id, source_type, source_ref_id, paid_spend_credits, net_margin_credits, rate_bps, commission_credits, settled_credits, tier_at_accrual, status, accrued_at_utc, mature_at_utc) VALUES ('acct_aff', 'r', 'fleet', 'ref2', 100, 10, 10, 5, 0, 'starter', 'pending', 'x', 'x')`)
	if _, err := s.CloseAccount(ctx, "acct_aff", now); !errors.As(err, &blocked) || !slices.Equal(blocked.Blockers, []string{ClosureBlockerAffiliateEarnings}) {
		t.Fatalf("affiliate blocker err = %v", err)
	}
	if _, err := s.CloseAccountWithOptions(ctx, "acct_aff", now, CloseAccountOptions{WaiveReferralEarnings: true}); err != nil {
		t.Fatalf("waived close failed: %v", err)
	}

	// Already-closed account stays idempotent even if a blocker appears later.
	if _, err := s.FreezeAccount(ctx, "acct_aff", "late", now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CloseAccount(ctx, "acct_aff", now.Add(time.Minute)); err != nil {
		t.Fatalf("idempotent re-close must succeed: %v", err)
	}

	// MaxWaivedReferralCredits rejects affiliate earnings above the consented cap.
	seedPrepaidAccount(t, s, "acct_cap", 5_000_000)
	mx(t, s, `INSERT INTO affiliate_ledger (referrer_account_id, referred_account_id, source_type, source_ref_id, paid_spend_credits, net_margin_credits, rate_bps, commission_credits, settled_credits, tier_at_accrual, status, accrued_at_utc, mature_at_utc) VALUES ('acct_cap', 'r', 'fleet', 'ref3', 100, 10, 10, 1000, 0, 'starter', 'pending', 'x', 'x')`)
	lowCap := int64(500)
	if _, err := s.CloseAccountWithOptions(ctx, "acct_cap", now, CloseAccountOptions{WaiveReferralEarnings: true, MaxWaivedReferralCredits: &lowCap}); !errors.As(err, &blocked) || !slices.Equal(blocked.Blockers, []string{ClosureBlockerAffiliateEarnings}) {
		t.Fatalf("expected cap rejection, got %v", err)
	}
	exactCap := int64(1000)
	if _, err := s.CloseAccountWithOptions(ctx, "acct_cap", now, CloseAccountOptions{WaiveReferralEarnings: true, MaxWaivedReferralCredits: &exactCap}); err != nil {
		t.Fatalf("exact cap close failed: %v", err)
	}

	// WholesaleAccount flag blocks closing even without a partners row.
	if _, err := s.CloseAccountWithOptions(ctx, "acct_ws", now, CloseAccountOptions{WholesaleAccount: true}); !errors.As(err, &blocked) || !slices.Equal(blocked.Blockers, []string{ClosureBlockerPartner}) {
		t.Fatalf("expected wholesale partner blocker, got %v", err)
	}
}

func TestEraseClosedAccountRemovesPartnerApplicationsAndAliases(t *testing.T) {
	s := newTestStripeBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	mx(t, s, `INSERT INTO partner_applications (account_id, path, status, company, website, contact, description, expected_volume, terms_version, created_at_utc, updated_at_utc) VALUES ('acct_pa', 'api_reseller', 'in_review', 'Acme', 'https://acme.test', 'owner@acme.test', 'd', '1k', 'v1', 'x', 'x')`)
	var appID int64
	if err := s.db.QueryRowContext(ctx, `SELECT id FROM partner_applications WHERE account_id = 'acct_pa'`).Scan(&appID); err != nil {
		t.Fatal(err)
	}
	mx(t, s, `INSERT INTO partner_application_terms (application_id, terms_version, accepted_at_utc) VALUES (?, 'v1', 'x')`, appID)
	mx(t, s, `INSERT INTO affiliate_code_aliases (code, account_id, created_at_utc) VALUES ('mb12345678', 'acct_pa', 'x')`)
	closeAndErase(t, s, "acct_pa", now)
	for _, q := range []string{
		`SELECT COUNT(*) FROM partner_applications WHERE account_id = 'acct_pa'`,
		`SELECT COUNT(*) FROM partner_application_terms WHERE application_id = ?`,
		`SELECT COUNT(*) FROM affiliate_code_aliases WHERE account_id = 'acct_pa'`,
	} {
		var n int
		var err error
		if strings.Contains(q, "?") {
			err = s.db.QueryRowContext(ctx, q, appID).Scan(&n)
		} else {
			err = s.db.QueryRowContext(ctx, q).Scan(&n)
		}
		if err != nil || n != 0 {
			t.Fatalf("expected 0 rows for %s, got %d err=%v", q, n, err)
		}
	}
	// Late-write trigger deletes newly inserted partner_applications row.
	mx(t, s, `INSERT INTO partner_applications (account_id, path, status, company, website, contact, description, expected_volume, terms_version, created_at_utc, updated_at_utc) VALUES ('acct_pa', 'api_reseller', 'in_review', 'Late', '', 'late@acme.test', 'd', '1k', 'v1', 'x', 'x')`)
	if n := closureCount(t, s, `SELECT COUNT(*) FROM partner_applications WHERE account_id = 'acct_pa'`); n != 0 {
		t.Fatalf("late partner application survived: %d", n)
	}
}

func TestMarkClosureStripeDoneIfAttemptRespectsConcurrentDefer(t *testing.T) {
	s := newTestStripeBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	c, err := s.CloseAccount(ctx, "acct_att", now)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DeferAccountClosure(ctx, "acct_att", "stake", now); err != nil {
		t.Fatal(err)
	}
	marked, err := s.MarkClosureStripeDoneIfAttempt(ctx, "acct_att", c.Attempts, now)
	if err != nil || marked {
		t.Fatalf("expected stale completion to be rejected, got marked=%v err=%v", marked, err)
	}
	if n := closureCount(t, s, `SELECT COUNT(*) FROM account_closures WHERE account_id = 'acct_att' AND last_error = 'stake' AND stripe_done_at_utc = ''`); n != 1 {
		t.Fatalf("defer state was overwritten: %d", n)
	}
	// Non-closed account DeferAccountClosure is a clean no-op.
	if err := s.DeferAccountClosure(ctx, "acct_never_closed", "stake", now); err != nil {
		t.Fatalf("expected no-op for open account, got %v", err)
	}
}
