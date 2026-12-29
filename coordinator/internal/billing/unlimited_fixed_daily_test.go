package billing

import (
	"context"
	"encoding/json"
	"math"
	"testing"
	"time"
)

func TestUnlimitedFixedDailyCycleMath(t *testing.T) {
	t0 := time.Date(2026, 12, 20, 8, 22, 15, 0, time.UTC).UnixMilli()
	day := unlimitedRollingDayMs

	s, e := unlimitedFixedDailyCycle(t0, t0-1000)
	if s != t0 || e != t0+day {
		t.Fatalf("before start: got [%d,%d), want [%d,%d)", s, e, t0, t0+day)
	}
	s, e = unlimitedFixedDailyCycle(t0, t0+day-1)
	if s != t0 || e != t0+day {
		t.Fatalf("end of day 0: got [%d,%d), want [%d,%d)", s, e, t0, t0+day)
	}
	s, e = unlimitedFixedDailyCycle(t0, t0+day)
	if s != t0+day || e != t0+2*day {
		t.Fatalf("start of day 1: got [%d,%d), want [%d,%d)", s, e, t0+day, t0+2*day)
	}
	s, e = unlimitedFixedDailyCycle(t0, t0+5*day+12345)
	if s != t0+5*day || e != t0+6*day {
		t.Fatalf("day 5: got [%d,%d), want [%d,%d)", s, e, t0+5*day, t0+6*day)
	}
	s, e = unlimitedFixedDailyCycle(0, t0)
	if s != 0 || e != 0 {
		t.Fatalf("zero periodStart: got [%d,%d), want [0,0)", s, e)
	}
}

