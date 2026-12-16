package billing

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

func seedActiveUnlimitedSubscriber(t *testing.T, store *Store, account string, now time.Time) {
	t.Helper()
	seedAdditionalPrepaidDeposit(t, store, account, "dep-init-"+account, UnlimitedPriceCredits*2, now)
	if _, err := store.SubscribeUnlimited(context.Background(), account, "sub-"+account, now); err != nil {
		t.Fatalf("SubscribeUnlimited: %v", err)
	}
}

func TestUnlimitedDailyPaceCapFallsBackAndRecovers(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	cfg := config.DefaultUnlimitedPlanConfig()
	cfg.SalesEnabled = true
	cfg.FairUseUnitsPerPeriod = 100_000_000
	cfg.FairUseUnitsPerDay = 10_000
	store.SetUnlimitedPlanConfig(cfg)

	now := time.Date(2026, 12, 16, 0, 30, 0, 0, time.UTC)
	account := "acct_unl_daily_recover"
	seedActiveUnlimitedSubscriber(t, store, account, now)

	h1, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: account, RequestID: "req_daily_1", Model: UnlimitedModel, NormalizedModel: UnlimitedModel,
		Funding: RoutedFundingAuto, MaxPromptTokens: 0, MaxOutputTokens: 10_000,
		PromptRatePerMtok: 50_000, CompletionRateMtok: 250_000, GlobalMultiplierPPM: 1_000_000, Now: now,
	})
	if err != nil || !h1.UnlimitedApplied || h1.BoundCredits != 0 {
		t.Fatalf("h1 admit got (%+v, %v), want unlimited", h1, err)
	}
	if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
		HoldID: h1.HoldID, PromptTokens: 0, CompletionTokens: 10_000, SettleReason: "completed", Now: now.Add(time.Second),
	}); err != nil {
		t.Fatalf("h1 close: %v", err)
	}

	st, err := store.GetUnlimitedStatus(ctx, account, now.Add(time.Minute))
	if err != nil {
		t.Fatalf("GetUnlimitedStatus after h1: %v", err)
	}
	if st.FairUseUnits != 10_000 || st.FairUseUnits24h != 10_000 || st.FairUseUnitsPerDay != 10_000 || !st.FairUseDailyExceeded || !st.FairUseExceeded {
		t.Fatalf("unexpected status after h1: %+v", st)
	}

	// Next request in the same 24h window must fall back to paid billing even though period budget remains.
	h2, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: account, RequestID: "req_daily_2", Model: UnlimitedModel, NormalizedModel: UnlimitedModel,
		Funding: RoutedFundingAuto, MaxPromptTokens: 1_000, MaxOutputTokens: 1_000,
		PromptRatePerMtok: 50_000, CompletionRateMtok: 250_000, GlobalMultiplierPPM: 1_000_000, Now: now.Add(2 * time.Minute),
	})
	if err != nil {
		t.Fatalf("h2 admit: %v", err)
	}
	if h2.UnlimitedApplied || h2.BoundCredits <= 0 {
		t.Fatalf("h2 expected paid fallback, got %+v", h2)
	}

	// Advance 25 hours so the 00:00 UTC bucket falls outside the rolling 24h cutoff bucket (01:00 UTC).
	later := now.Add(25 * time.Hour)
	stLater, err := store.GetUnlimitedStatus(ctx, account, later)
	if err != nil {
		t.Fatalf("GetUnlimitedStatus at +25h: %v", err)
	}
	if stLater.FairUseUnits != 10_000 || stLater.FairUseUnits24h != 0 || stLater.FairUseDailyExceeded || stLater.FairUseExceeded {
		t.Fatalf("expected rolling daily recovery at +25h, got %+v", stLater)
	}

	h3, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: account, RequestID: "req_daily_3", Model: UnlimitedModel, NormalizedModel: UnlimitedModel,
		Funding: RoutedFundingAuto, MaxPromptTokens: 4_000, MaxOutputTokens: 4_000,
		PromptRatePerMtok: 50_000, CompletionRateMtok: 250_000, GlobalMultiplierPPM: 1_000_000, Now: later,
	})
	if err != nil || !h3.UnlimitedApplied || h3.BoundCredits != 0 {
		t.Fatalf("h3 after 25h expected unlimited recovery, got (%+v, %v)", h3, err)
	}
}

