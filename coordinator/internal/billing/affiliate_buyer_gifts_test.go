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
	cfg.BuyerCardTopupBps = 500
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

// One top-up bonus per account, by card or crypto, each up to the cap of the new
// terms. Older referrals keep their own cap, and Unlimited brings none.
func TestBuyerGiftOnceUpToCap(t *testing.T) {
	s, _, now := bgSetup(t)
	auAttr(t, s, "ref", "u2", now)
	auAttr(t, s, "ref", "old", now.Add(-2*time.Hour))
	uMint(t, s, uInv("i1", "s1", "u1", "p1", now), now)
	bgPromo(t, s, "u1", 0, uMn(now, 1))
	if o := bgSummary(t, s, "u1", uMn(now, 1)).Offer; o == nil || *o != (BuyerGiftOffer{MaxCredits: 15_000_000, CryptoBps: 1000, CardBps: 500}) {
		t.Fatalf("offer %+v", o)
	}
	apCard(t, s, "u1", "pi1", 400_000_000, uMn(now, 2))
	bgPromo(t, s, "u1", 15_000_000, uMn(now, 3))
	seedAdditionalPrepaidDeposit(t, s, "u2", "n2", 400_000_000, uMn(now, 2))
	bgPromo(t, s, "u2", 15_000_000, uMn(now, 3))
	seedAdditionalPrepaidDeposit(t, s, "old", "n3", 400_000_000, uMn(now, 2))
	bgPromo(t, s, "old", 20_000_000, uMn(now, 3))
	for _, a := range []string{"u1", "u2"} {
		apCard(t, s, a, "later_"+a, 100_000_000, uDy(now, 1))
		seedAdditionalPrepaidDeposit(t, s, a, "later_"+a, 100_000_000, uDy(now, 1))
		bgPromo(t, s, a, 15_000_000, uDy(now, 2))
		if g := bgSummary(t, s, a, uDy(now, 2)); g.Offer != nil || g.Gift == nil || g.Gift.Credits != 15_000_000 {
			t.Fatalf("%s summary %+v", a, g)
		}
	}
}

// A shared promo code ties the buyer to nobody, so the referral stays and its
// commission follows the price really paid: 22% of $24, then 22% of $29. The
// first top-up bonus is still given.
func TestAffiliateSharedPromoCodeKeepsReferral(t *testing.T) {
	s, ctx, now := bgSetup(t)
	cfg := s.AffiliateConfig()
	cfg.UnlimitedBps = 2200
	s.SetAffiliateConfig(cfg)
	ok(t, s.EnsurePartnerIndexes(ctx))
	one := int64(1)
	ok(t, e2(s.CreatePromoCode(ctx, CreatePromoCodeInput{Code: "SHARED5", Kind: PromoKindStripeAmountOff, DiscountCents: 500,
		StripeCouponID: "cpn_shared5", AppliesTo: "unlimited", AllowedRails: "stripe_card", MaxRedemptionsPerAccount: &one, FirstPurchaseOnly: true}, now)))
	for _, a := range []string{"u1", "stranger"} {
		in := uInv("i_"+a, "s_"+a, a, "p_"+a, now)
		in.BillingReason, in.CardFingerprint = "subscription_create", "fp_"+a
		in.SubtotalCents, in.DiscountCents, in.AmountCents = 2900, 500, 2400
		in.PromoCode, in.StripeCouponID = "SHARED5", "cpn_shared5"
		uMint(t, s, in, now)
	}
	if n := uQ(t, s, `SELECT COUNT(*) FROM promo_redemptions`); n != 2 {
		t.Fatalf("%d redemptions", n)
	}
	first, full := int64(5_280_000), int64(6_380_000)
	auWant(t, auDash(t, s, uMn(now, 1)), first, 0, first)
	d1 := uDy(now, 30)
	next := uInv("i2", "s_u1", "u1", "p2", d1)
	next.BillingReason = "subscription_cycle"
	uMint(t, s, next, d1)
	auWant(t, auDash(t, s, uMn(d1, 1)), full, first, first+full)
	apCard(t, s, "u1", "pi1", 100_000_000, uMn(d1, 2))
	bgPromo(t, s, "u1", 5_000_000, uMn(d1, 3))
	apCard(t, s, "stranger", "pi2", 100_000_000, uMn(d1, 2)) // the code alone brings no bonus
	bgPromo(t, s, "stranger", 0, uMn(d1, 3))
	if n := uQ(t, s, `SELECT COUNT(*) FROM affiliate_attributions WHERE referred_account_id = 'u1' AND referrer_account_id = 'ref' AND blocked_reason = ''`); n != 1 {
		t.Fatal("the code replaced the referral")
	}
	if n := uQ(t, s, `SELECT COUNT(*) FROM affiliate_attributions WHERE referred_account_id = 'stranger'`); n != 0 {
		t.Fatal("the code attributed a buyer")
	}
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
		apCard(t, s, a, "pi"+a, 100_000_000, now)
	}
	bgPromo(t, s, "u1", 5_000_000, uMn(now, 1))
	for _, a := range []string{"old", "viapartner", "samecard", "stranger"} {
		bgPromo(t, s, a, 0, uMn(now, 1))
	}
}

