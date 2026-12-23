package billing

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

// tryTopUp reports whether a top-up may start, and leaves nothing reserved.
func tryTopUp(store *Store, account string, credits int64, limits CardTopUpLimits, at time.Time) error {
	ctx := context.Background()
	id := fmt.Sprintf("probe-%s-%d", account, credits)
	res, err := store.ReserveCardTopUp(ctx, id, account, "", credits, limits, at)
	if err != nil {
		return err
	}
	return store.ReleaseCardTopUp(ctx, res.ID, "", at)
}

type testTopUp struct {
	pi, account, fingerprint, source string
	credits                          int64
}

func creditCard(t *testing.T, store *Store, p testTopUp, at time.Time) {
	t.Helper()
	if _, err := store.CreditStripeDeposit(context.Background(), StripeDepositInput{
		EventID: "evt_" + p.pi, EventType: "payment_intent.succeeded", PaymentIntentID: p.pi,
		AccountID: p.account, StripeCustomerID: "cus_" + p.account, Source: p.source, AmountCredits: p.credits,
		SavePaymentMethod: true, PaymentMethodID: "pm_" + p.account, CardBrand: "visa", CardLast4: "4242",
		CardFingerprint: p.fingerprint,
	}, at); err != nil {
		t.Fatal(err)
	}
}

// SPEC-052-R008: both limits are inclusive, count checkout and auto-recharge
// payments together, and give room back once a payment is as old as the window.
func TestCardTopUpLimitsBoundaryAndRollover(t *testing.T) {
	store := newTestStripeBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	limits := CardTopUpLimits{Per24hCredits: 100_000_000, Per30dCredits: 250_000_000}
	check := func(at time.Time, credits int64, window time.Duration, remaining int64) {
		t.Helper()
		err := tryTopUp(store, "acct", credits, limits, at)
		if window == 0 {
			if err != nil {
				t.Fatalf("%d refused: %v", credits, err)
			}
			return
		}
		var limitErr *CardTopUpLimitError
		if !errors.As(err, &limitErr) || limitErr.Window != window || limitErr.RemainingCredits != remaining {
			t.Fatalf("got %v, want window %s with %d remaining", err, window, remaining)
		}
	}
	const day, month = 24 * time.Hour, 30 * 24 * time.Hour
	check(now, 100_000_000, 0, 0)
	check(now, 100_010_000, day, 100_000_000)

	creditCard(t, store, testTopUp{pi: "pi_1", account: "acct", source: "checkout", credits: 60_000_000}, now)
	creditCard(t, store, testTopUp{pi: "pi_other", account: "other", source: "checkout", credits: 100_000_000}, now)
	creditCard(t, store, testTopUp{pi: "pi_2", account: "acct", source: "auto_recharge", credits: 30_000_000}, now.Add(time.Hour+500*time.Millisecond))
	check(now.Add(2*time.Hour), 10_000_000, 0, 0)
	check(now.Add(2*time.Hour), 10_010_000, day, 10_000_000)
	// The first payment leaves the window exactly 24 hours after it was made.
	check(now.Add(day-time.Nanosecond), 70_000_000, day, 10_000_000)
	check(now.Add(day), 70_000_000, 0, 0)
	check(now.Add(day), 70_010_000, day, 70_000_000)

	creditCard(t, store, testTopUp{pi: "pi_3", account: "acct", source: "checkout", credits: 100_000_000}, now.Add(3*day))
	check(now.Add(10*day), 60_000_000, 0, 0)
	check(now.Add(10*day), 60_010_000, month, 60_000_000)
	// The nearer limit is named, with the amount that fits both.
	check(now.Add(10*day), 100_010_000, day, 60_000_000)
	check(now.Add(month), 90_000_000, 0, 0)

	// A refund does not give room back.
	if _, err := store.ApplyStripeRefund(ctx, "evt_refund", "pi_3", 100_000_000, now.Add(10*day)); err != nil {
		t.Fatal(err)
	}
	check(now.Add(10*day), 60_010_000, month, 60_000_000)

	limits = CardTopUpLimits{}
	check(now.Add(10*day), 400_000_000, 0, 0)
}