func TestUnlimitedDailyPaceCapIncludesActiveHoldReservations(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	cfg := config.DefaultUnlimitedPlanConfig()
	cfg.SalesEnabled = true
	cfg.FairUseUnitsPerPeriod = 100_000_000
	cfg.FairUseUnitsPerDay = 15_000
	store.SetUnlimitedPlanConfig(cfg)

	now := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	account := "acct_unl_daily_hold"
	seedActiveUnlimitedSubscriber(t, store, account, now)

	// Reserved units = 20_000 * 25% + 10_000 = 15_000, leaving 0 headroom against FairUseUnitsPerDay.
	h1, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: account, RequestID: "req_hold_1", Model: UnlimitedModel, NormalizedModel: UnlimitedModel,
		Funding: RoutedFundingAuto, MaxPromptTokens: 20_000, MaxOutputTokens: 10_000,
		PromptRatePerMtok: 50_000, CompletionRateMtok: 250_000, GlobalMultiplierPPM: 1_000_000, Now: now,
	})
	if err != nil || !h1.UnlimitedApplied {
		t.Fatalf("h1 expected unlimited hold, got (%+v, %v)", h1, err)
	}

	h2, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: account, RequestID: "req_hold_2", Model: UnlimitedModel, NormalizedModel: UnlimitedModel,
		Funding: RoutedFundingAuto, MaxPromptTokens: 1_000, MaxOutputTokens: 1_000,
		PromptRatePerMtok: 50_000, CompletionRateMtok: 250_000, GlobalMultiplierPPM: 1_000_000, Now: now.Add(time.Second),
	})
	if err != nil {
		t.Fatalf("h2 admit: %v", err)
	}
	if h2.UnlimitedApplied || h2.BoundCredits <= 0 {
		t.Fatalf("h2 expected paid fallback due to reserved daily headroom, got %+v", h2)
	}
}

func TestUnlimitedDailyPaceCapBlocksConcurrentAndNearCapOvershoot(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	cfg := config.DefaultUnlimitedPlanConfig()
	cfg.SalesEnabled = true
	cfg.FairUseUnitsPerPeriod = 100_000_000
	cfg.FairUseUnitsPerDay = 15_000
	store.SetUnlimitedPlanConfig(cfg)

	now := time.Date(2026, 12, 16, 11, 0, 0, 0, time.UTC)

	// Two concurrent 12.5k-unit requests from 0 cannot both fit under 15k.
	acctConc := "acct_unl_conc_cap"
	seedActiveUnlimitedSubscriber(t, store, acctConc, now)
	c1, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: acctConc, RequestID: "req_conc_1", Model: UnlimitedModel, NormalizedModel: UnlimitedModel,
		Funding: RoutedFundingAuto, MaxPromptTokens: 10_000, MaxOutputTokens: 10_000,
		PromptRatePerMtok: 50_000, CompletionRateMtok: 250_000, GlobalMultiplierPPM: 1_000_000, Now: now,
	})
	if err != nil || !c1.UnlimitedApplied {
		t.Fatalf("c1 expected unlimited, got (%+v, %v)", c1, err)
	}
	c2, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: acctConc, RequestID: "req_conc_2", Model: UnlimitedModel, NormalizedModel: UnlimitedModel,
		Funding: RoutedFundingAuto, MaxPromptTokens: 10_000, MaxOutputTokens: 10_000,
		PromptRatePerMtok: 50_000, CompletionRateMtok: 250_000, GlobalMultiplierPPM: 1_000_000, Now: now.Add(time.Second),
	})
	if err != nil || c2.UnlimitedApplied || c2.BoundCredits <= 0 {
		t.Fatalf("c2 expected paid fallback (12.5k + 12.5k > 15k), got (%+v, %v)", c2, err)
	}

	// Single near-cap request whose worst-case incoming units exceed remaining headroom falls back to paid.
	acctNear := "acct_unl_near_cap"
	seedActiveUnlimitedSubscriber(t, store, acctNear, now)
	n1, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: acctNear, RequestID: "req_near_1", Model: UnlimitedModel, NormalizedModel: UnlimitedModel,
		Funding: RoutedFundingAuto, MaxPromptTokens: 0, MaxOutputTokens: 14_999,
		PromptRatePerMtok: 50_000, CompletionRateMtok: 250_000, GlobalMultiplierPPM: 1_000_000, Now: now,
	})
	if err != nil || !n1.UnlimitedApplied {
		t.Fatalf("n1 expected unlimited, got (%+v, %v)", n1, err)
	}
	if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
		HoldID: n1.HoldID, PromptTokens: 0, CompletionTokens: 14_999, SettleReason: "completed", Now: now.Add(time.Second),
	}); err != nil {
		t.Fatalf("n1 close: %v", err)
	}
	n2, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: acctNear, RequestID: "req_near_2", Model: UnlimitedModel, NormalizedModel: UnlimitedModel,
		Funding: RoutedFundingAuto, MaxPromptTokens: 10_000, MaxOutputTokens: 10_000,
		PromptRatePerMtok: 50_000, CompletionRateMtok: 250_000, GlobalMultiplierPPM: 1_000_000, Now: now.Add(2 * time.Second),
	})
	if err != nil || n2.UnlimitedApplied || n2.BoundCredits <= 0 {
		t.Fatalf("n2 near-cap overshoot expected paid fallback, got (%+v, %v)", n2, err)
	}
}