func TestBuyerGiftSelfReferralTakesUnusedGiftsBack(t *testing.T) {
	s, _, now := bgSetup(t)
	uMint(t, s, uInv("i1", "s1", "u1", "p1", now), now)
	apCard(t, s, "u1", "pi1", 100_000_000, now)
	bgPromo(t, s, "u1", 5_000_000, uMn(now, 1))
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
	apCard(t, s, "u1", "pi1", 100_000_000, now)
	bgPromo(t, s, "u1", 5_000_000, uMn(now, 1))
	apSpendPromo(t, s, "u1", "r1", 2_000_000, uMn(now, 2))
	ok(t, s.withImmediateTx(ctx, func(conn *sql.Conn) error { return blockAttributionTx(ctx, conn, "u1", "shared_wallet") }))
	bgPromo(t, s, "u1", 2_000_000, uMn(now, 3))
	if g := bgSummary(t, s, "u1", uMn(now, 3)).Gift; g == nil || g.UsedCredits != 2_000_000 {
		t.Fatalf("gift %+v", g)
	}
	ok(t, e2(s.ApplyStripeRefund(ctx, "ev1", "pi1", 100_000_000, uDy(now, 1))))
	for i := range 2 {
		bgPromo(t, s, "u1", 2_000_000, uDy(now, 1+i))
		b, err := s.PrepaidBalanceFor(ctx, "u1")
		ok(t, err)
		if b.PaidCredits != 0 || b.StripeClawbackOwed != 2_000_000 {
			t.Fatalf("paid %d owed %d", b.PaidCredits, b.StripeClawbackOwed)
		}
	}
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
			payer, err = buyerGiftPayerQ(ctx, conn, a, "ref", now)
			if err != nil || payer.refused {
				return err
			}
			return insertBuyerGiftTx(ctx, conn, a, 1, 0, "", "", now)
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
	ok(t, s.withImmediateTx(ctx, func(conn *sql.Conn) error { return blockAttributionTx(ctx, conn, "u1", "shared_wallet") }))
	bgPromo(t, s, "u1", 0, uDy(now, 1))
	var reason, status string
	ok(t, s.db.QueryRowContext(ctx, `SELECT blocked_reason FROM affiliate_attributions WHERE referred_account_id = 'u1'`).Scan(&reason))
	ok(t, s.db.QueryRowContext(ctx, `SELECT status FROM affiliate_buyer_gifts WHERE account_id = 'u1'`).Scan(&status))
	if reason == affiliateBlockedReferrerClosed || status != "blocked" {
		t.Fatalf("reason=%q status=%q", reason, status)
	}
	if g := bgSummary(t, s, "u1", uDy(now, 1)); g.Offer != nil {
		t.Fatalf("offers %+v", g.Offer)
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
	ok(t, s.db.QueryRowContext(ctx, `SELECT returned_credits, returned_final FROM affiliate_buyer_gifts WHERE account_id = 'u1'`).Scan(&returned, &final))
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
	ok(t, s.db.QueryRowContext(ctx, `SELECT returned_credits, returned_final FROM affiliate_buyer_gifts WHERE account_id = 'u1'`).Scan(&returned, &final))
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

// Accounts that share a card, wallet or sign-in are one person with one gift, no
// matter when it shows.
func TestBuyerGiftOnePersonOneGift(t *testing.T) {
	for name, link := range map[string]func(s *Store, ctx context.Context, a string, at time.Time) error{
		"card of a later payment": func(s *Store, ctx context.Context, a string, at time.Time) error {
			return e2(s.CreditStripeDeposit(ctx, StripeDepositInput{EventID: "evt_" + a, EventType: "payment_intent.succeeded", PaymentIntentID: "pi_" + a,
				AccountID: a, StripeCustomerID: "cus_" + a, AmountCredits: 9_000_000, PaymentMethodID: "pm_" + a, CardFingerprint: "fp_both"}, at))
		},
		"alipay of a later payment": func(s *Store, ctx context.Context, a string, at time.Time) error {
			if err := e2(s.CreditStripeDeposit(ctx, StripeDepositInput{EventID: "evt_" + a, EventType: "payment_intent.succeeded", PaymentIntentID: "pi_" + a,
				AccountID: a, StripeCustomerID: "cus_" + a, AmountCredits: 9_000_000}, at)); err != nil {
				return err
			}
			return s.RecordStripePayerWallet(ctx, "pi_"+a, "alipay:both", at)
		},
		"card of a Malibu Pass": func(s *Store, ctx context.Context, a string, at time.Time) error {
			if a == "u2" {
				return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
					if _, err := conn.ExecContext(ctx, `INSERT INTO pass_subscription_invoices (stripe_invoice_id, stripe_subscription_id, account_id, tier, payment_intent_id, card_fingerprint, amount_cents, granted, created_at_utc) VALUES ('in', 'sub', ?, 'pass', 'pi_pass', 'fp_both', 499, 1, 'x')`, a); err != nil {
						return err
					}
					return reclaimDuplicateBuyerGiftsTx(ctx, conn, a)
				})
			}
			return e2(s.CreditStripeDeposit(ctx, StripeDepositInput{EventID: "evt_" + a, EventType: "payment_intent.succeeded", PaymentIntentID: "pi_" + a,
				AccountID: a, StripeCustomerID: "cus_" + a, AmountCredits: 9_000_000, PaymentMethodID: "pm_" + a, CardFingerprint: "fp_both"}, at))
		},
		"github": func(s *Store, ctx context.Context, a string, at time.Time) error {
			return s.SyncAccountGitHub(ctx, a, 77, at)
		},
		"google": func(s *Store, ctx context.Context, a string, at time.Time) error {
			return s.SyncAccountGoogle(ctx, a, "g77", at)
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, ctx, now := bgSetup(t)
			auAttr(t, s, "ref", "u2", now)
			auAttr(t, s, "ref", "u3", now)
			for i, a := range []string{"u1", "u2"} {
				ok(t, e2(s.BindStripeCustomer(ctx, a, "cus_"+a, now)))
				seedAdditionalPrepaidDeposit(t, s, a, "n_"+a, 100_000_000, uMn(now, i))
				bgPromo(t, s, a, 10_000_000, uMn(now, i+1))
			}
			ok(t, link(s, ctx, "u2", uMn(now, 100)))
			ok(t, link(s, ctx, "u1", uMn(now, 200)))
			bgPromo(t, s, "u1", 10_000_000, uMn(now, 201))
			bgPromo(t, s, "u2", 0, uMn(now, 201))
			// A third account of the same person gets nothing.
			ok(t, e2(s.BindStripeCustomer(ctx, "u3", "cus_u3", now)))
			ok(t, link(s, ctx, "u3", uMn(now, 300)))
			seedAdditionalPrepaidDeposit(t, s, "u3", "n_u3", 100_000_000, uMn(now, 301))
			bgPromo(t, s, "u3", 0, uMn(now, 302))
		})
	}
}

