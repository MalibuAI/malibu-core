package billing

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"
)

func bgSetup(t *testing.T) (*Store, context.Context, time.Time) {
	t.Helper()
	s, ctx, now := auSetup(t)
	cfg := s.AffiliateConfig()
	cfg.BuyerUnlimitedGiftCredits, cfg.BuyerCardTopupBps = 5_000_000, 500
	s.SetAffiliateConfig(cfg)
	auAttr(t, s, "ref", "u1", now)
	return s, ctx, now
}

// bgPromo settles at the given time and checks the buyer's granted gift credit.
func bgPromo(t *testing.T, s *Store, acct string, want int64, at time.Time) {
	t.Helper()
	ok(t, e2(s.MatureAffiliateCommissions(context.Background(), at)))
	b, err := s.PromoBalanceFor(context.Background(), acct)
	ok(t, err)
	if b.GrantedCredits != want {
		t.Fatalf("%s granted %d, want %d", acct, b.GrantedCredits, want)
	}
}

func bgSummary(t *testing.T, s *Store, acct string, at time.Time) BuyerGiftSummary {
	t.Helper()
	d, err := s.GetAffiliateDashboard(context.Background(), acct, 0, 10, at)
	ok(t, err)
	return d.BuyerGifts
}

func TestBuyerGiftsOffByDefault(t *testing.T) {
	s, _, now := auSetup(t)
	auAttr(t, s, "ref", "u1", now)
	uMint(t, s, uInv("i1", "s1", "u1", "p1", now), uMn(now, 1))
	apCard(t, s, "u1", "pi1", 100_000_000, uMn(now, 2))
	bgPromo(t, s, "u1", 0, uMn(now, 3))
}

func TestBuyerGiftUnlimitedOnceNotOnTrial(t *testing.T) {
	s, _, now := bgSetup(t)
	tr := uInv("i0", "s1", "u1", "p0", now)
	tr.AmountCents, tr.SubStatus, tr.CheckoutMode, tr.CardFingerprint = UnlimitedTrialFeeCents, "trialing", "trial", "fp_trial_card_01"
	tr.PeriodEndMs, tr.TrialEndMs = uDy(now, 1).UnixMilli(), uDy(now, 1).UnixMilli()
	uMint(t, s, tr, now)
	bgPromo(t, s, "u1", 0, uMn(now, 5))
	d1 := uDy(now, 1)
	in := uInv("i1", "s1", "u1", "p1", d1)
	in.BillingReason = "subscription_cycle"
	uMint(t, s, in, d1)
	bgPromo(t, s, "u1", 5_000_000, uMn(d1, 1))
	d2 := uDy(d1, 30)
	in = uInv("i2", "s1", "u1", "p2", d2)
	in.BillingReason = "subscription_cycle"
	uMint(t, s, in, d2)
	bgPromo(t, s, "u1", 5_000_000, uMn(d2, 1))
}

func TestBuyerGiftsShareLimitInEitherOrder(t *testing.T) {
	// Top-up first: $18 by card leaves $2 for Unlimited.
	s, _, now := bgSetup(t)
	apCard(t, s, "u1", "pi1", 360_000_000, now)
	bgPromo(t, s, "u1", 18_000_000, uMn(now, 1))
	g := bgSummary(t, s, "u1", uMn(now, 1))
	if len(g.Offers) != 1 || g.Offers[0].Kind != "unlimited" || g.Offers[0].MaxCredits != 2_000_000 || g.Offers[0].ExpiresAtUTC == "" {
		t.Fatalf("offers %+v", g.Offers)
	}
	uMint(t, s, uInv("i1", "s1", "u1", "p1", uDy(now, 29)), uDy(now, 29))
	bgPromo(t, s, "u1", 20_000_000, uDy(now, 29))
	apCard(t, s, "u1", "pi2", 100_000_000, uDy(now, 29)) // a later top-up earns nothing
	bgPromo(t, s, "u1", 20_000_000, uDy(now, 29))

	// Unlimited first: $15 is left for a crypto top-up.
	auAttr(t, s, "ref", "u2", now)
	uMint(t, s, uInv("i2", "s2", "u2", "p2", now), uMn(now, 1))
	bgPromo(t, s, "u2", 5_000_000, uMn(now, 2))
	seedAdditionalPrepaidDeposit(t, s, "u2", "n2", 500_000_000, uDy(now, 3))
	bgPromo(t, s, "u2", 20_000_000, uDy(now, 3))
	if g := bgSummary(t, s, "u2", uDy(now, 3)); len(g.Offers) != 0 || len(g.Gifts) != 2 {
		t.Fatalf("summary %+v", g)
	}
}