func TestUnlimitedDailyPaceCapZeroDisables(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	cfg := config.DefaultUnlimitedPlanConfig()
	cfg.SalesEnabled = true
	cfg.FairUseUnitsPerPeriod = 50_000
	cfg.FairUseUnitsPerDay = 0
	store.SetUnlimitedPlanConfig(cfg)

	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	account := "acct_unl_daily_disabled"
	seedActiveUnlimitedSubscriber(t, store, account, now)

	h1, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: account, RequestID: "req_nodaily_1", Model: UnlimitedModel, NormalizedModel: UnlimitedModel,
		Funding: RoutedFundingAuto, MaxPromptTokens: 10_000, MaxOutputTokens: 40_000,
		PromptRatePerMtok: 50_000, CompletionRateMtok: 250_000, GlobalMultiplierPPM: 1_000_000, Now: now,
	})
	if err != nil || !h1.UnlimitedApplied {
		t.Fatalf("h1 admit got (%+v, %v)", h1, err)
	}
	if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
		HoldID: h1.HoldID, PromptTokens: 0, CompletionTokens: 30_000, SettleReason: "completed", Now: now.Add(time.Second),
	}); err != nil {
		t.Fatalf("h1 close: %v", err)
	}

	st, err := store.GetUnlimitedStatus(ctx, account, now.Add(2*time.Second))
	if err != nil {
		t.Fatalf("GetUnlimitedStatus: %v", err)
	}
	if st.FairUseUnits24h != 30_000 || st.FairUseUnitsPerDay != 0 || st.FairUseDailyExceeded || st.FairUseExceeded {
		t.Fatalf("expected daily cap disabled status, got %+v", st)
	}

	h2, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: account, RequestID: "req_nodaily_2", Model: UnlimitedModel, NormalizedModel: UnlimitedModel,
		Funding: RoutedFundingAuto, MaxPromptTokens: 1_000, MaxOutputTokens: 1_000,
		PromptRatePerMtok: 50_000, CompletionRateMtok: 250_000, GlobalMultiplierPPM: 1_000_000, Now: now.Add(3 * time.Second),
	})
	if err != nil || !h2.UnlimitedApplied || h2.BoundCredits != 0 {
		t.Fatalf("h2 expected unlimited when daily cap disabled, got (%+v, %v)", h2, err)
	}
}

