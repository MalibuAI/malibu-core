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

// However a refund is split, the result is the same, also when another
// payment's refund or an operator refund ended the period first.
func TestRefundedWalletPeriodSplitRefunds(t *testing.T) {
	const top = 10_000_000
	third := UnlimitedPriceCredits / 3
	for _, tc := range []struct {
		name            string
		end             func(t *testing.T, s *Store, at time.Time)
		available, owed int64
	}{
		// Day 10: 2/3 of the fee comes back and pays for the spent top-up; the
		// top-up's refund and the restored part of the fee are taken from it.
		{"top-up refund ended it", func(t *testing.T, s *Store, at time.Time) {
			refundOK(t, s, "ev_top", "pi_top", top, at)
		}, 0, top},
		{"operator refund ended it", func(t *testing.T, s *Store, at time.Time) {
			usagePricesForTest(t, s, s.unlimitedPlanConfig().Model, at)
			ok(t, e2(s.db.Exec(`INSERT INTO unlimited_usage (account_id, period_start_ms, requests, prompt_tokens) SELECT account_id, period_start_ms, 1, 33000000 FROM plan_fee_charges`)))
			ok(t, e2(s.RevokeUnlimited(context.Background(), RevokeUnlimitedInput{AccountID: "acct_s", Reason: UnlimitedRevokeReasonOperatorRefund, RestoreCredits: true}, at)))
		}, 0, 0},
	} {
		for _, steps := range [][]int64{{UnlimitedPriceCredits}, {third, 2 * third, UnlimitedPriceCredits}, {1_000_000, 28_000_000, UnlimitedPriceCredits}} {
			s, ctx, now := uSetup(t)
			walletSales(s)
			ok(t, e2(s.CreditStripeDeposit(ctx, walletDeposit("pi_top", "acct_s", top, 0), now)))
			ok(t, e2(s.CreditStripeDeposit(ctx, walletDeposit("pi_w", "acct_s", UnlimitedPriceCredits, 1), now)))
			// Spend the top-up.
			ok(t, e2(s.db.Exec(`INSERT INTO prepaid_ledger_totals (account_id, media_prepaid_gross_credits) VALUES ('acct_s', ?) ON CONFLICT(account_id) DO UPDATE SET media_prepaid_gross_credits = excluded.media_prepaid_gross_credits`, top)))
			at := uMn(uDy(now, 10), 5)
			wantBalance(t, s, "acct_s", 0, 0)
			tc.end(t, s, at)
			for i, sum := range steps {
				refundOK(t, s, tc.name+string(rune('a'+i)), "pi_w", sum, uMn(at, i+1))
			}
			t.Logf("%s %v", tc.name, steps)
			wantBalance(t, s, "acct_s", tc.available, tc.owed)
		}
	}
}

// A partial refund taken from other balance while the plan stayed live is
// returned when a later refund ends the period.
func TestRefundedWalletPeriodCountsEarlierRefunds(t *testing.T) {
	s, ctx, now := uSetup(t)
	walletSales(s)
	ok(t, e2(s.CreditStripeDeposit(ctx, walletDeposit("pi_top", "acct_e", 50_000_000, 0), now)))
	ok(t, e2(s.CreditStripeDeposit(ctx, walletDeposit("pi_w", "acct_e", UnlimitedPriceCredits, 1), now)))
	uCfg(s, false, false, false)
	refundOK(t, s, "ev1", "pi_w", 10_000_000, uMn(now, 1))
	wantBalance(t, s, "acct_e", 40_000_000, 0)
	uCfg(s, true, false, false)
	refundOK(t, s, "ev2", "pi_w", UnlimitedPriceCredits, uMn(now, 2))
	wantBalance(t, s, "acct_e", 50_000_000, 0)
}