func TestBuyerGiftSecondWindow(t *testing.T) {
	s, _, now := bgSetup(t)
	auAttr(t, s, "ref", "u2", now)
	for _, a := range []string{"u1", "u2"} {
		uMint(t, s, uInv("i"+a, "s"+a, a, "p"+a, now), now)
		bgPromo(t, s, a, 5_000_000, now)
	}
	late := uDy(now, 31)
	apCard(t, s, "u1", "pi1", 100_000_000, late)
	seedAdditionalPrepaidDeposit(t, s, "u2", "n2", 100_000_000, late)
	bgPromo(t, s, "u1", 5_000_000, late)
	bgPromo(t, s, "u2", 5_000_000, late)
}

func TestBuyerGiftUnlimitedRefund(t *testing.T) {
	s, _, now := bgSetup(t)
	uMint(t, s, uInv("i1", "s1", "u1", "p1", now), now)
	apCard(t, s, "u1", "pi1", 1_000_000, now)
	bgPromo(t, s, "u1", 5_050_000, uMn(now, 1))
	apSpendPromo(t, s, "u1", "r1", 2_000_000, uMn(now, 2))
	// $3.05 is unused, which covers either gift for the most part.
	if g := bgSummary(t, s, "u1", uMn(now, 3)); g.Gifts[1].UsedCredits+g.Gifts[0].UsedCredits != 1_950_000 {
		t.Fatalf("%+v", g.Gifts)
	}
	uRev(t, s, "ev1", "p1", uDy(now, 2))
	// $3.05 is unused, so $3.05 goes and the paid balance stays untouched.
	bgPromo(t, s, "u1", 2_000_000, uDy(now, 2))
	bgPromo(t, s, "u1", 2_000_000, uDy(now, 3))
	b, err := s.PrepaidBalanceFor(context.Background(), "u1")
	ok(t, err)
	if b.PaidCredits != 1_000_000 || b.StripeClawbackOwed != 0 {
		t.Fatalf("paid %d owed %d", b.PaidCredits, b.StripeClawbackOwed)
	}
	// The gift never comes back with a new subscription.
	at := uDy(now, 4)
	uMint(t, s, uInv("i2", "s2", "u1", "p2", at), at)
	bgPromo(t, s, "u1", 2_000_000, at)
}

// apSpendPromo settles a routed request that gift credit pays for first.
func apSpendPromo(t *testing.T, s *Store, acct, req string, credits int64, at time.Time) {
	t.Helper()
	ctx := context.Background()
	hold, err := s.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: acct, RequestID: req, Model: "m", NormalizedModel: "m", Funding: RoutedFundingPrepaid,
		MaxPromptTokens: 1_000_000, MaxOutputTokens: 1, PromptRatePerMtok: credits, CompletionRateMtok: 1, GlobalMultiplierPPM: 1_000_000, Now: at,
	})
	ok(t, err)
	ok(t, e2(s.CloseRoutedHold(ctx, RoutedCloseInput{HoldID: hold.HoldID, PromptTokens: 1_000_000, SettleReason: "completed", Now: at})))
	b, err := s.PromoBalanceFor(ctx, acct)
	ok(t, err)
	if b.SpentCredits < credits {
		t.Fatalf("gift credit not spent first: %+v", b)
	}
}