func TestUnlimitedDailyUsageSaturates(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 16, 15, 30, 0, 0, time.UTC)
	account := "acct_unl_daily_sat"

	b1 := unlimitedHourBucketMs(now.Add(-2 * time.Hour).UnixMilli())
	b2 := unlimitedHourBucketMs(now.Add(-1 * time.Hour).UnixMilli())
	if _, err := store.db.ExecContext(ctx, `
INSERT INTO unlimited_usage_hourly (account_id, hour_bucket_ms, fair_use_units)
VALUES (?, ?, ?), (?, ?, ?)`, account, b1, int64(math.MaxInt64-10), account, b2, int64(50)); err != nil {
		t.Fatalf("seed hourly rows: %v", err)
	}
	got, err := unlimitedDailyUsageTx(ctx, store.db, account, now.UnixMilli())
	if err != nil {
		t.Fatalf("unlimitedDailyUsageTx: %v", err)
	}
	if got != math.MaxInt64 {
		t.Fatalf("got=%d, want MaxInt64", got)
	}

	// Verify write-side ON CONFLICT DO UPDATE also saturates at MaxInt64 without integer overflow
	// and prunes buckets older than 48 hours for that account.
	cfg := config.DefaultUnlimitedPlanConfig()
	cfg.SalesEnabled = true
	store.SetUnlimitedPlanConfig(cfg)
	acctWrite := "acct_unl_daily_write_sat"
	seedActiveUnlimitedSubscriber(t, store, acctWrite, now)
	bucket := unlimitedHourBucketMs(now.UnixMilli())
	staleBucket := unlimitedHourBucketMs(now.Add(-49 * time.Hour).UnixMilli())
	if _, err := store.db.ExecContext(ctx, `
INSERT INTO unlimited_usage_hourly (account_id, hour_bucket_ms, fair_use_units)
VALUES (?, ?, ?), (?, ?, ?)`, acctWrite, bucket, int64(math.MaxInt64-10), acctWrite, staleBucket, int64(1234)); err != nil {
		t.Fatalf("seed write-sat rows: %v", err)
	}
	conn, err := store.db.Conn(ctx)
	if err != nil {
		t.Fatalf("conn: %v", err)
	}
	if err := recordUnlimitedUsageTx(ctx, conn, cfg, acctWrite, now, now, 0, 0, 500); err != nil {
		_ = conn.Close()
		t.Fatalf("recordUnlimitedUsageTx write saturation: %v", err)
	}
	_ = conn.Close()
	gotWrite, err := unlimitedDailyUsageTx(ctx, store.db, acctWrite, now.UnixMilli())
	if err != nil {
		t.Fatalf("unlimitedDailyUsageTx after write: %v", err)
	}
	if gotWrite != math.MaxInt64 {
		t.Fatalf("gotWrite=%d, want MaxInt64", gotWrite)
	}
	var staleCount int
	if err := store.db.QueryRowContext(ctx, `
SELECT COUNT(*) FROM unlimited_usage_hourly WHERE account_id = ? AND hour_bucket_ms = ?`, acctWrite, staleBucket).Scan(&staleCount); err != nil || staleCount != 0 {
		t.Fatalf("expected >48h stale bucket pruned, count=%d err=%v", staleCount, err)
	}
}

func TestUnlimitedDailyRealisticCodingAgentBounds(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	cfg := config.DefaultUnlimitedPlanConfig()
	cfg.SalesEnabled = true
	store.SetUnlimitedPlanConfig(cfg) // 100M/period, 15M/day, 250k input PPM

	now := time.Date(2026, 12, 16, 14, 0, 0, 0, time.UTC)
	account := "acct_unl_realistic_bounds"
	seedActiveUnlimitedSubscriber(t, store, account, now)

	// Two concurrent 1M-context + 64k-output worst-case holds reserve 2 * 314k = 628k
	// (~4.2% of the 15M default daily pace cap) and both admit cleanly on Unlimited.
	h1, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: account, RequestID: "req_real_1", Model: UnlimitedModel, NormalizedModel: UnlimitedModel,
		Funding: RoutedFundingAuto, MaxPromptTokens: 1_000_000, MaxOutputTokens: 64_000,
		PromptRatePerMtok: 50_000, CompletionRateMtok: 250_000, GlobalMultiplierPPM: 1_000_000, Now: now,
	})
	if err != nil || !h1.UnlimitedApplied || h1.BoundCredits != 0 {
		t.Fatalf("h1 large-context admit got (%+v, %v), want unlimited", h1, err)
	}
	h2, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: account, RequestID: "req_real_2", Model: UnlimitedModel, NormalizedModel: UnlimitedModel,
		Funding: RoutedFundingAuto, MaxPromptTokens: 1_000_000, MaxOutputTokens: 64_000,
		PromptRatePerMtok: 50_000, CompletionRateMtok: 250_000, GlobalMultiplierPPM: 1_000_000, Now: now.Add(time.Second),
	})
	if err != nil || !h2.UnlimitedApplied || h2.BoundCredits != 0 {
		t.Fatalf("h2 concurrent large-context admit got (%+v, %v), want unlimited", h2, err)
	}

	// Verify GetUnlimitedStatus (read-only snapshot tx) works cleanly alongside active holds.
	st, err := store.GetUnlimitedStatus(ctx, account, now.Add(2*time.Second))
	if err != nil {
		t.Fatalf("GetUnlimitedStatus during active holds: %v", err)
	}
	if !st.Active || st.FairUseUnitsPerDay != 15_000_000 || st.FairUseDailyExceeded {
		t.Fatalf("unexpected status during active holds: %+v", st)
	}
}

