package billing

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestUnlimitedCardPricesFollowCreditPrice(t *testing.T) {
	if UnlimitedMonthlyCentsPerSeat*10_000 != UnlimitedPriceCredits {
		t.Fatalf("monthly cents %d do not match UnlimitedPriceCredits %d", UnlimitedMonthlyCentsPerSeat, UnlimitedPriceCredits)
	}
	if UnlimitedAnnualCentsPerSeat != UnlimitedAnnualMonthsBilled*UnlimitedMonthlyCentsPerSeat {
		t.Fatal("annual cents not derived from monthly")
	}
	if UnlimitedCardPriceCents(UnlimitedModeMonthly, 2) != 2*UnlimitedMonthlyCentsPerSeat || UnlimitedCardPriceCents(UnlimitedModeTrial, 1) != UnlimitedTrialFeeCents || UnlimitedCardPriceCents("x", 1) != 0 {
		t.Fatal("UnlimitedCardPriceCents")
	}
}

func TestUnlimitedCheckoutPrecheck(t *testing.T) {
	s, ctx, now := uSetup(t)
	pre := func(a, mode string, seats int) error {
		_, err := s.UnlimitedCheckoutPrecheck(ctx, a, mode, seats, now)
		return err
	}
	ok(t, pre("ap", "monthly", 1))
	ok(t, pre("ap", "monthly", UnlimitedMaxAgents+1), ErrPlanInvalidInput)
	ok(t, pre("ap", "weekly", 1), ErrPlanInvalidInput)
	ok(t, pre("ap", "trial", 1), ErrUnlimitedModeUnavailable)
	ok(t, pre("ap", "annual", 1), ErrUnlimitedModeUnavailable)
	uCfg(s, true, true, true)
	ok(t, pre("ap", "trial", 2), ErrPlanInvalidInput)
	ok(t, pre("ap", "trial", 1))
	ok(t, pre("ap", "annual", 2))

	c := s.unlimitedPlanConfig()
	c.SalesEnabled = false
	s.SetUnlimitedPlanConfig(c)
	ok(t, pre("ap", "monthly", 1), ErrUnlimitedSalesClosed)
	c.SalesEnabled = true
	c.RevocationEnabled = false
	s.SetUnlimitedPlanConfig(c)
	ok(t, pre("ap", "monthly", 1), ErrUnlimitedCardRevocationOff)
	c.RevocationEnabled = true
	s.SetUnlimitedPlanConfig(c)

	// A live card subscription or balance period refuses a second checkout.
	uMint(t, s, uInv("ip1", "sp1", "ap", "pp1", now), now)
	ok(t, pre("ap", "monthly", 1), ErrUnlimitedStripeSubscriptionActive)
	ok(t, uDep(s, "evb", "pib", "ab", "cus_ab", UnlimitedPriceCredits, now))
	ok(t, e2(s.SubscribeUnlimitedAgents(ctx, "ab", 1, "k", now)))
	ok(t, pre("ab", "monthly", 1), ErrUnlimitedBalancePeriodActive)

	// Trial used: by the account itself, or by its Stripe customer elsewhere.
	tr := uInv("it1", "st1", "at", "pt1", now)
	tr.AmountCents, tr.SubStatus, tr.CheckoutMode, tr.CardFingerprint = UnlimitedTrialFeeCents, "trialing", "trial", "fp1"
	tr.PeriodEndMs = now.Add(24 * time.Hour).UnixMilli()
	uMint(t, s, tr, now)
	ok(t, uSet(s, "st1", "canceled", false, 0, now))
	later := uDy(now, 2)
	_, err := s.UnlimitedCheckoutPrecheck(ctx, "at", "trial", 1, later)
	ok(t, err, ErrUnlimitedTrialUsed)
	ok(t, e2(s.db.ExecContext(ctx, `INSERT INTO prepaid_stripe_customers (account_id,stripe_customer_id,created_at_utc,updated_at_utc) VALUES ('ax','cus_at','x','x')`)))
	_, err = s.UnlimitedCheckoutPrecheck(ctx, "ax", "trial", 1, later)
	ok(t, err, ErrUnlimitedTrialUsed)
	ok(t, e2(s.UnlimitedCheckoutPrecheck(ctx, "ax", "monthly", 1, later)))

	// Frozen customers and a full cap are refused.
	ok(t, e2(s.db.ExecContext(ctx, `INSERT INTO prepaid_stripe_customers (account_id,stripe_customer_id,dispute_frozen,created_at_utc,updated_at_utc) VALUES ('af','cus_af',1,'x','x')`)))
	ok(t, pre("af", "monthly", 1), ErrStripeAccountFrozen)
	c.MaxActiveSubscribers = 2
	s.SetUnlimitedPlanConfig(c)
	ok(t, pre("anew", "monthly", 1), ErrUnlimitedSoldOut)
}

