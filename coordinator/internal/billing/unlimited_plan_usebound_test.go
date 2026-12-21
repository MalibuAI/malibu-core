package billing

import (
	"context"
	"fmt"
	"testing"
	"time"
)

func admitUnlimitedUseBoundTest(t *testing.T, store *Store, accountID, requestID string, maxPrompt, maxOutput int64, now time.Time) RoutedHold {
	t.Helper()
	h, err := store.AdmitRoutedHold(context.Background(), RoutedHoldAdmission{
		AccountID:           accountID,
		RequestID:           requestID,
		Model:               slowLaneModel,
		NormalizedModel:     slowLaneModel,
		Funding:             RoutedFundingAuto,
		MaxPromptTokens:     maxPrompt,
		MaxOutputTokens:     maxOutput,
		PromptRatePerMtok:   50_000,
		CompletionRateMtok:  250_000,
		GlobalMultiplierPPM: 1_000_000,
		Now:                 now,
	})
	if err != nil || !h.UnlimitedApplied {
		t.Fatalf("admit %s: %+v %v", requestID, h, err)
	}
	return h
}

func readUnlimitedUsageSummary(t *testing.T, store *Store, accountID string) (usageTotal, hourlyTotal int64, paceRows int) {
	t.Helper()
	ctx := context.Background()
	if err := store.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(fair_use_units), 0) FROM unlimited_usage WHERE account_id = ?`, accountID).Scan(&usageTotal); err != nil {
		t.Fatalf("read unlimited_usage %s: %v", accountID, err)
	}
	if err := store.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(fair_use_units), 0) FROM unlimited_usage_hourly WHERE account_id = ?`, accountID).Scan(&hourlyTotal); err != nil {
		t.Fatalf("read unlimited_usage_hourly %s: %v", accountID, err)
	}
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM unlimited_pace WHERE account_id = ?`, accountID).Scan(&paceRows); err != nil {
		t.Fatalf("read unlimited_pace count %s: %v", accountID, err)
	}
	return usageTotal, hourlyTotal, paceRows
}

// Upstream-fault UseBound closes return an error to the buyer and must record
// zero fair-use units and zero slow-lane pace debt/EWMA.
func TestUnlimitedUseBoundUpstreamFaultZeroFairUse(t *testing.T) {
	reasons := []string{
		"invalid_provider_response",
		"stream_incomplete",
		"stream_truncated",
		"stream_malformed",
		"upstream_read_failed",
		"upstream_parse_failed",
		"  STREAM_INCOMPLETE  ",
		"Invalid_Provider_Response",
	}
	ctx := context.Background()
	t0 := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)

	for i, reason := range reasons {
		t.Run(fmt.Sprintf("case_%d_%s", i, reason), func(t *testing.T) {
			store := openTestBillingStore(t)
			cfg := slowLaneTestConfig(store)
			cfg.SlowLaneBurstUnits = bucketTestBurst
			cfg.SlowLaneCloseDebitCapS = 45
			cfg.SlowLaneDeferredMaxUnits = 400_000
			cfg.FairUseInputWeightPPM = 250_000
			store.SetUnlimitedPlanConfig(cfg)

			acct := fmt.Sprintf("acct_upfault_%d", i)
			subscribeAgentsForTest(t, store, acct, 1, t0)

			// Verify fast-lane upstream fault records no usage or pace row.
			hFast := admitUnlimitedUseBoundTest(t, store, acct, "fast-fault", 900_000, 131_072, t0)
			ch, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
				HoldID:       hFast.HoldID,
				UseBound:     true,
				SettleReason: reason,
				Now:          t0.Add(time.Second),
			})
			if err != nil {
				t.Fatalf("close fast fault %q: %v", reason, err)
			}
			if ch.GrossCredits != 0 {
				t.Fatalf("expected gross_credits=0, got %d", ch.GrossCredits)
			}
			usage, hourly, paceRows := readUnlimitedUsageSummary(t, store, acct)
			if usage != 0 || hourly != 0 || paceRows != 0 {
				t.Fatalf("upstream fault %q burned usage=%d hourly=%d paceRows=%d", reason, usage, hourly, paceRows)
			}

			// Verify slow-lane upstream fault leaves balance, deferred_units, and ewma_units untouched.
			acctSlow := fmt.Sprintf("acct_upfault_slow_%d", i)
			deferTestConfig(store, 200_000)
			enterBucketSlowLane(t, store, acctSlow, 1, t0)
			t1 := t0.Add(time.Minute)
			drainBucket(t, store, acctSlow, t1)
			before := readPaceRow(t, store, acctSlow)
			beforeDef := readDeferred(t, store, acctSlow)
			beforeUsage, beforeHourly, _ := readUnlimitedUsageSummary(t, store, acctSlow)

			hSlow := admitUnlimitedUseBoundTest(t, store, acctSlow, "slow-fault", 900_000, 131_072, t1)
			chSlow, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
				HoldID:       hSlow.HoldID,
				UseBound:     true,
				SettleReason: reason,
				Now:          t1.Add(time.Second),
			})
			if err != nil {
				t.Fatalf("close slow fault %q: %v", reason, err)
			}
			if chSlow.GrossCredits != 0 {
				t.Fatalf("expected slow gross_credits=0, got %d", chSlow.GrossCredits)
			}
			after := readPaceRow(t, store, acctSlow)
			afterDef := readDeferred(t, store, acctSlow)
			afterUsage, afterHourly, _ := readUnlimitedUsageSummary(t, store, acctSlow)
			if afterUsage != beforeUsage || afterHourly != beforeHourly {
				t.Fatalf("slow upstream fault %q changed usage %d->%d hourly %d->%d", reason, beforeUsage, afterUsage, beforeHourly, afterHourly)
			}
			if after.balance != before.balance || afterDef != beforeDef || after.ewma != before.ewma {
				t.Fatalf("slow upstream fault %q changed pace row %+v(def=%d) -> %+v(def=%d)", reason, before, beforeDef, after, afterDef)
			}
		})
	}
}

// Measured (UseBound: false) close with invalid_provider_response still
// records the provider-reported usage unchanged.
func TestUnlimitedUseBoundMeasuredInvalidProviderStillRecords(t *testing.T) {
	store := openTestBillingStore(t)
	cfg := slowLaneTestConfig(store)
	cfg.FairUseInputWeightPPM = 250_000
	cfg.FairUseCachedWeightPPM = 5_000
	store.SetUnlimitedPlanConfig(cfg)

	ctx := context.Background()
	t0 := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	acct := "acct_measured_invalid"
	subscribeAgentsForTest(t, store, acct, 1, t0)

	h := admitUnlimitedUseBoundTest(t, store, acct, "measured-inv", 200_000, 32_000, t0)
	if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
		HoldID:             h.HoldID,
		PromptTokens:       10_000,
		CachedPromptTokens: 2_000,
		CompletionTokens:   1_000,
		UseBound:           false,
		SettleReason:       "invalid_provider_response",
		Now:                t0.Add(time.Second),
	}); err != nil {
		t.Fatalf("close measured invalid_provider_response: %v", err)
	}
	// 1,000 + (8,000 * 0.25) + (2,000 * 0.005) = 3,010
	usage, hourly, _ := readUnlimitedUsageSummary(t, store, acct)
	if usage != 3_010 || hourly != 3_010 {
		t.Fatalf("measured invalid_provider_response usage=%d hourly=%d, want 3010", usage, hourly)
	}
}

// Non-upstream-fault UseBound closes cap fair-use units at (64,000 prompt,
// 0 cached, 8,192 completion) = 24,192 units (at 0.25x input weight) instead
// of billing 200k-400k phantom bound units into quota and slow-lane debt.
func TestUnlimitedUseBoundCappedFairUseAndBoundedDebt(t *testing.T) {
	reasons := []string{
		"completed_without_usage",
		"client_disconnect_after_dispatch",
		"client_disconnect_without_usage",
		"stale_hold_reaped",
		"crash_recovery",
		"some_unknown_bound_reason",
	}
	const wantUnits int64 = 24_192 // 8,192 + (64,000 * 250,000 / 1,000,000)

	ctx := context.Background()
	t0 := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)

	for i, reason := range reasons {
		t.Run(reason, func(t *testing.T) {
			store := openTestBillingStore(t)
			const rate int64 = 200_000
			deferTestConfig(store, rate)

			acct := fmt.Sprintf("acct_cap_%d", i)
			enterBucketSlowLane(t, store, acct, 1, t0)
			t1 := t0.Add(time.Minute)
			drainBucket(t, store, acct, t1)
			beforeUsage, beforeHourly, _ := readUnlimitedUsageSummary(t, store, acct)
			before := readPaceRow(t, store, acct)

			h := admitUnlimitedUseBoundTest(t, store, acct, "cap-"+reason, 900_000, 131_072, t1)
			ch, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
				HoldID:       h.HoldID,
				UseBound:     true,
				SettleReason: reason,
				Now:          t1,
			})
			if err != nil {
				t.Fatalf("close %q: %v", reason, err)
			}
			if ch.GrossCredits != 0 {
				t.Fatalf("expected gross_credits=0, got %d", ch.GrossCredits)
			}
			afterUsage, afterHourly, _ := readUnlimitedUsageSummary(t, store, acct)
			if got := afterUsage - beforeUsage; got != wantUnits {
				t.Fatalf("%q usage delta=%d, want %d", reason, got, wantUnits)
			}
			if got := afterHourly - beforeHourly; got != wantUnits {
				t.Fatalf("%q hourly delta=%d, want %d", reason, got, wantUnits)
			}

			// Verify slow-lane deferred_units and ewma_units stayed bounded to wantUnits.
			lim := unlimitedLimitsFor(deferTestConfig(store, rate), 1)
			capUnits := lim.closeCapUnits(rate)
			wantDef := wantUnits - 1 - capUnits
			wantEWMA := (before.ewma*3 + wantUnits) / 4
			after := readPaceRow(t, store, acct)
			afterDef := readDeferred(t, store, acct)
			if after.balance != -capUnits || afterDef != wantDef {
				t.Fatalf("%q balance=%d deferred=%d, want %d and %d", reason, after.balance, afterDef, -capUnits, wantDef)
			}
			if after.ewma != wantEWMA {
				t.Fatalf("%q ewma=%d, want %d", reason, after.ewma, wantEWMA)
			}
		})
	}
}

// Tiny holds closed with UseBound: true record their exact bound without overcharging.
func TestUnlimitedUseBoundTinyHoldExact(t *testing.T) {
	store := openTestBillingStore(t)
	cfg := slowLaneTestConfig(store)
	cfg.FairUseInputWeightPPM = 250_000
	store.SetUnlimitedPlanConfig(cfg)

	ctx := context.Background()
	t0 := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	acct := "acct_tiny_bound"
	subscribeAgentsForTest(t, store, acct, 1, t0)

	h := admitUnlimitedUseBoundTest(t, store, acct, "tiny-disc", 205, 128, t0)
	if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
		HoldID:       h.HoldID,
		UseBound:     true,
		SettleReason: "client_disconnect_after_dispatch",
		Now:          t0.Add(time.Second),
	}); err != nil {
		t.Fatalf("close tiny hold: %v", err)
	}
	// 128 + (205 * 250,000 / 1,000,000) = 128 + 51 = 179
	usage, hourly, _ := readUnlimitedUsageSummary(t, store, acct)
	if usage != 179 || hourly != 179 {
		t.Fatalf("tiny hold usage=%d hourly=%d, want 179", usage, hourly)
	}
}

// stream_output_exceeded keeps completion at hold.MaxOutputTokens while
// capping the uncached prompt bound.
func TestUnlimitedUseBoundStreamOutputExceeded(t *testing.T) {
	store := openTestBillingStore(t)
	cfg := slowLaneTestConfig(store)
	cfg.FairUseInputWeightPPM = 250_000
	store.SetUnlimitedPlanConfig(cfg)

	ctx := context.Background()
	t0 := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	acct := "acct_out_exceeded"
	subscribeAgentsForTest(t, store, acct, 1, t0)

	h := admitUnlimitedUseBoundTest(t, store, acct, "out-exc", 900_000, 131_072, t0)
	if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
		HoldID:       h.HoldID,
		UseBound:     true,
		SettleReason: "stream_output_exceeded",
		Now:          t0.Add(time.Second),
	}); err != nil {
		t.Fatalf("close stream_output_exceeded: %v", err)
	}
	// 131,072 + (64,000 * 250,000 / 1,000,000) = 147,072
	usage, hourly, _ := readUnlimitedUsageSummary(t, store, acct)
	if usage != 147_072 || hourly != 147_072 {
		t.Fatalf("stream_output_exceeded usage=%d hourly=%d, want 147072", usage, hourly)
	}
}

// Non-Unlimited prepaid holds closed with UseBound: true are unaffected and
// continue billing their full BoundCredits.
func TestUnlimitedUseBoundPrepaidUnaffected(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	for _, reason := range []string{"stream_incomplete", "completed_without_usage"} {
		t.Run(reason, func(t *testing.T) {
			store := openTestBillingStore(t)
			acct := "acct_prepaid_" + reason
			seedPrepaidAccount(t, store, acct, 50_000_000)

			hold, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
				AccountID:           acct,
				RequestID:           "prepaid-" + reason,
				Model:               slowLaneModel,
				NormalizedModel:     slowLaneModel,
				Funding:             RoutedFundingPrepaid,
				MaxPromptTokens:     900_000,
				MaxOutputTokens:     131_072,
				PromptRatePerMtok:   50_000,
				CompletionRateMtok:  250_000,
				GlobalMultiplierPPM: 1_000_000,
				Now:                 now,
			})
			if err != nil || hold.UnlimitedApplied {
				t.Fatalf("admit prepaid hold: %+v %v", hold, err)
			}
			ch, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
				HoldID:       hold.HoldID,
				UseBound:     true,
				SettleReason: reason,
				Now:          now.Add(time.Second),
			})
			if err != nil {
				t.Fatalf("close prepaid hold: %v", err)
			}
			if ch.GrossCredits != hold.BoundCredits || ch.GrossCredits == 0 {
				t.Fatalf("prepaid %q gross_credits=%d, want full bound=%d", reason, ch.GrossCredits, hold.BoundCredits)
			}
		})
	}
}