func TestUnlimitedFixedDailyResetAnchoredAndStatusJSON(t *testing.T) {
	s, ctx, now := uSetup(t)
	start := time.Date(2026, 12, 20, 8, 22, 0, 0, time.UTC)
	c := s.unlimitedPlanConfig()
	c.DailyResetMode = "" // empty defaults to fixed
	c.FairUseUnitsPerPeriod = 0
	c.FairUseUnitsPerDay = 10_000
	c.SlowLaneStartUnitsPerHour = 2_000
	c.SlowLaneFloorUnitsPerHour = 1_000
	c.SlowLaneDecayStepUnits = 5_000
	s.SetUnlimitedPlanConfig(c)

	uMint(t, s, uInv("ifd1", "sfd1", "afd", "pfd1", start), start)
	st := uSt(t, s, "afd", start)
	wantDay1Reset := start.Add(24 * time.Hour).UTC().Format(time.RFC3339)
	if !st.Active || st.DailyResetMode != UnlimitedDailyResetFixed || st.DailyResetUTC != wantDay1Reset || st.DailyResetRolloffUnits != 0 || st.FairUseUnits24h != 0 || st.Lane != UnlimitedLaneFast {
		t.Fatalf("fresh fixed status: %+v want mode=fixed reset=%s", st, wantDay1Reset)
	}

	raw, err := json.Marshal(st)
	ok(t, err)
	var m map[string]any
	ok(t, json.Unmarshal(raw, &m))
	if m["daily_reset_mode"] != "fixed" || m["daily_reset_utc"] != wantDay1Reset {
		t.Fatalf("unexpected JSON fields: %s", raw)
	}
	if _, exists := m["fair_use_units_24h"]; !exists {
		t.Fatalf("expected fair_use_units_24h preserved in JSON: %s", raw)
	}

	// Admit and close 6,000 units at start + 5h: still in Day 1, reset stays start + 24h.
	t5 := start.Add(5 * time.Hour)
	adm, err := admitUnlimitedTest(t, s, "afd", "rfd1", c.Model, t5)
	ok(t, err)
	if !adm.UnlimitedApplied || adm.UnlimitedLane != UnlimitedLaneFast || time.UnixMilli(adm.UnlimitedDailyResetMs).UTC().Format(time.RFC3339) != wantDay1Reset {
		t.Fatalf("day1 admit: %+v want reset %s", adm, wantDay1Reset)
	}
	closeUnlimitedTest(t, s, adm.HoldID, 0, 0, 6_000, t5)

	st = uSt(t, s, "afd", t5.Add(time.Minute))
	if st.FairUseUnits24h != 6_000 || st.DailyResetRolloffUnits != 6_000 || st.DailyResetUTC != wantDay1Reset || st.Lane != UnlimitedLaneFast {
		t.Fatalf("day1 after usage: %+v", st)
	}
	// Dual-write check: hourly row also written for rollback/rolling safety.
	if got := uQ(t, s, `SELECT COALESCE(SUM(fair_use_units),0) FROM unlimited_usage_hourly WHERE account_id='afd'`); got != 6_000 {
		t.Fatalf("expected hourly dual-write 6000, got %d", got)
	}

	// Exhaust Day 1 allowance at start + 23h50m -> enters slow lane.
	t2350 := start.Add(23*time.Hour + 50*time.Minute)
	adm2, err := admitUnlimitedTest(t, s, "afd", "rfd2", c.Model, t2350)
	ok(t, err)
	closeUnlimitedTest(t, s, adm2.HoldID, 0, 0, 5_000, t2350)
	st = uSt(t, s, "afd", t2350.Add(time.Minute))
	if st.Lane != UnlimitedLaneSlow || st.FairUseUnits24h != 11_000 || st.DailyResetRolloffUnits != 11_000 || st.DailyResetUTC != wantDay1Reset {
		t.Fatalf("day1 slow lane: %+v", st)
	}

	// At start + 24h (only 10 minutes after the last usage!), Day 2 starts fresh at 0 / 100% fast lane!
	day2 := start.Add(24 * time.Hour)
	wantDay2Reset := start.Add(48 * time.Hour).UTC().Format(time.RFC3339)
	stDay2 := uSt(t, s, "afd", day2)
	if stDay2.Lane != UnlimitedLaneFast || stDay2.FairUseUnits24h != 0 || stDay2.DailyResetUTC != wantDay2Reset || stDay2.DailyResetRolloffUnits != 0 || stDay2.DailyResetMode != UnlimitedDailyResetFixed || stDay2.SlowLane {
		t.Fatalf("day2 fresh status: %+v want reset=%s", stDay2, wantDay2Reset)
	}
	adm3, err := admitUnlimitedTest(t, s, "afd", "rfd3", c.Model, day2.Add(time.Second))
	ok(t, err)
	if !adm3.UnlimitedApplied || adm3.UnlimitedLane != UnlimitedLaneFast || time.UnixMilli(adm3.UnlimitedDailyResetMs).UTC().Format(time.RFC3339) != wantDay2Reset {
		t.Fatalf("day2 admit: %+v want fast reset=%s", adm3, wantDay2Reset)
	}

	// When daily allowance is disabled (0), daily_reset_mode and daily_reset_utc stay omitted.
	c.FairUseUnitsPerDay = 0
	s.SetUnlimitedPlanConfig(c)
	stDisabled := uSt(t, s, "afd", day2)
	if stDisabled.DailyResetMode != "" || stDisabled.DailyResetUTC != "" || stDisabled.DailyResetRolloffUnits != 0 {
		t.Fatalf("disabled daily cap status: %+v", stDisabled)
	}
	// Avoid unused var warning.
	_ = ctx
	_ = now
}