// Money already received is credited whatever the limits say.
func TestCreditStripeDepositIgnoresTheLimits(t *testing.T) {
	store := newTestStripeBillingStore(t)
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	for i := 0; i < 6; i++ {
		creditCard(t, store, testTopUp{pi: fmt.Sprintf("pi_%d", i), account: "acct", source: "checkout", credits: 500_000_000}, now)
	}
	bal, err := store.PrepaidBalanceFor(context.Background(), "acct")
	if err != nil || bal.PaidCredits != 3_000_000_000 {
		t.Fatalf("balance %+v err %v", bal, err)
	}
}

// SPEC-052-R008: auto-recharge waits while a limit has no room, keeps its
// settings, and charges again once there is room.
func TestAutoRechargeWaitsForTheTopUpLimits(t *testing.T) {
	store := newTestStripeBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	creditCard(t, store, testTopUp{pi: "pi_1", account: "acct", source: "checkout", credits: 30_000_000}, now)
	enabled, trigger, recharge, monthly := true, int64(40_000_000), int64(20_000_000), int64(1_000_000_000)
	if _, err := store.PatchAutoRechargeSettings(ctx, "acct", AutoRechargePatch{
		Enabled: &enabled, TriggerCredits: &trigger, RechargeCredits: &recharge, MonthlyCapCredits: &monthly,
	}, AutoRechargeLimits{MinTopUpCredits: 10_000_000, MaxTopUpCredits: 500_000_000, MaxMonthlyCapCredit: 10_000_000_000}, now); err != nil {
		t.Fatal(err)
	}
	claim := func(at time.Time, limits CardTopUpLimits) int {
		t.Helper()
		due, err := store.ClaimDueAutoRecharges(ctx, at, 10, 2*time.Minute, limits)
		if err != nil {
			t.Fatal(err)
		}
		return len(due)
	}
	tight := CardTopUpLimits{Per24hCredits: 49_990_000}
	at := now.Add(time.Hour)
	if claim(at, tight) != 0 {
		t.Fatal("a recharge over the limit was claimed")
	}
	st, err := store.GetAutoRechargeSettings(ctx, "acct", at)
	if err != nil || !st.Enabled || st.CircuitOpen || st.LastErrorCode != CardTopUpLimitCode {
		t.Fatalf("settings %+v err %v", st, err)
	}
	if claim(at.Add(cardTopUpRetryDelay-time.Second), CardTopUpLimits{}) != 0 {
		t.Fatal("checked again before the delay")
	}
	if claim(now.Add(24*time.Hour), tight) != 1 {
		t.Fatal("not claimed once the window had room")
	}
}

func TestAutoRechargeAtTheLimitIsClaimed(t *testing.T) {
	store := newTestStripeBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	creditCard(t, store, testTopUp{pi: "pi_1", account: "acct", source: "checkout", credits: 30_000_000}, now)
	enabled, trigger, recharge, monthly := true, int64(40_000_000), int64(20_000_000), int64(1_000_000_000)
	if _, err := store.PatchAutoRechargeSettings(ctx, "acct", AutoRechargePatch{
		Enabled: &enabled, TriggerCredits: &trigger, RechargeCredits: &recharge, MonthlyCapCredits: &monthly,
	}, AutoRechargeLimits{MinTopUpCredits: 10_000_000, MaxTopUpCredits: 500_000_000, MaxMonthlyCapCredit: 10_000_000_000}, now); err != nil {
		t.Fatal(err)
	}
	due, err := store.ClaimDueAutoRecharges(ctx, now.Add(time.Hour), 10, 2*time.Minute, CardTopUpLimits{Per24hCredits: 50_000_000, Per30dCredits: 50_000_000})
	if err != nil || len(due) != 1 {
		t.Fatalf("due %+v err %v", due, err)
	}
}

