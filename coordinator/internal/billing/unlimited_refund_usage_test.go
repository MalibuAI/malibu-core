package billing

import (
	"context"
	"errors"
	"testing"
	"time"
)

func refundOK(t *testing.T, s *Store, ev, pi string, cumulative int64, at time.Time) {
	t.Helper()
	ok(t, e2(s.ApplyStripeRefund(context.Background(), ev, pi, cumulative, at)))
}

func wantBalance(t *testing.T, s *Store, account string, available, owed int64) {
	t.Helper()
	bal, err := s.PrepaidBalanceFor(context.Background(), account)
	ok(t, err)
	if bal.RawUSDCAvailable() != available || bal.StripeClawbackOwed != owed || bal.SpentCredits+bal.HeldCredits > bal.PaidCredits {
		t.Fatalf("balance: %+v, want available=%d owed=%d", bal, available, owed)
	}
}

// The part of a one-time payment that is not refunded pays for the usage: no
// credit is left over and nothing is owed, on the first day or later.
func TestRefundedWalletPeriodKeepsUnrefundedPart(t *testing.T) {
	for _, day := range []int{0, 10} {
		s, ctx, now := uSetup(t)
		walletSales(s)
		ok(t, e2(s.CreditStripeDeposit(ctx, walletDeposit("pi_w", "acct_w", UnlimitedPriceCredits, 1), now)))
		at := uMn(uDy(now, day), 5)
		refundOK(t, s, "ev1", "pi_w", 25_000_000, at)
		if st, err := s.GetUnlimitedStatus(ctx, "acct_w", at); err != nil || st.Active {
			t.Fatalf("day %d: refund must end the plan: %+v %v", day, st, err)
		}
		if n, reason, _, restored := unlimitedRevocationsForTest(t, s, "acct_w"); n != 1 || reason != UnlimitedRevokeReasonStripeRefund || restored != 25_000_000 {
			t.Fatalf("day %d: n=%d reason=%q restored=%d", day, n, reason, restored)
		}
		wantBalance(t, s, "acct_w", 0, 0)
		// Stripe delivers an event again; then the rest is refunded in two steps.
		refundOK(t, s, "ev1", "pi_w", 25_000_000, at)
		refundOK(t, s, "ev2", "pi_w", 26_000_000, at)
		refundOK(t, s, "ev3", "pi_w", UnlimitedPriceCredits, at)
		wantBalance(t, s, "acct_w", 0, 0)
	}
}

func TestRefundedWalletPeriodLeavesOtherBalance(t *testing.T) {
	s, ctx, now := uSetup(t)
	walletSales(s)
	ok(t, e2(s.CreditStripeDeposit(ctx, walletDeposit("pi_top", "acct_b", 50_000_000, 0), now)))
	ok(t, e2(s.CreditStripeDeposit(ctx, walletDeposit("pi_w", "acct_b", UnlimitedPriceCredits, 1), now)))
	refundOK(t, s, "ev1", "pi_w", 25_000_000, uMn(now, 5))
	if st, err := s.GetUnlimitedStatus(ctx, "acct_b", uMn(now, 6)); err != nil || st.Active {
		t.Fatalf("refund must end the plan: %+v %v", st, err)
	}
	wantBalance(t, s, "acct_b", 50_000_000, 0)
	refundOK(t, s, "ev2", "pi_w", UnlimitedPriceCredits, uMn(now, 7))
	wantBalance(t, s, "acct_b", 50_000_000, 0)
	// The top-up itself still refunds out of the balance.
	refundOK(t, s, "ev3", "pi_top", 50_000_000, uMn(now, 8))
	wantBalance(t, s, "acct_b", 0, 0)
}

func TestRefundedWalletPeriodAndRenewal(t *testing.T) {
	setup := func(t *testing.T) (*Store, context.Context, time.Time) {
		s, ctx, now := uSetup(t)
		walletSales(s)
		ok(t, e2(s.CreditStripeDeposit(ctx, walletDeposit("pi_1", "acct_r", UnlimitedPriceCredits, 1), now)))
		renewAt := uDy(now, 28)
		ok(t, e2(s.CreditStripeDeposit(ctx, walletDeposit("pi_2", "acct_r", UnlimitedPriceCredits, 1), renewAt)))
		return s, ctx, uMn(renewAt, 5)
	}
	t.Run("renewal refunded, current period stays", func(t *testing.T) {
		s, ctx, at := setup(t)
		refundOK(t, s, "ev1", "pi_2", UnlimitedPriceCredits, at)
		if st, err := s.GetUnlimitedStatus(ctx, "acct_r", at); err != nil || !st.Active {
			t.Fatalf("current period must stay: %+v %v", st, err)
		}
		wantBalance(t, s, "acct_r", 0, 0)
	})
	t.Run("current period refunded, unstarted renewal returns", func(t *testing.T) {
		s, ctx, at := setup(t)
		refundOK(t, s, "ev1", "pi_1", 1_000_000, at)
		if st, err := s.GetUnlimitedStatus(ctx, "acct_r", at); err != nil || st.Active {
			t.Fatalf("plan must end: %+v %v", st, err)
		}
		wantBalance(t, s, "acct_r", UnlimitedPriceCredits, 0)
	})
}