func TestUnlimitedMintRefusesNewSubscriptionOverCap(t *testing.T) {
	s, _, now := uSetup(t)
	c := s.unlimitedPlanConfig()
	c.MaxActiveSubscribers = 1
	s.SetUnlimitedPlanConfig(c)
	if st := uMint(t, s, uInv("ic1", "sc1", "ac1", "pc1", now), now); !st.Active {
		t.Fatal("first subscriber should be granted")
	}
	if st := uMint(t, s, uInv("ic2", "sc2", "ac2", "pc2", now), now); st.Active || uCh(t, s, "ic2") != 0 {
		t.Fatal("over-cap new subscription must record without a grant")
	}
	g, err := s.GetUnlimitedInvoiceGrant(context.Background(), "ic2")
	ok(t, err)
	if !g.Found || g.Granted || g.PaymentIntentID != "pc2" || g.Status != "" {
		t.Fatalf("grant %+v", g)
	}
	// The renewal of the subscriber already in never counts against the cap.
	ren := uInv("ic3", "sc1", "ac1", "pc3", uDy(now, 30))
	if st := uMint(t, s, ren, uDy(now, 30)); !st.Active || uCh(t, s, "ic3") == 0 {
		t.Fatal("renewal must grant at the cap")
	}
}

func uSeatInv(inv, sub, a, pi string, agents int, cents int64) UnlimitedInvoiceInput {
	return UnlimitedInvoiceInput{InvoiceID: inv, SubscriptionID: sub, AccountID: a, CustomerID: "cus_" + a, PaymentIntentID: pi, AmountCents: cents, Agents: agents, BillingReason: "subscription_update"}
}

func TestUnlimitedSeatInvoiceAddsSiblingsAndRefundsEndThem(t *testing.T) {
	s, ctx, now := uSetup(t)
	uMint(t, s, uInv("is1", "ss1", "as", "ps1", now), now)
	mid := uDy(now, 15)
	st, err := s.MintUnlimitedSeatInvoice(ctx, uSeatInv("is2", "ss1", "as", "ps2", 2, UnlimitedMonthlyCentsPerSeat/2), mid)
	ok(t, err)
	if !st.Active || st.Agents != 2 || st.MaxConcurrentSlots != 2*UnlimitedSlotsPerSeat || st.SubscriptionSeats != 2 {
		t.Fatalf("after seat invoice: %+v", st)
	}
	// Replay is a no-op.
	ok(t, e2(s.MintUnlimitedSeatInvoice(ctx, uSeatInv("is2", "ss1", "as", "ps2", 2, UnlimitedMonthlyCentsPerSeat/2), mid)))
	if n := uQ(t, s, `SELECT COUNT(*) `+qChg, "as"); n != 2 {
		t.Fatalf("fee rows %d", n)
	}
	// Refunding the seat invoice ends only its sibling.
	uRev(t, s, "evs1", "ps2", mid)
	if st := uSt(t, s, "as", mid); !st.Active || st.Agents != 1 {
		t.Fatalf("after seat refund: %+v", st)
	}

	// A second seat raise, then refund the base invoice: the sibling sharing
	// its window is revoked with it.
	ok(t, e2(s.MintUnlimitedSeatInvoice(ctx, uSeatInv("is3", "ss1", "as", "ps3", 2, 100), mid)))
	if st := uSt(t, s, "as", mid); st.Agents != 2 {
		t.Fatalf("second raise: %+v", st)
	}
	uRev(t, s, "evs2", "ps1", mid)
	if st := uSt(t, s, "as", mid); st.Active {
		t.Fatalf("base refund must end the seat sibling too: %+v", st)
	}
	if n := uQ(t, s, `SELECT COUNT(*) FROM plan_fee_charges c WHERE c.account_id='as' AND NOT EXISTS (SELECT 1 FROM plan_fee_revocations r WHERE r.charge_id=c.id)`); n != 0 {
		t.Fatalf("unrevoked rows %d", n)
	}
}