func TestUnlimitedHoldSpanningHourBoundaryRecordsCloseHour(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	cfg := config.DefaultUnlimitedPlanConfig()
	cfg.SalesEnabled = true
	cfg.FairUseUnitsPerPeriod = 100_000_000
	cfg.FairUseUnitsPerDay = 20_000
	store.SetUnlimitedPlanConfig(cfg)

	admitAt := time.Date(2026, 12, 16, 0, 55, 0, 0, time.UTC)
	account := "acct_unl_hour_span"
	seedActiveUnlimitedSubscriber(t, store, account, admitAt)

	// Admit 15k worst-case hold in the 00:00 UTC bucket.
	h1, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: account, RequestID: "req_span_1", Model: UnlimitedModel, NormalizedModel: UnlimitedModel,
		Funding: RoutedFundingAuto, MaxPromptTokens: 0, MaxOutputTokens: 15_000,
		PromptRatePerMtok: 50_000, CompletionRateMtok: 250_000, GlobalMultiplierPPM: 1_000_000, Now: admitAt,
	})
	if err != nil || !h1.UnlimitedApplied {
		t.Fatalf("h1 admit got (%+v, %v)", h1, err)
	}

	// Across the 01:00 UTC hour boundary while h1 is still open, reservedUnits still blocks an overlapping 10k request.
	inNextHour := time.Date(2026, 12, 16, 1, 5, 0, 0, time.UTC)
	h2, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: account, RequestID: "req_span_2", Model: UnlimitedModel, NormalizedModel: UnlimitedModel,
		Funding: RoutedFundingAuto, MaxPromptTokens: 0, MaxOutputTokens: 10_000,
		PromptRatePerMtok: 50_000, CompletionRateMtok: 250_000, GlobalMultiplierPPM: 1_000_000, Now: inNextHour,
	})
	if err != nil || h2.UnlimitedApplied || h2.BoundCredits <= 0 {
		t.Fatalf("h2 while h1 open across hour boundary expected paid fallback, got (%+v, %v)", h2, err)
	}

	// Close h1 at 01:06 UTC with 15k output tokens; hourly usage records in close-time 01:00 UTC bucket.
	closeAt := inNextHour.Add(time.Minute)
	if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
		HoldID: h1.HoldID, PromptTokens: 0, CompletionTokens: 15_000, SettleReason: "completed", Now: closeAt,
	}); err != nil {
		t.Fatalf("h1 close: %v", err)
	}
	var closeBucketUnits, admitBucketRows int64
	if err := store.db.QueryRowContext(ctx, `
SELECT fair_use_units FROM unlimited_usage_hourly WHERE account_id = ? AND hour_bucket_ms = ?`,
		account, unlimitedHourBucketMs(closeAt.UnixMilli())).Scan(&closeBucketUnits); err != nil || closeBucketUnits != 15_000 {
		t.Fatalf("close hour bucket units=%d err=%v", closeBucketUnits, err)
	}
	if err := store.db.QueryRowContext(ctx, `
SELECT COUNT(*) FROM unlimited_usage_hourly WHERE account_id = ? AND hour_bucket_ms = ?`,
		account, unlimitedHourBucketMs(admitAt.UnixMilli())).Scan(&admitBucketRows); err != nil || admitBucketRows != 0 {
		t.Fatalf("expected 0 rows in admit bucket, got %d err=%v", admitBucketRows, err)
	}
	st, err := store.GetUnlimitedStatus(ctx, account, closeAt)
	if err != nil {
		t.Fatalf("GetUnlimitedStatus after close: %v", err)
	}
	if st.FairUseUnits24h != 15_000 {
		t.Fatalf("FairUseUnits24h=%d, want 15000", st.FairUseUnits24h)
	}
}