func usagePricesForTest(t *testing.T, s *Store, model string, at time.Time) {
	t.Helper()
	ok(t, e2(s.InsertConfigSnapshot(context.Background(), RewardsConfig{
		GlobalMultiplier: 1, ProviderShare: 0.9,
		RateCard: map[string]RateCardEntry{
			"default": {PromptCreditsPerMtok: 9_000_000, CompletionCreditsPerMtok: 9_000_000},
			model:     {PromptCreditsPerMtok: 100_000, PromptCacheHitCreditsPerMtok: 2_000, CompletionCreditsPerMtok: 400_000},
		},
	}, at)))
}

func TestOperatorRefundRestoresFeeLessUsage(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		reason                     string
		prompt, cached, completion int64
		used                       int64
	}{
		{"no usage", UnlimitedRevokeReasonOperatorRefund, 0, 0, 0, 0},
		// 15M uncached x 0.1 + 500M cached x 0.002 + 2M output x 0.4, in USD.
		{"usage deducted", UnlimitedRevokeReasonOperatorRefund, 515_000_000, 500_000_000, 2_000_000, 3_300_000},
		{"rounds up", UnlimitedRevokeReasonOperatorRefund, 1, 0, 0, 1},
		{"never above the fee", UnlimitedRevokeReasonOperatorRefund, 9_000_000_000, 0, 0, UnlimitedPriceCredits},
		{"convert keeps the full fee", UnlimitedRevokeReasonOperatorConvertPAYG, 515_000_000, 500_000_000, 2_000_000, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, ctx, now := uSetup(t)
			seedAdditionalPrepaidDeposit(t, s, "acct_o", "n1", UnlimitedPriceCredits, now)
			ok(t, e2(s.SubscribeUnlimited(ctx, "acct_o", "", now)))
			usagePricesForTest(t, s, s.unlimitedPlanConfig().Model, now)
			if tc.prompt > 0 {
				ok(t, e2(s.db.Exec(`INSERT INTO unlimited_usage (account_id, period_start_ms, requests, prompt_tokens, cached_prompt_tokens, completion_tokens) VALUES (?,?,1,?,?,?)`,
					"acct_o", now.UnixMilli(), tc.prompt, tc.cached, tc.completion)))
			}
			in := RevokeUnlimitedInput{AccountID: "acct_o", Reason: tc.reason, RestoreCredits: true, IdempotencyKey: "k"}
			want := UnlimitedPriceCredits - tc.used
			for range 2 { // the second call is the idempotent replay
				res, err := s.RevokeUnlimited(ctx, in, uMn(now, 5))
				if err != nil || res.RevokedCount != 1 || res.RestoredCredits != want {
					t.Fatalf("got %+v %v, want restored %d", res, err, want)
				}
			}
			wantBalance(t, s, "acct_o", want, 0)
			in.RestoreCredits = false
			if tc.reason == UnlimitedRevokeReasonOperatorRefund {
				if _, err := s.RevokeUnlimited(ctx, in, uMn(now, 6)); !errors.Is(err, ErrPlanIdempotencyConflict) {
					t.Fatalf("key reuse without restore: %v", err)
				}
			}
		})
	}
}

// Usage of a model with no listed price is never refunded at a guess.
func TestOperatorRefundWithoutRateChangesNothing(t *testing.T) {
	s, ctx, now := uSetup(t)
	seedAdditionalPrepaidDeposit(t, s, "acct_o", "n1", UnlimitedPriceCredits, now)
	ok(t, e2(s.SubscribeUnlimited(ctx, "acct_o", "", now)))
	usagePricesForTest(t, s, "some/other-model", now)
	ok(t, e2(s.db.Exec(`INSERT INTO unlimited_usage (account_id, period_start_ms, requests, prompt_tokens) VALUES ('acct_o',?,1,1000)`, now.UnixMilli())))
	if _, err := s.RevokeUnlimited(ctx, RevokeUnlimitedInput{AccountID: "acct_o", Reason: UnlimitedRevokeReasonOperatorRefund, RestoreCredits: true}, uMn(now, 5)); err == nil {
		t.Fatal("refund without a rate must fail")
	}
	if st, err := s.GetUnlimitedStatus(ctx, "acct_o", uMn(now, 6)); err != nil || !st.Active {
		t.Fatalf("plan must stay: %+v %v", st, err)
	}
}