func TestBuyerGiftTopupRefund(t *testing.T) {
	s, ctx, now := bgSetup(t)
	apCard(t, s, "u1", "pi1", 100_000_000, now)
	bgPromo(t, s, "u1", 5_000_000, uMn(now, 1))
	// Half the top-up is returned, so half the gift goes.
	ok(t, e2(s.ApplyStripeRefund(ctx, "ev1", "pi1", 50_000_000, uDy(now, 1))))
	bgPromo(t, s, "u1", 2_500_000, uDy(now, 1))
	// The rest of the gift is used, then the refund is reduced by it.
	apSpendPromo(t, s, "u1", "r1", 2_500_000, uDy(now, 2))
	ok(t, e2(s.ApplyStripeRefund(ctx, "ev2", "pi1", 97_500_000, uDy(now, 3))))
	bgPromo(t, s, "u1", 2_500_000, uDy(now, 3))
	b, err := s.PrepaidBalanceFor(ctx, "u1")
	ok(t, err)
	if b.PaidCredits != 125_000 || b.StripeClawbackOwed != 0 {
		t.Fatalf("paid %d owed %d", b.PaidCredits, b.StripeClawbackOwed)
	}
	// A full refund leaves the last used part owed, once.
	ok(t, e2(s.ApplyStripeRefund(ctx, "ev3", "pi1", 100_000_000, uDy(now, 4))))
	bgPromo(t, s, "u1", 2_500_000, uDy(now, 4))
	bgPromo(t, s, "u1", 2_500_000, uDy(now, 5))
	b, err = s.PrepaidBalanceFor(ctx, "u1")
	ok(t, err)
	if b.PaidCredits != 0 || b.StripeClawbackOwed != 2_500_000 {
		t.Fatalf("paid %d owed %d", b.PaidCredits, b.StripeClawbackOwed)
	}
}

func TestBuyerGiftTopupDisputeWonGivesItBack(t *testing.T) {
	s, ctx, now := bgSetup(t)
	apCard(t, s, "u1", "pi1", 100_000_000, now)
	bgPromo(t, s, "u1", 5_000_000, uMn(now, 1))
	apSpendPromo(t, s, "u1", "r1", 1_000_000, uMn(now, 2))
	ok(t, e2(s.ApplyStripeDisputeCreated(ctx, "ev1", "dp1", "pi1", 100_000_000, uDy(now, 1))))
	bgPromo(t, s, "u1", 1_000_000, uDy(now, 1))
	ok(t, e2(s.ApplyStripeDisputeClosed(ctx, "ev2", "dp1", "won", uDy(now, 2))))
	bgPromo(t, s, "u1", 5_000_000, uDy(now, 2))
	b, err := s.PrepaidBalanceFor(ctx, "u1")
	ok(t, err)
	if b.PaidCredits != 100_000_000 || b.StripeClawbackOwed != 0 {
		t.Fatalf("paid %d owed %d", b.PaidCredits, b.StripeClawbackOwed)
	}
}

func TestBuyerGiftExclusions(t *testing.T) {
	s, ctx, now := bgSetup(t)
	ok(t, s.EnsurePartnerIndexes(ctx))
	pCreate(t, s, "botco", "pa", 2000, 365, now)
	auAttr(t, s, "ref", "old", now.Add(-2*time.Hour))
	auAttr(t, s, "pa", "viapartner", now)
	auAttr(t, s, "ref", "samecard", now)
	for _, a := range []string{"u1", "samecard"} {
		mx(t, s, `INSERT INTO account_card_fingerprints (account_id, card_fingerprint, source, updated_at_utc) VALUES (?, 'fp_shared', 'test', 'x')`, a)
	}
	for _, a := range []string{"u1", "old", "viapartner", "samecard", "stranger"} {
		uMint(t, s, uInv("i"+a, "s"+a, a, "p"+a, now), now)
		apCard(t, s, a, "pi"+a, 100_000_000, now)
	}
	bgPromo(t, s, "u1", 10_000_000, uMn(now, 1))
	for _, a := range []string{"old", "viapartner", "samecard", "stranger"} {
		bgPromo(t, s, a, 0, uMn(now, 1))
	}
}

