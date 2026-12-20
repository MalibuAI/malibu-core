package billing

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"
)

func newPromoTestStore(t *testing.T) *Store {
	t.Helper()
	st, _, _ := uSetup(t)
	return st
}

func TestPromoDiscountMathAndD2Bounds(t *testing.T) {
	p20 := PromoCode{Kind: PromoKindStripePercentOff, AppliesTo: PromoAppliesToUnlimited, AllowedRails: PromoRailStripeCard, DiscountBps: 2000}
	sub, disc, net, err := ComputeUnlimitedPromoDiscount(p20, UnlimitedModeMonthly, 1)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if sub != 2900 || disc != 580 || net != 2320 {
		t.Fatalf("monthly 20%% off = (%d, %d, %d), want (2900, 580, 2320)", sub, disc, net)
	}
	sub, disc, net, err = ComputeUnlimitedPromoDiscount(p20, UnlimitedModeAnnual, 2)
	if err != nil {
		t.Fatalf("annual 20%% off err: %v", err)
	}
	if sub != 58000 || disc != 11600 || net != 46400 {
		t.Fatalf("annual 2-seat 20%% off = (%d, %d, %d), want (58000, 11600, 46400)", sub, disc, net)
	}
	// Trial strictly forbidden (D2).
	if _, _, _, err := ComputeUnlimitedPromoDiscount(p20, UnlimitedModeTrial, 1); !errors.Is(err, ErrPromoTrialUnsupported) {
		t.Fatalf("trial err=%v want ErrPromoTrialUnsupported", err)
	}
	// >90% off rejected (D2).
	p95 := p20
	p95.DiscountBps = 9500
	if _, _, _, err := ComputeUnlimitedPromoDiscount(p95, UnlimitedModeMonthly, 1); !errors.Is(err, ErrPromoDiscountOutOfBounds) {
		t.Fatalf("95%% off err=%v want ErrPromoDiscountOutOfBounds", err)
	}
	// Non-whole percent rejected.
	pFrac := p20
	pFrac.DiscountBps = 1550
	if _, _, _, err := ComputeUnlimitedPromoDiscount(pFrac, UnlimitedModeMonthly, 1); !errors.Is(err, ErrPromoDiscountOutOfBounds) {
		t.Fatalf("fractional percent err=%v want ErrPromoDiscountOutOfBounds", err)
	}
	// Amount off leaving < $2.00 rejected (D2).
	pAmtTooBig := PromoCode{Kind: PromoKindStripeAmountOff, AppliesTo: PromoAppliesToUnlimited, AllowedRails: PromoRailStripeCard, DiscountCents: 2750}
	if _, _, _, err := ComputeUnlimitedPromoDiscount(pAmtTooBig, UnlimitedModeMonthly, 1); !errors.Is(err, ErrPromoDiscountOutOfBounds) {
		t.Fatalf("amount_off leaving 150c err=%v want ErrPromoDiscountOutOfBounds", err)
	}
	// Amount off leaving 290c (90% off $29) allowed.
	pAmt90 := PromoCode{Kind: PromoKindStripeAmountOff, AppliesTo: PromoAppliesToUnlimited, AllowedRails: PromoRailStripeCard, DiscountCents: 2610}
	sub, disc, net, err = ComputeUnlimitedPromoDiscount(pAmt90, UnlimitedModeMonthly, 1)
	if err != nil || sub != 2900 || disc != 2610 || net != 290 {
		t.Fatalf("amount_off 90%% got (%d,%d,%d,%v)", sub, disc, net, err)
	}
}