// SPEC-052-R008: an open or lost dispute on a card stops new card top-ups on
// every account that used the card; a won dispute releases them.
func TestDisputedCardStopsTopUpsOnEveryAccount(t *testing.T) {
	store := newTestStripeBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	creditCard(t, store, testTopUp{pi: "pi_a", account: "a", fingerprint: "fpShared1", credits: 20_000_000}, now)
	creditCard(t, store, testTopUp{pi: "pi_a2", account: "a", fingerprint: "fpOther22", credits: 20_000_000}, now)
	creditCard(t, store, testTopUp{pi: "pi_b", account: "b", fingerprint: "fpShared1", credits: 20_000_000}, now)
	creditCard(t, store, testTopUp{pi: "pi_c", account: "c", fingerprint: "fpOther22", credits: 20_000_000}, now)
	check := func(want map[string]bool) {
		t.Helper()
		for account, refused := range want {
			err := tryTopUp(store, account, 10_000_000, CardTopUpLimits{}, now)
			if errors.Is(err, ErrCardTopUpDisputedCard) != refused || (!refused && err != nil) {
				t.Fatalf("account %s: %v, refused want %v", account, err, refused)
			}
		}
	}
	check(map[string]bool{"a": false, "b": false, "c": false})
	if _, err := store.ApplyStripeDisputeCreated(ctx, "evt_d", "dp_1", "pi_a", 20_000_000, now); err != nil {
		t.Fatal(err)
	}
	check(map[string]bool{"a": true, "b": true, "c": false, "new": false})
	if _, err := store.ApplyStripeDisputeClosed(ctx, "evt_won", "dp_1", "won", now); err != nil {
		t.Fatal(err)
	}
	check(map[string]bool{"b": false})
	if _, err := store.ApplyStripeDisputeCreated(ctx, "evt_d2", "dp_2", "pi_b", 20_000_000, now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyStripeDisputeClosed(ctx, "evt_lost", "dp_2", "lost", now); err != nil {
		t.Fatal(err)
	}
	check(map[string]bool{"a": true, "b": true, "c": false})
}

// A payment recorded without its card is matched through the account's cards
// where that is unambiguous.
func TestDisputedPaymentWithoutARecordedCard(t *testing.T) {
	store := newTestStripeBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	creditCard(t, store, testTopUp{pi: "pi_a", account: "a", fingerprint: "fpOnly111", credits: 20_000_000}, now)
	creditCard(t, store, testTopUp{pi: "pi_b", account: "b", fingerprint: "fpOnly111", credits: 20_000_000}, now)
	if _, err := store.db.ExecContext(ctx, `UPDATE prepaid_stripe_payments SET card_fingerprint = '' WHERE payment_intent_id = 'pi_a'`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyStripeDisputeCreated(ctx, "evt_d", "dp_1", "pi_a", 20_000_000, now); err != nil {
		t.Fatal(err)
	}
	if err := tryTopUp(store, "b", 10_000_000, CardTopUpLimits{}, now); !errors.Is(err, ErrCardTopUpDisputedCard) {
		t.Fatalf("got %v", err)
	}
	creditCard(t, store, testTopUp{pi: "pi_a2", account: "a", fingerprint: "fpSecond2", credits: 20_000_000}, now)
	if err := tryTopUp(store, "b", 10_000_000, CardTopUpLimits{}, now); err != nil {
		t.Fatalf("an ambiguous card stopped another account: %v", err)
	}
}

// Started top-ups count until they are paid, released or expired, and a paid
// one counts once.
func TestTopUpReservationsCountAgainstTheLimits(t *testing.T) {
	store := newTestStripeBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	limits := CardTopUpLimits{Per24hCredits: 100_000_000}
	reserve := func(id string, credits int64, at time.Time) (CardTopUpReservation, error) {
		return store.ReserveCardTopUp(ctx, id, "acct", "", credits, limits, at)
	}
	first, err := reserve("r1", 60_000_000, now)
	if err != nil || !first.Created || first.SessionExpiresUnix != now.Add(CardCheckoutSessionTTL).Unix() {
		t.Fatalf("reservation %+v err %v", first, err)
	}
	if again, err := reserve("r1", 60_000_000, now.Add(time.Minute)); err != nil || again.Created || again.SessionExpiresUnix != first.SessionExpiresUnix {
		t.Fatalf("repeat %+v err %v", again, err)
	}
	if _, err := store.ReserveCardTopUp(ctx, "r1", "other", "", 10_000_000, limits, now); !errors.Is(err, ErrPrepaidInvalid) {
		t.Fatalf("another account's id: %v", err)
	}
	var limitErr *CardTopUpLimitError
	if _, err := reserve("r2", 50_000_000, now); !errors.As(err, &limitErr) || limitErr.RemainingCredits != 40_000_000 || limitErr.Replaceable != nil {
		t.Fatalf("no session to replace yet: %v %+v", err, limitErr)
	}
	// With its session known, the account can replace the open checkout.
	if err := store.AttachCardTopUpSession(ctx, "r1", "cs_1", limits, now); err != nil {
		t.Fatal(err)
	}
	if _, err := reserve("r2", 50_000_000, now); !errors.As(err, &limitErr) || limitErr.RemainingCredits != 100_000_000 || len(limitErr.Replaceable) != 1 || limitErr.Replaceable[0].CheckoutSessionID != "cs_1" {
		t.Fatalf("replaceable: %v %+v", err, limitErr)
	}
	if _, err := reserve("r2", 100_010_000, now); !errors.As(err, &limitErr) || limitErr.Replaceable != nil {
		t.Fatalf("replacing would not make it fit: %v %+v", err, limitErr)
	}
	// Paid: counted as a payment, not as a reservation as well.
	if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID: "evt_1", EventType: "checkout.session.completed", CheckoutSessionID: "cs_1", PaymentIntentID: "pi_1",
		AccountID: "acct", StripeCustomerID: "cus_1", Source: "checkout", AmountCredits: 60_000_000,
	}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := reserve("r2", 40_000_000, now); err != nil {
		t.Fatal(err)
	}
	if _, err := reserve("r3", 10_000_000, now); !errors.As(err, &limitErr) || limitErr.RemainingCredits != 0 {
		t.Fatalf("full: %v", err)
	}
	if _, err := reserve("r3", 10_000_000, now.Add(cardTopUpReservationTTL)); err != nil {
		t.Fatalf("after the reservation ended by time: %v", err)
	}
	// Money for a reservation that already ended is credited all the same.
	if err := store.ReleaseCardTopUp(ctx, "r3", "", now); err != nil {
		t.Fatal(err)
	}
	for i, id := range []string{"r3", "never-reserved"} {
		if res, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
			EventID: "evt_late" + id, EventType: "payment_intent.succeeded", PaymentIntentID: fmt.Sprintf("pi_late%d", i),
			AccountID: "acct", StripeCustomerID: "cus_1", Source: "checkout", AmountCredits: 100_000_000, ReservationID: id,
		}, now); err != nil || res.AlreadyProcessed {
			t.Fatalf("late payment %+v err %v", res, err)
		}
	}
}

