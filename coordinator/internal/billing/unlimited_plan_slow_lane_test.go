package billing

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

const slowLaneModel = seatsCustomModel

func slowLaneTestConfig(store *Store) config.UnlimitedPlanConfig {
	cfg := config.DefaultUnlimitedPlanConfig()
	cfg.SalesEnabled = true
	cfg.Model = slowLaneModel
	cfg.FairUseUnitsPerPeriod = 0
	cfg.FairUseUnitsPerDay = 10_000
	cfg.SlowLaneStartUnitsPerHour = 3_600
	cfg.SlowLaneFloorUnitsPerHour = 900
	cfg.SlowLaneDecayStepUnits = 10_000
	cfg.FairUseCachedWeightPPM = 5_000
	// The I.13a debt taper (on by default wherever deferral is on) is
	// tested in unlimited_plan_slow_lane_taper_test.go; the I.12 and I.13
	// tests pin their own rules without it.
	cfg.SlowLaneTaperMidPct = 0
	store.SetUnlimitedPlanConfig(cfg)
	return cfg
}

func paceWait(t *testing.T, err error) time.Duration {
	t.Helper()
	var pe *UnlimitedPaceError
	if !errors.Is(err, ErrUnlimitedPaced) || !errors.As(err, &pe) {
		t.Fatalf("expected *UnlimitedPaceError, got %v", err)
	}
	return pe.RetryAfter
}

func TestUnlimitedSlowLanePacesInsteadOfBilling(t *testing.T) {
	store := openTestBillingStore(t)
	slowLaneTestConfig(store)
	ctx := context.Background()
	t0 := time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC)
	subscribeAgentsForTest(t, store, "acct_slow", 1, t0)

	h1, err := admitUnlimitedTest(t, store, "acct_slow", "req_s1", slowLaneModel, t0)
	if err != nil || !h1.UnlimitedApplied || h1.UnlimitedAgents != 1 || h1.BoundCredits != 0 {
		t.Fatalf("h1: %+v %v", h1, err)
	}
	if c := closeUnlimitedTest(t, store, h1.HoldID, 0, 0, 12_000, t0.Add(time.Second)); c.GrossCredits != 0 {
		t.Fatalf("unlimited close must be free: %+v", c)
	}
	st, err := store.GetUnlimitedStatus(ctx, "acct_slow", t0.Add(2*time.Second))
	if err != nil || !st.FairUseDailyExceeded || !st.SlowLane || st.FairUseExceeded || st.SlowLaneUnitsPerHour != 3_600 ||
		st.NextAdmitUTC != t0.Add(2001*time.Second).Format(time.RFC3339) {
		t.Fatalf("slow-lane status: %+v %v", st, err)
	}

	_, err = admitUnlimitedTest(t, store, "acct_slow", "req_s2", slowLaneModel, t0.Add(2*time.Second))
	if got := paceWait(t, err); got != 1999*time.Second {
		t.Fatalf("wait = %s, want 1999s", got)
	}
	h2, err := admitUnlimitedTest(t, store, "acct_slow", "req_s2", slowLaneModel, t0.Add(2001*time.Second))
	if err != nil || !h2.UnlimitedApplied || h2.BoundCredits != 0 {
		t.Fatalf("h2 after wait: %+v %v", h2, err)
	}
	closeAt := t0.Add(2010 * time.Second)
	closeUnlimitedTest(t, store, h2.HoldID, 0, 0, 1_000, closeAt)
	_, err = admitUnlimitedTest(t, store, "acct_slow", "req_s3", slowLaneModel, closeAt)
	if got := paceWait(t, err); got != 1000*time.Second {
		t.Fatalf("wait after slow-lane close = %s, want 1000s", got)
	}
	// While actively pace-blocked on covered requests at closeAt, non-covered models still bill normally.
	seedAdditionalPrepaidDeposit(t, store, "acct_slow", "dep-other-model", 1_000_000, closeAt)
	hOther, err := admitUnlimitedTest(t, store, "acct_slow", "req_other_model", "deepseek/deepseek-v4-pro", closeAt)
	if err != nil || hOther.UnlimitedApplied || hOther.BoundCredits <= 0 {
		t.Fatalf("non-covered model admit while paced = %+v, err=%v; want paid non-unlimited hold", hOther, err)
	}

	h4, err := admitUnlimitedTest(t, store, "acct_slow", "req_s4", slowLaneModel, t0.Add(25*time.Hour))
	if err != nil || !h4.UnlimitedApplied {
		t.Fatalf("next day: %+v %v", h4, err)
	}
	bal, err := store.PrepaidBalanceFor(ctx, "acct_slow")
	if err != nil || bal.SpentCredits != UnlimitedPriceCredits {
		t.Fatalf("only fee may be spent: %+v %v", bal, err)
	}
}