func TestUnlimitedFixedDailyMidDaySeatUpgradePreservesUsage(t *testing.T) {
	s, _, _ := uSetup(t)
	start := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	c := s.unlimitedPlanConfig()
	c.FairUseUnitsPerPeriod = 0
	c.FairUseUnitsPerDay = 10_000
	c.SlowLaneStartUnitsPerHour = 2_000
	c.SlowLaneFloorUnitsPerHour = 1_000
	c.SlowLaneDecayStepUnits = 5_000
	s.SetUnlimitedPlanConfig(c)

	uMint(t, s, uInv("iup1", "sup1", "aup", "pup1", start), start)
	t2 := start.Add(2 * time.Hour)
	adm, err := admitUnlimitedTest(t, s, "aup", "rup1", c.Model, t2)
	ok(t, err)
	closeUnlimitedTest(t, s, adm.HoldID, 0, 0, 10_000, t2)

	// 1 seat exhausted -> slow lane.
	st1 := uSt(t, s, "aup", t2.Add(time.Minute))
	if st1.Agents != 1 || st1.FairUseUnitsPerDay != 10_000 || st1.FairUseUnits24h != 10_000 || st1.Lane != UnlimitedLaneSlow {
		t.Fatalf("pre-upgrade status: %+v", st1)
	}

	// Mid-day upgrade to 2 seats scales daily allowance to 20k while preserving 10k used and same reset time.
	mid := start.Add(4 * time.Hour)
	stUp, err := s.MintUnlimitedSeatInvoice(context.Background(), uSeatInv("iup2", "sup1", "aup", "pup2", 2, UnlimitedMonthlyCentsPerSeat/2), mid)
	ok(t, err)
	wantReset := start.Add(24 * time.Hour).UTC().Format(time.RFC3339)
	if stUp.Agents != 2 || stUp.FairUseUnitsPerDay != 20_000 || stUp.FairUseUnits24h != 10_000 || stUp.Lane != UnlimitedLaneFast || stUp.DailyResetUTC != wantReset || stUp.DailyResetMode != UnlimitedDailyResetFixed {
		t.Fatalf("post-upgrade status: %+v", stUp)
	}
}

func TestUnlimitedFixedDailyClearsSlowLaneDebtAcrossDayBoundary(t *testing.T) {
	s, ctx, _ := uSetup(t)
	start := time.Date(2026, 12, 20, 6, 0, 0, 0, time.UTC)
	c := s.unlimitedPlanConfig()
	c.FairUseUnitsPerPeriod = 0
	c.FairUseUnitsPerDay = 10_000
	c.SlowLaneStartUnitsPerHour = 100_000
	c.SlowLaneFloorUnitsPerHour = 50_000
	c.SlowLaneDecayStepUnits = 200_000
	c.SlowLaneBurstUnits = 50_000
	c.SlowLaneInflightPerSeat = 2
	c.SlowLaneCloseDebitCapS = 60
	s.SetUnlimitedPlanConfig(c)

	uMint(t, s, uInv("idebt1", "sdebt1", "adebt", "pdebt1", start), start)

	// Seed heavy Day-1 usage and slow-lane/deferred debt right before the boundary.
	lateDay1 := start.Add(23*time.Hour + 55*time.Minute)
	ok(t, e2(s.db.ExecContext(ctx, `INSERT INTO unlimited_usage_daily (account_id, cycle_start_ms, fair_use_units) VALUES ('adebt', ?, 15000)`, start.UnixMilli())))
	ok(t, e2(s.db.ExecContext(ctx, `INSERT INTO unlimited_pace (account_id, next_admit_ms, balance_units, updated_ms, ewma_units, mirror_next_ms, deferred_units) VALUES ('adebt', ?, -40000, ?, 42000, ?, 350000)`,
		lateDay1.Add(3*time.Hour).UnixMilli(), lateDay1.UnixMilli(), lateDay1.Add(3*time.Hour).UnixMilli())))

	// Crossing into Day 2 resets daily usage and slow-lane/deferred debt cleanly while preserving ewma.
	day2 := start.Add(24*time.Hour + time.Minute)
	stDay2 := uSt(t, s, "adebt", day2)
	if stDay2.Lane != UnlimitedLaneFast || stDay2.FairUseUnits24h != 0 || stDay2.SlowLane {
		t.Fatalf("day2 expected fresh fast lane, got %+v", stDay2)
	}

	// Simulate immediately exhausting Day 2 (e.g., seeded right at cap): status & admit must NOT carry Day-1 debt.
	day2Start := start.Add(24 * time.Hour)
	ok(t, e2(s.db.ExecContext(ctx, `INSERT INTO unlimited_usage_daily (account_id, cycle_start_ms, fair_use_units) VALUES ('adebt', ?, 10000)`, day2Start.UnixMilli())))
	stDay2Cap := uSt(t, s, "adebt", day2)
	if stDay2Cap.Lane != UnlimitedLaneSlow || stDay2Cap.NextAdmitUTC != day2.UTC().Format(time.RFC3339) {
		t.Fatalf("day2 slow lane should have zero leftover debt (next_admit == now), got %+v want %s", stDay2Cap, day2.UTC().Format(time.RFC3339))
	}

	// Admit succeeds immediately on Day 2 (not blocked by Day-1 debt/deferred_units), and closing persists ewma without Day-1 debt.
	adm, err := admitUnlimitedTest(t, s, "adebt", "rdebt_d2", c.Model, day2)
	ok(t, err)
	if !adm.UnlimitedApplied || adm.UnlimitedLane != UnlimitedLaneSlow {
		t.Fatalf("day2 admit failed: %+v", adm)
	}
	closeUnlimitedTest(t, s, adm.HoldID, 0, 0, 2_000, day2.Add(time.Second))
	row, err := unlimitedPaceTx(ctx, s.db, "adebt")
	ok(t, err)
	// Expected EWMA: (42000*3 + 2000) / 4 = 32000. Balance started at burst (50000) - 2000 = 48000, deferred = 0.
	if row.ewma != 32_000 || row.deferred != 0 || row.balance != 48_000 {
		t.Fatalf("day2 pace row after close = %+v, want ewma=32000 deferred=0 balance=48000", row)
	}
}