func TestPromoClassifyUnlimitedInvoiceWithDiscount(t *testing.T) {
	if kind, ok := ClassifyUnlimitedInvoiceWithDiscount(2900, 2320, 580, 1, "active", "monthly", "SAVE20"); !ok || kind != "monthly" {
		t.Fatalf("discounted monthly got (%q,%v) want (monthly,true)", kind, ok)
	}
	if kind, ok := ClassifyUnlimitedInvoiceWithDiscount(29000, 23200, 5800, 1, "active", "annual", "SAVE20"); !ok || kind != "annual" {
		t.Fatalf("discounted annual got (%q,%v) want (annual,true)", kind, ok)
	}
	// Trial forbidden.
	if _, ok := ClassifyUnlimitedInvoiceWithDiscount(2900, 2320, 580, 1, "trialing", "trial", "SAVE20"); ok {
		t.Fatal("discounted trial must fail")
	}
	// Net < 200 cents rejected.
	if _, ok := ClassifyUnlimitedInvoiceWithDiscount(2900, 150, 2750, 1, "active", "monthly", "BIG"); ok {
		t.Fatal("discounted net < 200 must fail")
	}
	// Math mismatch rejected.
	if _, ok := ClassifyUnlimitedInvoiceWithDiscount(2900, 2000, 580, 1, "active", "monthly", "SAVE20"); ok {
		t.Fatal("mismatched subtotal-discount must fail")
	}
}

func TestPromoCreateValidateReserveAndMintLifecycle(t *testing.T) {
	ctx := context.Background()
	st := newPromoTestStore(t)
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	maxTotal := int64(1)
	maxPerAcct := int64(1)
	created, err := st.CreatePromoCode(ctx, CreatePromoCodeInput{
		Code:                     "save20",
		Kind:                     PromoKindStripePercentOff,
		DiscountBps:              2000,
		MaxRedemptionsTotal:      &maxTotal,
		MaxRedemptionsPerAccount: &maxPerAcct,
		FirstPurchaseOnly:        true,
		StripeCouponID:           "cpn_save20",
		StartsAtUTC:              now.Add(-time.Hour).Format(time.RFC3339),
		ExpiresAtUTC:             now.Add(24 * time.Hour).Format(time.RFC3339),
	}, now)
	if err != nil {
		t.Fatalf("create promo: %v", err)
	}
	if created.Code != "SAVE20" {
		t.Fatalf("normalized code=%q want SAVE20", created.Code)
	}
	// Duplicate rejected.
	if _, err := st.CreatePromoCode(ctx, CreatePromoCodeInput{
		Code: "SAVE20", Kind: PromoKindStripePercentOff, DiscountBps: 2000, StripeCouponID: "cpn_save20",
	}, now); !errors.Is(err, ErrPromoDuplicate) {
		t.Fatalf("dup err=%v want ErrPromoDuplicate", err)
	}
	// Validate succeeds.
	v, err := st.ValidateUnlimitedPromo(ctx, "acct_buyer1", "save20", "monthly", 1, now)
	if err != nil || v.DiscountCents != 580 || v.NetCents != 2320 {
		t.Fatalf("validate got (%+v, %v)", v, err)
	}
	// Reserve slot for buyer1 and bind session.
	r1, err := st.ReserveUnlimitedPromo(ctx, "acct_buyer1", "SAVE20", "monthly", 1, 35*time.Minute, now)
	if err != nil {
		t.Fatalf("reserve buyer1: %v", err)
	}
	if err := st.BindPromoReservationSession(ctx, r1.ID, "cs_buyer1", now); err != nil {
		t.Fatalf("bind session: %v", err)
	}
	// Second concurrent tab by same buyer rejected.
	if _, err := st.ReserveUnlimitedPromo(ctx, "acct_buyer1", "SAVE20", "monthly", 1, 35*time.Minute, now); !errors.Is(err, ErrPromoUsedUp) {
		t.Fatalf("second tab err=%v want ErrPromoUsedUp", err)
	}
	// Another buyer blocked while total=1 is reserved.
	if _, err := st.ReserveUnlimitedPromo(ctx, "acct_buyer2", "SAVE20", "monthly", 1, 35*time.Minute, now); !errors.Is(err, ErrPromoUsedUp) {
		t.Fatalf("buyer2 while reserved err=%v want ErrPromoUsedUp", err)
	}
	// Releasing expired session frees total=1 slot.
	if err := st.ReleasePromoReservationBySession(ctx, "cs_buyer1", now.Add(time.Minute)); err != nil {
		t.Fatalf("release session: %v", err)
	}
	r2, err := st.ReserveUnlimitedPromo(ctx, "acct_buyer2", "SAVE20", "monthly", 1, 35*time.Minute, now.Add(2*time.Minute))
	if err != nil {
		t.Fatalf("buyer2 after release: %v", err)
	}
	// Mint discounted invoice with matching coupon & fingerprint.
	start := now.Add(2 * time.Minute)
	end := start.Add(30 * 24 * time.Hour)
	_, err = st.MintUnlimitedSubscriptionInvoice(ctx, UnlimitedInvoiceInput{
		InvoiceID: "in_disc1", SubscriptionID: "sub_disc1", AccountID: "acct_buyer2", CustomerID: "cus_buyer2",
		PaymentIntentID: "pi_disc1", CardFingerprint: "fp_shared",
		AmountCents: 2320, SubtotalCents: 2900, DiscountCents: 580,
		PromoCode: "SAVE20", StripeCouponID: "cpn_save20",
		Agents: 1, SubStatus: "active", CheckoutMode: "monthly", BillingReason: "subscription_create",
		PeriodStartMs: start.UnixMilli(), PeriodEndMs: end.UnixMilli(),
	}, start)
	if err != nil {
		t.Fatalf("mint discounted invoice: %v", err)
	}
	// Billing compat floor bumped lazily to contract 15.
	var floor int64
	if err := st.db.QueryRow(`SELECT contract FROM billing_compat_floor WHERE id = 1`).Scan(&floor); err != nil {
		t.Fatalf("compat floor: %v", err)
	}
	if floor != billingCompatContractPromoCodes {
		t.Fatalf("compat floor=%d want %d", floor, billingCompatContractPromoCodes)
	}
	// Verify invoice columns stored accurately.
	var kind, code string
	var sub, disc, amt int64
	if err := st.db.QueryRow(`SELECT invoice_kind, subtotal_cents, discount_cents, amount_cents, promo_code FROM unlimited_subscription_invoices WHERE stripe_invoice_id='in_disc1'`).Scan(&kind, &sub, &disc, &amt, &code); err != nil {
		t.Fatalf("invoice row: %v", err)
	}
	if kind != "monthly" || sub != 2900 || disc != 580 || amt != 2320 || code != "SAVE20" {
		t.Fatalf("invoice row=(%s,%d,%d,%d,%s)", kind, sub, disc, amt, code)
	}
	// Check report.
	rep, err := st.GetPromoCodeReport(ctx, start)
	if err != nil || len(rep) != 1 {
		t.Fatalf("report=(%+v,%v)", rep, err)
	}
	if rep[0].Redemptions != 1 || rep[0].Reserved != 0 || rep[0].GrossCents != 2900 || rep[0].DiscountCents != 580 || rep[0].NetCashCents != 2320 {
		t.Fatalf("report[0]=%+v", rep[0])
	}
	_ = r2
}

