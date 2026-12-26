package billing

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func mustExecTest(t *testing.T, s *Store, q string, args ...any) {
	t.Helper()
	if _, err := s.db.Exec(q, args...); err != nil {
		t.Fatalf("exec failed: %v\nquery: %s", err, q)
	}
}

func TestPartnerChannelSummaryReconciliationAndPrivacy(t *testing.T) {
	s, ctx, _ := pSetup(t)
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	ts := now.Format(time.RFC3339Nano)

	// Affiliate profiles:
	// - "alpha": enrolled partner, highest cash
	// - "beta": self-serve vanity, lower cash, clicks
	// - "idle": zero activity (must be omitted from leaderboard)
	mustExecTest(t, s, `INSERT INTO affiliate_profiles (account_id, code, is_vanity, created_at_utc, updated_at_utc) VALUES
		('acct_ref_alpha', 'alpha', 1, ?, ?),
		('acct_ref_beta',  'beta',  1, ?, ?),
		('acct_ref_idle',  'idle',  0, ?, ?)`, ts, ts, ts, ts, ts, ts)
	mustExecTest(t, s, `INSERT INTO partners (code, account_id, unlimited_share_bps, attribution_term_days, enabled, notes, enabled_since_utc, created_at_utc, updated_at_utc)
		VALUES ('alpha', 'acct_ref_alpha', 2000, 365, 1, 'enrolled', ?, ?, ?)`, ts, ts, ts)

	// Clicks
	mustExecTest(t, s, `INSERT INTO affiliate_click_counts (code, day, clicks) VALUES
		('alpha', '2026-12-20', 10),
		('beta',  '2026-12-21', 25)`)

	// Link attributions: 3 unblocked under alpha, 1 blocked under alpha, 1 unblocked under beta.
	mustExecTest(t, s, `INSERT INTO affiliate_attributions (referred_account_id, referrer_account_id, referral_code, source, attributed_at_utc, expires_at_utc, blocked_reason, first_deposit_bonus_granted) VALUES
		('acct_secret_buyer_1', 'acct_ref_alpha', 'alpha', 'link', ?, ?, '', 0),
		('acct_secret_buyer_2', 'acct_ref_alpha', 'alpha', 'link', ?, ?, '', 0),
		('acct_secret_buyer_3', 'acct_ref_alpha', 'alpha', 'link', ?, ?, '', 0),
		('acct_secret_blocked', 'acct_ref_alpha', 'alpha', 'link', ?, ?, 'self_referral', 0),
		('acct_secret_buyer_4', 'acct_ref_beta',  'beta',  'link', ?, ?, '', 0)`,
		ts, ts, ts, ts, ts, ts, ts, ts, ts, ts)

	// Checkout-only partner attribution under alpha (plus duplicate for buyer_2 which must NOT double count).
	mustExecTest(t, s, `INSERT INTO partner_attributions (account_id, partner_code, source, share_bps, attributed_at_utc, expires_at_utc, blocked_reason, created_at_utc) VALUES
		('acct_secret_checkout', 'alpha', 'checkout', 2000, ?, ?, '', ?),
		('acct_secret_buyer_2',  'alpha', 'checkout', 2000, ?, ?, '', ?)`,
		ts, ts, ts, ts, ts, ts)

	// Crypto PAYG deposits: include credited non-Stripe; exclude pending, expired, blocked, and Stripe-like rows.
	mustExecTest(t, s, `INSERT INTO prepaid_payments (payer, nonce, account_id, pay_to, amount_credits, from_block, valid_before, status, tx_hash, created_at_utc, checked_at_utc, closed_at_utc) VALUES
		('0xabc1', 'n1',          'acct_secret_buyer_1', '0xpay', 10000000, 1, 9999, 'credited', '0xtx1',        ?, ?, ?),
		('0xabc2', 'n2',          'acct_secret_buyer_1', '0xpay',  5000000, 1, 9999, 'pending',  '0xtx2',        ?, ?, NULL),
		('0xabc3', 'n3',          'acct_secret_buyer_1', '0xpay',  3000000, 1, 9999, 'expired',  '0xtx3',        ?, ?, NULL),
		('STRIPE', 's1',          'acct_secret_buyer_1', '0xpay', 99000000, 1, 9999, 'credited', 'STRIPE:pi_1',  ?, ?, ?),
		('0xabc4', 'STRIPE:2',    'acct_secret_buyer_1', '0xpay', 88000000, 1, 9999, 'credited', '0xtx4',        ?, ?, ?),
		('0xabc5', 'tx:STRIPE:3', 'acct_secret_buyer_1', '0xpay', 77000000, 1, 9999, 'credited', '0xtx5',        ?, ?, ?),
		('0xabc6', 'n6',          'acct_secret_buyer_1', '0xpay', 66000000, 1, 9999, 'credited', 'stripe:pi_9',  ?, ?, ?),
		('0xabc7', 'n7',          'acct_secret_blocked', '0xpay', 44000000, 1, 9999, 'credited', '0xtx7',        ?, ?, ?),
		('0xabc8', 'n8',          'acct_secret_buyer_4', '0xpay',  2000000, 1, 9999, 'credited', '0xtx8',        ?, ?, ?)`,
		ts, ts, ts, ts, ts, ts, ts, ts, ts, ts, ts, ts, ts, ts, ts, ts, ts, ts, ts, ts, ts, ts, ts, ts, ts)

	// Stripe PAYG deposits (read ONLY from prepaid_stripe_payments + open/lost dispute subtraction).
	// buyer_1: gross 20M, refunded 5M, open dispute 3M -> net 12M
	// buyer_4: gross 4M, refunded 4M, lost dispute 4M with refund_deferred=4M -> no double-subtract -> net 0
	// buyer_1 pi_won: gross 1M, won dispute 1M -> net 1M (total alpha Stripe net = 13M, gross = 25M, refunded = 9M, disputed = 7M)
	mustExecTest(t, s, `INSERT INTO prepaid_stripe_payments (payment_intent_id, account_id, stripe_customer_id, checkout_session_id, source, credited_credits, clawback_offset_credits, refunded_credits, refund_deferred_credits, created_at_utc, updated_at_utc) VALUES
		('pi_1',   'acct_secret_buyer_1', 'cus_1', 'cs_1', 'checkout', 20000000, 0, 5000000,       0, ?, ?),
		('pi_won', 'acct_secret_buyer_1', 'cus_1', 'cs_w', 'checkout',  1000000, 0,       0,       0, ?, ?),
		('pi_2',   'acct_secret_buyer_4', 'cus_4', 'cs_4', 'checkout',  4000000, 0, 4000000, 4000000, ?, ?)`,
		ts, ts, ts, ts, ts, ts)
	mustExecTest(t, s, `INSERT INTO prepaid_stripe_disputes (dispute_id, payment_intent_id, account_id, amount_credits, clawed_back_credits, shortfall_credits, status, created_at_utc, updated_at_utc) VALUES
		('dp_open', 'pi_1',   'acct_secret_buyer_1', 3000000, 3000000,       0, 'open', ?, ?),
		('dp_won',  'pi_won', 'acct_secret_buyer_1', 1000000,       0,       0, 'won',  ?, ?),
		('dp_lost', 'pi_2',   'acct_secret_buyer_4', 4000000, 2000000, 2000000, 'lost', ?, ?)`,
		ts, ts, ts, ts, ts, ts)

	// Unlimited subscriptions & invoices:
	// - buyer_2: $1 trial invoice + active monthly ($29.00) + prorated seat invoice ($0.50 = 50¢, MUST count as sub, NOT trial!)
	//   + rejected invoice (charge_id = 0, excluded) + revoked invoice (plan_fee_revocations, excluded)
	// - buyer_3: canceled trial sub + $1 trial invoice -> trial account, 100¢
	// - buyer_4: incomplete trial sub (abandoned checkout, no paid invoice) -> MUST NOT count as trial account!
	// - acct_secret_checkout: checkout-only partner attribution with active monthly ($29.00) + refunded invoice ($29.00 excluded via stripe event)
	mustExecTest(t, s, `INSERT INTO unlimited_subscriptions (account_id, stripe_subscription_id, mode, agents, status, created_at_utc, updated_at_utc) VALUES
		('acct_secret_buyer_2',  'sub_b2_trial',   'trial',   1, 'canceled',   ?, ?),
		('acct_secret_buyer_2',  'sub_b2_monthly', 'monthly', 1, 'active',     ?, ?),
		('acct_secret_buyer_3',  'sub_b3_trial',   'trial',   1, 'canceled',   ?, ?),
		('acct_secret_buyer_4',  'sub_b4_incomp',  'trial',   1, 'incomplete', ?, ?),
		('acct_secret_checkout', 'sub_chk_month',  'monthly', 1, 'active',     ?, ?)`,
		ts, ts, ts, ts, ts, ts, ts, ts, ts, ts)
	mustExecTest(t, s, `INSERT INTO plan_fee_charges (id, account_id, tier, event_type, model, price_credits, agents, funding, period_start_ms, period_end_ms, idempotency_key, created_at_utc) VALUES
		(10, 'acct_secret_buyer_2', 'unlimited', 'subscribe', 'm', 100, 1, 'stripe_subscription', 1, 2, 'stripe:inv_b2_revoked', ?),
		(11, 'acct_secret_buyer_2', 'unlimited', 'renew',     'm', 100, 1, 'stripe_subscription', 1, 2, 'stripe:inv_b2_leg_seat:seat:0', ?)`, ts, ts)
	mustExecTest(t, s, `INSERT INTO plan_fee_revocations (charge_id, account_id, reason, restore_credits, actor, idempotency_key, created_at_utc)
		VALUES (10, 'acct_secret_buyer_2', 'operator_refund', 100, 'operator', 'rev_10', ?)`, ts)
	mustExecTest(t, s, `INSERT INTO prepaid_stripe_events (event_id, event_type, payment_intent_id, account_id, processed_at_utc)
		VALUES ('evt_ref_chk', 'charge.refunded', 'pi_chk_ref', 'acct_secret_checkout', ?)`, ts)
	mustExecTest(t, s, `INSERT INTO unlimited_subscription_invoices (stripe_invoice_id, stripe_subscription_id, account_id, charge_id, payment_intent_id, amount_cents, invoice_kind, created_at_utc) VALUES
		('inv_b2_trial',    'sub_b2_trial',   'acct_secret_buyer_2',  1,  'pi_u1',        100, 'trial',   ?),
		('inv_b2_month',    'sub_b2_monthly', 'acct_secret_buyer_2',  2,  'pi_u2',       2900, 'monthly', ?),
		('inv_b2_seat50',   'sub_b2_monthly', 'acct_secret_buyer_2',  3,  'pi_u_seat50',   50, 'seat',    ?),
		('inv_b2_leg_seat', 'sub_b2_monthly', 'acct_secret_buyer_2',  11, 'pi_u_lseat',   100, '',        ?),
		('inv_b2_revoked',  'sub_b2_monthly', 'acct_secret_buyer_2',  10, 'pi_u_rev',    1900, 'monthly', ?),
		('inv_b2_reject',   'sub_b2_monthly', 'acct_secret_buyer_2',  0,  'pi_u3',       9900, 'monthly', ?),
		('inv_b3_trial',    'sub_b3_trial',   'acct_secret_buyer_3',  4,  'pi_u4',        100, 'trial',   ?),
		('inv_chk_month',   'sub_chk_month',  'acct_secret_checkout', 5,  'pi_chk_ok',   2900, 'monthly', ?),
		('inv_chk_ref',     'sub_chk_month',  'acct_secret_checkout', 6,  'pi_chk_ref',  2900, 'monthly', ?)`,
		ts, ts, ts, ts, ts, ts, ts, ts, ts)

	// Unspent deposits & promo credits.
	mustExecTest(t, s, `INSERT INTO prepaid_balances (account_id, paid_credits, spent_credits) VALUES
		('acct_secret_buyer_1', 25000000, 10000000),
		('acct_secret_buyer_4',  2000000,  3000000)`) // over-spent clamped to 0
	mustExecTest(t, s, `INSERT INTO promo_credit_balances (account_id, granted_credits, spent_credits) VALUES
		('acct_secret_buyer_1', 500000, 200000),
		('acct_secret_buyer_4', 100000,  50000)`)
	mustExecTest(t, s, `INSERT INTO promo_credit_charges (account_id, request_id, source_type, gross_credits, promo_credits, usdc_credits, created_at_utc) VALUES
		('acct_secret_buyer_1', 'req_p1', 'routed', 500000, 180000, 320000, ?),
		('acct_secret_buyer_4', 'req_p2', 'media',  100000,  40000,  60000, ?)`,
		ts, ts)

	// Routed holds & charges verifying #592 mutually-exclusive split:
	// std (1000 + 700 = 1700) + member (2000) + legacy (3000) + unlimited (400) + free (500) == 7600
	// Also verify free_access_applied=1 with member_discount_bps=500 lands ONLY in free_access_spend_credits.
	insertRouted := func(id, acct, funding, day, model string, wholesale, mdBps, unlim, free int, gross int64) {
		mustExecTest(t, s, `INSERT INTO routed_holds (hold_id, account_id, request_id, model, normalized_model, funding, day, max_prompt_tokens, max_output_tokens, bound_credits, prompt_rate_per_mtok, completion_rate_per_mtok, global_multiplier_ppm, wholesale_applied, member_discount_bps, unlimited_applied, free_access_applied, status, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, 100, 100, ?, 1000, 1000, 1000000, ?, ?, ?, ?, 'closed', ?)`,
			"h_"+id, acct, "r_"+id, model, model, funding, day, gross, wholesale, mdBps, unlim, free, ts)
		mustExecTest(t, s, `INSERT INTO routed_billing_charges (hold_id, request_id, account_id, model, normalized_model, funding, day, prompt_tokens, completion_tokens, prompt_rate_per_mtok, completion_rate_per_mtok, global_multiplier_ppm, wholesale_applied, unlimited_applied, free_access_applied, gross_credits, operator_credits, settle_reason, charged_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, 100, 100, 1000, 1000, 1000000, ?, ?, ?, ?, ?, 'ok', ?)`,
			"h_"+id, "r_"+id, acct, model, model, funding, day, wholesale, unlim, free, gross, gross, ts)
	}
	insertRouted("1", "acct_secret_buyer_1", "prepaid", "2026-12-20", "m1", 0, 0, 0, 0, 1000)
	insertRouted("2", "acct_secret_buyer_1", "prepaid", "2026-12-20", "m1", 1, 500, 0, 0, 2000)
	insertRouted("3", "acct_secret_buyer_1", "prepaid", "2026-12-20", "m1", 1, 0, 0, 0, 3000)
	insertRouted("4", "acct_secret_buyer_1", "prepaid", "2026-12-20", "m1", 0, 0, 1, 0, 400)
	insertRouted("5", "acct_secret_buyer_1", "prepaid", "2026-12-20", "m1", 0, 500, 0, 1, 500)
	insertRouted("6", "acct_secret_buyer_1", "allowance", "2026-12-20", "m1", 0, 0, 0, 0, 9999)
	insertRouted("7", "acct_secret_buyer_4", "prepaid", "2026-12-20", "m1", 0, 0, 0, 0, 700)

	// Media prepaid spend.
	mustExecTest(t, s, `INSERT INTO media_billing_charges (hold_id, request_id, account_id, model, kind, size, funding, day, held_units, billed_units, unit_credits, bound_credits, gross_credits, refunded_credits, operator_credits, outcome, charged_at) VALUES
		('mh1', 'mr1', 'acct_secret_buyer_1', 'img1', 'image', '1024', 'prepaid',   '2026-12-20', 1, 1, 800, 800, 800, 0, 800, 'succeeded', ?),
		('mh2', 'mr2', 'acct_secret_buyer_1', 'img1', 'image', '1024', 'allowance', '2026-12-20', 1, 1, 500, 500, 500, 0, 500, 'succeeded', ?)`,
		ts, ts)

	// Affiliate ledger commissions.
	mustExecTest(t, s, `INSERT INTO affiliate_ledger (referrer_account_id, referred_account_id, source_type, source_ref_id, model, paid_spend_credits, net_margin_credits, rate_bps, commission_credits, settled_credits, tier_at_accrual, status, accrued_at_utc, mature_at_utc) VALUES
		('acct_ref_alpha', 'acct_secret_buyer_1', 'routed', 'ref1', 'm1', 1000, 500, 1000, 100, 0, 'starter', 'pending',   ?, ?),
		('acct_ref_alpha', 'acct_secret_buyer_1', 'routed', 'ref2', 'm1', 2000, 900, 1000, 200, 0, 'starter', 'available', ?, ?),
		('acct_ref_alpha', 'acct_secret_buyer_1', 'routed', 'ref3', 'm1', 3000, 900, 1000, 300, 300, 'starter', 'converted', ?, ?),
		('acct_ref_alpha', 'acct_secret_buyer_1', 'routed', 'ref4', 'm1', 4000, 900, 1000, 400, 0, 'starter', 'void',      ?, ?)`,
		ts, ts, ts, ts, ts, ts, ts, ts)

	// Wholesale account ws_1: balance, promo, deposit qualifying for builder member tier,
	// legacy plan subscription, key budgets (one with secret, one with NULL budget_credits),
	// current-month routed spend including promo portion + unlimited_applied + free_access_applied.
	mustExecTest(t, s, `INSERT INTO prepaid_balances (account_id, paid_credits, spent_credits) VALUES ('acct_ws_1', 30000000, 12000000)`)
	mustExecTest(t, s, `INSERT INTO promo_credit_balances (account_id, granted_credits, spent_credits) VALUES ('acct_ws_1', 1000000, 250000)`)
	mustExecTest(t, s, `INSERT INTO prepaid_payments (payer, nonce, account_id, pay_to, amount_credits, from_block, valid_before, status, tx_hash, created_at_utc, checked_at_utc, closed_at_utc)
		VALUES ('0xws', 'wn1', 'acct_ws_1', '0xpay', 20000000, 1, 9999, 'credited', '0xwtx1', ?, ?, ?)`,
		now.Add(-48*time.Hour).Format(time.RFC3339Nano), ts, now.Add(-48*time.Hour).Format(time.RFC3339Nano))
	mustExecTest(t, s, `INSERT INTO plan_subscriptions (account_id, tier, price_credits, wholesale_tier, daily_bonus_tokens, started_at_utc, expires_at_utc, auto_renew, status, updated_at_utc)
		VALUES ('acct_ws_1', 'pro', 49000000, 't2', 0, ?, ?, 0, 'active', ?)`, ts, ts, ts)
	mustExecTest(t, s, `INSERT INTO prepaid_key_budgets (account_id, key_id, budget_credits, spent_credits, budget_interval, budget_period_start_utc, spend_alert_webhook_url, spend_alert_signing_secret, updated_at_utc) VALUES
		('acct_ws_1', 'key_alpha', 5000000, 1200000, 'monthly', '2026-12-01T00:00:00Z', 'https://secret.example/hook', 'whsec_super_secret', ?),
		('acct_ws_1', 'key_null',  NULL,          0, 'none',    '',                     '',                          '',                   ?)`, ts, ts)
	insertRouted("ws_cur_1", "acct_ws_1", "prepaid", "2026-12-10", "glm-5.3", 0, 0, 0, 0, 6000000)
	insertRouted("ws_cur_2", "acct_ws_1", "prepaid", "2026-12-12", "other-model", 0, 0, 0, 0, 2000000)
	insertRouted("ws_unlim", "acct_ws_1", "prepaid", "2026-12-13", "glm-5.3", 0, 0, 1, 0, 9999999)
	insertRouted("ws_free", "acct_ws_1", "prepaid", "2026-12-14", "glm-5.3", 0, 0, 0, 1, 8888888)
	insertRouted("ws_prev", "acct_ws_1", "prepaid", "2026-11-30", "glm-5.3", 0, 0, 0, 0, 9000000)
	// Mark 500k of ws_cur_1 as promo-funded -> eligible cash spend for glm-5.3 is 5.5M (NOT 6M, NOT 24.8M!).
	mustExecTest(t, s, `INSERT INTO promo_credit_charges (account_id, request_id, source_type, gross_credits, promo_credits, usdc_credits, created_at_utc)
		VALUES ('acct_ws_1', 'r_ws_cur_1', 'routed', 6000000, 500000, 5500000, ?)`, ts)
	mustExecTest(t, s, `INSERT INTO media_billing_charges (hold_id, request_id, account_id, model, kind, size, funding, day, held_units, billed_units, unit_credits, bound_credits, gross_credits, refunded_credits, operator_credits, outcome, charged_at) VALUES
		('mh_ws', 'mr_ws', 'acct_ws_1', 'img1', 'image', '1024', 'prepaid', '2026-12-15', 1, 1, 500000, 500000, 500000, 0, 500000, 'succeeded', ?)`, ts)

	// Promo-only wholesale account must report found=true.
	mustExecTest(t, s, `INSERT INTO promo_credit_balances (account_id, granted_credits, spent_credits) VALUES ('acct_ws_promo', 100000, 0)`)

	got, err := s.PartnerChannelSummary(ctx, []PartnerWholesaleAccountSpec{
		{
			AccountID:               "acct_ws_1",
			Label:                   "House Pool",
			Notes:                   "Primary",
			RebateModel:             "glm-5.3",
			RebateMinMonthlyCredits: 5_000_000,
			RebateBps:               500,
		},
		{AccountID: "acct_ws_1", Label: "DupIgnored"},
		{AccountID: "acct_ws_promo", Label: "PromoOnly"},
		{AccountID: "acct_ws_missing", Label: "Missing"},
	}, now)
	if err != nil {
		t.Fatalf("PartnerChannelSummary: %v", err)
	}

	if !got.MemberDiscountColumnAvailable {
		t.Fatalf("expected member_discount_column_available=true")
	}
	// 4 link unblocked + 1 checkout-only = 5 attributed signups.
	if got.VerifiedClicks != 35 || got.AttributedSignups != 5 || got.BlockedSignups != 1 || got.EnrolledPartnersCount != 1 {
		t.Fatalf("unexpected funnel: clicks=%d attr=%d blocked=%d enrolled=%d", got.VerifiedClicks, got.AttributedSignups, got.BlockedSignups, got.EnrolledPartnersCount)
	}
	// buyer_1 (crypto+stripe), buyer_2 (unlimited monthly/seat), buyer_4 (crypto), acct_secret_checkout (unlimited monthly); buyer_3 trial-only excluded.
	if got.UniquePayingBuyers != 4 {
		t.Fatalf("unique_paying_buyers=%d, want 4", got.UniquePayingBuyers)
	}
	if got.CryptoPAYGCredits != 12_000_000 {
		t.Fatalf("crypto_payg_credits=%d, want 12000000", got.CryptoPAYGCredits)
	}
	if got.StripePAYGGrossCredits != 25_000_000 || got.StripePAYGRefundedCredits != 9_000_000 || got.StripePAYGRefundDeferredCredits != 4_000_000 || got.StripePAYGDisputedCredits != 7_000_000 || got.StripePAYGNetCredits != 13_000_000 {
		t.Fatalf("stripe=gross:%d refunded:%d deferred:%d disputed:%d net:%d, want 25M/9M/4M/7M/13M",
			got.StripePAYGGrossCredits, got.StripePAYGRefundedCredits, got.StripePAYGRefundDeferredCredits, got.StripePAYGDisputedCredits, got.StripePAYGNetCredits)
	}
	if got.StripePAYGGrossCredits-(got.StripePAYGRefundedCredits-got.StripePAYGRefundDeferredCredits)-got.StripePAYGDisputedCredits != got.StripePAYGNetCredits {
		t.Fatalf("stripe fields do not reconcile: gross=%d refunded=%d deferred=%d disputed=%d net=%d",
			got.StripePAYGGrossCredits, got.StripePAYGRefundedCredits, got.StripePAYGRefundDeferredCredits, got.StripePAYGDisputedCredits, got.StripePAYGNetCredits)
	}
	// active_paid: buyer_2 + checkout = 2; trial_only: buyer_3 = 1 (buyer_4 incomplete excluded).
	if got.UnlimitedActivePaidAccounts != 2 || got.UnlimitedTrialAccounts != 1 {
		t.Fatalf("unlimited accounts: active_paid=%d trial=%d, want 2/1", got.UnlimitedActivePaidAccounts, got.UnlimitedTrialAccounts)
	}
	// trial: inv_b2_trial (100) + inv_b3_trial (100) = 200
	// sub: inv_b2_month (2900) + inv_b2_seat50 (50) + inv_b2_leg_seat (100) + inv_chk_month (2900) = 5950
	if got.UnlimitedTrialCents != 200 || got.UnlimitedSubscriptionCents != 5950 {
		t.Fatalf("unlimited cents: trial=%d sub=%d, want 200/5950", got.UnlimitedTrialCents, got.UnlimitedSubscriptionCents)
	}
	if got.RoutedSpendCredits != 7600 || got.MediaSpendCredits != 800 {
		t.Fatalf("spend: routed=%d media=%d, want 7600/800", got.RoutedSpendCredits, got.MediaSpendCredits)
	}
	// Exact mutually-exclusive split sum identity.
	if got.StandardPAYGCredits != 1700 || got.MemberTierCredits != 2000 || got.LegacyWholesaleCredits != 3000 || got.UnlimitedSpendCredits != 400 || got.FreeAccessSpendCredits != 500 {
		t.Fatalf("split: std=%d member=%d legacy=%d unlim=%d free=%d", got.StandardPAYGCredits, got.MemberTierCredits, got.LegacyWholesaleCredits, got.UnlimitedSpendCredits, got.FreeAccessSpendCredits)
	}
	if got.StandardPAYGCredits+got.MemberTierCredits+got.LegacyWholesaleCredits+got.UnlimitedSpendCredits+got.FreeAccessSpendCredits != got.RoutedSpendCredits {
		t.Fatalf("split does not sum to routed_spend_credits")
	}
	if got.EligibleUSDCSpendCredits != 6000 {
		t.Fatalf("eligible_usdc_spend_credits=%d, want 6000", got.EligibleUSDCSpendCredits)
	}
	if got.UnspentDepositCredits != 15_000_000 {
		t.Fatalf("unspent_deposit_credits=%d, want 15000000", got.UnspentDepositCredits)
	}
	if got.PromoGrantedCredits != 600_000 || got.PromoSpentCredits != 250_000 || got.PromoBurnCredits != 220_000 {
		t.Fatalf("promo: granted=%d spent=%d burn=%d, want 600k/250k/220k", got.PromoGrantedCredits, got.PromoSpentCredits, got.PromoBurnCredits)
	}
	if got.Commissions.PendingCredits != 100 || got.Commissions.AvailableCredits != 200 || got.Commissions.ConvertedCredits != 300 || got.Commissions.VoidCredits != 400 || got.Commissions.TotalAccruedCredits != 600 {
		t.Fatalf("commissions=%+v", got.Commissions)
	}

	// Leaderboard: idle omitted, alpha ranked before beta, not truncated.
	if got.AffiliatesTotal != 2 || got.AffiliatesTruncated || len(got.Affiliates) != 2 || got.Affiliates[0].Code != "alpha" || got.Affiliates[1].Code != "beta" {
		t.Fatalf("unexpected affiliates: total=%d trunc=%v rows=%+v", got.AffiliatesTotal, got.AffiliatesTruncated, got.Affiliates)
	}
	if !got.Affiliates[0].IsEnrolledPartner || got.Affiliates[1].IsEnrolledPartner {
		t.Fatalf("unexpected is_enrolled_partner flags: %+v", got.Affiliates)
	}
	if got.Affiliates[0].StandardPAYGCredits != 1000 || got.Affiliates[1].StandardPAYGCredits != 700 {
		t.Fatalf("unexpected per-affiliate standard_payg_credits: alpha=%d beta=%d", got.Affiliates[0].StandardPAYGCredits, got.Affiliates[1].StandardPAYGCredits)
	}

	// Wholesale deduped to 3 rows (acct_ws_1, acct_ws_promo, acct_ws_missing).
	if len(got.WholesaleAccounts) != 3 {
		t.Fatalf("wholesale count=%d, want 3", len(got.WholesaleAccounts))
	}
	ws := got.WholesaleAccounts[0]
	if !ws.Found || ws.Label != "House Pool" || ws.PaidCredits != 30_000_000 || ws.SpentCredits != 12_000_000 || ws.RemainingCredits != 18_000_000 {
		t.Fatalf("ws balance=%+v", ws)
	}
	if ws.PromoGrantedCredits != 1_000_000 || ws.PromoSpentCredits != 250_000 {
		t.Fatalf("ws promo=%+v", ws)
	}
	if ws.MemberTier.Tier != "builder" || ws.MemberTier.Deposits30dCredits != 20_000_000 || ws.MemberTier.NextTier != "pro" || ws.MemberTier.NextTierShortfallCredits != 29_000_000 {
		t.Fatalf("ws member tier=%+v", ws.MemberTier)
	}
	if ws.LegacyPlanTier != "pro" || ws.LegacyPlanStatus != "active" {
		t.Fatalf("ws legacy plan=%s/%s", ws.LegacyPlanTier, ws.LegacyPlanStatus)
	}
	if len(ws.KeyBudgets) != 2 || ws.KeyBudgets[0].KeyID != "key_alpha" || ws.KeyBudgets[0].BudgetCredits == nil || *ws.KeyBudgets[0].BudgetCredits != 5_000_000 || ws.KeyBudgets[1].KeyID != "key_null" || ws.KeyBudgets[1].BudgetCredits != nil {
		t.Fatalf("ws key budgets=%+v", ws.KeyBudgets)
	}
	// unlimited_applied and free_access_applied excluded from month routed spend.
	if ws.MonthRoutedSpendCredits != 8_000_000 || ws.MonthMediaSpendCredits != 500_000 {
		t.Fatalf("ws month spend=%d/%d, want 8M/500k", ws.MonthRoutedSpendCredits, ws.MonthMediaSpendCredits)
	}
	// Cash spend for glm-5.3 = 6M - 500k promo = 5.5M -> 5% rebate = 275k.
	if ws.Rebate.Month != "2026-12" || ws.Rebate.EligibleSpendCredits != 5_500_000 || !ws.Rebate.Qualified || ws.Rebate.EstimatedRebateCredits != 275_000 {
		t.Fatalf("ws rebate=%+v, want 5.5M qualified 275k", ws.Rebate)
	}
	if !got.WholesaleAccounts[1].Found {
		t.Fatalf("promo-only wholesale account must report found=true")
	}
	if got.WholesaleAccounts[2].Found {
		t.Fatalf("missing wholesale account must report found=false")
	}

	// Privacy check: serialized JSON must never leak end-user account IDs, referrer account IDs, or webhook secrets.
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	payload := string(raw)
	for _, forbidden := range []string{
		"acct_secret_buyer_1",
		"acct_secret_buyer_2",
		"acct_secret_buyer_3",
		"acct_secret_buyer_4",
		"acct_secret_blocked",
		"acct_secret_checkout",
		"acct_ref_alpha",
		"acct_ref_beta",
		"acct_ref_idle",
		"https://secret.example/hook",
		"whsec_super_secret",
	} {
		if strings.Contains(payload, forbidden) {
			t.Fatalf("channel response leaked forbidden value %q", forbidden)
		}
	}
}