func TestUnlimitedFixedDailyTrialToPaidResetAndRollingFallback(t *testing.T) {
	s, ctx, _ := uSetup(t)
	t0 := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	c := s.unlimitedPlanConfig()
	c.TrialEnabled = true
	c.FairUseUnitsPerPeriod = 0
	c.FairUseUnitsPerDay = 10_000
	c.SlowLaneStartUnitsPerHour = 2_000
	c.SlowLaneFloorUnitsPerHour = 1_000
	c.SlowLaneDecayStepUnits = 5_000
	s.SetUnlimitedPlanConfig(c)

	tr := uInv("ift1", "sft1", "aft", "pft1", t0)
	tr.AmountCents = UnlimitedTrialFeeCents
	tr.SubStatus = "trialing"
	tr.CheckoutMode = "trial"
	tr.PeriodEndMs = t0.Add(UnlimitedTrialDuration).UnixMilli()
	tr.TrialEndMs = tr.PeriodEndMs
	tr.CardFingerprint = "fp_ft"
	uMint(t, s, tr, t0)

	// Burn trial daily allowance.
	adm, err := admitUnlimitedTest(t, s, "aft", "rft1", c.Model, t0.Add(time.Hour))
	ok(t, err)
	closeUnlimitedTest(t, s, adm.HoldID, 0, 0, 10_000, t0.Add(time.Hour))
	if got := uQ(t, s, `SELECT COALESCE(SUM(fair_use_units),0) FROM unlimited_usage_daily WHERE account_id='aft'`); got != 10_000 {
		t.Fatalf("expected trial daily row 10000, got %d", got)
	}

	// Convert to paid period starting 24h later -> trial daily rows cleared, new fixed reset anchored to paidStart.
	paidStart := t0.Add(24 * time.Hour)
	stPaid := uMint(t, s, uInv("ifp1", "sft1", "aft", "pfp1", paidStart), paidStart)
	wantPaidReset := paidStart.Add(24 * time.Hour).UTC().Format(time.RFC3339)
	if stPaid.Lane != UnlimitedLaneFast || stPaid.FairUseUnits24h != 0 || stPaid.DailyResetUTC != wantPaidReset || stPaid.DailyResetMode != UnlimitedDailyResetFixed {
		t.Fatalf("post-trial fixed status: %+v", stPaid)
	}
	if got := uQ(t, s, `SELECT COUNT(*) FROM unlimited_usage_daily WHERE account_id='aft' AND cycle_start_ms < ?`, paidStart.UnixMilli()); got != 0 {
		t.Fatalf("expected prior trial daily rows cleared, got %d", got)
	}

	// Verify explicit rolling mode uses hourly table and sets daily_reset_mode="rolling".
	c.DailyResetMode = UnlimitedDailyResetRolling
	s.SetUnlimitedPlanConfig(c)
	stRollFresh := uSt(t, s, "aft", paidStart)
	if stRollFresh.DailyResetMode != UnlimitedDailyResetRolling || stRollFresh.DailyResetUTC != "" {
		t.Fatalf("rolling fresh status: %+v", stRollFresh)
	}
	b := unlimitedHourBucketMs(paidStart.Add(time.Hour).UnixMilli())
	ok(t, e2(s.db.ExecContext(ctx, `INSERT INTO unlimited_usage_hourly (account_id, hour_bucket_ms, fair_use_units) VALUES ('aft', ?, 3000)`, b)))
	stRoll := uSt(t, s, "aft", paidStart.Add(time.Hour))
	wantRoll := time.UnixMilli(b + unlimitedRollingDayMs + unlimitedHourMs).UTC().Format(time.RFC3339)
	if stRoll.DailyResetMode != UnlimitedDailyResetRolling || stRoll.FairUseUnits24h != 3_000 || stRoll.DailyResetUTC != wantRoll || stRoll.DailyResetRolloffUnits != 3_000 {
		t.Fatalf("rolling status: %+v want reset=%s", stRoll, wantRoll)
	}
}