// An id belongs to one amount and one payment. Its reservation is reused while
// Stripe still accepts the session's expiry; after that a repeat needs new room.
func TestTopUpReservationIDIsBound(t *testing.T) {
	store := newTestStripeBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	limits := CardTopUpLimits{Per24hCredits: 100_000_000}
	reserve := func(credits int64, at time.Time) (CardTopUpReservation, error) {
		return store.ReserveCardTopUp(ctx, "k", "acct", "", credits, limits, at)
	}
	first, err := reserve(40_000_000, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reserve(50_000_000, now); !errors.Is(err, ErrCardTopUpKeyReused) {
		t.Fatalf("another amount: %v", err)
	}
	// The first request can be resumed while its session could be paid.
	if again, err := reserve(40_000_000, now.Add(CardCheckoutSessionTTL-cardCheckoutResumeMin)); err != nil || again.Created || again.ID != first.ID {
		t.Fatalf("resume %+v err %v", again, err)
	}
	// After that it still counts for a while and the repeat gets its own.
	late := now.Add(CardCheckoutSessionTTL - cardCheckoutResumeMin + time.Second)
	second, err := reserve(40_000_000, late)
	if err != nil || !second.Created || second.ID == first.ID || second.SessionExpiresUnix != late.Add(CardCheckoutSessionTTL).Unix() {
		t.Fatalf("second %+v err %v", second, err)
	}
	if again, err := reserve(40_000_000, late); err != nil || again.ID != second.ID || again.Created {
		t.Fatalf("repeat %+v err %v", again, err)
	}
	if err := tryTopUp(store, "acct", 20_010_000, limits, late); err == nil {
		t.Fatal("one of the two reservations does not count")
	}

	// A session is attached only to a reservation that counts.
	if err := store.ReleaseCardTopUp(ctx, second.ID, "", late); err != nil {
		t.Fatal(err)
	}
	if err := store.AttachCardTopUpSession(ctx, second.ID, "cs_2", limits, late); err != nil {
		t.Fatalf("reopen within the limit: %v", err)
	}
	if err := tryTopUp(store, "acct", 20_010_000, limits, late); err == nil {
		t.Fatal("the reopened reservation does not count")
	}
	// With a session, only naming that session releases it.
	if err := store.ReleaseCardTopUp(ctx, second.ID, "", late); err != nil {
		t.Fatal(err)
	}
	if again, err := reserve(40_000_000, late); err != nil || again.CheckoutSessionID != "cs_2" {
		t.Fatalf("released with a session attached: %+v err %v", again, err)
	}
	if err := store.ReleaseCardTopUp(ctx, first.ID, "", late); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ReserveCardTopUp(ctx, "other", "acct", "", 60_000_000, limits, late); err != nil {
		t.Fatal(err)
	}
	var limitErr *CardTopUpLimitError
	if err := store.AttachCardTopUpSession(ctx, first.ID, "cs_1", limits, late); !errors.As(err, &limitErr) {
		t.Fatalf("reopened beyond the limit: %v", err)
	}
	if err := store.AttachCardTopUpSession(ctx, "unknown", "cs_9", limits, late); err == nil {
		t.Fatal("attached to no reservation")
	}

	if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID: "evt_1", EventType: "checkout.session.completed", CheckoutSessionID: "cs_2", PaymentIntentID: "pi_1",
		AccountID: "acct", StripeCustomerID: "cus_1", Source: "checkout", AmountCredits: 40_000_000, ReservationID: second.ID,
	}, late); err != nil {
		t.Fatal(err)
	}
	if _, err := reserve(40_000_000, late); !errors.Is(err, ErrCardTopUpKeyReused) {
		t.Fatalf("a paid id starts no other top-up: %v", err)
	}
}