func TestPromoCardFingerprintAndFirstPurchaseTrial(t *testing.T) {
	ctx := context.Background()
	st := newPromoTestStore(t)
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	_, err := st.CreatePromoCode(ctx, CreatePromoCodeInput{
		Code: "WELCOME50", Kind: PromoKindStripePercentOff, DiscountBps: 5000,
		FirstPurchaseOnly: true, StripeCouponID: "cpn_welcome50",
	}, now)
	if err != nil {
		t.Fatalf("create promo: %v", err)
	}
	start := now
	end := start.Add(30 * 24 * time.Hour)
	// First redemption with fp_card1 succeeds.
	if _, err := st.MintUnlimitedSubscriptionInvoice(ctx, UnlimitedInvoiceInput{
		InvoiceID: "in_fp1", SubscriptionID: "sub_fp1", AccountID: "acct_fp1", CustomerID: "cus_fp1",
		PaymentIntentID: "pi_fp1", CardFingerprint: "fp_card1",
		AmountCents: 1450, SubtotalCents: 2900, DiscountCents: 1450,
		PromoCode: "WELCOME50", StripeCouponID: "cpn_welcome50",
		Agents: 1, SubStatus: "active", CheckoutMode: "monthly", BillingReason: "subscription_create",
		PeriodStartMs: start.UnixMilli(), PeriodEndMs: end.UnixMilli(),
	}, start); err != nil {
		t.Fatalf("first fp mint: %v", err)
	}
	// Second account using SAME card fingerprint is denied (charge_id=0).
	if _, err := st.MintUnlimitedSubscriptionInvoice(ctx, UnlimitedInvoiceInput{
		InvoiceID: "in_fp2", SubscriptionID: "sub_fp2", AccountID: "acct_fp2", CustomerID: "cus_fp2",
		PaymentIntentID: "pi_fp2", CardFingerprint: "fp_card1",
		AmountCents: 1450, SubtotalCents: 2900, DiscountCents: 1450,
		PromoCode: "WELCOME50", StripeCouponID: "cpn_welcome50",
		Agents: 1, SubStatus: "active", CheckoutMode: "monthly", BillingReason: "subscription_create",
		PeriodStartMs: start.UnixMilli(), PeriodEndMs: end.UnixMilli(),
	}, start); err != nil {
		t.Fatalf("second fp mint call: %v", err)
	}
	var chargeID int64
	if err := st.db.QueryRow(`SELECT charge_id FROM unlimited_subscription_invoices WHERE stripe_invoice_id='in_fp2'`).Scan(&chargeID); err != nil {
		t.Fatalf("query in_fp2: %v", err)
	}
	if chargeID != 0 {
		t.Fatalf("expected reused card_fingerprint to be refused (charge_id=0), got %d", chargeID)
	}
	// Account with prior $1 trial invoice fails first_purchase_only.
	if _, err := st.db.Exec(`INSERT INTO unlimited_subscription_invoices (stripe_invoice_id, stripe_subscription_id, account_id, stripe_customer_id, charge_id, payment_intent_id, amount_cents, invoice_kind, subtotal_cents, discount_cents, promo_code, created_at_utc) VALUES ('in_tr', 'sub_tr', 'acct_trial', 'cus_tr', 1, 'pi_tr', 100, 'trial', 100, 0, '', ?)`, now.Format(unlimTSFmt)); err != nil {
		t.Fatalf("seed trial invoice: %v", err)
	}
	if _, err := st.ValidateUnlimitedPromo(ctx, "acct_trial", "WELCOME50", "monthly", 1, now); !errors.Is(err, ErrPromoFirstPurchaseOnly) {
		t.Fatalf("trial account err=%v want ErrPromoFirstPurchaseOnly", err)
	}
	// Discounted monthly invoice does NOT mark trial as used via invoice_kind.
	used, err := unlimitedTrialUsedTx(ctx, st.db, "acct_fp1", "")
	if err != nil || used {
		t.Fatalf("discounted monthly should not mark trial used: used=%v err=%v", used, err)
	}
}