func TestUnlimitedFixedDailyWriteSaturatesAndPrunes(t *testing.T) {
	s, ctx, _ := uSetup(t)
	start := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	c := s.unlimitedPlanConfig()
	c.FairUseUnitsPerPeriod = 0
	c.FairUseUnitsPerDay = 100_000
	s.SetUnlimitedPlanConfig(c)

	uMint(t, s, uInv("ifs1", "sfs1", "afs", "pfs1", start), start)
	day3 := start.Add(48 * time.Hour)
	ok(t, e2(s.db.ExecContext(ctx, `INSERT INTO unlimited_usage_daily (account_id, cycle_start_ms, fair_use_units) VALUES ('afs', ?, ?), ('afs', ?, 123)`,
		day3.UnixMilli(), int64(math.MaxInt64-10), start.Add(-24*time.Hour).UnixMilli())))

	conn, err := s.db.Conn(ctx)
	ok(t, err)
	err = recordUnlimitedUsageTx(ctx, conn, c, "afs", start, day3.Add(time.Minute), 0, 0, 500)
	_ = conn.Close()
	ok(t, err)

	got, err := unlimitedFixedDailyUsageTx(ctx, s.db, "afs", day3.UnixMilli())
	ok(t, err)
	if got != math.MaxInt64 {
		t.Fatalf("expected saturated MaxInt64, got %d", got)
	}
	if cnt := uQ(t, s, `SELECT COUNT(*) FROM unlimited_usage_daily WHERE account_id='afs' AND cycle_start_ms < ?`, day3.UnixMilli()-2*unlimitedRollingDayMs); cnt != 0 {
		t.Fatalf("expected stale daily rows pruned, got %d", cnt)
	}
}