func TestUnlimitedSeatInvoiceThatCannotGrantIsRecordedWithoutGrant(t *testing.T) {
	s, ctx, now := uSetup(t)
	uMint(t, s, uInv("ig1", "sg1", "ag", "pg1", now), now)
	cases := []UnlimitedInvoiceInput{
		uSeatInv("ig2", "sg1", "ag", "pg2", 2, UnlimitedMonthlyCentsPerSeat+1), // above the added seat's full price
		uSeatInv("ig3", "sg1", "ag", "pg3", 1, 100),                            // seats not raised
	}
	for _, in := range cases {
		ok(t, e2(s.MintUnlimitedSeatInvoice(ctx, in, now)))
		g, err := s.GetUnlimitedInvoiceGrant(ctx, in.InvoiceID)
		ok(t, err)
		if !g.Found || g.Granted {
			t.Fatalf("%s: %+v", in.InvoiceID, g)
		}
	}
	if st := uSt(t, s, "ag", now); st.Agents != 1 {
		t.Fatalf("seats changed: %+v", st)
	}
	// Unknown subscription and a foreign account are refused.
	ok(t, e2(s.MintUnlimitedSeatInvoice(ctx, uSeatInv("ig4", "sgx", "ag", "pg4", 2, 100), now)), ErrUnlimitedSubscriptionNotFound)
	ok(t, e2(s.MintUnlimitedSeatInvoice(ctx, uSeatInv("ig5", "sg1", "ah", "pg5", 2, 100), now)), ErrStripeCustomerMismatch)
	// Zero-amount seat invoices change nothing.
	ok(t, e2(s.MintUnlimitedSeatInvoice(ctx, uSeatInv("ig6", "sg1", "ag", "", 2, 0), now)))
	g, err := s.GetUnlimitedInvoiceGrant(ctx, "ig6")
	ok(t, err)
	if g.Found {
		t.Fatal("zero invoice recorded")
	}
}

func TestUnlimitedAnnualSeatInvoiceCoversEverySlice(t *testing.T) {
	s, ctx, now := uSetup(t)
	uCfg(s, true, false, true)
	uMint(t, s, uYInv("iya", "sya", "aya", "pya", now), now)
	mid := uDy(now, 100)
	ok(t, e2(s.MintUnlimitedSeatInvoice(ctx, uSeatInv("iyb", "sya", "aya", "pyb", 2, 10_000), mid)))
	live := uQ(t, s, `SELECT COUNT(*) FROM plan_fee_charges WHERE account_id='aya' AND period_end_ms>? AND idempotency_key LIKE 'stripe:iyb:seat:%'`, mid.UnixMilli())
	if live < 8 || live > 9 {
		t.Fatalf("seat siblings %d", live)
	}
	if got := uQ(t, s, `SELECT SUM(price_credits) FROM plan_fee_charges WHERE account_id='aya' AND idempotency_key LIKE 'stripe:iyb:seat:%'`); got != 10_000*10_000 {
		t.Fatalf("sibling prices sum %d", got)
	}
	for _, d := range []int{100, 200, 360} {
		if st := uSt(t, s, "aya", uDy(now, d)); st.Agents != 2 {
			t.Fatalf("day %d agents %d", d, st.Agents)
		}
	}
}