func TestPromoRenewalWithDiscountFailsClosed(t *testing.T) {
	ctx := context.Background()
	st := newPromoTestStore(t)
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	_, err := st.MintUnlimitedSubscriptionInvoice(ctx, UnlimitedInvoiceInput{
		InvoiceID: "in_ren1", SubscriptionID: "sub_ren1", AccountID: "acct_ren", CustomerID: "cus_ren",
		PaymentIntentID: "pi_ren1", CardFingerprint: "fp_ren",
		AmountCents: 2320, SubtotalCents: 2900, DiscountCents: 580,
		PromoCode: "SAVE20", StripeCouponID: "cpn_save20",
		Agents: 1, SubStatus: "active", CheckoutMode: "monthly", BillingReason: "subscription_cycle",
		PeriodStartMs: now.UnixMilli(), PeriodEndMs: now.Add(30 * 24 * time.Hour).UnixMilli(),
	}, now)
	if !errors.Is(err, ErrUnlimitedInvoiceAmount) {
		t.Fatalf("renewal with discount err=%v want ErrUnlimitedInvoiceAmount", err)
	}
}

func TestPromoVanityPartnerAttributionFirstTouch(t *testing.T) {
	ctx := context.Background()
	st := newPromoTestStore(t)
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	// Seed partner.
	if _, err := st.db.Exec(`INSERT INTO partners (code, account_id, unlimited_share_bps, attribution_term_days, enabled, notes, created_at_utc, updated_at_utc) VALUES ('partnerb', 'acct_partnerb', 2000, 365, 1, '', ?, ?)`, now.Format(unlimTSFmt), now.Format(unlimTSFmt)); err != nil {
		t.Fatalf("seed partner: %v", err)
	}
	if _, err := st.CreatePromoCode(ctx, CreatePromoCodeInput{
		Code: "PARTNERB20", Kind: PromoKindStripePercentOff, DiscountBps: 2000,
		StripeCouponID: "cpn_pb20", PartnerCode: "partnerb",
	}, now); err != nil {
		t.Fatalf("create partner promo: %v", err)
	}
	start, end := now, now.Add(30*24*time.Hour)
	// Organic buyer gets attributed to partnerb.
	if _, err := st.MintUnlimitedSubscriptionInvoice(ctx, UnlimitedInvoiceInput{
		InvoiceID: "in_org1", SubscriptionID: "sub_org1", AccountID: "acct_org", CustomerID: "cus_org",
		PaymentIntentID: "pi_org1", CardFingerprint: "fp_org",
		AmountCents: 2320, SubtotalCents: 2900, DiscountCents: 580,
		PromoCode: "PARTNERB20", StripeCouponID: "cpn_pb20",
		Agents: 1, SubStatus: "active", CheckoutMode: "monthly", BillingReason: "subscription_create",
		PeriodStartMs: start.UnixMilli(), PeriodEndMs: end.UnixMilli(),
	}, start); err != nil {
		t.Fatalf("mint organic: %v", err)
	}
	var refCode sql.NullString
	if err := st.db.QueryRow(`SELECT referral_code FROM unlimited_subscriptions WHERE stripe_subscription_id='sub_org1'`).Scan(&refCode); err != nil {
		t.Fatalf("read sub referral_code: %v", err)
	}
	if refCode.String != "partnerb" {
		t.Fatalf("organic referral_code=%q want partnerb", refCode.String)
	}
	// Buyer with existing affiliate attribution keeps first-touch (promo still applies!).
	if _, err := st.db.Exec(`INSERT INTO affiliate_attributions (referred_account_id, referrer_account_id, referral_code, source, attributed_at_utc, expires_at_utc, first_deposit_bonus_granted) VALUES ('acct_refa', 'acct_a', 'refa', 'link', ?, ?, 0)`, now.Format(unlimTSFmt), now.Add(90*24*time.Hour).Format(unlimTSFmt)); err != nil {
		t.Fatalf("seed affiliate_attributions: %v", err)
	}
	if _, err := st.MintUnlimitedSubscriptionInvoice(ctx, UnlimitedInvoiceInput{
		InvoiceID: "in_refa", SubscriptionID: "sub_refa", AccountID: "acct_refa", CustomerID: "cus_refa",
		PaymentIntentID: "pi_refa", CardFingerprint: "fp_refa",
		AmountCents: 2320, SubtotalCents: 2900, DiscountCents: 580,
		PromoCode: "PARTNERB20", StripeCouponID: "cpn_pb20",
		Agents: 1, SubStatus: "active", CheckoutMode: "monthly", BillingReason: "subscription_create",
		PeriodStartMs: start.UnixMilli(), PeriodEndMs: end.UnixMilli(),
	}, start); err != nil {
		t.Fatalf("mint refa: %v", err)
	}
	var refACode string
	if err := st.db.QueryRow(`SELECT referral_code FROM unlimited_subscriptions WHERE stripe_subscription_id='sub_refa'`).Scan(&refACode); err != nil {
		t.Fatalf("read sub_refa referral_code: %v", err)
	}
	if refACode != "" {
		t.Fatalf("existing first-touch refa must not be overridden by partnerb, got %q", refACode)
	}
}
