package billing

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestAccountHasSignInRecognizesNonOAuthRecords(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	cfg := enableUnlimitedSalesForTest(t, store)
	cfg.MaxActiveSubscribers = 100
	store.SetUnlimitedPlanConfig(cfg)

	stamp := grantTestNow.Format(time.RFC3339Nano)
	expiredStartMs := grantTestNow.Add(-60 * 24 * time.Hour).UnixMilli()
	expiredEndMs := grantTestNow.Add(-30 * 24 * time.Hour).UnixMilli()

	cases := []struct {
		name  string
		seed  func(t *testing.T, acct string)
		check func(t *testing.T, acct string)
	}{
		{
			name: "affiliate_profiles",
			seed: func(t *testing.T, acct string) {
				mustExecTest(t, store, `INSERT INTO affiliate_profiles (account_id, code, created_at_utc, updated_at_utc) VALUES (?, ?, ?, ?)`, acct, "code_"+acct, stamp, stamp)
			},
		},
		{
			name: "partners",
			seed: func(t *testing.T, acct string) {
				mustExecTest(t, store, `INSERT INTO partners (code, account_id, unlimited_share_bps, attribution_term_days, created_at_utc, updated_at_utc) VALUES (?, ?, 1000, 90, ?, ?)`, "ptn_"+acct, acct, stamp, stamp)
			},
		},
		{
			name: "prepaid_balances",
			seed: func(t *testing.T, acct string) {
				mustExecTest(t, store, `INSERT INTO prepaid_balances (account_id, paid_credits, spent_credits) VALUES (?, 0, 0)`, acct)
			},
		},
		{
			name: "promo_credit_balances",
			seed: func(t *testing.T, acct string) {
				mustExecTest(t, store, `INSERT INTO promo_credit_balances (account_id, granted_credits, spent_credits) VALUES (?, 0, 0)`, acct)
			},
		},
		{
			name: "prepaid_stripe_customers",
			seed: func(t *testing.T, acct string) {
				mustExecTest(t, store, `INSERT INTO prepaid_stripe_customers (account_id, stripe_customer_id, created_at_utc, updated_at_utc) VALUES (?, ?, ?, ?)`, acct, "cus_"+acct, stamp, stamp)
			},
		},
		{
			name: "unlimited_subscriptions_canceled",
			seed: func(t *testing.T, acct string) {
				mustExecTest(t, store, `INSERT INTO unlimited_subscriptions (account_id, stripe_subscription_id, mode, agents, status, current_period_start_ms, current_period_end_ms, created_at_utc, updated_at_utc) VALUES (?, ?, 'monthly', 1, 'canceled', ?, ?, ?, ?)`, acct, "sub_"+acct, expiredStartMs, expiredEndMs, stamp, stamp)
			},
		},
		{
			name: "plan_subscriptions",
			seed: func(t *testing.T, acct string) {
				mustExecTest(t, store, `INSERT INTO plan_subscriptions (account_id, tier, price_credits, wholesale_tier, daily_bonus_tokens, started_at_utc, expires_at_utc, status, updated_at_utc) VALUES (?, 'starter', 1000000, 't1', 0, ?, ?, 'expired', ?)`, acct, stamp, stamp, stamp)
			},
		},
		{
			name: "pass_subscriptions",
			seed: func(t *testing.T, acct string) {
				mustExecTest(t, store, `INSERT INTO pass_subscriptions (account_id, tier, stripe_subscription_id, status, created_at_utc, updated_at_utc) VALUES (?, 'pass', ?, 'canceled', ?, ?)`, acct, "psub_"+acct, stamp, stamp)
			},
		},
		{
			name: "plan_fee_charges_expired",
			seed: func(t *testing.T, acct string) {
				mustExecTest(t, store, `INSERT INTO plan_fee_charges (account_id, tier, event_type, model, price_credits, agents, funding, period_start_ms, period_end_ms, idempotency_key, created_at_utc) VALUES (?, 'unlimited', 'subscribe', ?, 1000000, 1, 'balance', ?, ?, ?, ?)`, acct, UnlimitedModel, expiredStartMs, expiredEndMs, "fee_"+acct, stamp)
			},
		},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			acct := fmt.Sprintf("acct_otp_%d", i)
			if known, err := accountHasSignInTx(ctx, store.db, acct); err != nil || known {
				t.Fatalf("before seed: known=%v err=%v, want false/nil", known, err)
			}
			tc.seed(t, acct)
			if known, err := accountHasSignInTx(ctx, store.db, acct); err != nil || !known {
				t.Fatalf("after seed: known=%v err=%v, want true/nil", known, err)
			}
			if _, err := store.GrantCredits(ctx, GrantCreditsInput{
				AccountID: acct, AmountUSD: 5, Note: "email otp credit", IdempotencyKey: "cg-" + acct,
			}, grantTestNow); err != nil {
				t.Fatalf("GrantCredits(%s): %v", tc.name, err)
			}
			if _, err := store.GrantSupportCredits(ctx, GrantCreditsInput{
				AccountID: acct, AmountUSD: 5, Note: "email otp support credit", IdempotencyKey: "scg-" + acct,
			}, grantTestNow); err != nil {
				t.Fatalf("GrantSupportCredits(%s): %v", tc.name, err)
			}
			if _, err := store.GrantUnlimited(ctx, GrantUnlimitedInput{
				AccountID: acct, Note: "email otp unlimited", IdempotencyKey: "ug-" + acct,
			}, grantTestNow); err != nil {
				t.Fatalf("GrantUnlimited(%s): %v", tc.name, err)
			}
			if tc.check != nil {
				tc.check(t, acct)
			}
		})
	}
}

