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
	r1, err := st.ReserveUnlimitedPromo(ctx, "acct_buyer1", "SAVE20", "monthly", 1, "idem-b1", 35*time.Minute, now)
	if err != nil {
		t.Fatalf("reserve buyer1: %v", err)
	}
	if err := st.BindPromoReservationSession(ctx, r1.ID, "cs_buyer1", now); err != nil {
		t.Fatalf("bind session: %v", err)
	}
	// Idempotent re-bind with same sessionID succeeds; different sessionID fails.
	if err := st.BindPromoReservationSession(ctx, r1.ID, "cs_buyer1", now); err != nil {
		t.Fatalf("idempotent rebind failed: %v", err)
	}
	if err := st.BindPromoReservationSession(ctx, r1.ID, "cs_other", now); err == nil {
		t.Fatal("binding a different sessionID to an already-bound reservation must fail")
	}
	// Second concurrent tab by same buyer with different key rejected.
	if _, err := st.ReserveUnlimitedPromo(ctx, "acct_buyer1", "SAVE20", "monthly", 1, "idem-b1-tab2", 35*time.Minute, now); !errors.Is(err, ErrPromoUsedUp) {
		t.Fatalf("second tab err=%v want ErrPromoUsedUp", err)
	}
	// Another buyer blocked while total=1 is reserved.
	if _, err := st.ReserveUnlimitedPromo(ctx, "acct_buyer2", "SAVE20", "monthly", 1, "idem-b2", 35*time.Minute, now); !errors.Is(err, ErrPromoUsedUp) {
		t.Fatalf("buyer2 while reserved err=%v want ErrPromoUsedUp", err)
	}
	// Releasing expired session frees total=1 slot.
	if err := st.ReleasePromoReservationBySession(ctx, "cs_buyer1", now.Add(time.Minute)); err != nil {
		t.Fatalf("release session: %v", err)
	}
	// Binding a released reservation fails.
	if err := st.BindPromoReservationSession(ctx, r1.ID, "cs_buyer1", now.Add(time.Minute)); err == nil {
		t.Fatal("binding a released reservation must fail")
	}
	r2, err := st.ReserveUnlimitedPromo(ctx, "acct_buyer2", "SAVE20", "monthly", 1, "idem-b2", 35*time.Minute, now.Add(2*time.Minute))
	if err != nil {
		t.Fatalf("buyer2 after release: %v", err)
	}
	// Mint discounted invoice with matching coupon, reservation ID & fingerprint.
	start := now.Add(2 * time.Minute)
	end := start.Add(30 * 24 * time.Hour)
	_, err = st.MintUnlimitedSubscriptionInvoice(ctx, UnlimitedInvoiceInput{
		InvoiceID: "in_disc1", SubscriptionID: "sub_disc1", AccountID: "acct_buyer2", CustomerID: "cus_buyer2",
		PaymentIntentID: "pi_disc1", CardFingerprint: "fp_shared",
		AmountCents: 2320, SubtotalCents: 2900, DiscountCents: 580,
		PromoCode: "SAVE20", StripeCouponID: "cpn_save20", PromoReservationID: r2.ID,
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
	// Checkout referral_code beats vanity partner_code when invoice.paid arrives before subscription.created.
	if _, err := st.MintUnlimitedSubscriptionInvoice(ctx, UnlimitedInvoiceInput{
		InvoiceID: "in_ref_order1", SubscriptionID: "sub_ref_order1", AccountID: "acct_ro1", CustomerID: "cus_ro1",
		PaymentIntentID: "pi_ro1", CardFingerprint: "fp_ro1",
		AmountCents: 2320, SubtotalCents: 2900, DiscountCents: 580,
		PromoCode: "PARTNERB20", StripeCouponID: "cpn_pb20", ReferralCode: "ref_checkout",
		Agents: 1, SubStatus: "active", CheckoutMode: "monthly", BillingReason: "subscription_create",
		PeriodStartMs: start.UnixMilli(), PeriodEndMs: end.UnixMilli(),
	}, start); err != nil {
		t.Fatalf("mint ro1: %v", err)
	}
	var ro1Ref string
	if err := st.db.QueryRow(`SELECT referral_code FROM unlimited_subscriptions WHERE stripe_subscription_id='sub_ref_order1'`).Scan(&ro1Ref); err != nil {
		t.Fatalf("read ro1 referral_code: %v", err)
	}
	if ro1Ref != "ref_checkout" {
		t.Fatalf("expected checkout referral_code ref_checkout, got %q", ro1Ref)
	}
	// Pre-existing unlimited_subscriptions.referral_code also blocks vanity partner_code when invoice.paid arrives second.
	if err := st.UpsertUnlimitedSubscription(ctx, UnlimitedSubscriptionWrite{
		AccountID: "acct_ro2", StripeSubscriptionID: "sub_ro2", StripeCustomerID: "cus_ro2",
		Mode: "monthly", Agents: 1, Status: "incomplete", ReferralCode: "ref_sub_first",
	}, start); err != nil {
		t.Fatalf("upsert ro2: %v", err)
	}
	if _, err := st.MintUnlimitedSubscriptionInvoice(ctx, UnlimitedInvoiceInput{
		InvoiceID: "in_ref_order2", SubscriptionID: "sub_ro2", AccountID: "acct_ro2", CustomerID: "cus_ro2",
		PaymentIntentID: "pi_ro2", CardFingerprint: "fp_ro2",
		AmountCents: 2320, SubtotalCents: 2900, DiscountCents: 580,
		PromoCode: "PARTNERB20", StripeCouponID: "cpn_pb20",
		Agents: 1, SubStatus: "active", CheckoutMode: "monthly", BillingReason: "subscription_create",
		PeriodStartMs: start.UnixMilli(), PeriodEndMs: end.UnixMilli(),
	}, start); err != nil {
		t.Fatalf("mint ro2: %v", err)
	}
	var ro2Ref string
	if err := st.db.QueryRow(`SELECT referral_code FROM unlimited_subscriptions WHERE stripe_subscription_id='sub_ro2'`).Scan(&ro2Ref); err != nil {
		t.Fatalf("read ro2 referral_code: %v", err)
	}
	if ro2Ref != "ref_sub_first" {
		t.Fatalf("expected pre-existing ref_sub_first, got %q", ro2Ref)
	}
}

func TestPromoUnboundLeaseAndIdempotencyKeyReuse(t *testing.T) {
	ctx := context.Background()
	st := newPromoTestStore(t)
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	if _, err := st.CreatePromoCode(ctx, CreatePromoCodeInput{
		Code: "LEASE20", Kind: PromoKindStripePercentOff, DiscountBps: 2000, StripeCouponID: "cpn_l20",
	}, now); err != nil {
		t.Fatalf("create promo: %v", err)
	}
	// Fresh unbound reservation blocks a concurrent request with a DIFFERENT key.
	r1, err := st.ReserveUnlimitedPromo(ctx, "acct_lease", "LEASE20", "monthly", 1, "idem-1", 35*time.Minute, now)
	if err != nil {
		t.Fatalf("first reserve: %v", err)
	}
	if _, err := st.ReserveUnlimitedPromo(ctx, "acct_lease", "LEASE20", "monthly", 1, "idem-2", 35*time.Minute, now.Add(10*time.Second)); !errors.Is(err, ErrPromoUsedUp) {
		t.Fatalf("concurrent different key err=%v want ErrPromoUsedUp", err)
	}
	// Retry with the SAME Idempotency-Key & matching (mode, seats) reuses r1.ID.
	rRetry, err := st.ReserveUnlimitedPromo(ctx, "acct_lease", "LEASE20", "monthly", 1, "idem-1", 35*time.Minute, now.Add(10*time.Second))
	if err != nil || rRetry.ID != r1.ID {
		t.Fatalf("same idem retry got (%+v, %v) want ID %d", rRetry, err, r1.ID)
	}
	// Retry with the SAME Idempotency-Key & DIFFERENT (mode, seats) returns ErrPlanIdempotencyConflict.
	if _, err := st.ReserveUnlimitedPromo(ctx, "acct_lease", "LEASE20", "annual", 1, "idem-1", 35*time.Minute, now.Add(10*time.Second)); !errors.Is(err, ErrPlanIdempotencyConflict) {
		t.Fatalf("mismatched retry err=%v want ErrPlanIdempotencyConflict", err)
	}
	// After 2m lease expires, stale unbound row is auto-released and a new key succeeds.
	r2, err := st.ReserveUnlimitedPromo(ctx, "acct_lease", "LEASE20", "monthly", 1, "idem-3", 35*time.Minute, now.Add(promoUnboundReservationLease+time.Second))
	if err != nil || r2.ID == r1.ID {
		t.Fatalf("post-lease reserve got (%+v, %v) want new ID != %d", r2, err, r1.ID)
	}
}

func TestPromoReservationIsolationAndRejectedRelease(t *testing.T) {
	ctx := context.Background()
	st := newPromoTestStore(t)
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	maxPerAcct := int64(2)
	if _, err := st.CreatePromoCode(ctx, CreatePromoCodeInput{
		Code: "ISO20", Kind: PromoKindStripePercentOff, DiscountBps: 2000,
		MaxRedemptionsPerAccount: &maxPerAcct, StripeCouponID: "cpn_iso20",
	}, now); err != nil {
		t.Fatalf("create promo: %v", err)
	}
	rA, err := st.ReserveUnlimitedPromo(ctx, "acct_iso", "ISO20", "monthly", 1, "idem-a", 35*time.Minute, now)
	if err != nil {
		t.Fatalf("reserve A: %v", err)
	}
	if err := st.BindPromoReservationSession(ctx, rA.ID, "cs_iso_a", now); err != nil {
		t.Fatalf("bind A: %v", err)
	}
	// Rejected invoice tagged with another reservation ID (or stale ID) leaves A untouched.
	if err := st.RecordUnlimitedInvoiceRejected(ctx, UnlimitedInvoiceInput{
		InvoiceID: "in_iso_other", SubscriptionID: "sub_iso_other", AccountID: "acct_iso", CustomerID: "cus_iso",
		PaymentIntentID: "pi_iso_other", AmountCents: 2320, SubtotalCents: 2900, DiscountCents: 580,
		PromoCode: "ISO20", PromoReservationID: 99999,
	}, now); err != nil {
		t.Fatalf("record rejected other: %v", err)
	}
	var statusA string
	if err := st.db.QueryRow(`SELECT status FROM promo_redemptions WHERE id = ?`, rA.ID).Scan(&statusA); err != nil || statusA != "reserved" {
		t.Fatalf("reservation A must remain reserved, got %q err=%v", statusA, err)
	}
	// Rejected invoice matching rA.ID releases rA inside the same tx.
	if err := st.RecordUnlimitedInvoiceRejected(ctx, UnlimitedInvoiceInput{
		InvoiceID: "in_iso_a", SubscriptionID: "sub_iso_a", AccountID: "acct_iso", CustomerID: "cus_iso",
		PaymentIntentID: "pi_iso_a", AmountCents: 2320, SubtotalCents: 2900, DiscountCents: 580,
		PromoCode: "ISO20", PromoReservationID: rA.ID,
	}, now); err != nil {
		t.Fatalf("record rejected A: %v", err)
	}
	if err := st.db.QueryRow(`SELECT status FROM promo_redemptions WHERE id = ?`, rA.ID).Scan(&statusA); err != nil || statusA != "released" {
		t.Fatalf("reservation A must be released after reject, got %q err=%v", statusA, err)
	}
}

func TestPromoRefundAndDisputeLifecycleAndCaps(t *testing.T) {
	ctx := context.Background()
	st := newPromoTestStore(t)
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	if _, err := st.CreatePromoCode(ctx, CreatePromoCodeInput{
		Code: "REFUND20", Kind: PromoKindStripePercentOff, DiscountBps: 2000,
		FirstPurchaseOnly: true, StripeCouponID: "cpn_r20",
	}, now); err != nil {
		t.Fatalf("create promo: %v", err)
	}
	// Rejected invoice (charge_id=0) does NOT block first_purchase_only.
	if err := st.RecordUnlimitedInvoiceRejected(ctx, UnlimitedInvoiceInput{
		InvoiceID: "in_fp_zero", SubscriptionID: "sub_fp_zero", AccountID: "acct_ref", CustomerID: "cus_ref",
		PaymentIntentID: "pi_fp_zero", AmountCents: 2320, SubtotalCents: 2900, DiscountCents: 580,
		PromoCode: "REFUND20",
	}, now); err != nil {
		t.Fatalf("record rejected: %v", err)
	}
	if _, err := st.ValidateUnlimitedPromo(ctx, "acct_ref", "REFUND20", "monthly", 1, now); err != nil {
		t.Fatalf("rejected charge_id=0 invoice must not block first_purchase_only: %v", err)
	}
	// Mint discounted invoice, then refund it -> status becomes 'voided'.
	start, end := now, now.Add(30*24*time.Hour)
	if _, err := st.MintUnlimitedSubscriptionInvoice(ctx, UnlimitedInvoiceInput{
		InvoiceID: "in_rv1", SubscriptionID: "sub_rv1", AccountID: "acct_ref", CustomerID: "cus_ref",
		PaymentIntentID: "pi_rv1", CardFingerprint: "fp_rv1",
		AmountCents: 2320, SubtotalCents: 2900, DiscountCents: 580,
		PromoCode: "REFUND20", StripeCouponID: "cpn_r20",
		Agents: 1, SubStatus: "active", CheckoutMode: "monthly", BillingReason: "subscription_create",
		PeriodStartMs: start.UnixMilli(), PeriodEndMs: end.UnixMilli(),
	}, start); err != nil {
		t.Fatalf("mint rv1: %v", err)
	}
	if _, err := st.RevokeUnlimitedSubscriptionPayment(ctx, "evt_rf1", "charge.refunded", "pi_rv1", UnlimitedRevokeReasonStripeRefund, now.Add(time.Minute)); err != nil {
		t.Fatalf("revoke refund: %v", err)
	}
	rep, err := st.GetPromoCodeReport(ctx, now.Add(time.Minute))
	if err != nil || len(rep) != 1 {
		t.Fatalf("report=(%+v, %v)", rep, err)
	}
	if rep[0].Redemptions != 0 || rep[0].Voided != 1 || rep[0].GrossCents != 0 || rep[0].DiscountCents != 0 || rep[0].NetCashCents != 0 {
		t.Fatalf("refunded report row=%+v want redemptions=0 voided=1 revenue=0", rep[0])
	}
	// Voided row still blocks reuse on the same account AND same card fingerprint.
	if _, err := st.ValidateUnlimitedPromo(ctx, "acct_ref", "REFUND20", "monthly", 1, now.Add(2*time.Minute)); err == nil {
		t.Fatal("refunded buyer must not be able to reuse promo")
	}
	// Dispute after refund transitions 'voided' -> 'clawed_back'.
	if _, err := st.RecordUnlimitedSubscriptionDispute(ctx, "evt_dp1", "dp_1", "pi_rv1", 23200000, now.Add(3*time.Minute)); err != nil {
		t.Fatalf("record dispute: %v", err)
	}
	rep, err = st.GetPromoCodeReport(ctx, now.Add(3*time.Minute))
	if err != nil || len(rep) != 1 || rep[0].Voided != 0 || rep[0].ClawedBack != 1 {
		t.Fatalf("disputed report row=%+v err=%v want voided=0 clawed_back=1", rep, err)
	}
}

func TestPromoRound3Hardening(t *testing.T) {
	ctx := context.Background()
	st := newPromoTestStore(t)
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	maxPerAcct := int64(2)
	for _, code := range []string{"R3A", "R3B"} {
		if _, err := st.CreatePromoCode(ctx, CreatePromoCodeInput{
			Code: code, Kind: PromoKindStripePercentOff, DiscountBps: 2000,
			MaxRedemptionsPerAccount: &maxPerAcct, StripeCouponID: "cpn_" + code,
		}, now); err != nil {
			t.Fatalf("create %s: %v", code, err)
		}
	}

	// 1. Cross-code Idempotency-Key reuse returns ErrPlanIdempotencyConflict.
	rA, err := st.ReserveUnlimitedPromo(ctx, "acct_r3", "R3A", "monthly", 1, "idem-cross", 35*time.Minute, now)
	if err != nil {
		t.Fatalf("reserve R3A: %v", err)
	}
	if _, err := st.ReserveUnlimitedPromo(ctx, "acct_r3", "R3B", "monthly", 1, "idem-cross", 35*time.Minute, now); !errors.Is(err, ErrPlanIdempotencyConflict) {
		t.Fatalf("cross-code idem err=%v want ErrPlanIdempotencyConflict", err)
	}

	// 2. ReleasePromoReservation refuses to release a bound reservation.
	if err := st.BindPromoReservationSession(ctx, rA.ID, "cs_r3_bound", now); err != nil {
		t.Fatalf("bind R3A: %v", err)
	}
	if err := st.ReleasePromoReservation(ctx, rA.ID, now); err != nil {
		t.Fatalf("release bound call err: %v", err)
	}
	var stA string
	if err := st.db.QueryRow(`SELECT status FROM promo_redemptions WHERE id = ?`, rA.ID).Scan(&stA); err != nil || stA != "reserved" {
		t.Fatalf("bound reservation must stay reserved, got %q err=%v", stA, err)
	}

	// 3. Untagged redeem (PromoReservationID == 0) must NOT steal bound reservation rA.
	start, end := now, now.Add(30*24*time.Hour)
	if _, err := st.MintUnlimitedSubscriptionInvoice(ctx, UnlimitedInvoiceInput{
		InvoiceID: "in_r3_untagged", SubscriptionID: "sub_r3_u", AccountID: "acct_r3", CustomerID: "cus_r3",
		PaymentIntentID: "pi_r3_u", CardFingerprint: "fp_r3_u",
		AmountCents: 2320, SubtotalCents: 2900, DiscountCents: 580,
		PromoCode: "R3A", StripeCouponID: "cpn_R3A", PromoReservationID: 0,
		Agents: 1, SubStatus: "active", CheckoutMode: "monthly", BillingReason: "subscription_create",
		PeriodStartMs: start.UnixMilli(), PeriodEndMs: end.UnixMilli(),
	}, start); err != nil {
		t.Fatalf("mint untagged: %v", err)
	}
	if err := st.db.QueryRow(`SELECT status FROM promo_redemptions WHERE id = ?`, rA.ID).Scan(&stA); err != nil || stA != "reserved" {
		t.Fatalf("untagged redeem stole bound reservation rA: status=%q err=%v", stA, err)
	}

	// 4. Dispute-before-invoice.paid (ChargeDisputed=true) marks reservation 'clawed_back' with card_fingerprint.
	rB, err := st.ReserveUnlimitedPromo(ctx, "acct_r3_disp", "R3B", "monthly", 1, "idem-disp", 35*time.Minute, now)
	if err != nil {
		t.Fatalf("reserve R3B: %v", err)
	}
	if err := st.RecordUnlimitedInvoiceRejected(ctx, UnlimitedInvoiceInput{
		InvoiceID: "in_r3_disp", SubscriptionID: "sub_r3_d", AccountID: "acct_r3_disp", CustomerID: "cus_r3_d",
		PaymentIntentID: "pi_r3_d", CardFingerprint: "fp_r3_disputed",
		AmountCents: 2320, SubtotalCents: 2900, DiscountCents: 580,
		PromoCode: "R3B", PromoReservationID: rB.ID, ChargeDisputed: true,
	}, now); err != nil {
		t.Fatalf("record disputed rejected: %v", err)
	}
	var dStatus, dFP string
	if err := st.db.QueryRow(`SELECT status, card_fingerprint FROM promo_redemptions WHERE id = ?`, rB.ID).Scan(&dStatus, &dFP); err != nil {
		t.Fatalf("query disputed row: %v", err)
	}
	if dStatus != "clawed_back" || dFP != "fp_r3_disputed" {
		t.Fatalf("disputed rejected row=(%q,%q) want (clawed_back, fp_r3_disputed)", dStatus, dFP)
	}

	// 5. MintUnlimitedSeatInvoice rejects DiscountCents > 0.
	if _, err := st.MintUnlimitedSeatInvoice(ctx, UnlimitedInvoiceInput{
		InvoiceID: "in_r3_seat_disc", SubscriptionID: "sub_r3_u", AccountID: "acct_r3", CustomerID: "cus_r3",
		PaymentIntentID: "pi_r3_sd", AmountCents: 2320, SubtotalCents: 2900, DiscountCents: 580, Agents: 2,
	}, now); !errors.Is(err, ErrUnlimitedInvoiceAmount) {
		t.Fatalf("discounted seat invoice err=%v want ErrUnlimitedInvoiceAmount", err)
	}

	// 6. Sub-second promo window preserved via promoTSFmt.
	pSub, err := st.CreatePromoCode(ctx, CreatePromoCodeInput{
		Code: "SUBSEC", Kind: PromoKindStripePercentOff, DiscountBps: 1000, StripeCouponID: "cpn_sub",
		StartsAtUTC:  "2026-12-20T12:00:00.100Z",
		ExpiresAtUTC: "2026-12-20T12:00:00.900Z",
	}, now)
	if err != nil {
		t.Fatalf("create subsec promo: %v", err)
	}
	if pSub.StartsAtUTC == pSub.ExpiresAtUTC {
		t.Fatalf("sub-second window was truncated: start=%q end=%q", pSub.StartsAtUTC, pSub.ExpiresAtUTC)
	}

	// 7. Disputed delayed invoice (>35m, reservation already released) still transitions to clawed_back with fingerprint.
	rRel, err := st.ReserveUnlimitedPromo(ctx, "acct_r3_rel", "R3B", "monthly", 1, "idem-rel", 35*time.Minute, now)
	if err != nil {
		t.Fatalf("reserve R3B rel: %v", err)
	}
	if err := st.ReleasePromoReservation(ctx, rRel.ID, now); err != nil {
		t.Fatalf("release R3B rel: %v", err)
	}
	if err := st.RecordUnlimitedInvoiceRejected(ctx, UnlimitedInvoiceInput{
		InvoiceID: "in_r3_rel_disp", SubscriptionID: "sub_r3_rd", AccountID: "acct_r3_rel", CustomerID: "cus_r3_rd",
		PaymentIntentID: "pi_r3_rd", CardFingerprint: "fp_r3_rel_disp",
		AmountCents: 2320, SubtotalCents: 2900, DiscountCents: 580,
		PromoCode: "R3B", PromoReservationID: rRel.ID, ChargeDisputed: true,
	}, now); err != nil {
		t.Fatalf("record delayed disputed rejected: %v", err)
	}
	if err := st.db.QueryRow(`SELECT status, card_fingerprint FROM promo_redemptions WHERE id = ?`, rRel.ID).Scan(&dStatus, &dFP); err != nil {
		t.Fatalf("query delayed disputed row: %v", err)
	}
	if dStatus != "clawed_back" || dFP != "fp_r3_rel_disp" {
		t.Fatalf("delayed disputed row=(%q,%q) want (clawed_back, fp_r3_rel_disp)", dStatus, dFP)
	}

	// 8. Disputed untagged invoice (PromoReservationID=0) inserts a clawed_back row blocking card reuse.
	if err := st.RecordUnlimitedInvoiceRejected(ctx, UnlimitedInvoiceInput{
		InvoiceID: "in_r3_untag_disp", SubscriptionID: "sub_r3_ud", AccountID: "acct_r3_ud", CustomerID: "cus_r3_ud",
		PaymentIntentID: "pi_r3_ud", CardFingerprint: "fp_r3_untag_disp",
		AmountCents: 2320, SubtotalCents: 2900, DiscountCents: 580,
		PromoCode: "R3B", PromoReservationID: 0, ChargeDisputed: true,
	}, now); err != nil {
		t.Fatalf("record untagged disputed rejected: %v", err)
	}
	var cnt int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM promo_redemptions WHERE source_ref = 'in_r3_untag_disp' AND status = 'clawed_back' AND card_fingerprint = 'fp_r3_untag_disp'`).Scan(&cnt); err != nil || cnt != 1 {
		t.Fatalf("expected 1 clawed_back row for untagged disputed invoice, got %d err=%v", cnt, err)
	}
}