// Requests at the same time see each other's reservations.
func TestConcurrentCheckoutsStayWithinTheLimit(t *testing.T) {
	store := newTestStripeBillingStore(t)
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	const n = 12
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		go func(i int) {
			_, err := store.ReserveCardTopUp(context.Background(), fmt.Sprintf("r%d", i), "acct", "", 30_000_000, CardTopUpLimits{Per24hCredits: 100_000_000}, now)
			errs <- err
		}(i)
	}
	ok := 0
	for i := 0; i < n; i++ {
		var limitErr *CardTopUpLimitError
		if err := <-errs; err == nil {
			ok++
		} else if !errors.As(err, &limitErr) {
			t.Fatal(err)
		}
	}
	if ok != 3 {
		t.Fatalf("%d checkouts started, want 3", ok)
	}
}

// An auto-recharge reserves its amount until the attempt ends.
func TestAutoRechargeReservesItsAmount(t *testing.T) {
	store := newTestStripeBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	creditCard(t, store, testTopUp{pi: "pi_1", account: "acct", source: "checkout", credits: 30_000_000}, now)
	enabled, trigger, recharge, monthly := true, int64(40_000_000), int64(20_000_000), int64(1_000_000_000)
	if _, err := store.PatchAutoRechargeSettings(ctx, "acct", AutoRechargePatch{
		Enabled: &enabled, TriggerCredits: &trigger, RechargeCredits: &recharge, MonthlyCapCredits: &monthly,
	}, AutoRechargeLimits{MinTopUpCredits: 10_000_000, MaxTopUpCredits: 500_000_000, MaxMonthlyCapCredit: 10_000_000_000}, now); err != nil {
		t.Fatal(err)
	}
	limits := CardTopUpLimits{Per24hCredits: 60_000_000}
	due, err := store.ClaimDueAutoRecharges(ctx, now.Add(time.Hour), 10, 2*time.Minute, limits)
	if err != nil || len(due) != 1 {
		t.Fatalf("due %+v err %v", due, err)
	}
	if err := tryTopUp(store, "acct", 20_000_000, limits, now.Add(time.Hour)); err == nil {
		t.Fatal("the running recharge does not count")
	}
	if err := store.CompleteAutoRechargeAttempt(ctx, "acct", due[0].AttemptID, false, true, false, "card_declined", 0, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := tryTopUp(store, "acct", 30_000_000, limits, now.Add(time.Hour)); err != nil {
		t.Fatalf("a declined recharge still counts: %v", err)
	}
}

// An attempt with an unknown outcome runs again with the amount and card it was
// started with; changed settings apply to the next attempt. One whose payment
// was credited meanwhile is not charged again.
func TestAutoRechargeRepeatsAnAttemptUnchanged(t *testing.T) {
	store := newTestStripeBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	creditCard(t, store, testTopUp{pi: "pi_1", account: "acct", source: "checkout", credits: 30_000_000}, now)
	patch := func(recharge int64, pm string) {
		t.Helper()
		enabled, trigger, monthly := true, int64(40_000_000), int64(1_000_000_000)
		if _, err := store.PatchAutoRechargeSettings(ctx, "acct", AutoRechargePatch{
			Enabled: &enabled, TriggerCredits: &trigger, RechargeCredits: &recharge, MonthlyCapCredits: &monthly,
		}, AutoRechargeLimits{MinTopUpCredits: 10_000_000, MaxTopUpCredits: 500_000_000, MaxMonthlyCapCredit: 10_000_000_000}, now); err != nil {
			t.Fatal(err)
		}
		if _, err := store.db.Exec(`UPDATE prepaid_stripe_customers SET default_payment_method_id = ? WHERE account_id = 'acct'`, pm); err != nil {
			t.Fatal(err)
		}
	}
	claim := func(at time.Time) []ClaimedAutoRecharge {
		t.Helper()
		due, err := store.ClaimDueAutoRecharges(ctx, at, 10, 2*time.Minute, CardTopUpLimits{})
		if err != nil {
			t.Fatal(err)
		}
		return due
	}
	complete := func(attempt string, over bool, at time.Time) {
		t.Helper()
		if sent, err := store.MarkAutoRechargeSent(ctx, "acct", attempt, at); err != nil || !sent {
			t.Fatalf("not sent: %v", err)
		}
		if err := store.CompleteAutoRechargeAttempt(ctx, "acct", attempt, false, false, over, "stripe_error", 0, at); err != nil {
			t.Fatal(err)
		}
	}
	patch(20_000_000, "pm_old")
	at := now.Add(time.Hour)
	first := claim(at)
	if len(first) != 1 || first[0].RechargeCredits != 20_000_000 || first[0].PaymentMethodID != "pm_old" {
		t.Fatalf("first %+v", first)
	}
	complete(first[0].AttemptID, false, at)
	patch(50_000_000, "pm_old")
	// Also after the reservation stopped counting.
	at = at.Add(2 * time.Hour)
	if again := claim(at); len(again) != 1 || again[0] != first[0] {
		t.Fatalf("repeat %+v, want %+v", again, first)
	}
	// Not once 23 hours passed since the first request, and not after a pass
	// that was claimed in time but came to the charge late.
	if sent, err := store.MarkAutoRechargeSent(ctx, "acct", first[0].AttemptID, now.Add(24*time.Hour)); err != nil || sent {
		t.Fatalf("sent after the limit: %v err %v", sent, err)
	}
	complete(first[0].AttemptID, true, at)
	patch(50_000_000, "pm_new")
	at = at.Add(24 * time.Hour)
	next := claim(at)
	if len(next) != 1 || next[0].AttemptID == first[0].AttemptID || next[0].RechargeCredits != 50_000_000 || next[0].PaymentMethodID != "pm_new" {
		t.Fatalf("next %+v", next)
	}

	complete(next[0].AttemptID, false, at)
	if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID: "evt_late", EventType: "payment_intent.succeeded", PaymentIntentID: "pi_late", AccountID: "acct", StripeCustomerID: "cus_acct",
		Source: "auto_recharge", AmountCredits: 50_000_000, ReservationID: next[0].AttemptID,
	}, at); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`UPDATE prepaid_balances SET spent_credits = paid_credits WHERE account_id = 'acct'`); err != nil {
		t.Fatal(err)
	}
	at = at.Add(48 * time.Hour)
	if due := claim(at); len(due) != 0 {
		t.Fatalf("a credited attempt was charged again: %+v", due)
	}
	if due := claim(at.Add(time.Hour)); len(due) != 1 || due[0].AttemptID == next[0].AttemptID {
		t.Fatalf("after it %+v", due)
	}
}