func TestAccountHasSignInRejectsClosedAccounts(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	cfg := enableUnlimitedSalesForTest(t, store)
	store.SetUnlimitedPlanConfig(cfg)
	stamp := grantTestNow.Format(time.RFC3339Nano)
	expiredStartMs := grantTestNow.Add(-60 * 24 * time.Hour).UnixMilli()
	expiredEndMs := grantTestNow.Add(-30 * 24 * time.Hour).UnixMilli()

	for _, tc := range []struct {
		name     string
		acct     string
		erasedAt string
	}{
		{"pending_erasure", "acct_closed_pending", ""},
		{"erased", "acct_closed_erased", stamp},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Insert closure first with erased_at_utc = '' so late-write triggers
			// don't strip identity links when testing the pending-erasure case.
			mustExecTest(t, store, `INSERT INTO account_github_links (account_id, github_user_id, updated_at_utc) VALUES (?, ?, ?)`, tc.acct, 9001, stamp)
			mustExecTest(t, store, `INSERT INTO account_google_links (account_id, google_user_id, updated_at_utc) VALUES (?, ?, ?)`, tc.acct, "goog_"+tc.acct, stamp)
			mustExecTest(t, store, `INSERT INTO account_wallet_links (account_id, chain, wallet_address, wallet_key, updated_at_utc) VALUES (?, 'evm', '0x1111111111111111111111111111111111111111', '0x1111111111111111111111111111111111111111', ?)`, tc.acct, stamp)
			mustExecTest(t, store, `INSERT INTO affiliate_profiles (account_id, code, created_at_utc, updated_at_utc) VALUES (?, ?, ?, ?)`, tc.acct, "code_"+tc.acct, stamp, stamp)
			mustExecTest(t, store, `INSERT INTO prepaid_balances (account_id, paid_credits, spent_credits) VALUES (?, 5000000, 0)`, tc.acct)
			mustExecTest(t, store, `INSERT INTO promo_credit_balances (account_id, granted_credits, spent_credits) VALUES (?, 5000000, 0)`, tc.acct)
			mustExecTest(t, store, `INSERT INTO prepaid_stripe_customers (account_id, stripe_customer_id, created_at_utc, updated_at_utc) VALUES (?, ?, ?, ?)`, tc.acct, "cus_"+tc.acct, stamp, stamp)
			mustExecTest(t, store, `INSERT INTO unlimited_subscriptions (account_id, stripe_subscription_id, mode, agents, status, current_period_start_ms, current_period_end_ms, created_at_utc, updated_at_utc) VALUES (?, ?, 'monthly', 1, 'canceled', ?, ?, ?, ?)`, tc.acct, "sub_"+tc.acct, expiredStartMs, expiredEndMs, stamp, stamp)
			mustExecTest(t, store, `INSERT INTO plan_subscriptions (account_id, tier, price_credits, wholesale_tier, daily_bonus_tokens, started_at_utc, expires_at_utc, status, updated_at_utc) VALUES (?, 'starter', 1000000, 't1', 0, ?, ?, 'expired', ?)`, tc.acct, stamp, stamp, stamp)
			mustExecTest(t, store, `INSERT INTO pass_subscriptions (account_id, tier, stripe_subscription_id, status, created_at_utc, updated_at_utc) VALUES (?, 'pass', ?, 'canceled', ?, ?)`, tc.acct, "psub_"+tc.acct, stamp, stamp)
			mustExecTest(t, store, `INSERT INTO plan_fee_charges (account_id, tier, event_type, model, price_credits, agents, funding, period_start_ms, period_end_ms, idempotency_key, created_at_utc) VALUES (?, 'unlimited', 'subscribe', ?, 1000000, 1, 'balance', ?, ?, ?, ?)`, tc.acct, UnlimitedModel, expiredStartMs, expiredEndMs, "fee_"+tc.acct, stamp)

			if known, err := accountHasSignInTx(ctx, store.db, tc.acct); err != nil || !known {
				t.Fatalf("before closure: known=%v err=%v, want true/nil", known, err)
			}
			mustExecTest(t, store, `INSERT INTO account_closures (account_id, closed_at_utc, erased_at_utc) VALUES (?, ?, ?)`, tc.acct, stamp, tc.erasedAt)

			if known, err := accountHasSignInTx(ctx, store.db, tc.acct); err != nil || known {
				t.Fatalf("after closure: known=%v err=%v, want false/nil", known, err)
			}
			if _, err := store.GrantCredits(ctx, GrantCreditsInput{
				AccountID: tc.acct, AmountUSD: 5, Note: "should fail", IdempotencyKey: "cg-" + tc.acct,
			}, grantTestNow); !errors.Is(err, ErrCreditGrantUnknownAccount) {
				t.Fatalf("GrantCredits on closed account = %v, want ErrCreditGrantUnknownAccount", err)
			}
			if _, err := store.GrantSupportCredits(ctx, GrantCreditsInput{
				AccountID: tc.acct, AmountUSD: 5, Note: "should fail", IdempotencyKey: "scg-" + tc.acct,
			}, grantTestNow); !errors.Is(err, ErrCreditGrantUnknownAccount) {
				t.Fatalf("GrantSupportCredits on closed account = %v, want ErrCreditGrantUnknownAccount", err)
			}
			if _, err := store.GrantUnlimited(ctx, GrantUnlimitedInput{
				AccountID: tc.acct, Note: "should fail", IdempotencyKey: "ug-" + tc.acct,
			}, grantTestNow); !errors.Is(err, ErrUnlimitedGrantUnknownAccount) {
				t.Fatalf("GrantUnlimited on closed account = %v, want ErrUnlimitedGrantUnknownAccount", err)
			}
		})
	}
}