func TestUnlimitedLaneAndDailyReset(t *testing.T) {
	s, ctx, now := uSetup(t)
	c := s.unlimitedPlanConfig()
	c.DailyResetMode = UnlimitedDailyResetRolling
	c.FairUseUnitsPerDay, c.SlowLaneStartUnitsPerHour, c.SlowLaneFloorUnitsPerHour, c.SlowLaneDecayStepUnits = 1000, 100, 10, 500
	s.SetUnlimitedPlanConfig(c)
	uMint(t, s, uInv("il1", "sl1", "al", "pl1", now), now)
	st := uSt(t, s, "al", now)
	if st.Lane != UnlimitedLaneFast || st.DailyResetUTC != "" || st.DailyResetRolloffUnits != 0 {
		t.Fatalf("fresh: %+v", st)
	}
	b1 := unlimitedHourBucketMs(now.Add(-3 * time.Hour).UnixMilli())
	b2 := unlimitedHourBucketMs(now.Add(-1 * time.Hour).UnixMilli())
	ok(t, e2(s.db.ExecContext(ctx, `INSERT INTO unlimited_usage_hourly (account_id,hour_bucket_ms,fair_use_units) VALUES ('al',?,600),('al',?,300)`, b1, b2)))
	st = uSt(t, s, "al", now)
	want := time.UnixMilli(b1 + unlimitedRollingDayMs + unlimitedHourMs).UTC().Format(time.RFC3339)
	if st.Lane != UnlimitedLaneFast || st.DailyResetUTC != want || st.DailyResetRolloffUnits != 600 {
		t.Fatalf("fast lane reset %+v want %s rolloff 600", st, want)
	}
	adm, err := admitUnlimitedTest(t, s, "al", "rl1", s.unlimitedPlanConfig().Model, now)
	ok(t, err)
	if !adm.UnlimitedApplied || adm.UnlimitedLane != UnlimitedLaneFast || time.UnixMilli(adm.UnlimitedDailyResetMs).UTC().Format(time.RFC3339) != want {
		t.Fatalf("admit %+v", adm)
	}
	closeUnlimitedTest(t, s, adm.HoldID, 0, 0, 1, now)

	// Over the allowance: slow lane; full speed returns once enough of the
	// oldest usage leaves the window (dropping b1's 600 gets under 1000).
	ok(t, e2(s.db.ExecContext(ctx, `UPDATE unlimited_usage_hourly SET fair_use_units=fair_use_units+500 WHERE account_id='al' AND hour_bucket_ms=?`, b2)))
	st = uSt(t, s, "al", now)
	if st.Lane != UnlimitedLaneSlow || st.DailyResetUTC != want || st.DailyResetRolloffUnits != 600 {
		t.Fatalf("slow lane %+v want %s rolloff 600", st, want)
	}
	// Multi-bucket slow-lane drop: adding a third bucket between b1 and b2
	// pushes total over limit by more than b1 alone, so both b1 and b3 must roll off.
	b3 := unlimitedHourBucketMs(now.Add(-2 * time.Hour).UnixMilli())
	ok(t, e2(s.db.ExecContext(ctx, `INSERT INTO unlimited_usage_hourly (account_id,hour_bucket_ms,fair_use_units) VALUES ('al',?,400)`, b3)))
	st = uSt(t, s, "al", now)
	wantB3 := time.UnixMilli(b3 + unlimitedRollingDayMs + unlimitedHourMs).UTC().Format(time.RFC3339)
	if st.Lane != UnlimitedLaneSlow || st.DailyResetUTC != wantB3 || st.DailyResetRolloffUnits != 1000 {
		t.Fatalf("slow lane multi-bucket %+v want %s rolloff 1000", st, wantB3)
	}
	ok(t, e2(s.db.ExecContext(ctx, `DELETE FROM unlimited_pace WHERE account_id='al'`)))
	adm, err = admitUnlimitedTest(t, s, "al", "rl2", s.unlimitedPlanConfig().Model, now)
	ok(t, err)
	if adm.UnlimitedLane != UnlimitedLaneSlow {
		t.Fatalf("slow admit %+v", adm)
	}

	// With the slow lane off, the exhausted day is billed: metered.
	c.SlowLaneStartUnitsPerHour = 0
	s.SetUnlimitedPlanConfig(c)
	if st = uSt(t, s, "al", now); st.Lane != UnlimitedLaneMetered || st.DailyResetRolloffUnits != 1000 {
		t.Fatalf("metered %+v", st)
	}
}