func TestUnlimitedCloseAfter24HoursStillCountsInRollingWindow(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	cfg := config.DefaultUnlimitedPlanConfig()
	cfg.SalesEnabled = true
	cfg.FairUseUnitsPerPeriod = 100_000_000
	cfg.FairUseUnitsPerDay = 10_000
	store.SetUnlimitedPlanConfig(cfg)

	admitAt := time.Date(2026, 12, 16, 2, 0, 0, 0, time.UTC)
	account := "acct_unl_late_close"
	seedActiveUnlimitedSubscriber(t, store, account, admitAt)

	h1, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: account, RequestID: "req_late_1", Model: UnlimitedModel, NormalizedModel: UnlimitedModel,
		Funding: RoutedFundingAuto, MaxPromptTokens: 0, MaxOutputTokens: 10_000,
		PromptRatePerMtok: 50_000, CompletionRateMtok: 250_000, GlobalMultiplierPPM: 1_000_000, Now: admitAt,
	})
	if err != nil || !h1.UnlimitedApplied {
		t.Fatalf("h1 admit got (%+v, %v)", h1, err)
	}

	// Close 25 hours after admit; close-time bucketing keeps usage counted for the next rolling 24h.
	closeAt := admitAt.Add(25 * time.Hour)
	if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
		HoldID: h1.HoldID, PromptTokens: 0, CompletionTokens: 10_000, SettleReason: "completed", Now: closeAt,
	}); err != nil {
		t.Fatalf("h1 late close: %v", err)
	}
	st, err := store.GetUnlimitedStatus(ctx, account, closeAt.Add(time.Minute))
	if err != nil {
		t.Fatalf("GetUnlimitedStatus after late close: %v", err)
	}
	if st.FairUseUnits24h != 10_000 || !st.FairUseDailyExceeded || !st.FairUseExceeded {
		t.Fatalf("expected late close to count in rolling 24h window, got %+v", st)
	}
	h2, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: account, RequestID: "req_late_2", Model: UnlimitedModel, NormalizedModel: UnlimitedModel,
		Funding: RoutedFundingAuto, MaxPromptTokens: 0, MaxOutputTokens: 1_000,
		PromptRatePerMtok: 50_000, CompletionRateMtok: 250_000, GlobalMultiplierPPM: 1_000_000, Now: closeAt.Add(time.Minute),
	})
	if err != nil || h2.UnlimitedApplied || h2.BoundCredits <= 0 {
		t.Fatalf("expected paid fallback after late close filled daily cap, got (%+v, %v)", h2, err)
	}
}