func TestPartnerChannelSummaryWithoutMemberDiscountColumnAndCaps(t *testing.T) {
	s, ctx, _ := pSetup(t)
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	ts := now.Format(time.RFC3339Nano)

	// Recreate routed_holds without member_discount_bps to verify graceful degradation.
	mustExecTest(t, s, `DROP TABLE routed_holds`)
	mustExecTest(t, s, `CREATE TABLE routed_holds (
		hold_id TEXT PRIMARY KEY,
		account_id TEXT NOT NULL,
		request_id TEXT NOT NULL UNIQUE
	)`)
	mustExecTest(t, s, `INSERT INTO affiliate_attributions (referred_account_id, referrer_account_id, referral_code, source, attributed_at_utc, expires_at_utc, blocked_reason, first_deposit_bonus_granted)
		VALUES ('acct_b1', 'acct_r1', 'r1code', 'link', ?, ?, '', 0)`, ts, ts)
	mustExecTest(t, s, `INSERT INTO routed_holds (hold_id, account_id, request_id) VALUES ('h1', 'acct_b1', 'req1')`)
	mustExecTest(t, s, `INSERT INTO routed_billing_charges (hold_id, request_id, account_id, model, normalized_model, funding, day, prompt_tokens, completion_tokens, prompt_rate_per_mtok, completion_rate_per_mtok, global_multiplier_ppm, wholesale_applied, gross_credits, operator_credits, settle_reason, charged_at)
		VALUES ('h1', 'req1', 'acct_b1', 'm1', 'm1', 'prepaid', '2026-12-20', 10, 10, 1000, 1000, 1000000, 1, 1234, 1234, 'ok', ?)`, ts)

	// Verify >100 affiliates cap and truncation metadata.
	for i := 0; i < 105; i++ {
		code := fmt.Sprintf("aff_%03d", i)
		acct := fmt.Sprintf("acct_r_%03d", i)
		mustExecTest(t, s, `INSERT INTO affiliate_profiles (account_id, code, is_vanity, created_at_utc, updated_at_utc) VALUES (?, ?, 0, ?, ?)`, acct, code, ts, ts)
		mustExecTest(t, s, `INSERT INTO affiliate_click_counts (code, day, clicks) VALUES (?, '2026-12-20', ?)`, code, i+1)
	}

	got, err := s.PartnerChannelSummary(ctx, nil, now)
	if err != nil {
		t.Fatalf("PartnerChannelSummary: %v", err)
	}
	if got.MemberDiscountColumnAvailable {
		t.Fatalf("expected member_discount_column_available=false")
	}
	if got.LegacyWholesaleCredits != 1234 || got.MemberTierCredits != 0 {
		t.Fatalf("unexpected fallback split: legacy=%d member=%d", got.LegacyWholesaleCredits, got.MemberTierCredits)
	}
	if got.AffiliatesTotal != 105 || !got.AffiliatesTruncated || len(got.Affiliates) != PartnerChannelMaxAffiliates {
		t.Fatalf("affiliates total=%d trunc=%v len=%d, want 105/true/%d", got.AffiliatesTotal, got.AffiliatesTruncated, len(got.Affiliates), PartnerChannelMaxAffiliates)
	}
	if got.Affiliates[0].Code != "aff_104" {
		t.Fatalf("expected highest clicks first, got %s", got.Affiliates[0].Code)
	}

	// Verify NormalizePartnerCode rejects "channel".
	if _, err := NormalizePartnerCode("channel"); err == nil {
		t.Fatalf("expected NormalizePartnerCode to reject 'channel'")
	}

	// Verify >50 unique wholesale accounts rejected.
	tooMany := make([]PartnerWholesaleAccountSpec, PartnerChannelMaxWholesaleAccounts+1)
	for i := range tooMany {
		tooMany[i] = PartnerWholesaleAccountSpec{AccountID: fmt.Sprintf("acct_ws_%d", i)}
	}
	if _, err := s.PartnerChannelSummary(ctx, tooMany, now); err == nil {
		t.Fatalf("expected error for >50 wholesale accounts")
	}
	// Verify >200 raw duplicate specs rejected.
	tooManyDups := make([]PartnerWholesaleAccountSpec, PartnerChannelMaxWholesaleInputSpecs+1)
	for i := range tooManyDups {
		tooManyDups[i] = PartnerWholesaleAccountSpec{AccountID: "acct_dup"}
	}
	if _, err := s.PartnerChannelSummary(ctx, tooManyDups, now); err == nil {
		t.Fatalf("expected error for >200 raw wholesale specs")
	}
}