// An attempt that a binary without reservations left open is looked up from the
// time the customer was made, not charged as a new one. Failures counted here,
// and hard declines, are known outcomes.
func TestAutoRechargeOfAnOlderBinaryIsLookedUp(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	touched := now.Add(48 * time.Hour)
	for _, tc := range []struct {
		name, set  string
		unresolved bool
	}{
		{"no failure", `consecutive_failures = 0`, false},
		{"unknown outcome", `consecutive_failures = 1`, true},
		{"stopped after three", `consecutive_failures = 3, circuit_open = 1, enabled = 0`, true},
		{"run stopped", `inflight_attempt_id = 'ar_acct_0', inflight_until_utc = updated_at_utc`, true},
		{"failure counted here", `consecutive_failures = 1, tracked_failures = 1`, false},
		{"hard decline", `consecutive_failures = 1, circuit_open = 1, enabled = 0`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newTestStripeBillingStore(t)
			ctx := context.Background()
			creditCard(t, store, testTopUp{pi: "pi_1", account: "acct", source: "checkout", credits: 30_000_000}, now)
			enabled, trigger, recharge, monthly := true, int64(40_000_000), int64(20_000_000), int64(1_000_000_000)
			patch := AutoRechargePatch{Enabled: &enabled, TriggerCredits: &trigger, RechargeCredits: &recharge, MonthlyCapCredits: &monthly}
			limits := AutoRechargeLimits{MinTopUpCredits: 10_000_000, MaxTopUpCredits: 500_000_000, MaxMonthlyCapCredit: 10_000_000_000}
			if _, err := store.PatchAutoRechargeSettings(ctx, "acct", patch, limits, touched); err != nil {
				t.Fatal(err)
			}
			if _, err := store.db.Exec(`UPDATE prepaid_stripe_auto_recharge SET ` + tc.set); err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 2; i++ {
				if err := store.ensurePrepaidStripeTables(ctx); err != nil {
					t.Fatal(err)
				}
			}
			at := touched.Add(time.Hour)
			if _, err := store.PatchAutoRechargeSettings(ctx, "acct", patch, limits, at); err != nil {
				t.Fatal(err)
			}
			due, err := store.ClaimDueAutoRecharges(ctx, at, 10, 2*time.Minute, CardTopUpLimits{})
			if err != nil || len(due) != 1 || due[0].AttemptID != "ar_acct_0" || due[0].Unresolved != tc.unresolved {
				t.Fatalf("due %+v err %v", due, err)
			}
			if tc.unresolved && (due[0].FirstSentUnix != touched.Unix() || due[0].LookupFrom.After(now)) {
				t.Fatalf("times %+v", due[0])
			}
			if sent, err := store.MarkAutoRechargeSent(ctx, "acct", "ar_acct_0", at); err != nil || sent == tc.unresolved {
				t.Fatalf("sent %v err %v", sent, err)
			}
		})
	}
}