func TestUnlimitedFixedDailyBucketToLegacyAndLegacyCrossBoundary(t *testing.T) {
	s, ctx, _ := uSetup(t)
	start := time.Date(2026, 12, 20, 6, 0, 0, 0, time.UTC)
	c := s.unlimitedPlanConfig()
	c.FairUseUnitsPerPeriod = 0
	c.FairUseUnitsPerDay = 10_000
	c.SlowLaneStartUnitsPerHour = 100_000
	c.SlowLaneFloorUnitsPerHour = 50_000
	c.SlowLaneDecayStepUnits = 200_000
	c.SlowLaneBurstUnits = 50_000
	c.SlowLaneInflightPerSeat = 2
	s.SetUnlimitedPlanConfig(c)

	// Day 1 with token bucket enabled writes updated_ms > 0.
	uMint(t, s, uInv("ib2l1", "sb2l1", "ab2l", "pb2l1", start), start)
	t1 := start.Add(23*time.Hour + 50*time.Minute)
	adm1, err := admitUnlimitedTest(t, s, "ab2l", "rb2l_1", c.Model, t1)
	ok(t, err)
	closeUnlimitedTest(t, s, adm1.HoldID, 0, 0, 15_000, t1)

	// Switch burst 50k -> 0 (legacy clock) on Day 2: must NOT bypass slow-lane pacing!
	c.SlowLaneBurstUnits = 0
	c.SlowLaneInflightPerSeat = 1
	s.SetUnlimitedPlanConfig(c)
	day2 := start.Add(24*time.Hour + time.Minute)
	adm2, err := admitUnlimitedTest(t, s, "ab2l", "rb2l_2", c.Model, day2)
	ok(t, err)
	closeUnlimitedTest(t, s, adm2.HoldID, 0, 0, 20_000, day2)

	row, err := unlimitedPaceTx(ctx, s.db, "ab2l")
	ok(t, err)
	if row.updatedMs != 0 || row.legacyUpdatedMs != day2.UnixMilli() || row.nextAdmitMs <= day2.UnixMilli() {
		t.Fatalf("expected legacy_updated_ms=%d updated_ms=0 next>%d, got %+v", day2.UnixMilli(), day2.UnixMilli(), row)
	}
	// Subsequent Day-2 request MUST be paced (no bypass!).
	_, err = admitUnlimitedTest(t, s, "ab2l", "rb2l_3", c.Model, day2.Add(time.Second))
	if err == nil {
		t.Fatal("expected slow-lane pace refusal after bucket->legacy transition on Day 2")
	}

	// Legacy Day 2 close right before Day 3 pushes next_admit_ms past Day3Start:
	// Day 3 must clear that legacy debt cleanly (both legacy->legacy and legacy->bucket).
	lateDay2 := start.Add(47*time.Hour + 55*time.Minute)
	ok(t, e2(s.db.ExecContext(ctx, `UPDATE unlimited_pace SET next_admit_ms=?, updated_ms=0, legacy_updated_ms=? WHERE account_id='ab2l'`,
		start.Add(48*time.Hour+45*time.Minute).UnixMilli(), lateDay2.UnixMilli())))
	day3 := start.Add(48*time.Hour + time.Minute)
	ok(t, e2(s.db.ExecContext(ctx, `INSERT INTO unlimited_usage_daily (account_id, cycle_start_ms, fair_use_units) VALUES ('ab2l', ?, 10000)`, start.Add(48*time.Hour).UnixMilli())))
	stDay3 := uSt(t, s, "ab2l", day3)
	if stDay3.Lane != UnlimitedLaneSlow || stDay3.NextAdmitUTC != day3.UTC().Format(time.RFC3339) {
		t.Fatalf("day3 legacy debt should be cleared, got %+v want next=%s", stDay3, day3.UTC().Format(time.RFC3339))
	}
	adm3, err := admitUnlimitedTest(t, s, "ab2l", "rb2l_4", c.Model, day3)
	ok(t, err)
	if !adm3.UnlimitedApplied || adm3.UnlimitedLane != UnlimitedLaneSlow {
		t.Fatalf("day3 legacy admit should succeed immediately, got %+v", adm3)
	}
}

func TestUnlimitedFixedDailyOutOfOrderCloseDoesNotPoisonDay2(t *testing.T) {
	s, ctx, _ := uSetup(t)
	start := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	c := s.unlimitedPlanConfig()
	c.FairUseUnitsPerPeriod = 0
	c.FairUseUnitsPerDay = 10_000
	c.SlowLaneStartUnitsPerHour = 100_000
	c.SlowLaneFloorUnitsPerHour = 50_000
	c.SlowLaneDecayStepUnits = 200_000
	c.SlowLaneBurstUnits = 50_000
	c.SlowLaneInflightPerSeat = 2
	s.SetUnlimitedPlanConfig(c)

	uMint(t, s, uInv("iooo1", "sooo1", "aooo", "pooo1", start), start)
	day1Late := start.Add(23*time.Hour + 50*time.Minute)
	day2 := start.Add(24*time.Hour + 10*time.Second)

	// Admit h1 on Day 1, and h2 on Day 2; close h2 FIRST so pace row is in Day 2.
	h1, err := admitUnlimitedTest(t, s, "aooo", "rooo_1", c.Model, day1Late)
	ok(t, err)
	h2, err := admitUnlimitedTest(t, s, "aooo", "rooo_2", c.Model, day2)
	ok(t, err)
	closeUnlimitedTest(t, s, h2.HoldID, 0, 0, 2_000, day2.Add(time.Second))
	before, err := unlimitedPaceTx(ctx, s.db, "aooo")
	ok(t, err)

	// Now close h1 backdated to Day 1 (large slow-lane overshoot): must NOT debit Day 2's bucket!
	closeUnlimitedTest(t, s, h1.HoldID, 0, 0, 40_000, day1Late.Add(time.Second))
	after, err := unlimitedPaceTx(ctx, s.db, "aooo")
	ok(t, err)
	if after.balance != before.balance || after.deferred != before.deferred || after.updatedMs != before.updatedMs {
		t.Fatalf("out-of-order Day-1 close poisoned Day-2 pace row: before=%+v after=%+v", before, after)
	}
}