func TestBuyerGiftSelfReferralTakesUnusedGiftsBack(t *testing.T) {
	s, _, now := bgSetup(t)
	uMint(t, s, uInv("i1", "s1", "u1", "p1", now), now)
	apCard(t, s, "u1", "pi1", 100_000_000, now)
	bgPromo(t, s, "u1", 10_000_000, uMn(now, 1))
	for _, a := range []string{"ref", "u1"} {
		mx(t, s, `INSERT INTO account_google_links (account_id, google_user_id, updated_at_utc) VALUES (?, 'g1', 'x')`, a)
	}
	apSpendPromo(t, s, "u1", "r1", 1_000_000, uMn(now, 2))
	d1 := uDy(now, 30)
	in := uInv("i2", "s1", "u1", "p2", d1)
	in.BillingReason = "subscription_cycle"
	uMint(t, s, in, d1)
	bgPromo(t, s, "u1", 1_000_000, d1)
}

// A discounted month brings no gift, the first later month at full price does.
func TestBuyerGiftNotStackedWithUnlimitedPromo(t *testing.T) {
	s, _, now := bgSetup(t)
	uMint(t, s, uInv("i1", "s1", "u1", "p1", now), now)
	mx(t, s, `UPDATE unlimited_subscription_invoices SET discount_cents = 2610, promo_code = 'HALF' WHERE stripe_invoice_id = 'i1'`)
	bgPromo(t, s, "u1", 0, uMn(now, 1))
	d1 := uDy(now, 30)
	in := uInv("i2", "s1", "u1", "p2", d1)
	in.BillingReason = "subscription_cycle"
	uMint(t, s, in, d1)
	bgPromo(t, s, "u1", 5_000_000, uMn(d1, 1))
}

// A card payment whose payer is unknown does not lift the limit for a shared
// sender, and its gifts are counted.
func TestBuyerGiftUnknownCardKeepsSharedSenderLimit(t *testing.T) {
	s, ctx, now := bgSetup(t)
	for i := range buyerGiftSharedPayerLimit + 2 {
		a := fmt.Sprintf("x%d", i)
		auAttr(t, s, "ref", a, now)
		ok(t, e2(s.BindStripeCustomer(ctx, a, "cus_"+a, now)))
		ok(t, e2(s.CreditStripeDeposit(ctx, StripeDepositInput{EventID: "evt_" + a, EventType: "payment_intent.succeeded", PaymentIntentID: "pi_" + a,
			AccountID: a, StripeCustomerID: "cus_" + a, AmountCredits: 9_000_000, PaymentMethodID: "pm_" + a}, now)))
		ok(t, s.withImmediateTx(ctx, func(conn *sql.Conn) error {
			if _, err := conn.ExecContext(ctx, `INSERT INTO prepaid_payments (nonce, account_id, payer, pay_to, amount_credits, from_block, valid_before, status, created_at_utc) VALUES (?, ?, '0xexchange', 'x', 100000000, 0, 0, 'credited', ?)`,
				fmt.Sprintf("tx:base_hd:%d", i), a, now.Format(time.RFC3339Nano)); err != nil {
				return err
			}
			got, err := maybeGrantReferralFirstDepositBonusTx(ctx, conn, s.AffiliateConfig(), a, "0xexchange", 100_000_000, now)
			if want := i < buyerGiftSharedPayerLimit; (got > 0) != want {
				t.Errorf("buyer %d got %d", i, got)
			}
			return err
		}))
	}
}