// The operator releases one card for one account; the release covers the
// disputes of that time and clears the auto-recharge status.
func TestOperatorReleasesADisputedCard(t *testing.T) {
	store := newTestStripeBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	for _, account := range []string{"a", "b", "c"} {
		creditCard(t, store, testTopUp{pi: "pi_" + account, account: account, fingerprint: "fpShared1", credits: 20_000_000}, now)
	}
	enabled, trigger, recharge, monthly := true, int64(40_000_000), int64(20_000_000), int64(1_000_000_000)
	if _, err := store.PatchAutoRechargeSettings(ctx, "b", AutoRechargePatch{
		Enabled: &enabled, TriggerCredits: &trigger, RechargeCredits: &recharge, MonthlyCapCredits: &monthly,
	}, AutoRechargeLimits{MinTopUpCredits: 10_000_000, MaxTopUpCredits: 500_000_000, MaxMonthlyCapCredit: 10_000_000_000}, now); err != nil {
		t.Fatal(err)
	}
	in := CardReviewInput{AccountID: "b", CardFingerprint: "fpShared1", Reason: "own card", Actor: "operator_key", IdempotencyKey: "k1"}
	if _, err := store.ReleaseDisputedCard(ctx, in, now); !errors.Is(err, ErrCardReviewCardNotBlocked) {
		t.Fatalf("nothing to release: %v", err)
	}
	if _, err := store.ApplyStripeDisputeCreated(ctx, "evt_d", "dp_1", "pi_a", 20_000_000, now); err != nil {
		t.Fatal(err)
	}
	if due, err := store.ClaimDueAutoRecharges(ctx, now, 10, 2*time.Minute, CardTopUpLimits{}); err != nil || len(due) != 0 {
		t.Fatalf("due %+v err %v", due, err)
	}
	status := func(at time.Time) string {
		t.Helper()
		st, err := store.GetAutoRechargeSettings(ctx, "b", at)
		if err != nil {
			t.Fatal(err)
		}
		return st.LastErrorCode
	}
	if got := status(now); got != CardTopUpReviewCode {
		t.Fatalf("status %q", got)
	}
	if got := status(now.Add(cardTopUpRetryDelay)); got != "" {
		t.Fatalf("status %q after the delay", got)
	}
	acct, err := store.CardReviewAccountFor(ctx, "b")
	if err != nil || len(acct.BlockedCards["fpShared1"]) != 1 {
		t.Fatalf("account %+v err %v", acct, err)
	}
	in.DisputeIDs = []string{"dp_0"}
	if _, err := store.ReleaseDisputedCard(ctx, in, now); !errors.Is(err, ErrCardReviewHoldChanged) {
		t.Fatalf("other disputes than the card has: %v", err)
	}
	in.DisputeIDs = acct.BlockedCards["fpShared1"]
	if _, err := store.ReleaseDisputedCard(ctx, in, now); err != nil {
		t.Fatal(err)
	}
	if got := status(now); got != "" {
		t.Fatalf("status %q after the release", got)
	}
	if err := tryTopUp(store, "b", 10_000_000, CardTopUpLimits{}, now); err != nil {
		t.Fatal(err)
	}
	if err := tryTopUp(store, "c", 10_000_000, CardTopUpLimits{}, now); !errors.Is(err, ErrCardTopUpDisputedCard) {
		t.Fatalf("the release reached another account: %v", err)
	}
	if _, err := store.ApplyStripeDisputeCreated(ctx, "evt_d2", "dp_2", "pi_c", 20_000_000, now); err != nil {
		t.Fatal(err)
	}
	if err := tryTopUp(store, "b", 10_000_000, CardTopUpLimits{}, now); !errors.Is(err, ErrCardTopUpDisputedCard) {
		t.Fatalf("a later dispute: %v", err)
	}
}