func TestAccountHasSignInRejectsUnknownAndResellerOnlyAccounts(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	cfg := enableUnlimitedSalesForTest(t, store)
	store.SetUnlimitedPlanConfig(cfg)
	stamp := grantTestNow.Format(time.RFC3339Nano)

	// Penalty-only and reseller/child-key-only rows must not make an account grant-eligible.
	mustExecTest(t, store, `INSERT INTO account_freezes (account_id, source, note, frozen_at_utc) VALUES ('acct_freeze_only', 'operator', 'review', ?)`, stamp)
	mustExecTest(t, store, `INSERT INTO account_card_blocks (account_id, note, blocked_at_utc) VALUES ('acct_cardblock_only', 'block', ?)`, stamp)
	mustExecTest(t, store, `INSERT INTO reseller_accounts (account_id, status, created_at_utc, updated_at_utc) VALUES ('acct_reseller_only', 'active', ?, ?)`, stamp, stamp)
	mustExecTest(t, store, `INSERT INTO reseller_accounts (account_id, status, created_at_utc, updated_at_utc) VALUES ('acct_reseller_child_only', 'active', ?, ?)`, stamp, stamp)
	mustExecTest(t, store, `INSERT INTO prepaid_key_budgets (account_id, key_id, is_reseller_child, updated_at_utc) VALUES ('acct_reseller_child_only', 'key_child_1', 1, ?)`, stamp)

	for _, acct := range []string{
		"acct_typo",
		"acct_freeze_only",
		"acct_cardblock_only",
		"acct_reseller_only",
		"acct_reseller_child_only",
	} {
		t.Run(acct, func(t *testing.T) {
			if known, err := accountHasSignInTx(ctx, store.db, acct); err != nil || known {
				t.Fatalf("known=%v err=%v, want false/nil", known, err)
			}
			if _, err := store.GrantCredits(ctx, GrantCreditsInput{
				AccountID: acct, AmountUSD: 5, Note: "should fail", IdempotencyKey: "cg-" + acct,
			}, grantTestNow); !errors.Is(err, ErrCreditGrantUnknownAccount) {
				t.Fatalf("GrantCredits = %v, want ErrCreditGrantUnknownAccount", err)
			}
			if _, err := store.GrantUnlimited(ctx, GrantUnlimitedInput{
				AccountID: acct, Note: "should fail", IdempotencyKey: "ug-" + acct,
			}, grantTestNow); !errors.Is(err, ErrUnlimitedGrantUnknownAccount) {
				t.Fatalf("GrantUnlimited = %v, want ErrUnlimitedGrantUnknownAccount", err)
			}
		})
	}
}