// A used top-up gift is still charged when the referral was blocked before the
// refund, and the unused part is taken only once.
func TestBuyerGiftBlockedThenRefunded(t *testing.T) {
	s, ctx, now := bgSetup(t)
	uMint(t, s, uInv("i1", "s1", "u1", "p1", now), now)
	apCard(t, s, "u1", "pi1", 100_000_000, now)
	bgPromo(t, s, "u1", 10_000_000, uMn(now, 1))
	apSpendPromo(t, s, "u1", "r1", 7_000_000, uMn(now, 2))
	ok(t, s.withImmediateTx(ctx, func(conn *sql.Conn) error { return blockAttributionTx(ctx, conn, "u1", "shared_wallet") }))
	bgPromo(t, s, "u1", 7_000_000, uMn(now, 3))
	used := map[string]int64{}
	for _, g := range bgSummary(t, s, "u1", uMn(now, 3)).Gifts {
		used[g.Kind] = g.UsedCredits
	}
	if used["topup"] != 2_000_000 || used["unlimited"] != 5_000_000 {
		t.Fatalf("used %v", used)
	}
	ok(t, e2(s.ApplyStripeRefund(ctx, "ev1", "pi1", 100_000_000, uDy(now, 1))))
	for i := range 2 {
		bgPromo(t, s, "u1", 7_000_000, uDy(now, 1+i))
		b, err := s.PrepaidBalanceFor(ctx, "u1")
		ok(t, err)
		if b.PaidCredits != 0 || b.StripeClawbackOwed != 2_000_000 {
			t.Fatalf("paid %d owed %d", b.PaidCredits, b.StripeClawbackOwed)
		}
	}
}

// Winning a dispute gives the gift back, so its room stays taken until then.
func TestBuyerGiftDisputeKeepsLimit(t *testing.T) {
	s, ctx, now := bgSetup(t)
	apCard(t, s, "u1", "pi1", 400_000_000, now)
	bgPromo(t, s, "u1", 20_000_000, uMn(now, 1))
	ok(t, e2(s.ApplyStripeDisputeCreated(ctx, "ev1", "dp1", "pi1", 400_000_000, uDy(now, 1))))
	bgPromo(t, s, "u1", 0, uDy(now, 1))
	ok(t, e2(s.ApplyStripeDisputeClosed(ctx, "ev2", "dp1", "won", uDy(now, 2))))
	uMint(t, s, uInv("i1", "s1", "u1", "p1", uDy(now, 2)), uDy(now, 2))
	ok(t, s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		return runAffiliateQueueTx(ctx, conn, s.AffiliateConfig(), uDy(now, 2))
	}))
	bgPromo(t, s, "u1", 20_000_000, uDy(now, 2))
}

// Two accounts that linked one Solana wallet, whose address has capitals.
func TestBuyerGiftSharedSolanaWallet(t *testing.T) {
	s, ctx, now := bgSetup(t)
	auAttr(t, s, "ref", "u2", now)
	for _, a := range []string{"u1", "u2"} {
		mx(t, s, `INSERT INTO account_wallet_links (account_id, chain, wallet_address, wallet_key, updated_at_utc) VALUES (?, 'solana', 'So1WalletABC', 'So1WalletABC', 'x')`, a)
	}
	for i, a := range []string{"u1", "u2"} {
		payer := buyerGiftPayer{}
		ok(t, s.withImmediateTx(ctx, func(conn *sql.Conn) (err error) {
			payer, err = buyerGiftPayerQ(ctx, conn, a, "ref", buyerGiftTopup, now)
			if err != nil || payer.refused {
				return err
			}
			return insertBuyerGiftTx(ctx, conn, a, buyerGiftTopup, 1, 0, 0, "", "", now, now)
		}))
		if payer.refused != (i == 1) {
			t.Fatalf("%s refused %v", a, payer.refused)
		}
	}
}