func TestUnlimitedDailyResetRolloffTrialCarryover(t *testing.T) {
	s, ctx, now := uSetup(t)
	c := s.unlimitedPlanConfig()
	c.DailyResetMode = UnlimitedDailyResetRolling
	c.TrialEnabled = true
	c.FairUseUnitsPerDay = 1000
	s.SetUnlimitedPlanConfig(c)

	// Grant a $1 trial, then immediately grant the first paid period starting
	// one day later (pending trial carryover reset).
	tr := uInv("it1", "st1", "atc", "pt1", now)
	tr.AmountCents, tr.SubStatus, tr.CheckoutMode, tr.CardFingerprint = UnlimitedTrialFeeCents, "trialing", "trial", "fp_tc"
	tr.PeriodEndMs = now.Add(24 * time.Hour).UnixMilli()
	uMint(t, s, tr, now)
	paidStart := now.Add(24 * time.Hour)
	uMint(t, s, uInv("ip1", "st1", "atc", "pp1", paidStart), now.Add(23*time.Hour+30*time.Minute))

	trialBucket := unlimitedHourBucketMs(paidStart.UnixMilli())
	postBucket := unlimitedHourBucketMs(paidStart.Add(time.Hour).UnixMilli())
	ok(t, e2(s.db.ExecContext(ctx, `INSERT INTO unlimited_usage_hourly (account_id,hour_bucket_ms,fair_use_units) VALUES ('atc',?,700)`, trialBucket)))

	// Only pre-paid trial bucket present -> excluded from both DailyResetUTC and DailyResetRolloffUnits.
	stClean := uSt(t, s, "atc", paidStart)
	if stClean.FairUseUnits24h != 0 || stClean.DailyResetUTC != "" || stClean.DailyResetRolloffUnits != 0 {
		t.Fatalf("trial carryover clean reset %+v want units=0 reset='' rolloff=0", stClean)
	}

	// Add a post-paid bucket strictly after paidStart's hour -> only it counts.
	ok(t, e2(s.db.ExecContext(ctx, `INSERT INTO unlimited_usage_hourly (account_id,hour_bucket_ms,fair_use_units) VALUES ('atc',?,250)`, postBucket)))
	st := uSt(t, s, "atc", paidStart)
	want := time.UnixMilli(postBucket + unlimitedRollingDayMs + unlimitedHourMs).UTC().Format(time.RFC3339)
	if st.FairUseUnits24h != 250 || st.DailyResetUTC != want || st.DailyResetRolloffUnits != 250 {
		t.Fatalf("trial carryover reset %+v want units=250 reset=%s rolloff=250", st, want)
	}
}

// pr-reviewer follow-up: an open dispute blocks a PAYG-only account even
// when the customer row is not frozen, and closing it lifts the block.
func TestOpenDisputeBlocksPAYGOnlyAccountUntilClosed(t *testing.T) {
	s, ctx, now := uSetup(t)
	ok(t, uDep(s, "evd1", "pid1", "ad", "cus_ad", 20_000_000, now))
	ok(t, e2(s.db.ExecContext(ctx, `INSERT INTO prepaid_stripe_disputes (dispute_id,payment_intent_id,account_id,amount_credits,clawed_back_credits,shortfall_credits,status,created_at_utc,updated_at_utc) VALUES ('dp1','pid1','ad',1,0,0,'open','x','x')`)))
	ok(t, e2(s.db.ExecContext(ctx, `UPDATE prepaid_stripe_customers SET dispute_frozen=0 WHERE account_id='ad'`)))
	if b := uBal(t, s, "ad"); !b.StripeBlocked() {
		t.Fatal("open dispute must block")
	}
	ok(t, uCD(s, "evd2", "dp1", "won", now))
	if b := uBal(t, s, "ad"); b.StripeBlocked() {
		t.Fatal("won dispute must unblock")
	}
	for _, status := range []string{"lost", "warning_closed"} {
		id := "dp_" + status
		ok(t, e2(s.db.ExecContext(ctx, `INSERT INTO prepaid_stripe_disputes (dispute_id,payment_intent_id,account_id,amount_credits,clawed_back_credits,shortfall_credits,status,created_at_utc,updated_at_utc) VALUES (?,'pid1','ad',1,0,0,'open','x','x')`, id)))
		ok(t, uCD(s, "ev_"+status, id, status, now))
		if n := uQ(t, s, `SELECT COUNT(*) FROM prepaid_stripe_disputes WHERE dispute_id=? AND status='open'`, id); n != 0 {
			t.Fatalf("%s close left the dispute open", status)
		}
	}
}