func TestUnlimitedFixedDailyAnnualSlicesKeepAnchor(t *testing.T) {
	s, ctx, _ := uSetup(t)
	start := time.Date(2026, 12, 20, 8, 22, 0, 0, time.UTC)
	c := s.unlimitedPlanConfig()
	c.AnnualEnabled = true
	c.FairUseUnitsPerPeriod = 0
	c.FairUseUnitsPerDay = 10_000
	s.SetUnlimitedPlanConfig(c)

	inv := uInv("iann1", "sann1", "aann", "pann1", start)
	inv.CheckoutMode = "annual"
	inv.AmountCents = UnlimitedAnnualCentsPerSeat
	inv.PeriodEndMs = start.Add(365 * 24 * time.Hour).UnixMilli()
	uMint(t, s, inv, start)

	// Move to slice 1 (start + 30d 10h): reset time-of-day MUST stay 08:22:00Z, NOT 18:22:00Z!
	slice1At := start.Add(30*24*time.Hour + 10*time.Hour + time.Minute)
	stSlice1 := uSt(t, s, "aann", slice1At)
	wantReset := start.Add(31 * 24 * time.Hour).UTC().Format(time.RFC3339)
	if stSlice1.DailyResetUTC != wantReset {
		t.Fatalf("annual slice 1 reset drifted: got %s, want %s", stSlice1.DailyResetUTC, wantReset)
	}
	// Verify mid-slice seat upgrade preserves the annual slice-0 anchor too.
	stUp, err := s.MintUnlimitedSeatInvoice(ctx, uSeatInv("iann_seat", "sann1", "aann", "pann_seat", 2, UnlimitedAnnualCentsPerSeat/2), slice1At.Add(time.Minute))
	ok(t, err)
	if stUp.Agents != 2 || stUp.DailyResetUTC != wantReset {
		t.Fatalf("annual slice 1 seat upgrade reset drifted: got %+v, want %s", stUp, wantReset)
	}
}

func TestUnlimitedFixedDailyTrialExactBoundaryAndPeriodExceeded(t *testing.T) {
	s, ctx, _ := uSetup(t)
	t0 := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	c := s.unlimitedPlanConfig()
	c.TrialEnabled = true
	c.FairUseUnitsPerPeriod = 15_000
	c.FairUseUnitsPerDay = 10_000
	s.SetUnlimitedPlanConfig(c)

	tr := uInv("itb1", "stb1", "atb", "ptb1", t0)
	tr.AmountCents = UnlimitedTrialFeeCents
	tr.SubStatus = "trialing"
	tr.CheckoutMode = "trial"
	tr.PeriodEndMs = t0.Add(UnlimitedTrialDuration).UnixMilli()
	tr.TrialEndMs = tr.PeriodEndMs
	tr.CardFingerprint = "fp_tb"
	uMint(t, s, tr, t0)

	paidStart := t0.Add(24 * time.Hour)
	// Seed trial daily row landing at exact cycle_start_ms == paidStart.
	ok(t, e2(s.db.ExecContext(ctx, `INSERT INTO unlimited_usage_daily (account_id, cycle_start_ms, fair_use_units) VALUES ('atb', ?, 9000)`, paidStart.UnixMilli())))
	stPaid := uMint(t, s, uInv("ipb1", "stb1", "atb", "ppb1", paidStart), paidStart)
	if stPaid.FairUseUnits24h != 0 || stPaid.Lane != UnlimitedLaneFast {
		t.Fatalf("exact-boundary trial daily row leaked into paid Day 1: %+v", stPaid)
	}

	// Exceed period ceiling -> lane is metered, daily_reset_utc omitted.
	ok(t, e2(s.db.ExecContext(ctx, `INSERT INTO unlimited_usage (account_id, period_start_ms, requests, prompt_tokens, cached_prompt_tokens, completion_tokens, fair_use_units) VALUES ('atb', ?, 1, 0, 0, 15000, 15000)`, paidStart.UnixMilli())))
	stPeriod := uSt(t, s, "atb", paidStart.Add(2*time.Minute))
	if stPeriod.Lane != UnlimitedLaneMetered || !stPeriod.FairUseExceeded || stPeriod.DailyResetUTC != "" || stPeriod.DailyResetRolloffUnits != 0 {
		t.Fatalf("period-exceeded status should omit daily_reset_utc, got %+v", stPeriod)
	}
}