func TestUnlimitedHourlyWriteFailureRollsBackPeriodUsage(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	cfg := config.DefaultUnlimitedPlanConfig()
	cfg.SalesEnabled = true
	store.SetUnlimitedPlanConfig(cfg)

	now := time.Date(2026, 12, 16, 4, 0, 0, 0, time.UTC)
	account := "acct_unl_atomic_rollback"
	seedActiveUnlimitedSubscriber(t, store, account, now)

	h1, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: account, RequestID: "req_rb_1", Model: UnlimitedModel, NormalizedModel: UnlimitedModel,
		Funding: RoutedFundingAuto, MaxPromptTokens: 1_000, MaxOutputTokens: 2_000,
		PromptRatePerMtok: 50_000, CompletionRateMtok: 250_000, GlobalMultiplierPPM: 1_000_000, Now: now,
	})
	if err != nil || !h1.UnlimitedApplied {
		t.Fatalf("h1 admit got (%+v, %v)", h1, err)
	}

	if _, err := store.db.ExecContext(ctx, `
CREATE TRIGGER fail_unlimited_hourly_insert
BEFORE INSERT ON unlimited_usage_hourly
BEGIN
    SELECT RAISE(ABORT, 'injected hourly write failure');
END`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}
	defer func() { _, _ = store.db.ExecContext(ctx, `DROP TRIGGER IF EXISTS fail_unlimited_hourly_insert`) }()

	if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
		HoldID: h1.HoldID, PromptTokens: 500, CompletionTokens: 1_000, SettleReason: "completed", Now: now.Add(time.Second),
	}); err == nil {
		t.Fatal("expected CloseRoutedHold failure from injected hourly trigger")
	}

	var periodRows int
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM unlimited_usage WHERE account_id = ?`, account).Scan(&periodRows); err != nil || periodRows != 0 {
		t.Fatalf("expected period usage rolled back (0 rows), got %d err=%v", periodRows, err)
	}
	var holdStatus string
	if err := store.db.QueryRowContext(ctx, `SELECT status FROM routed_holds WHERE hold_id = ?`, h1.HoldID).Scan(&holdStatus); err != nil || holdStatus != "active" {
		t.Fatalf("expected hold status active after rollback, got %q err=%v", holdStatus, err)
	}
}

func TestUnlimitedConcurrentHoldBurstCloseStaysWithinDailyCap(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	cfg := config.DefaultUnlimitedPlanConfig()
	cfg.SalesEnabled = true
	cfg.FairUseUnitsPerPeriod = 100_000_000
	cfg.FairUseUnitsPerDay = 15_000
	store.SetUnlimitedPlanConfig(cfg)

	admitAt := time.Date(2026, 12, 16, 5, 0, 0, 0, time.UTC)
	account := "acct_unl_burst_close"
	seedActiveUnlimitedSubscriber(t, store, account, admitAt)

	// Admit 3 concurrent holds totaling 15_000 worst-case units (5_000 each).
	holds := make([]RoutedHold, 0, 3)
	for i := range 3 {
		h, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
			AccountID: account, RequestID: "req_burst_" + string(rune('1'+i)), Model: UnlimitedModel, NormalizedModel: UnlimitedModel,
			Funding: RoutedFundingAuto, MaxPromptTokens: 0, MaxOutputTokens: 5_000,
			PromptRatePerMtok: 50_000, CompletionRateMtok: 250_000, GlobalMultiplierPPM: 1_000_000, Now: admitAt,
		})
		if err != nil || !h.UnlimitedApplied {
			t.Fatalf("hold %d admit got (%+v, %v)", i, h, err)
		}
		holds = append(holds, h)
	}

	// A 4th concurrent hold cannot fit even 1k units against the 15k cap and falls back to paid.
	h4, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: account, RequestID: "req_burst_4", Model: UnlimitedModel, NormalizedModel: UnlimitedModel,
		Funding: RoutedFundingAuto, MaxPromptTokens: 0, MaxOutputTokens: 1_000,
		PromptRatePerMtok: 50_000, CompletionRateMtok: 250_000, GlobalMultiplierPPM: 1_000_000, Now: admitAt.Add(time.Second),
	})
	if err != nil || h4.UnlimitedApplied || h4.BoundCredits <= 0 {
		t.Fatalf("h4 expected paid fallback, got (%+v, %v)", h4, err)
	}

	// Close all 3 holds in one burst 2 hours later in the same close hour bucket,
	// passing over-bound tokens (2_000 prompt, 10_000 completion vs 0 / 5_000 hold bounds);
	// unconditional CloseRoutedHold clamping keeps total settled <= 15_000.
	burstCloseAt := admitAt.Add(2 * time.Hour)
	for _, h := range holds {
		ch, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
			HoldID: h.HoldID, PromptTokens: 2_000, CompletionTokens: 10_000, SettleReason: "completed", Now: burstCloseAt,
		})
		if err != nil {
			t.Fatalf("burst close %s: %v", h.HoldID, err)
		}
		if ch.PromptTokens != 0 || ch.CompletionTokens != 5_000 {
			t.Fatalf("expected unconditional clamp to (0, 5000), got (%d, %d)", ch.PromptTokens, ch.CompletionTokens)
		}
	}

	st, err := store.GetUnlimitedStatus(ctx, account, burstCloseAt.Add(time.Second))
	if err != nil {
		t.Fatalf("GetUnlimitedStatus: %v", err)
	}
	if st.FairUseUnits24h != 15_000 || !st.FairUseDailyExceeded || !st.FairUseExceeded {
		t.Fatalf("expected burst close capped at 15000, got %+v", st)
	}
	if err := store.ensureUnlimitedPlanTables(ctx); err != nil {
		t.Fatalf("ensureUnlimitedPlanTables idempotent check: %v", err)
	}
}

func TestUnlimitedConfigReloadLowersDailyCapTriggersPaidFallback(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	cfg := config.DefaultUnlimitedPlanConfig()
	cfg.SalesEnabled = true
	cfg.FairUseUnitsPerPeriod = 100_000_000
	cfg.FairUseUnitsPerDay = 20_000
	store.SetUnlimitedPlanConfig(cfg)

	now := time.Date(2026, 12, 16, 6, 0, 0, 0, time.UTC)
	account := "acct_unl_reload_lower"
	seedActiveUnlimitedSubscriber(t, store, account, now)

	h1, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: account, RequestID: "req_lower_1", Model: UnlimitedModel, NormalizedModel: UnlimitedModel,
		Funding: RoutedFundingAuto, MaxPromptTokens: 0, MaxOutputTokens: 15_000,
		PromptRatePerMtok: 50_000, CompletionRateMtok: 250_000, GlobalMultiplierPPM: 1_000_000, Now: now,
	})
	if err != nil || !h1.UnlimitedApplied {
		t.Fatalf("h1 admit got (%+v, %v)", h1, err)
	}
	if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
		HoldID: h1.HoldID, PromptTokens: 0, CompletionTokens: 15_000, SettleReason: "completed", Now: now.Add(time.Second),
	}); err != nil {
		t.Fatalf("h1 close: %v", err)
	}

	// Lower FairUseUnitsPerDay below already-settled 15k usage via live config reload.
	cfg.FairUseUnitsPerDay = 10_000
	store.SetUnlimitedPlanConfig(cfg)

	st, err := store.GetUnlimitedStatus(ctx, account, now.Add(2*time.Second))
	if err != nil {
		t.Fatalf("GetUnlimitedStatus after reload: %v", err)
	}
	if !st.FairUseDailyExceeded || !st.FairUseExceeded || st.FairUseUnits24h != 15_000 || st.FairUseUnitsPerDay != 10_000 {
		t.Fatalf("expected daily exceeded after lowering cap, got %+v", st)
	}
	h2, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: account, RequestID: "req_lower_2", Model: UnlimitedModel, NormalizedModel: UnlimitedModel,
		Funding: RoutedFundingAuto, MaxPromptTokens: 0, MaxOutputTokens: 1_000,
		PromptRatePerMtok: 50_000, CompletionRateMtok: 250_000, GlobalMultiplierPPM: 1_000_000, Now: now.Add(3 * time.Second),
	})
	if err != nil || h2.UnlimitedApplied || h2.BoundCredits <= 0 {
		t.Fatalf("expected paid fallback after lowering daily cap below settled usage, got (%+v, %v)", h2, err)
	}
}

func TestUnlimitedPeriodTailFallbackAndClosedAtFallback(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	cfg := config.DefaultUnlimitedPlanConfig()
	cfg.SalesEnabled = true
	cfg.FairUseUnitsPerPeriod = 10_000
	cfg.FairUseUnitsPerDay = 100_000_000
	store.SetUnlimitedPlanConfig(cfg)

	admitAt := time.Date(2026, 12, 16, 8, 0, 0, 0, time.UTC)
	account := "acct_unl_period_tail"
	seedActiveUnlimitedSubscriber(t, store, account, admitAt)

	// Consume 9_000 units of the 10_000 period cap (1_000 units remain).
	h1, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: account, RequestID: "req_ptail_1", Model: UnlimitedModel, NormalizedModel: UnlimitedModel,
		Funding: RoutedFundingAuto, MaxPromptTokens: 0, MaxOutputTokens: 9_000,
		PromptRatePerMtok: 50_000, CompletionRateMtok: 250_000, GlobalMultiplierPPM: 1_000_000, Now: admitAt,
	})
	if err != nil || !h1.UnlimitedApplied {
		t.Fatalf("h1 admit got (%+v, %v)", h1, err)
	}
	if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
		HoldID: h1.HoldID, PromptTokens: 0, CompletionTokens: 9_000, SettleReason: "completed", Now: admitAt.Add(time.Second),
	}); err != nil {
		t.Fatalf("h1 close: %v", err)
	}

	// Next request asking for 2_000 output tokens (> 1_000 remaining period headroom)
	// intentionally falls back to paid billing at the period tail.
	h2, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: account, RequestID: "req_ptail_2", Model: UnlimitedModel, NormalizedModel: UnlimitedModel,
		Funding: RoutedFundingAuto, MaxPromptTokens: 0, MaxOutputTokens: 2_000,
		PromptRatePerMtok: 50_000, CompletionRateMtok: 250_000, GlobalMultiplierPPM: 1_000_000, Now: admitAt.Add(2 * time.Second),
	})
	if err != nil || h2.UnlimitedApplied || h2.BoundCredits <= 0 {
		t.Fatalf("expected period-tail paid fallback, got (%+v, %v)", h2, err)
	}

	// Verify recordUnlimitedUsageTx clamps zero or pre-admit closedAt safely back to admittedAt.
	conn, err := store.db.Conn(ctx)
	if err != nil {
		t.Fatalf("conn: %v", err)
	}
	if err := recordUnlimitedUsageTx(ctx, conn, cfg, account, admitAt, time.Time{}, 0, 0, 100); err != nil {
		_ = conn.Close()
		t.Fatalf("zero closedAt: %v", err)
	}
	if err := recordUnlimitedUsageTx(ctx, conn, cfg, account, admitAt, admitAt.Add(-2*time.Hour), 0, 0, 200); err != nil {
		_ = conn.Close()
		t.Fatalf("stale pre-admit closedAt: %v", err)
	}
	_ = conn.Close()

	var bucketUnits int64
	if err := store.db.QueryRowContext(ctx, `
SELECT fair_use_units FROM unlimited_usage_hourly WHERE account_id = ? AND hour_bucket_ms = ?`,
		account, unlimitedHourBucketMs(admitAt.UnixMilli())).Scan(&bucketUnits); err != nil || bucketUnits != 9_300 {
		t.Fatalf("expected fallback to admitAt bucket (9300 units), got %d err=%v", bucketUnits, err)
	}
}