// A crypto top-up brings the gift only with a GitHub sign-in of 90 days or more.
func TestBuyerGiftCryptoNeedsOldGitHub(t *testing.T) {
	s, ctx, now := bgSetup(t)
	mx(t, s, `DELETE FROM account_github_ages`)
	mx(t, s, `DELETE FROM account_github_links`)
	lock := func(want string) {
		t.Helper()
		o := bgSummary(t, s, "u1", now).Offer
		if o == nil || o.CryptoLocked != want || (o.CryptoBps > 0) != (want == "") || (o.CryptoLockedBps > 0) != (want != "") || o.CardBps <= 0 {
			t.Fatalf("want %q, offer %+v", want, o)
		}
	}
	pay := func(nonce string, want int64) {
		t.Helper()
		seedAdditionalPrepaidDeposit(t, s, "u1", nonce, 20_000_000, now)
		bgPromo(t, s, "u1", want, now)
	}
	lock("github_missing")
	pay("n1", 0)
	ok(t, s.SyncAccountGitHub(ctx, "u1", 5, now))
	lock("github_age_unknown")
	pay("n2", 0)
	ok(t, s.SyncAccountGitHubAge(ctx, "u1", 5, now.Add(-90*24*time.Hour+time.Minute), now))
	lock("github_too_new")
	pay("n3", 0)
	// The age of another GitHub user does not count.
	ok(t, s.SyncAccountGitHubAge(ctx, "u1", 5, now.Add(-90*24*time.Hour), now))
	ok(t, s.SyncAccountGitHub(ctx, "u1", 6, now))
	lock("github_age_unknown")
	ok(t, s.SyncAccountGitHubAge(ctx, "u1", 6, now.Add(-90*24*time.Hour), now))
	lock("")
	pay("n4", 2_000_000)
}

