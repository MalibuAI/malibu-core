package billing

import (
	"context"
	"errors"
	"testing"
	"time"
)

// Offline admission v2 (SPEC-005 §2.1d item 6): Unlimited, free access,
// wholesale and the Unlimited stale/offline open-hold exemption (issue 405).

func unlimitedLateAdmission(acct, req, holdID string, now, servedAt time.Time) RoutedLateAdmission {
	return RoutedLateAdmission{
		RoutedHoldAdmission: RoutedHoldAdmission{
			HoldID: holdID, AccountID: acct, RequestID: req,
			Model: unlimitedTestModel, NormalizedModel: unlimitedTestModel, Funding: RoutedFundingAuto,
			MaxPromptTokens: 200_000, MaxOutputTokens: 50_000,
			PromptRatePerMtok: 50_000, CompletionRateMtok: 250_000, GlobalMultiplierPPM: 1_000_000,
			Now: now,
		},
		OfflineAdmittedAt: servedAt,
		CapCredits:        1_000_000,
		OfflineClass:      RoutedOfflineClassUnlimited,
	}
}

func subscribeUnlimitedForTest(t *testing.T, store *Store, acct string, now time.Time) {
	t.Helper()
	seedAdditionalPrepaidDeposit(t, store, acct, "n-"+acct, UnlimitedPriceCredits+1_000_000, now)
	if _, err := store.SubscribeUnlimited(context.Background(), acct, "", now); err != nil {
		t.Fatalf("SubscribeUnlimited: %v", err)
	}
}

func lateHoldID(n int) string {
	const hex = "0123456789abcdef"
	b := []byte("rh_00000000000000000000000000000000")
	for i := len(b) - 1; n > 0 && i >= 3; i-- {
		b[i] = hex[n%16]
		n /= 16
	}
	return string(b)
}

func TestUnlimitedAdmitOfflineSnapshot(t *testing.T) {
	store := openTestBillingStore(t)
	cfg := enableUnlimitedSalesForTest(t, store)
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	subscribeUnlimitedForTest(t, store, "acct-uo", now)

	h, err := admitUnlimitedTest(t, store, "acct-uo", "uo-off", unlimitedTestModel, now)
	if err != nil || !h.UnlimitedApplied || h.OfflineEligible || h.UnlimitedOfflineUnits != 0 {
		t.Fatalf("late admit off: Unlimited admit must not be offline eligible: %+v err=%v", h, err)
	}
	closeUnlimitedTest(t, store, h.HoldID, 0, 0, 0, now)

	store.SetRoutedLateAdmitEnabled(true)
	h, err = admitUnlimitedTest(t, store, "acct-uo", "uo-on", unlimitedTestModel, now)
	if err != nil || !h.UnlimitedApplied || !h.OfflineEligible {
		t.Fatalf("fast-lane Unlimited admit must be offline eligible: %+v err=%v", h, err)
	}
	// Headroom: the daily allowance less this hold's worst case.
	worst := unlimitedFairUseUnits(cfg, 200_000, 0, 50_000)
	want := min(cfg.FairUseUnitsPerDay, cfg.FairUseUnitsPerPeriod) - worst
	if cfg.FairUseUnitsPerPeriod <= 0 {
		want = cfg.FairUseUnitsPerDay - worst
	}
	if cfg.FairUseUnitsPerDay > 0 && h.UnlimitedOfflineUnits != want {
		t.Fatalf("UnlimitedOfflineUnits = %d, want %d", h.UnlimitedOfflineUnits, want)
	}
	if h.UnlimitedInputWeightPPM != cfg.FairUseInputWeightPPM || h.PrepaidAvailableCredits != 0 {
		t.Fatalf("snapshot weight/prepaid: %+v", h)
	}
}