// pr-reviewer follow-up: the prepaidKnownTx skip only applies to a live
// Unlimited entitlement; without one, an account with no prepaid rows is
// still refused on the prepaid lane.
func TestUnlimitedAdmitSkipsPrepaidKnownOnlyWithEntitlement(t *testing.T) {
	s, _, now := uSetup(t)
	model := s.unlimitedPlanConfig().Model
	if _, err := admitUnlimitedTest(t, s, "anone", "rk1", model, now); err == nil {
		t.Fatal("account without prepaid rows or plan must be refused")
	}
	uMint(t, s, uInv("ik1", "sk1", "acard", "pk1", now), now)
	if n := uQ(t, s, `SELECT COUNT(*) FROM prepaid_balances WHERE account_id='acard'`); n != 0 {
		t.Fatal("card-only account should have no prepaid balance row")
	}
	h, err := admitUnlimitedTest(t, s, "acard", "rk2", model, now)
	ok(t, err)
	if !h.UnlimitedApplied || h.BoundCredits != 0 {
		t.Fatalf("card-only entitled admit %+v", h)
	}
	if _, err := admitUnlimitedTest(t, s, "acard", "rk3", "other/model", now); err == nil {
		t.Fatal("uncovered model on a card-only account must be refused")
	}
}

func TestUnlimitedSeatOnlyRefundKeepsRenewals(t *testing.T) {
	s, ctx, now := uSetup(t)
	uMint(t, s, uInv("ir1", "sr1", "ar", "pr1", now), now)
	mid := uDy(now, 15)
	ok(t, e2(s.MintUnlimitedSeatInvoice(ctx, uSeatInv("ir2", "sr1", "ar", "pr2", 2, UnlimitedMonthlyCentsPerSeat/2), mid)))
	uRev(t, s, "evr1", "pr2", mid)
	after := uDy(now, 31)
	// The base period has ended; a status sync must not read the seat refund
	// as a revoked subscription.
	ok(t, uSet(s, "sr1", "active", false, 1, after))
	if sub, found, err := s.GetUnlimitedSubscriptionByID(ctx, "sr1"); err != nil || !found || sub.Status != "active" {
		t.Fatalf("sync after seat-only refund: %+v found=%v err=%v", sub, found, err)
	}
	st := uMint(t, s, uInv("ir3", "sr1", "ar", "pr3", uDy(now, 30)), after)
	if !st.Active || st.Agents != 1 {
		t.Fatalf("renewal after a seat-only refund must grant: %+v", st)
	}
}

func TestUnlimitedMintRefusesNewSubscriptionWhenSalesClosed(t *testing.T) {
	s, ctx, now := uSetup(t)
	uMint(t, s, uInv("ik1", "sk1", "ak1", "pk1", now), now)
	c := s.unlimitedPlanConfig()
	c.SalesEnabled, c.TrialEnabled = false, true
	s.SetUnlimitedPlanConfig(c)
	// A trial checkout opened before sales closed is paid afterwards: no
	// grant, and the trial is not used up.
	tr := uInv("ik2", "sk2", "ak2", "pk2", now)
	tr.AmountCents, tr.SubStatus, tr.CheckoutMode, tr.CardFingerprint = UnlimitedTrialFeeCents, "trialing", "trial", "fpk2"
	tr.PeriodEndMs = now.Add(24 * time.Hour).UnixMilli()
	if st := uMint(t, s, tr, now); st.Active || uCh(t, s, "ik2") != 0 {
		t.Fatal("a new subscription paid after sales closed must not grant")
	}
	// The webhook sync stores the refused trial subscription as canceled.
	ok(t, s.UpsertUnlimitedSubscription(ctx, UnlimitedSubscriptionWrite{AccountID: "ak2", StripeSubscriptionID: "sk2", StripeCustomerID: "cus_ak2", Mode: "trial", Status: "trialing", Agents: 1, PeriodStartMs: now.UnixMilli(), PeriodEndMs: tr.PeriodEndMs}, now))
	if sub, _, err := s.GetUnlimitedSubscriptionByID(ctx, "sk2"); err != nil || sub.Status != "canceled" {
		t.Fatalf("refused trial row %+v err=%v", sub, err)
	}
	// The renewal of an existing subscriber still grants.
	if st := uMint(t, s, uInv("ik3", "sk1", "ak1", "pk3", uDy(now, 30)), uDy(now, 30)); !st.Active || uCh(t, s, "ik3") == 0 {
		t.Fatal("renewal must grant while sales are closed")
	}
	c.SalesEnabled = true
	s.SetUnlimitedPlanConfig(c)
	if _, err := s.UnlimitedCheckoutPrecheck(ctx, "ak2", "trial", 1, now); err != nil {
		t.Fatalf("a refused trial must not count as used: %v", err)
	}
	if st := uSt(t, s, "ak2", now); !st.TrialEligible {
		t.Fatalf("status must agree with checkout: %+v", st)
	}
}