func TestBuyerGiftReferrerClosedThenSelfReferral(t *testing.T) {
	s, ctx, now := bgSetup(t)
	apCard(t, s, "u1", "pi1", 100_000_000, now)
	bgPromo(t, s, "u1", 5_000_000, uMn(now, 1))
	mx(t, s, `UPDATE affiliate_attributions SET blocked_reason = ? WHERE referred_account_id = 'u1'`, affiliateBlockedReferrerClosed)
	for _, a := range []string{"ref", "u1"} {
		mx(t, s, `INSERT INTO account_google_links (account_id, google_user_id, updated_at_utc) VALUES (?, 'g1', 'x')`, a)
	}
	uMint(t, s, uInv("i1", "s1", "u1", "p1", uDy(now, 1)), uDy(now, 1))
	bgPromo(t, s, "u1", 0, uDy(now, 1))
	var reason, status string
	ok(t, s.db.QueryRowContext(ctx, `SELECT blocked_reason FROM affiliate_attributions WHERE referred_account_id = 'u1'`).Scan(&reason))
	ok(t, s.db.QueryRowContext(ctx, `SELECT status FROM affiliate_buyer_gifts WHERE account_id = 'u1' AND kind = 'topup'`).Scan(&status))
	if reason == affiliateBlockedReferrerClosed || status != "blocked" {
		t.Fatalf("reason=%q status=%q", reason, status)
	}
	if g := bgSummary(t, s, "u1", uDy(now, 1)); len(g.Offers) != 0 {
		t.Fatalf("offers %+v", g.Offers)
	}
}

func TestBuyerGiftSharedPayerDustCannotBypassCap(t *testing.T) {
	s, ctx, now := bgSetup(t)
	for i := range buyerGiftSharedPayerLimit + 1 {
		a := fmt.Sprintf("d%d", i)
		auAttr(t, s, "ref", a, now)
		ok(t, s.withImmediateTx(ctx, func(conn *sql.Conn) error {
			if _, err := conn.ExecContext(ctx, `INSERT INTO prepaid_payments (nonce, account_id, payer, pay_to, amount_credits, from_block, valid_before, status, created_at_utc) VALUES (?, ?, '0xfeed', 'x', 100000000, 0, 0, 'credited', ?)`,
				fmt.Sprintf("tx:base_hd:main:%d", i), a, now.Format(time.RFC3339Nano)); err != nil {
				return err
			}
			// A lexicographically smaller dust deposit must not displace or bypass the cap.
			if _, err := conn.ExecContext(ctx, `INSERT INTO prepaid_payments (nonce, account_id, payer, pay_to, amount_credits, from_block, valid_before, status, created_at_utc) VALUES (?, ?, ?, 'x', 1, 0, 0, 'credited', ?)`,
				fmt.Sprintf("tx:base_hd:dust:%d", i), a, fmt.Sprintf("0x000%d", i), now.Format(time.RFC3339Nano)); err != nil {
				return err
			}
			got, err := maybeGrantReferralFirstDepositBonusTx(ctx, conn, s.AffiliateConfig(), a, "0xfeed", 100_000_000, now)
			if want := i < buyerGiftSharedPayerLimit; (got > 0) != want {
				t.Errorf("buyer %d got %d", i, got)
			}
			return err
		}))
	}
}