func TestLateAdmitUnlimitedClassRecordsUsageAndIsFree(t *testing.T) {
	store := openTestBillingStore(t)
	cfg := enableUnlimitedSalesForTest(t, store)
	store.SetRoutedLateAdmitEnabled(true)
	ctx := context.Background()
	obs := &recordingRoutedObserver{}
	store.SetRoutedBillingObserver(obs)
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	subscribeUnlimitedForTest(t, store, "acct-ul2", now)
	balBefore, err := store.PrepaidBalanceFor(ctx, "acct-ul2")
	if err != nil {
		t.Fatal(err)
	}

	lateNow := now.Add(3 * time.Minute)
	in := unlimitedLateAdmission("acct-ul2", "ul2-req", lateTestHoldA, lateNow, now.Add(time.Minute))
	h, err := store.LateAdmitRoutedHold(ctx, in)
	if err != nil {
		t.Fatalf("late admit unlimited: %v", err)
	}
	if !h.UnlimitedApplied || h.BoundCredits != 0 || !h.Offline || h.OfflineClass != RoutedOfflineClassUnlimited || obs.last() != RoutedLateAdmitOutcomeAdmitted {
		t.Fatalf("offline Unlimited hold: %+v outcome=%s", h, obs.last())
	}
	// Idempotent replay.
	if again, err := store.LateAdmitRoutedHold(ctx, in); err != nil || again.HoldID != h.HoldID || obs.last() != RoutedLateAdmitOutcomeReplayed {
		t.Fatalf("replay: %+v err=%v outcome=%s", again, err, obs.last())
	}
	daily0, err := unlimitedDailyUsageTx(ctx, store.db, "acct-ul2", lateNow.UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	charge := closeUnlimitedTest(t, store, h.HoldID, 10_000, 0, 2_000, lateNow)
	if charge.GrossCredits != 0 {
		t.Fatalf("offline Unlimited close must be free: %+v", charge)
	}
	daily1, err := unlimitedDailyUsageTx(ctx, store.db, "acct-ul2", lateNow.UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	if got, want := daily1-daily0, unlimitedFairUseUnits(cfg, 10_000, 0, 2_000); got != want {
		t.Fatalf("fair-use usage recorded %d, want %d", got, want)
	}
	balAfter, err := store.PrepaidBalanceFor(ctx, "acct-ul2")
	if err != nil {
		t.Fatal(err)
	}
	if balAfter.Available() != balBefore.Available() {
		t.Fatalf("offline Unlimited request moved the balance: %d -> %d", balBefore.Available(), balAfter.Available())
	}

	// Not covered: no subscription, or a model the plan does not cover.
	seedPrepaidAccount(t, store, "acct-nosub", 10_000_000)
	if _, err := store.LateAdmitRoutedHold(ctx, unlimitedLateAdmission("acct-nosub", "nosub-req", lateTestHoldB, lateNow, now)); !errors.Is(err, ErrRoutedLateAdmitNotEligible) {
		t.Fatalf("no subscription: want not eligible, got %v", err)
	}
	other := unlimitedLateAdmission("acct-ul2", "ul2-other", lateHoldID(7), lateNow, now)
	other.Model, other.NormalizedModel = "glm-5.3-flash", "glm-5.3-flash"
	if _, err := store.LateAdmitRoutedHold(ctx, other); !errors.Is(err, ErrRoutedLateAdmitNotEligible) {
		t.Fatalf("uncovered model: want not eligible, got %v", err)
	}
}

// Offline Unlimited holds are served requests waiting for their close: they
// never take a slot, so an outage backlog cannot refuse live requests.
func TestOfflineUnlimitedHoldsTakeNoSlots(t *testing.T) {
	store := openTestBillingStore(t)
	enableUnlimitedSalesForTest(t, store)
	store.SetRoutedLateAdmitEnabled(true)
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	subscribeUnlimitedForTest(t, store, "acct-slots", now)
	for i := 1; i <= 2*UnlimitedSlotsPerSeat+2; i++ {
		in := unlimitedLateAdmission("acct-slots", "slots-off-"+lateHoldID(i), lateHoldID(i), now.Add(time.Minute), now)
		in.MaxPromptTokens, in.MaxOutputTokens = 10, 10
		if _, err := store.LateAdmitRoutedHold(ctx, in); err != nil {
			t.Fatalf("late admit %d: %v", i, err)
		}
	}
	if h, err := admitUnlimitedTest(t, store, "acct-slots", "slots-live", unlimitedTestModel, now.Add(time.Minute)); err != nil || !h.UnlimitedApplied {
		t.Fatalf("live admit behind offline holds: %+v err=%v", h, err)
	}
}

// Issue 405: an orphaned Unlimited hold older than any live request stops
// pinning the account's slots.
func TestStaleUnlimitedHoldsStopCountingAsOpen(t *testing.T) {
	store := openTestBillingStore(t)
	enableUnlimitedSalesForTest(t, store)
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	subscribeUnlimitedForTest(t, store, "acct-stale", now)
	for i := 0; i < 2*UnlimitedSlotsPerSeat; i++ {
		if _, err := admitUnlimitedTest(t, store, "acct-stale", "stale-"+lateHoldID(i), unlimitedTestModel, now); err != nil {
			t.Fatalf("admit %d: %v", i, err)
		}
	}
	if _, err := admitUnlimitedTest(t, store, "acct-stale", "stale-busy", unlimitedTestModel, now.Add(time.Minute)); !errors.Is(err, ErrUnlimitedSlotsBusy) {
		t.Fatalf("fresh open holds must fill the slots: %v", err)
	}
	if h, err := admitUnlimitedTest(t, store, "acct-stale", "stale-after", unlimitedTestModel, now.Add(unlimitedStaleOpenHoldAge+time.Minute)); err != nil || !h.UnlimitedApplied {
		t.Fatalf("orphaned holds older than %s must not pin the slots: %+v err=%v", unlimitedStaleOpenHoldAge, h, err)
	}
}

func TestFreeAccessOfflineSnapshotAndLateAdmit(t *testing.T) {
	store := openTestBillingStore(t)
	enableFreeAccessForTest(store, 3, 100)
	ctx := context.Background()
	obs := &recordingRoutedObserver{}
	store.SetRoutedBillingObserver(obs)
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	seedFreePlanAccount(t, store, "acct-fa", "builder", 25_000_000, now)

	h, err := admitFree(t, store, "acct-fa", "fa-off", now)
	if err != nil || h.OfflineEligible {
		t.Fatalf("late admit off: free admit must not be offline eligible: %+v err=%v", h, err)
	}
	store.SetRoutedLateAdmitEnabled(true)
	h, err = admitFree(t, store, "acct-fa", "fa-on", now)
	if err != nil || !h.OfflineEligible || h.FreeAccessRemainingRequests != 1 || h.FreeAccessGlobalRemaining != 98 {
		t.Fatalf("free snapshot: %+v err=%v", h, err)
	}

	late := func(req, holdID string, served time.Time) RoutedLateAdmission {
		in := RoutedLateAdmission{
			RoutedHoldAdmission: freeAdmission("acct-fa", req, now.Add(2*time.Minute)),
			OfflineAdmittedAt:   served,
			CapCredits:          1_000_000,
			OfflineClass:        RoutedOfflineClassFreeAccess,
		}
		in.HoldID = holdID
		return in
	}
	// Served offline past the daily limit (3): recorded, never refused.
	for i, id := range []string{lateTestHoldA, lateTestHoldB} {
		fh, err := store.LateAdmitRoutedHold(ctx, late("fa-late-"+id, id, now.Add(time.Minute)))
		if err != nil || !fh.FreeAccessApplied || fh.BoundCredits != 0 || !fh.Offline {
			t.Fatalf("free late admit %d: %+v err=%v", i, fh, err)
		}
	}
	acct, global, err := store.FreeAccessUsage(ctx, freeAccessDay(now), "acct-fa")
	if err != nil || acct != 4 || global != 4 {
		t.Fatalf("free usage after offline: acct=%d global=%d err=%v", acct, global, err)
	}
	// A close with no tokens gives the request back.
	if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{HoldID: lateTestHoldB, Now: now.Add(3 * time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if acct, _, _ := store.FreeAccessUsage(ctx, freeAccessDay(now), "acct-fa"); acct != 3 {
		t.Fatalf("no-token close must release the request: acct=%d", acct)
	}

	// Not entitled, and free access turned off: not eligible.
	seedPrepaidAccount(t, store, "acct-nofa", 10_000_000)
	in := late("fa-noent", lateHoldID(9), now)
	in.AccountID = "acct-nofa"
	if _, err := store.LateAdmitRoutedHold(ctx, in); !errors.Is(err, ErrRoutedLateAdmitNotEligible) {
		t.Fatalf("not entitled: want not eligible, got %v", err)
	}
}

func TestLateAdmitOfflineClassValidation(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	seedPrepaidAccount(t, store, "acct-v", 10_000_000)
	now := lateAdmitNow
	cases := map[string]RoutedLateAdmission{}
	in := lateAdmission("acct-v", "v1", lateTestHoldA, 1_000, 1_000)
	in.OfflineClass = "bogus"
	cases["unknown class"] = in
	in = lateAdmission("acct-v", "v2", lateTestHoldA, 1_000, 0)
	cases["prepaid zero bound"] = in
	in = lateAdmission("acct-v", "v3", lateTestHoldA, 1_000, 1_000)
	in.OfflineClass = RoutedOfflineClassFreeAccess
	cases["free class without free_access"] = in
	in = lateAdmission("acct-v", "v4", lateTestHoldA, 1_000, 1_000)
	in.FreeAccess = true
	cases["free_access without class"] = in
	in = unlimitedLateAdmission("acct-v", "v5", lateTestHoldA, now, now)
	in.OfflineBoundCredits = -1
	cases["negative zero-bound"] = in
	for name, c := range cases {
		if _, err := store.LateAdmitRoutedHold(ctx, c); !errors.Is(err, ErrRoutedInvalid) {
			t.Errorf("%s: want ErrRoutedInvalid, got %v", name, err)
		}
	}
}

// Wholesale (member-priced) prepaid admits are offline eligible in v2: the
// admit answer carries the member rates the gateway prices its bound with.
func TestWholesaleAdmitIsOfflineEligible(t *testing.T) {
	store := openTestBillingStore(t)
	store.SetRoutedLateAdmitEnabled(true)
	ctx := context.Background()
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	seedAdditionalPrepaidDeposit(t, store, "acct-ws2", "nonce_ws2", 25_000_000, now)
	if _, err := store.SubscribePlan(ctx, "acct-ws2", "builder", true, now); err != nil {
		t.Fatal(err)
	}
	wh, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: "acct-ws2", RequestID: "req-ws2", Model: "deepseek/deepseek-v4.1-flash", NormalizedModel: "deepseek/deepseek-v4.1-flash",
		Funding: RoutedFundingPrepaid, MaxPromptTokens: 1_000, MaxOutputTokens: 1_000,
		PromptRatePerMtok: 50_000, CompletionRateMtok: 250_000, GlobalMultiplierPPM: 1_000_000, Now: now.Add(time.Minute),
	})
	if err != nil || !wh.WholesaleApplied || !wh.OfflineEligible || wh.PrepaidAvailableCredits <= 0 {
		t.Fatalf("wholesale admit: %+v err=%v", wh, err)
	}
}