// A refund overlapping an open partial dispute leaves no debt once the dispute
// closes in our favour.
func TestRefundedWalletPeriodDuringDispute(t *testing.T) {
	s, ctx, now := uSetup(t)
	walletSales(s)
	ok(t, e2(s.CreditStripeDeposit(ctx, walletDeposit("pi_w", "acct_d", UnlimitedPriceCredits, 1), now)))
	ok(t, e2(s.ApplyStripeDisputeCreated(ctx, "ev1", "dp", "pi_w", 10_000_000, uMn(now, 1))))
	refundOK(t, s, "ev2", "pi_w", 25_000_000, uMn(now, 2))
	ok(t, e2(s.ApplyStripeDisputeClosed(ctx, "ev3", "dp", "warning_closed", uMn(now, 3))))
	wantBalance(t, s, "acct_d", 0, 0)
}

// With revocation off the plan stays and the refund is an ordinary one: taken
// from the balance, and owed where that is short.
func TestRefundedWalletPeriodWithRevocationOff(t *testing.T) {
	s, ctx, now := uSetup(t)
	walletSales(s)
	ok(t, e2(s.CreditStripeDeposit(ctx, walletDeposit("pi_top", "acct_f", 4_000_000, 0), now)))
	ok(t, e2(s.CreditStripeDeposit(ctx, walletDeposit("pi_w", "acct_f", UnlimitedPriceCredits, 1), now)))
	uCfg(s, false, false, false)
	refundOK(t, s, "ev1", "pi_w", 10_000_000, uMn(now, 1))
	wantBalance(t, s, "acct_f", 0, 6_000_000)
	if st, err := s.GetUnlimitedStatus(ctx, "acct_f", uMn(now, 2)); err != nil || !st.Active {
		t.Fatalf("plan must stay: %+v %v", st, err)
	}
}

// A card fee never came from the balance, so an operator refund ends the period
// and restores nothing, whatever was used.
func TestOperatorRefundOfCardPeriodRestoresNothing(t *testing.T) {
	s, ctx, now := uSetup(t)
	ok(t, e2(s.db.Exec(`INSERT INTO plan_fee_charges (account_id, tier, event_type, model, price_credits, agents, funding, period_start_ms, period_end_ms, idempotency_key, created_at_utc)
VALUES ('acct_c', 'unlimited', 'subscribe', ?, ?, 1, ?, ?, ?, 'stripe:in_c', ?)`, s.unlimitedPlanConfig().Model, UnlimitedPriceCredits, UnlimitedFundingStripe,
		now.UnixMilli(), uDy(now, 30).UnixMilli(), now.UTC().Format(time.RFC3339Nano))))
	// Usage of a model without a rate must not matter: nothing is priced.
	ok(t, e2(s.db.Exec(`INSERT INTO unlimited_usage (account_id, period_start_ms, requests, prompt_tokens) VALUES ('acct_c',?,1,1000)`, now.UnixMilli())))
	in := RevokeUnlimitedInput{AccountID: "acct_c", Reason: UnlimitedRevokeReasonOperatorRefund, RestoreCredits: true, IdempotencyKey: "k"}
	for range 2 {
		res, err := s.RevokeUnlimited(ctx, in, uMn(now, 5))
		if err != nil || res.RevokedCount != 1 || res.RestoredCredits != 0 || res.Unlimited.Active {
			t.Fatalf("got %+v %v", res, err)
		}
	}
	wantBalance(t, s, "acct_c", 0, 0)
	in.RestoreCredits = false
	if _, err := s.RevokeUnlimited(ctx, in, uMn(now, 6)); !errors.Is(err, ErrPlanIdempotencyConflict) {
		t.Fatalf("key reuse without restore: %v", err)
	}
}

// A period ended for another reason is not ended twice: its restored fee is
// ordinary balance, which later refunds of the payment take, once per event.
func TestRefundedWalletPeriodAfterConvert(t *testing.T) {
	s, ctx, now := uSetup(t)
	walletSales(s)
	ok(t, e2(s.CreditStripeDeposit(ctx, walletDeposit("pi_w", "acct_v", UnlimitedPriceCredits, 1), now)))
	ok(t, e2(s.RevokeUnlimited(ctx, RevokeUnlimitedInput{AccountID: "acct_v", Reason: UnlimitedRevokeReasonOperatorConvertPAYG, RestoreCredits: true}, uMn(now, 1))))
	refundOK(t, s, "ev1", "pi_w", 10_000_000, uMn(now, 2))
	refundOK(t, s, "ev1", "pi_w", 10_000_000, uMn(now, 3))
	wantBalance(t, s, "acct_v", UnlimitedPriceCredits-10_000_000, 0)
	refundOK(t, s, "ev2", "pi_w", UnlimitedPriceCredits, uMn(now, 4))
	wantBalance(t, s, "acct_v", 0, 0)
}