func TestAccountHasSignInQueryPlanIndexedOnly(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()

	assertIndexedPlan := func(phase string) {
		t.Helper()
		rows, err := store.db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+accountHasSignInSQL, "acct_plan_probe")
		if err != nil {
			t.Fatalf("%s: EXPLAIN QUERY PLAN: %v", phase, err)
		}
		defer rows.Close()
		var details []string
		var searchCount int
		for rows.Next() {
			var id, parent, notused int
			var detail string
			if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
				t.Fatalf("%s: scan plan row: %v", phase, err)
			}
			details = append(details, detail)
			upper := strings.ToUpper(detail)
			if upper == "SCAN CONSTANT ROW" {
				continue
			}
			if strings.Contains(upper, "SCAN ") {
				t.Fatalf("%s: unindexed SCAN in accountHasSignInSQL plan: %s", phase, detail)
			}
			if strings.HasPrefix(upper, "SEARCH ") {
				searchCount++
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("%s: rows err: %v", phase, err)
		}
		if searchCount != 13 {
			t.Fatalf("%s: expected 13 indexed SEARCH steps (account_closures + 12 tables), got %d: %v", phase, searchCount, details)
		}
	}

	assertIndexedPlan("fresh_schema")

	// Seed synthetic rows across tables and ANALYZE to confirm the planner stays indexed.
	stamp := grantTestNow.Format(time.RFC3339Nano)
	for i := 0; i < 20; i++ {
		acct := fmt.Sprintf("acct_syn_%d", i)
		mustExecTest(t, store, `INSERT INTO account_github_links (account_id, github_user_id, updated_at_utc) VALUES (?, ?, ?)`, acct, 1000+i, stamp)
		mustExecTest(t, store, `INSERT INTO account_google_links (account_id, google_user_id, updated_at_utc) VALUES (?, ?, ?)`, acct, fmt.Sprintf("g_%d", i), stamp)
		mustExecTest(t, store, `INSERT INTO account_wallet_links (account_id, chain, wallet_address, wallet_key, updated_at_utc) VALUES (?, 'evm', ?, ?, ?)`, acct, fmt.Sprintf("0x%040x", i+1), fmt.Sprintf("0x%040x", i+1), stamp)
		mustExecTest(t, store, `INSERT INTO affiliate_profiles (account_id, code, created_at_utc, updated_at_utc) VALUES (?, ?, ?, ?)`, acct, fmt.Sprintf("syn_%d", i), stamp, stamp)
		mustExecTest(t, store, `INSERT INTO partners (code, account_id, unlimited_share_bps, attribution_term_days, created_at_utc, updated_at_utc) VALUES (?, ?, 1000, 90, ?, ?)`, fmt.Sprintf("ptn_syn_%d", i), acct, stamp, stamp)
		mustExecTest(t, store, `INSERT INTO prepaid_balances (account_id, paid_credits, spent_credits) VALUES (?, 0, 0)`, acct)
		mustExecTest(t, store, `INSERT INTO promo_credit_balances (account_id, granted_credits, spent_credits) VALUES (?, 0, 0)`, acct)
		mustExecTest(t, store, `INSERT INTO prepaid_stripe_customers (account_id, stripe_customer_id, created_at_utc, updated_at_utc) VALUES (?, ?, ?, ?)`, acct, fmt.Sprintf("cus_syn_%d", i), stamp, stamp)
		mustExecTest(t, store, `INSERT INTO unlimited_subscriptions (account_id, stripe_subscription_id, mode, agents, status, current_period_start_ms, current_period_end_ms, created_at_utc, updated_at_utc) VALUES (?, ?, 'monthly', 1, 'canceled', 1, 2, ?, ?)`, acct, fmt.Sprintf("sub_syn_%d", i), stamp, stamp)
		mustExecTest(t, store, `INSERT INTO plan_subscriptions (account_id, tier, price_credits, wholesale_tier, daily_bonus_tokens, started_at_utc, expires_at_utc, status, updated_at_utc) VALUES (?, 'starter', 1000000, 't1', 0, ?, ?, 'expired', ?)`, acct, stamp, stamp, stamp)
		mustExecTest(t, store, `INSERT INTO pass_subscriptions (account_id, tier, stripe_subscription_id, status, created_at_utc, updated_at_utc) VALUES (?, 'pass', ?, 'canceled', ?, ?)`, acct, fmt.Sprintf("psub_syn_%d", i), stamp, stamp)
		mustExecTest(t, store, `INSERT INTO plan_fee_charges (account_id, tier, event_type, model, price_credits, agents, funding, period_start_ms, period_end_ms, idempotency_key, created_at_utc) VALUES (?, 'unlimited', 'subscribe', ?, 1000000, 1, 'balance', 1, 2, ?, ?)`, acct, UnlimitedModel, fmt.Sprintf("fee_syn_%d", i), stamp)
		mustExecTest(t, store, `INSERT INTO account_closures (account_id, closed_at_utc, erased_at_utc) VALUES (?, ?, ?)`, fmt.Sprintf("acct_cl_%d", i), stamp, stamp)
	}
	mustExecTest(t, store, `ANALYZE`)
	assertIndexedPlan("after_analyze")
}