// A dispute of an Unlimited invoice names the card of that invoice, also when
// the account has several.
func TestUnlimitedDisputeStopsItsCard(t *testing.T) {
	store := newTestStripeBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	if _, err := store.MintUnlimitedSubscriptionInvoice(ctx, UnlimitedInvoiceInput{
		InvoiceID: "in_1", SubscriptionID: "sub_1", AccountID: "a", CustomerID: "cus_a", PaymentIntentID: "pi_sub", CardFingerprint: "fpPlan111",
		AmountCents: UnlimitedMonthlyCentsPerSeat, Agents: 1, SubStatus: "active", CheckoutMode: "monthly",
		PeriodStartMs: now.UnixMilli(), PeriodEndMs: now.Add(30 * 24 * time.Hour).UnixMilli(),
	}, now); err != nil {
		t.Fatal(err)
	}
	creditCard(t, store, testTopUp{pi: "pi_a", account: "a", fingerprint: "fpOther22", credits: 20_000_000}, now)
	creditCard(t, store, testTopUp{pi: "pi_b", account: "b", fingerprint: "fpPlan111", credits: 20_000_000}, now)
	creditCard(t, store, testTopUp{pi: "pi_c", account: "c", fingerprint: "fpOther22", credits: 20_000_000}, now)
	if _, err := store.RecordUnlimitedSubscriptionDispute(ctx, "evt_d", "dp_1", "pi_sub", 50_000_000, now); err != nil {
		t.Fatal(err)
	}
	if err := tryTopUp(store, "b", 10_000_000, CardTopUpLimits{}, now); !errors.Is(err, ErrCardTopUpDisputedCard) {
		t.Fatalf("account with the plan's card: %v", err)
	}
	if err := tryTopUp(store, "c", 10_000_000, CardTopUpLimits{}, now); err != nil {
		t.Fatalf("account with the other card: %v", err)
	}
	if !accountHeld(t, store, "a") {
		t.Fatal("the dispute does not hold the account's credits")
	}
}
