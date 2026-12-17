package billing

import (
	"context"
	"math"
	"testing"
	"time"
)

func TestUnlimitedSlowLaneOffFallsBackToBilling(t *testing.T) {
	store := openTestBillingStore(t)
	cfg := slowLaneTestConfig(store)
	cfg.SlowLaneStartUnitsPerHour = 0
	store.SetUnlimitedPlanConfig(cfg)
	t0 := time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC)
	subscribeAgentsForTest(t, store, "acct_off", 1, t0)
	seedAdditionalPrepaidDeposit(t, store, "acct_off", "dep-extra", 10_000_000, t0)
	h, err := store.AdmitRoutedHold(context.Background(), RoutedHoldAdmission{
		AccountID: "acct_off", RequestID: "req_o1", Model: slowLaneModel, NormalizedModel: slowLaneModel,
		Funding: RoutedFundingAuto, MaxOutputTokens: 10_000,
		PromptRatePerMtok: 50_000, CompletionRateMtok: 250_000, GlobalMultiplierPPM: 1_000_000, Now: t0,
	})
	if err != nil || !h.UnlimitedApplied {
		t.Fatalf("admit: %+v %v", h, err)
	}
	closeUnlimitedTest(t, store, h.HoldID, 0, 0, 10_000, t0.Add(time.Second))
	h2, err := admitUnlimitedTest(t, store, "acct_off", "req_o2", slowLaneModel, t0.Add(time.Minute))
	if err != nil || h2.UnlimitedApplied || h2.BoundCredits <= 0 {
		t.Fatalf("slow lane off: past the allowance must bill normally: %+v %v", h2, err)
	}
	st, err := store.GetUnlimitedStatus(context.Background(), "acct_off", t0.Add(time.Minute))
	if err != nil || st.SlowLane || !st.FairUseExceeded {
		t.Fatalf("status: %+v %v", st, err)
	}
}

func TestUnlimitedSlowLaneAdmitsOneRequestAtATime(t *testing.T) {
	store := openTestBillingStore(t)
	slowLaneTestConfig(store)
	t0 := time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC)
	subscribeAgentsForTest(t, store, "acct_serial", 2, t0)
	h, err := admitUnlimitedTest(t, store, "acct_serial", "req_x0", slowLaneModel, t0)
	if err != nil || !h.UnlimitedApplied {
		t.Fatalf("admit: %+v %v", h, err)
	}
	closeUnlimitedTest(t, store, h.HoldID, 0, 0, 20_000, t0)
	h1, err := admitUnlimitedTest(t, store, "acct_serial", "req_x1", slowLaneModel, t0.Add(time.Second))
	if err != nil || !h1.UnlimitedApplied {
		t.Fatalf("first slow-lane admit: %+v %v", h1, err)
	}
	_, err = admitUnlimitedTest(t, store, "acct_serial", "req_x2", slowLaneModel, t0.Add(time.Second))
	if got := paceWait(t, err); got != unlimitedSlowLaneBusyRetry {
		t.Fatalf("concurrent slow-lane admit wait = %s, want %s", got, unlimitedSlowLaneBusyRetry)
	}
	closeUnlimitedTest(t, store, h1.HoldID, 0, 0, 7_200, t0.Add(2*time.Second))
	_, err = admitUnlimitedTest(t, store, "acct_serial", "req_x2", slowLaneModel, t0.Add(2*time.Second))
	if got := paceWait(t, err); got != time.Hour {
		t.Fatalf("wait after close = %s, want 1h", got)
	}
}

func TestUnlimitedSlowLaneAdmitHugePaceWaitDoesNotOverflow(t *testing.T) {
	store := openTestBillingStore(t)
	slowLaneTestConfig(store)
	t0 := time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC)
	subscribeAgentsForTest(t, store, "acct_huge", 1, t0)
	h, err := admitUnlimitedTest(t, store, "acct_huge", "req_h0", slowLaneModel, t0)
	if err != nil || !h.UnlimitedApplied {
		t.Fatalf("admit: %+v %v", h, err)
	}
	closeUnlimitedTest(t, store, h.HoldID, 0, 0, 20_000, t0)
	// Simulate an extreme future next_admit_ms (> 292 years ahead) so raw
	// (next - nowMs) * time.Millisecond would overflow int64 without clamping.
	hugeNextMs := t0.UnixMilli() + math.MaxInt64/int64(time.Millisecond) + 10_000
	if _, err := store.db.Exec(`INSERT OR REPLACE INTO unlimited_pace(account_id, next_admit_ms) VALUES ('acct_huge', ?)`, hugeNextMs); err != nil {
		t.Fatalf("seed huge unlimited_pace: %v", err)
	}
	_, err = admitUnlimitedTest(t, store, "acct_huge", "req_h1", slowLaneModel, t0.Add(time.Second))
	if got := paceWait(t, err); got != UnlimitedMaxPaceDebt {
		t.Fatalf("huge wait clamped = %s, want %s", got, UnlimitedMaxPaceDebt)
	}
}