func TestBuyerGiftCollectUsedWithoutStripeCustomer(t *testing.T) {
	s, ctx, now := bgSetup(t)
	apCard(t, s, "u1", "pi1", 100_000_000, now)
	bgPromo(t, s, "u1", 5_000_000, uMn(now, 1))
	apSpendPromo(t, s, "u1", "r1", 5_000_000, uMn(now, 2))
	mx(t, s, `DELETE FROM prepaid_stripe_customers WHERE account_id = 'u1'`)
	ok(t, e2(s.ApplyStripeRefund(ctx, "ev1", "pi1", 100_000_000, uDy(now, 1))))
	bgPromo(t, s, "u1", 5_000_000, uDy(now, 1))
	var returned int64
	var final bool
	ok(t, s.db.QueryRowContext(ctx, `SELECT returned_credits, returned_final FROM affiliate_buyer_gifts WHERE account_id = 'u1' AND kind = 'topup'`).Scan(&returned, &final))
	if returned != 0 || final {
		t.Fatalf("missing customer row finalized return: returned=%d final=%v", returned, final)
	}
	ok(t, e2(s.BindStripeCustomer(ctx, "u1", "cus_u1", uDy(now, 2))))
	bgPromo(t, s, "u1", 5_000_000, uDy(now, 2))
	b, err := s.PrepaidBalanceFor(ctx, "u1")
	ok(t, err)
	if b.StripeClawbackOwed != 5_000_000 {
		t.Fatalf("owed %d, want 5000000", b.StripeClawbackOwed)
	}
	ok(t, s.db.QueryRowContext(ctx, `SELECT returned_credits, returned_final FROM affiliate_buyer_gifts WHERE account_id = 'u1' AND kind = 'topup'`).Scan(&returned, &final))
	if returned != 5_000_000 || !final {
		t.Fatalf("after restore: returned=%d final=%v", returned, final)
	}
}

func TestBuyerGiftLateCardOrWalletReclaimsDuplicate(t *testing.T) {
	s, ctx, now := bgSetup(t)
	auAttr(t, s, "ref", "u2", now)
	// u1 receives top-up gift first using card fp_dup and Alipay wallet alipay:dup1.
	mx(t, s, `INSERT INTO account_card_fingerprints (account_id, card_fingerprint, source, updated_at_utc) VALUES ('u1', 'fp_dup', 'test', ?)`, now.Format(unlimTSFmt))
	seedAdditionalPrepaidDeposit(t, s, "u1", "n1", 100_000_000, now)
	bgPromo(t, s, "u1", 10_000_000, uMn(now, 1))
	// u2 has a pending card lookup, takes a crypto gift from a fresh wallet, and then resolves to fp_dup.
	ok(t, e2(s.BindStripeCustomer(ctx, "u2", "cus_u2", now)))
	ok(t, e2(s.CreditStripeDeposit(ctx, StripeDepositInput{EventID: "evt_u2", EventType: "payment_intent.succeeded", PaymentIntentID: "pi_u2",
		AccountID: "u2", StripeCustomerID: "cus_u2", AmountCredits: 9_000_000, PaymentMethodID: "pm_u2"}, uMn(now, 2))))
	seedAdditionalPrepaidDeposit(t, s, "u2", "n2", 100_000_000, uMn(now, 2))
	bgPromo(t, s, "u2", 10_000_000, uMn(now, 3))
	ok(t, s.FinishStripeCardLookup(ctx, "pi_u2", "fp_dup", true, uMn(now, 4)))
	bgPromo(t, s, "u2", 0, uMn(now, 5))
	bgPromo(t, s, "u1", 10_000_000, uMn(now, 5))

	// Reverse arrival order via RecordStripePayerWallet: u4 resolves first, u3 resolves second.
	auAttr(t, s, "ref", "u3", now)
	auAttr(t, s, "ref", "u4", now)
	for i, a := range []string{"u3", "u4"} {
		at := uMn(now, 10+i)
		ok(t, e2(s.BindStripeCustomer(ctx, a, "cus_"+a, at)))
		ok(t, e2(s.CreditStripeDeposit(ctx, StripeDepositInput{EventID: "evt_" + a, EventType: "payment_intent.succeeded", PaymentIntentID: "pi_" + a,
			AccountID: a, StripeCustomerID: "cus_" + a, AmountCredits: 9_000_000, PaymentMethodID: "pm_" + a}, at)))
		seedAdditionalPrepaidDeposit(t, s, a, "n_"+a, 100_000_000, at)
		bgPromo(t, s, a, 10_000_000, at)
	}
	ok(t, s.RecordStripePayerWallet(ctx, "pi_u4", "alipay:dup1", uMn(now, 12)))
	bgPromo(t, s, "u4", 10_000_000, uMn(now, 12))
	ok(t, s.RecordStripePayerWallet(ctx, "pi_u3", "alipay:dup1", uMn(now, 13)))
	bgPromo(t, s, "u3", 10_000_000, uMn(now, 13))
	bgPromo(t, s, "u4", 0, uMn(now, 13))
}