func TestUnlimitedSlowLaneDecayCapAndBurst(t *testing.T) {
	cfg := config.DefaultUnlimitedPlanConfig()
	cfg.SlowLaneStartUnitsPerHour = 100_000
	for _, tc := range []struct {
		agents     int
		over, want int64
	}{
		{1, 0, 100_000}, {1, 500_000, 50_000}, {1, 1_000_000, 25_000}, {1, 1_500_000, 18_000},
		{2, 0, 200_000}, {2, 1_000_000, 100_000}, {2, 3_000_000, 36_000},
	} {
		if got := unlimitedLimitsFor(cfg, tc.agents).slowLaneRate(tc.over); got != tc.want {
			t.Fatalf("agents=%d over=%d: rate %d, want %d", tc.agents, tc.over, got, tc.want)
		}
	}
	store := openTestBillingStore(t)
	slowLaneTestConfig(store)
	ctx := context.Background()
	t0 := time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC)
	subscribeAgentsForTest(t, store, "acct_debt", 1, t0)
	h, err := admitUnlimitedTest(t, store, "acct_debt", "req_d1", slowLaneModel, t0)
	if err != nil || !h.UnlimitedApplied {
		t.Fatalf("admit: %+v %v", h, err)
	}
	closeUnlimitedTest(t, store, h.HoldID, 0, 0, 60_000, t0)
	_, err = admitUnlimitedTest(t, store, "acct_debt", "req_d2", slowLaneModel, t0)
	if got := paceWait(t, err); got != UnlimitedMaxPaceDebt {
		t.Fatalf("cap wait = %s, want %s", got, UnlimitedMaxPaceDebt)
	}
	// Near-cap concurrent protection: one large hold whose worst case crosses
	// the daily allowance pauses a 2nd concurrent admit for 2s instead of
	// letting 4 concurrent large holds overshoot together.
	subscribeAgentsForTest(t, store, "acct_burst", 1, t0)
	hFirst, err := admitUnlimitedTest(t, store, "acct_burst", "req_b1", slowLaneModel, t0)
	if err != nil || !hFirst.UnlimitedApplied {
		t.Fatalf("first overshoot admit: %+v %v", hFirst, err)
	}
	_, err = admitUnlimitedTest(t, store, "acct_burst", "req_b2", slowLaneModel, t0)
	if got := paceWait(t, err); got != unlimitedSlowLaneBusyRetry {
		t.Fatalf("near-cap concurrent wait = %s, want %s", got, unlimitedSlowLaneBusyRetry)
	}
	closeUnlimitedTest(t, store, hFirst.HoldID, 0, 0, 12_000, t0.Add(time.Second))
	// Multi-close accumulation after advancing past first wait stays <= close + 1h.
	var next1 int64
	if err := store.db.QueryRowContext(ctx, `SELECT next_admit_ms FROM unlimited_pace WHERE account_id = 'acct_burst'`).Scan(&next1); err != nil || next1 <= t0.UnixMilli() {
		t.Fatalf("next1=%d err=%v", next1, err)
	}
	hNext, err := admitUnlimitedTest(t, store, "acct_burst", "req_b3", slowLaneModel, time.UnixMilli(next1))
	if err != nil || !hNext.UnlimitedApplied {
		t.Fatalf("admit after wait: %+v %v", hNext, err)
	}
	closeAt := time.UnixMilli(next1).Add(time.Second)
	closeUnlimitedTest(t, store, hNext.HoldID, 0, 0, 60_000, closeAt)
	var next2 int64
	if err := store.db.QueryRowContext(ctx, `SELECT next_admit_ms FROM unlimited_pace WHERE account_id = 'acct_burst'`).Scan(&next2); err != nil {
		t.Fatal(err)
	}
	if maxAllowed := closeAt.Add(UnlimitedMaxPaceDebt).UnixMilli(); next2 <= next1 || next2 > maxAllowed {
		t.Fatalf("multi-close next_admit_ms=%d outside (%d, %d]", next2, next1, maxAllowed)
	}
	// Stale hold reap in the slow lane charges worst-case units and advances next_admit_ms.
	subscribeAgentsForTest(t, store, "acct_reap", 1, t0)
	h0, _ := admitUnlimitedTest(t, store, "acct_reap", "req_r0", slowLaneModel, t0)
	closeUnlimitedTest(t, store, h0.HoldID, 0, 0, 10_000, t0)
	if _, err := admitUnlimitedTest(t, store, "acct_reap", "req_r1", slowLaneModel, t0.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	reapAt := t0.Add(4 * time.Hour)
	if n, err := store.ReapStaleRoutedHolds(ctx, 2*time.Hour, 10, reapAt); err != nil || n != 1 {
		t.Fatalf("reap slow lane n=%d err=%v", n, err)
	}
	var reapNext int64
	if err := store.db.QueryRowContext(ctx, `SELECT next_admit_ms FROM unlimited_pace WHERE account_id = 'acct_reap'`).Scan(&reapNext); err != nil || reapNext != reapAt.Add(UnlimitedMaxPaceDebt).UnixMilli() {
		t.Fatalf("reap must advance next_admit_ms to %d, got %d err=%v", reapAt.Add(UnlimitedMaxPaceDebt).UnixMilli(), reapNext, err)
	}
	// Sustained throughput at the slow-lane floor (900/h) across 3 sequential closes of 450 units each.
	subscribeAgentsForTest(t, store, "acct_floor", 1, t0)
	hSeed, _ := admitUnlimitedTest(t, store, "acct_floor", "req_f0", slowLaneModel, t0)
	closeUnlimitedTest(t, store, hSeed.HoldID, 0, 0, 30_000, t0)
	cursor := t0.Add(UnlimitedMaxPaceDebt)
	var cumulativeWait time.Duration
	for i := 0; i < 3; i++ {
		hStep, err := admitUnlimitedTest(t, store, "acct_floor", fmt.Sprintf("req_f%d", i+1), slowLaneModel, cursor)
		if err != nil || !hStep.UnlimitedApplied {
			t.Fatalf("floor step %d admit: %+v %v", i, hStep, err)
		}
		stepClose := cursor.Add(time.Second)
		closeUnlimitedTest(t, store, hStep.HoldID, 0, 0, 450, stepClose)
		_, err = admitUnlimitedTest(t, store, "acct_floor", fmt.Sprintf("req_f%d_wait", i+1), slowLaneModel, stepClose)
		wait := paceWait(t, err)
		cumulativeWait += wait
		cursor = stepClose.Add(wait)
	}
	if cumulativeWait != 5400*time.Second {
		t.Fatalf("sustained 3x450 floor wait = %s, want 5400s", cumulativeWait)
	}
	// Transaction atomicity: CloseRoutedHold writes compat floor 12 and unlimited_pace inside one BEGIN IMMEDIATE tx.
	storeTx := openTestBillingStore(t)
	cfgTx := config.DefaultUnlimitedPlanConfig()
	cfgTx.SalesEnabled = true
	cfgTx.FairUseUnitsPerPeriod = 0
	cfgTx.FairUseUnitsPerDay = 10_000
	cfgTx.SlowLaneStartUnitsPerHour = 3_600
	cfgTx.SlowLaneFloorUnitsPerHour = 900
	cfgTx.SlowLaneDecayStepUnits = 10_000
	storeTx.SetUnlimitedPlanConfig(cfgTx)
	subscribeAgentsForTest(t, storeTx, "acct_tx", 1, t0)
	if f := compatFloorForTest(t, storeTx); f != billingCompatContractEvidenceRetention {
		t.Fatalf("pre-pace compat floor = %d, want %d", f, billingCompatContractEvidenceRetention)
	}
	hTx, err := admitUnlimitedTest(t, storeTx, "acct_tx", "req_tx", UnlimitedModel, t0)
	if err != nil || !hTx.UnlimitedApplied {
		t.Fatalf("tx atomicity admit: %+v %v", hTx, err)
	}
	preCloseFloor := compatFloorForTest(t, storeTx)
	if preCloseFloor >= billingCompatContractUnlimitedAgents {
		t.Fatalf("pre-close compat floor = %d, want < %d", preCloseFloor, billingCompatContractUnlimitedAgents)
	}
	if _, err := storeTx.db.ExecContext(ctx, `CREATE TRIGGER abort_pace_test BEFORE INSERT ON unlimited_pace BEGIN SELECT RAISE(ABORT, 'inject pace failure'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := storeTx.CloseRoutedHold(ctx, RoutedCloseInput{
		HoldID:           hTx.HoldID,
		CompletionTokens: 12_000,
		SettleReason:     "completed",
		Now:              t0.Add(time.Second),
	}); err == nil {
		t.Fatalf("expected CloseRoutedHold error on injected unlimited_pace abort")
	}
	if f := compatFloorForTest(t, storeTx); f != preCloseFloor {
		t.Fatalf("compat floor leaked after aborted pace tx: got %d, want %d", f, preCloseFloor)
	}
}

func TestUnlimitedRecordPacedRefusalHourlyRollup(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	t0 := time.Date(2026, 12, 20, 10, 5, 0, 0, time.UTC)
	t1 := time.Date(2026, 12, 20, 10, 30, 0, 0, time.UTC)
	t2 := time.Date(2026, 12, 20, 11, 5, 0, 0, time.UTC)

	if err := store.RecordUnlimitedPacedRefusal(ctx, "acct_pace_log", 45_000, t0); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordUnlimitedPacedRefusal(ctx, "acct_pace_log", 210_000, t0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordUnlimitedPacedRefusal(ctx, "acct_pace_log", 240_000, t1); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordUnlimitedPacedRefusal(ctx, "acct_pace_log", 12_000, t2); err != nil {
		t.Fatal(err)
	}

	var paced, longWait, maxWait, lastAt int64
	if err := store.db.QueryRowContext(ctx, `SELECT paced_count, long_wait_count, max_retry_after_ms, last_paced_at_ms FROM unlimited_paced_hourly WHERE account_id='acct_pace_log' AND hour_bucket_ms=?`,
		unlimitedHourBucketMs(t0.UnixMilli())).Scan(&paced, &longWait, &maxWait, &lastAt); err != nil {
		t.Fatal(err)
	}
	if paced != 3 || longWait != 1 || maxWait != 240_000 || lastAt != t1.UnixMilli() {
		t.Fatalf("hour 10 rollup = (paced=%d, long=%d, max=%d, last=%d), want (3, 1, 240000, %d)", paced, longWait, maxWait, lastAt, t1.UnixMilli())
	}

	if err := store.db.QueryRowContext(ctx, `SELECT paced_count, long_wait_count, max_retry_after_ms, last_paced_at_ms FROM unlimited_paced_hourly WHERE account_id='acct_pace_log' AND hour_bucket_ms=?`,
		unlimitedHourBucketMs(t2.UnixMilli())).Scan(&paced, &longWait, &maxWait, &lastAt); err != nil {
		t.Fatal(err)
	}
	if paced != 1 || longWait != 0 || maxWait != 12_000 || lastAt != t2.UnixMilli() {
		t.Fatalf("hour 11 rollup = (paced=%d, long=%d, max=%d, last=%d), want (1, 0, 12000, %d)", paced, longWait, maxWait, lastAt, t2.UnixMilli())
	}

	// Batch flush coalesces across calls and prunes buckets older than 90 days.
	stale := t2.Add(-95 * 24 * time.Hour)
	if err := store.FlushUnlimitedPacedRefusals(ctx, []UnlimitedPacedBatchEntry{
		{AccountID: "acct_pace_log", HourBucketMs: unlimitedHourBucketMs(stale.UnixMilli()), PacedCount: 2, LongWaitCount: 1, MaxRetryAfterMs: 300_000, LastPacedAtMs: stale.UnixMilli()},
		{AccountID: "acct_pace_log", HourBucketMs: unlimitedHourBucketMs(t2.UnixMilli()), PacedCount: 4, LongWaitCount: 2, MaxRetryAfterMs: 250_000, LastPacedAtMs: t2.Add(time.Minute).UnixMilli()},
	}, t2.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	var staleCount int
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM unlimited_paced_hourly WHERE account_id='acct_pace_log' AND hour_bucket_ms=?`, unlimitedHourBucketMs(stale.UnixMilli())).Scan(&staleCount); err != nil || staleCount != 0 {
		t.Fatalf("stale bucket count = %d, err=%v; want pruned to 0", staleCount, err)
	}
	if err := store.db.QueryRowContext(ctx, `SELECT paced_count, long_wait_count, max_retry_after_ms, last_paced_at_ms FROM unlimited_paced_hourly WHERE account_id='acct_pace_log' AND hour_bucket_ms=?`,
		unlimitedHourBucketMs(t2.UnixMilli())).Scan(&paced, &longWait, &maxWait, &lastAt); err != nil {
		t.Fatal(err)
	}
	if paced != 5 || longWait != 2 || maxWait != 250_000 || lastAt != t2.Add(time.Minute).UnixMilli() {
		t.Fatalf("hour 11 after batch = (paced=%d, long=%d, max=%d, last=%d), want (5, 2, 250000, %d)", paced, longWait, maxWait, lastAt, t2.Add(time.Minute).UnixMilli())
	}
}