// Only what is left of the gift itself is taken back. The card comes with the
// second webhook of a payment made before the gift, and the earlier gift is blocked.
func TestBuyerGiftReclaimKeepsOtherPromoCredit(t *testing.T) {
	for _, tc := range []struct{ spent, want, taken int64 }{{10_000_000, 15_000_000, 0}, {4_000_000, 9_000_000, 6_000_000}} {
		s, ctx, now := bgSetup(t)
		auAttr(t, s, "ref", "u2", now)
		mx(t, s, `INSERT INTO account_card_fingerprints (account_id, card_fingerprint, source, updated_at_utc) VALUES ('u1', 'fp_dup', 'test', ?)`, now.Format(unlimTSFmt))
		seedAdditionalPrepaidDeposit(t, s, "u1", "n1", 100_000_000, now)
		bgPromo(t, s, "u1", 10_000_000, uMn(now, 1))
		mx(t, s, `UPDATE affiliate_buyer_gifts SET status = 'blocked' WHERE account_id = 'u1'`)
		ok(t, e2(s.BindStripeCustomer(ctx, "u2", "cus_u2", now)))
		in := StripeDepositInput{EventID: "evt_a", EventType: "checkout.session.completed", PaymentIntentID: "pi_u2",
			AccountID: "u2", StripeCustomerID: "cus_u2", AmountCredits: 9_000_000, PaymentMethodID: "pm_u2"}
		ok(t, e2(s.CreditStripeDeposit(ctx, in, uMn(now, 2))))
		seedAdditionalPrepaidDeposit(t, s, "u2", "n2", 100_000_000, uMn(now, 3))
		bgPromo(t, s, "u2", 10_000_000, uMn(now, 3))
		mx(t, s, `UPDATE promo_credit_balances SET spent_credits = ? WHERE account_id = 'u2'`, tc.spent)
		ok(t, s.withImmediateTx(ctx, func(conn *sql.Conn) error {
			return e2(grantPromoCreditsTx(ctx, conn, "u2", "admin_grant", 5_000_000, "later", "{}", uMn(now, 4)))
		}))
		in.EventID, in.EventType, in.CardFingerprint = "evt_b", "payment_intent.succeeded", "fp_dup"
		ok(t, e2(s.CreditStripeDeposit(ctx, in, uMn(now, 5))))
		bgPromo(t, s, "u2", tc.want, uMn(now, 6))
		if g := bgSummary(t, s, "u2", uMn(now, 6)).Gift; g == nil || g.TakenCredits != tc.taken || g.UsedCredits != tc.spent {
			t.Fatalf("spent %d: gift %+v", tc.spent, g)
		}
	}
}