func TestBuyerGiftUnnamedPayerDustCannotBypassCap(t *testing.T) {
	s, ctx, now := bgSetup(t)
	for i := range buyerGiftSharedPayerLimit + 1 {
		a := fmt.Sprintf("u_dust_%d", i)
		auAttr(t, s, "ref", a, now)
		ok(t, e2(s.BindStripeCustomer(ctx, a, "cus_"+a, now)))
		ok(t, e2(s.CreditStripeDeposit(ctx, StripeDepositInput{EventID: "evt_" + a, EventType: "payment_intent.succeeded", PaymentIntentID: "pi_" + a,
			AccountID: a, StripeCustomerID: "cus_" + a, AmountCredits: 9_000_000, PaymentMethodID: "pm_" + a}, now)))
		ok(t, s.withImmediateTx(ctx, func(conn *sql.Conn) error {
			// A fresh personal-address dust deposit must not suppress the unknown-payer cap.
			if _, err := conn.ExecContext(ctx, `INSERT INTO prepaid_payments (nonce, account_id, payer, pay_to, amount_credits, from_block, valid_before, status, created_at_utc) VALUES (?, ?, ?, 'x', 1, 0, 0, 'credited', ?)`,
				fmt.Sprintf("tx:base_hd:fresh:%d", i), a, fmt.Sprintf("0xfresh%d", i), now.Format(time.RFC3339Nano)); err != nil {
				return err
			}
			got, err := maybeGrantReferralFirstDepositBonusTx(ctx, conn, s.AffiliateConfig(), a, fmt.Sprintf("0xfresh%d", i), 100_000_000, now)
			if want := i < buyerGiftSharedPayerLimit; (got > 0) != want {
				t.Errorf("buyer %d got %d", i, got)
			}
			return err
		}))
	}
}

func TestBuyerGiftRoomUnparseableStampFailsClosed(t *testing.T) {
	s, ctx, now := bgSetup(t)
	mx(t, s, `INSERT INTO affiliate_buyer_gifts (account_id, kind, credits, paid_at_utc, granted_at_utc, updated_at_utc) VALUES ('u1', 'unlimited', 5000000, 'not-a-timestamp', ?, ?)`, now.Format(unlimTSFmt), now.Format(unlimTSFmt))
	room, _, open, err := buyerGiftRoomQ(ctx, s.db, s.AffiliateConfig(), "u1", buyerGiftTopup, now)
	ok(t, err)
	if open || room != 0 {
		t.Fatalf("room=%d open=%v, want 0 false", room, open)
	}
}

func TestBuyerGiftsDisabledStillReturnsHistory(t *testing.T) {
	s, ctx, now := bgSetup(t)
	apCard(t, s, "u1", "pi1", 100_000_000, now)
	bgPromo(t, s, "u1", 5_000_000, uMn(now, 1))
	cfg := s.AffiliateConfig()
	cfg.Enabled = false
	s.SetAffiliateConfig(cfg)
	g, err := s.BuyerGiftsFor(ctx, "u1", uMn(now, 2))
	ok(t, err)
	if len(g.Gifts) != 1 || len(g.Offers) != 0 {
		t.Fatalf("summary %+v", g)
	}
}