// A refund of a period that is already over gives up its fee: other balance is
// not taken, nothing is owed and a later period stays.
func TestRefundedWalletPeriodAlreadyOver(t *testing.T) {
	for _, tc := range []struct {
		name       string
		revocation bool
		abuse      bool
	}{{"time ran out", true, false}, {"time ran out, revocation off", false, false}, {"revoked for abuse", true, true}} {
		t.Run(tc.name, func(t *testing.T) {
			s, ctx, now := uSetup(t)
			walletSales(s)
			ok(t, e2(s.CreditStripeDeposit(ctx, walletDeposit("pi_top", "acct_x", 50_000_000, 0), now)))
			ok(t, e2(s.CreditStripeDeposit(ctx, walletDeposit("pi_1", "acct_x", UnlimitedPriceCredits, 1), now)))
			at := uMn(now, 5)
			if tc.abuse {
				ok(t, e2(s.RevokeUnlimited(ctx, RevokeUnlimitedInput{AccountID: "acct_x", Reason: UnlimitedRevokeReasonOperatorAbuse}, uMn(now, 1))))
			} else {
				at = uDy(now, 31)
			}
			ok(t, e2(s.CreditStripeDeposit(ctx, walletDeposit("pi_2", "acct_x", UnlimitedPriceCredits, 1), at)))
			cfg := s.unlimitedPlanConfig()
			cfg.RevocationEnabled = tc.revocation
			s.SetUnlimitedPlanConfig(cfg)
			refundOK(t, s, "ev1", "pi_1", 10_000_000, uMn(at, 1))
			refundOK(t, s, "ev1", "pi_1", 10_000_000, uMn(at, 2))
			wantBalance(t, s, "acct_x", 50_000_000, 0)
			refundOK(t, s, "ev2", "pi_1", UnlimitedPriceCredits, uMn(at, 3))
			wantBalance(t, s, "acct_x", 50_000_000, 0)
			if st, err := s.GetUnlimitedStatus(ctx, "acct_x", uMn(at, 4)); err != nil || !st.Active {
				t.Fatalf("later period must stay: %+v %v", st, err)
			}
		})
	}
}

// Usage is priced at the rates in force at the refund, not at purchase.
func TestOperatorRefundUsesRatesAtRefund(t *testing.T) {
	s, ctx, now := uSetup(t)
	seedAdditionalPrepaidDeposit(t, s, "acct_r", "n1", UnlimitedPriceCredits, now)
	ok(t, e2(s.SubscribeUnlimited(ctx, "acct_r", "", now)))
	model := s.unlimitedPlanConfig().Model
	usagePricesForTest(t, s, model, now)
	ok(t, e2(s.InsertConfigSnapshot(ctx, RewardsConfig{GlobalMultiplier: 1, ProviderShare: 0.9, RateCard: map[string]RateCardEntry{
		"default": {PromptCreditsPerMtok: 9_000_000, CompletionCreditsPerMtok: 9_000_000},
		model:     {PromptCreditsPerMtok: 200_000, PromptCacheHitCreditsPerMtok: 2_000, CompletionCreditsPerMtok: 400_000},
	}}, uMn(now, 3))))
	ok(t, e2(s.db.Exec(`INSERT INTO unlimited_usage (account_id, period_start_ms, requests, prompt_tokens) VALUES ('acct_r',?,1,10000000)`, now.UnixMilli())))
	res, err := s.RevokeUnlimited(ctx, RevokeUnlimitedInput{AccountID: "acct_r", Reason: UnlimitedRevokeReasonOperatorRefund, RestoreCredits: true}, uMn(now, 5))
	if err != nil || res.RestoredCredits != UnlimitedPriceCredits-2_000_000 {
		t.Fatalf("got %+v %v", res, err)
	}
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