// A sync that changes nothing does not check all referrals again.
func TestSyncUnchangedGitHubLinkSkipsReconcile(t *testing.T) {
	s, ctx, now := bgSetup(t)
	blocked := func() (r string) {
		ok(t, s.db.QueryRowContext(ctx, `SELECT blocked_reason FROM affiliate_attributions WHERE referred_account_id = 'u1'`).Scan(&r))
		return r
	}
	sync := func(a string, id int64) {
		ok(t, s.withImmediateTx(ctx, func(conn *sql.Conn) error { return syncAccountGitHubTx(ctx, conn, a, id, now) }))
	}
	sync("ref", 5)
	mx(t, s, `UPDATE account_github_links SET github_user_id = 5 WHERE account_id = 'u1'`)
	sync("ref", 5)
	if r := blocked(); r != "" {
		t.Fatalf("unchanged link was checked: %q", r)
	}
	sync("u1", 6)
	sync("u1", 5)
	if r := blocked(); r != "shared_github_identity" {
		t.Fatalf("changed link not checked: %q", r)
	}
}

// A later promo grant that was refunded does not protect the gift.
func TestBuyerGiftReclaimAfterRefundedPromo(t *testing.T) {
	s, ctx, now := bgSetup(t)
	auAttr(t, s, "ref", "u2", now)
	for i, a := range []string{"u1", "u2"} {
		seedAdditionalPrepaidDeposit(t, s, a, "n_"+a, 100_000_000, uMn(now, i))
		bgPromo(t, s, a, 10_000_000, uMn(now, i+1))
	}
	ok(t, s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if err := e2(grantPromoCreditsTx(ctx, conn, "u2", "promo_code", 10_000_000, "promo_stripe_payg:pi_x", "{}", uMn(now, 4))); err != nil {
			return err
		}
		_, _, err := clawbackGrantedPromoTx(ctx, conn, "u2", "pi_x", "code", "refund:x", 10_000_000, "stripe_refund", uMn(now, 5))
		return err
	}))
	ok(t, s.SyncAccountGitHub(ctx, "u1", 77, uMn(now, 6)))
	ok(t, s.SyncAccountGitHub(ctx, "u2", 77, uMn(now, 7)))
	bgPromo(t, s, "u2", 0, uMn(now, 8))
}

// No offer is shown that the self-referral check would refuse.
func TestBuyerGiftNoOfferForSelfReferral(t *testing.T) {
	s, _, now := bgSetup(t)
	if bgSummary(t, s, "u1", now).Offer == nil {
		t.Fatal("no offer before")
	}
	for _, a := range []string{"ref", "u1"} {
		mx(t, s, `INSERT INTO account_card_fingerprints (account_id, card_fingerprint, source, updated_at_utc) VALUES (?, 'fp_self', 'test', ?)`, a, now.Format(unlimTSFmt))
	}
	if o := bgSummary(t, s, "u1", now).Offer; o != nil {
		t.Fatalf("offer %+v", o)
	}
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

func TestBuyerGiftsDisabledStillReturnsHistory(t *testing.T) {
	s, ctx, now := bgSetup(t)
	apCard(t, s, "u1", "pi1", 100_000_000, now)
	bgPromo(t, s, "u1", 5_000_000, uMn(now, 1))
	cfg := s.AffiliateConfig()
	cfg.Enabled = false
	s.SetAffiliateConfig(cfg)
	g, err := s.BuyerGiftsFor(ctx, "u1", uMn(now, 2))
	ok(t, err)
	if g.Gift == nil || g.Offer != nil {
		t.Fatalf("summary %+v", g)
	}
}