func TestUnlimitedMintRefusesNewSubscriptionWhenRevocationOff(t *testing.T) {
	s, _, now := uSetup(t)
	uMint(t, s, uInv("iv1", "sv1", "av1", "pv1", now), now)
	c := s.unlimitedPlanConfig()
	c.RevocationEnabled = false
	s.SetUnlimitedPlanConfig(c)
	if st := uMint(t, s, uInv("iv2", "sv2", "av2", "pv2", now), now); st.Active || uCh(t, s, "iv2") != 0 {
		t.Fatal("a new subscription must not grant while revocation is off")
	}
	if st := uMint(t, s, uInv("iv3", "sv1", "av1", "pv3", uDy(now, 30)), uDy(now, 30)); !st.Active {
		t.Fatal("renewal still grants")
	}
}

func TestUnlimitedRefundedTrialStaysUsed(t *testing.T) {
	s, ctx, now := uSetup(t)
	c := s.unlimitedPlanConfig()
	c.TrialEnabled = true
	s.SetUnlimitedPlanConfig(c)
	tr := uInv("itr", "str", "atr", "ptr", now)
	tr.AmountCents, tr.SubStatus, tr.CheckoutMode, tr.CardFingerprint = UnlimitedTrialFeeCents, "trialing", "trial", "fptr"
	tr.PeriodEndMs = now.Add(24 * time.Hour).UnixMilli()
	uMint(t, s, tr, now)
	// A granted trial that is later refunded is still the account's one trial.
	uRev(t, s, "evtr", "ptr", uMn(now, 5))
	later := uDy(now, 2)
	if _, err := s.UnlimitedCheckoutPrecheck(ctx, "atr", "trial", 1, later); !errors.Is(err, ErrUnlimitedTrialUsed) {
		t.Fatalf("refunded trial must stay used: %v", err)
	}
	if st := uSt(t, s, "atr", later); st.TrialEligible {
		t.Fatal("status must agree")
	}
}

func TestUnlimitedTrialCardColumnAddedToExistingLedger(t *testing.T) {
	s, ctx, now := uSetup(t)
	for _, stmt := range []string{
		`ALTER TABLE unlimited_trial_fingerprints DROP COLUMN radar_list_id`,
		`ALTER TABLE unlimited_trial_fingerprints DROP COLUMN radar_refused_ms`,
		`ALTER TABLE unlimited_trial_fingerprints DROP COLUMN radar_refused_list_id`,
		`DROP TABLE unlimited_trial_card_refusals`,
		`INSERT INTO unlimited_trial_fingerprints (account_id,stripe_customer_id,card_fingerprint,created_at_utc) VALUES ('old','cus_old','fp_old','2026-12-20T00:00:00Z'),('nocard','cus_nocard','','2026-12-20T00:00:00Z')`,
	} {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 { // idempotent
		ok(t, s.ensureUnlimitedTrialCards(ctx))
	}
	if cards, err := s.UnlistedUnlimitedTrialCards(ctx, "rsl_1", now, 10); err != nil || len(cards) != 1 || cards[0] != "fp_old" {
		t.Fatalf("earlier trial cards must be waiting: %v %v", cards, err)
	}
	ok(t, s.MarkUnlimitedTrialCardListed(ctx, "rsl_1", "fp_old"))
	if cards, err := s.UnlistedUnlimitedTrialCards(ctx, "rsl_1", now, 10); err != nil || len(cards) != 0 {
		t.Fatalf("listed card still waiting: %v %v", cards, err)
	}
	if st := uSt(t, s, "new", now); st.TrialCardRefusedUTC != "" {
		t.Fatalf("no refusal: %+v", st)
	}
}