func TestUnlimitedFixedDailyBackfillOnUpgrade(t *testing.T) {
	s, ctx, _ := uSetup(t)
	start := time.Now().UTC().Add(-6 * time.Hour).Truncate(time.Minute)
	c := s.unlimitedPlanConfig()
	c.FairUseUnitsPerPeriod = 0
	c.FairUseUnitsPerDay = 10_000
	s.SetUnlimitedPlanConfig(c)

	uMint(t, s, uInv("ibf1", "sbf1", "abf", "pbf1", start), start)
	// Simulate pre-upgrade state: hourly rows exist, unlimited_usage_daily is empty.
	b := unlimitedHourBucketMs(start.Add(2 * time.Hour).UnixMilli())
	ok(t, e2(s.db.ExecContext(ctx, `INSERT INTO unlimited_usage_hourly (account_id, hour_bucket_ms, fair_use_units) VALUES ('abf', ?, 4500)`, b)))
	ok(t, e2(s.db.ExecContext(ctx, `DELETE FROM unlimited_usage_daily`)))

	ok(t, s.ensureUnlimitedDailyBackfill(ctx))
	got, err := unlimitedFixedDailyUsageTx(ctx, s.db, "abf", start.UnixMilli())
	ok(t, err)
	if got != 4_500 {
		t.Fatalf("backfilled daily usage = %d, want 4500", got)
	}
}

func TestUnlimitedFixedDailyOfflineDay1CloseOnDay2DoesNotLaunderDebt(t *testing.T) {
	s, ctx, _ := uSetup(t)
	start := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	c := s.unlimitedPlanConfig()
	c.FairUseUnitsPerPeriod = 0
	c.FairUseUnitsPerDay = 10_000
	c.SlowLaneStartUnitsPerHour = 100_000
	c.SlowLaneFloorUnitsPerHour = 50_000
	c.SlowLaneDecayStepUnits = 200_000
	c.SlowLaneBurstUnits = 50_000
	c.SlowLaneInflightPerSeat = 2
	s.SetUnlimitedPlanConfig(c)

	uMint(t, s, uInv("ioff1", "soff1", "aoff", "poff1", start), start)
	// Offline hold served on Day 1 (23h00m), late-closed on Day 2 (25h00m) with no prior Day-2 pace row.
	servedAt := start.Add(23 * time.Hour)
	closedAt := start.Add(25 * time.Hour)

	conn, err := s.db.Conn(ctx)
	ok(t, err)
	err = recordUnlimitedUsageFullTx(ctx, conn, c, "aoff", servedAt, closedAt, 0, 0, 40_000, false, true)
	_ = conn.Close()
	ok(t, err)

	// Usage attributed to Day 1, NOT Day 2.
	day1Units, err := unlimitedFixedDailyUsageTx(ctx, s.db, "aoff", start.UnixMilli())
	ok(t, err)
	day2Units, err := unlimitedFixedDailyUsageTx(ctx, s.db, "aoff", start.Add(24*time.Hour).UnixMilli())
	ok(t, err)
	if day1Units != 40_000 || day2Units != 0 {
		t.Fatalf("offline usage attribution wrong: day1=%d day2=%d, want 40000/0", day1Units, day2Units)
	}
	// Pace row must NOT have been stamped into Day 2.
	row, err := unlimitedPaceTx(ctx, s.db, "aoff")
	ok(t, err)
	if row.found {
		t.Fatalf("offline Day-1 close on Day 2 must not write pace debt into Day 2, got %+v", row)
	}
}

