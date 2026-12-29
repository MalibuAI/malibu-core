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

func readUnlimitedUsageSummary(t *testing.T, store *Store, accountID string) (usageTotal, requestsTotal, hourlyTotal int64, paceRows int) {
	t.Helper()
	ctx := context.Background()
	if err := store.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(fair_use_units), 0), COALESCE(SUM(requests), 0) FROM unlimited_usage WHERE account_id = ?`, accountID).Scan(&usageTotal, &requestsTotal); err != nil {
		t.Fatalf("read unlimited_usage %s: %v", accountID, err)
	}
	if err := store.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(fair_use_units), 0) FROM unlimited_usage_hourly WHERE account_id = ?`, accountID).Scan(&hourlyTotal); err != nil {
		t.Fatalf("read unlimited_usage_hourly %s: %v", accountID, err)
	}
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM unlimited_pace WHERE account_id = ?`, accountID).Scan(&paceRows); err != nil {
		t.Fatalf("read unlimited_pace count %s: %v", accountID, err)
	}
	return usageTotal, requestsTotal, hourlyTotal, paceRows
}

// Upstream-fault UseBound closes return an error to the buyer and must record
// zero tokens in routed_billing_charges, zero fair-use units/requests, and zero
// slow-lane pace debt/EWMA across fast lane, token bucket, and legacy clock.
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

			hFast := admitUnlimitedUseBoundTest(t, store, acct, "fast-fault", 900_000, 131_072, t0)
			ch, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
				HoldID:           hFast.HoldID,
				PromptTokens:     500_000,
				CompletionTokens: 10_000,
				UseBound:         true,
				SettleReason:     reason,
				Now:              t0.Add(time.Second),
			})
			if err != nil {
				t.Fatalf("close fast fault %q: %v", reason, err)
			}
			if ch.GrossCredits != 0 || ch.PromptTokens != 0 || ch.CachedPromptTokens != 0 || ch.CompletionTokens != 0 {
				t.Fatalf("expected zeroed charge row, got %+v", ch)
			}
			usage, reqs, hourly, paceRows := readUnlimitedUsageSummary(t, store, acct)
			if usage != 0 || reqs != 0 || hourly != 0 || paceRows != 0 {
				t.Fatalf("upstream fault %q burned usage=%d reqs=%d hourly=%d paceRows=%d", reason, usage, reqs, hourly, paceRows)
			}

			// Slow-lane token bucket: balance, deferred_units, and ewma_units untouched.
			acctSlow := fmt.Sprintf("acct_upfault_slow_%d", i)
			deferTestConfig(store, 200_000)
			enterBucketSlowLane(t, store, acctSlow, 1, t0)
			t1 := t0.Add(time.Minute)
			drainBucket(t, store, acctSlow, t1)
			before := readPaceRow(t, store, acctSlow)
			beforeDef := readDeferred(t, store, acctSlow)
			beforeUsage, beforeReqs, beforeHourly, _ := readUnlimitedUsageSummary(t, store, acctSlow)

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
			if chSlow.GrossCredits != 0 || chSlow.PromptTokens != 0 || chSlow.CompletionTokens != 0 {
				t.Fatalf("expected zeroed slow charge row, got %+v", chSlow)
			}
			after := readPaceRow(t, store, acctSlow)
			afterDef := readDeferred(t, store, acctSlow)
			afterUsage, afterReqs, afterHourly, _ := readUnlimitedUsageSummary(t, store, acctSlow)
			if afterUsage != beforeUsage || afterReqs != beforeReqs || afterHourly != beforeHourly {
				t.Fatalf("slow upstream fault %q changed usage %d->%d reqs %d->%d hourly %d->%d",
					reason, beforeUsage, afterUsage, beforeReqs, afterReqs, beforeHourly, afterHourly)
			}
			if after.balance != before.balance || afterDef != beforeDef || after.ewma != before.ewma {
				t.Fatalf("slow upstream fault %q changed pace row %+v(def=%d) -> %+v(def=%d)",
					reason, before, beforeDef, after, afterDef)
			}
		})
	}

	// Legacy slow-lane clock (SlowLaneBurstUnits == 0): upstream fault leaves next_admit_ms untouched.
	t.Run("legacy_clock", func(t *testing.T) {
		store := openTestBillingStore(t)
		cfg := slowLaneTestConfig(store)
		cfg.FairUseUnitsPerDay = 1
		cfg.SlowLaneStartUnitsPerHour = 200_000
		cfg.SlowLaneFloorUnitsPerHour = 200_000
		cfg.SlowLaneDecayStepUnits = 1_000_000_000_000
		cfg.SlowLaneBurstUnits = 0
		cfg.FairUseInputWeightPPM = 250_000
		store.SetUnlimitedPlanConfig(cfg)

		acct := "acct_upfault_legacy"
		subscribeAgentsForTest(t, store, acct, 1, t0)
		hEntry := admitUnlimitedUseBoundTest(t, store, acct, "legacy-entry", 10_000, 10_000, t0)
		closeUnlimitedTest(t, store, hEntry.HoldID, 0, 0, 100, t0)
		before := readPaceRow(t, store, acct)

		hFault := admitUnlimitedUseBoundTest(t, store, acct, "legacy-fault", 900_000, 131_072, t0.Add(time.Minute))
		ch, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
			HoldID:       hFault.HoldID,
			UseBound:     true,
			SettleReason: "stream_incomplete",
			Now:          t0.Add(time.Minute + time.Second),
		})
		if err != nil || ch.PromptTokens != 0 || ch.CompletionTokens != 0 {
			t.Fatalf("legacy fault close: %+v err=%v", ch, err)
		}
		after := readPaceRow(t, store, acct)
		if after.next != before.next {
			t.Fatalf("legacy clock next_admit_ms moved %d -> %d", before.next, after.next)
		}
	})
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
	usage, reqs, hourly, _ := readUnlimitedUsageSummary(t, store, acct)
	if usage != 3_010 || reqs != 1 || hourly != 3_010 {
		t.Fatalf("measured invalid_provider_response usage=%d reqs=%d hourly=%d, want 3010/1/3010", usage, reqs, hourly)
	}
}

// Non-upstream-fault UseBound closes with gateway-supplied observed estimates
// record those clamped estimates identically in routed_billing_charges and
// Unlimited usage tables (no 64k prompt bypass, no 131k phantom output) and
// preserve unlimited_pace.ewma_units unchanged.
func TestUnlimitedUseBoundObservedEstimatesAndEWMAPreserved(t *testing.T) {
	reasons := []string{
		"completed_without_usage",
		"client_disconnect_after_dispatch",
		"client_disconnect_without_usage",
		"stream_byte_cap_exceeded",
		"response_byte_cap_exceeded",
		"stream_output_exceeded",
		"",
	}
	ctx := context.Background()
	t0 := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)

	for i, reason := range reasons {
		t.Run(fmt.Sprintf("case_%d_%s", i, reason), func(t *testing.T) {
			store := openTestBillingStore(t)
			const rate int64 = 200_000
			deferTestConfig(store, rate)

			acct := fmt.Sprintf("acct_obs_%d", i)
			enterBucketSlowLane(t, store, acct, 1, t0)
			t1 := t0.Add(time.Minute)
			drainBucket(t, store, acct, t1)
			beforeUsage, beforeReqs, beforeHourly, _ := readUnlimitedUsageSummary(t, store, acct)
			before := readPaceRow(t, store, acct)

			// Large 900k prompt: observed 500k prompt + 1,200 delivered output = 126,200 units (never discounted to 64k).
			h := admitUnlimitedUseBoundTest(t, store, acct, "obs-"+fmt.Sprintf("%d", i), 900_000, 131_072, t1)
			ch, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
				HoldID:             h.HoldID,
				PromptTokens:       500_000,
				CachedPromptTokens: 400_000, // must be forced to 0 on UseBound
				CompletionTokens:   1_200,
				UseBound:           true,
				SettleReason:       reason,
				Now:                t1,
			})
			if err != nil {
				t.Fatalf("close %q: %v", reason, err)
			}
			if ch.GrossCredits != 0 || ch.PromptTokens != 500_000 || ch.CachedPromptTokens != 0 || ch.CompletionTokens != 1_200 {
				t.Fatalf("%q charge mismatch: %+v", reason, ch)
			}
			wantUnits := int64(1_200 + 500_000*250_000/1_000_000) // 126,200
			afterUsage, afterReqs, afterHourly, _ := readUnlimitedUsageSummary(t, store, acct)
			if got := afterUsage - beforeUsage; got != wantUnits {
				t.Fatalf("%q usage delta=%d, want %d", reason, got, wantUnits)
			}
			if got := afterHourly - beforeHourly; got != wantUnits {
				t.Fatalf("%q hourly delta=%d, want %d", reason, got, wantUnits)
			}
			if afterReqs != beforeReqs+1 {
				t.Fatalf("%q reqs %d -> %d, want +1", reason, beforeReqs, afterReqs)
			}
			// EWMA must remain unchanged on UseBound closes.
			after := readPaceRow(t, store, acct)
			if after.ewma != before.ewma {
				t.Fatalf("%q ewma mutated %d -> %d on UseBound close", reason, before.ewma, after.ewma)
			}
		})
	}
}

// When no observed estimates are supplied (0, 0) — e.g. stale_hold_reaped,
// crash_recovery, or an older gateway — fall back to full hold bounds while
// still preserving ewma_units unchanged. Repeated close is idempotent.
func TestUnlimitedUseBoundZeroEstimatesFallbackToBoundsAndIdempotent(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	for i, reason := range []string{"stale_hold_reaped", "crash_recovery"} {
		t.Run(reason, func(t *testing.T) {
			store := openTestBillingStore(t)
			deferTestConfig(store, 200_000)

			acct := fmt.Sprintf("acct_fallback_%d", i)
			enterBucketSlowLane(t, store, acct, 1, t0)
			t1 := t0.Add(time.Minute)
			drainBucket(t, store, acct, t1)
			beforeUsage, beforeReqs, beforeHourly, _ := readUnlimitedUsageSummary(t, store, acct)
			before := readPaceRow(t, store, acct)

			h := admitUnlimitedUseBoundTest(t, store, acct, "fb-"+reason, 200_000, 10_000, t1)
			ch1, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
				HoldID:       h.HoldID,
				UseBound:     true,
				SettleReason: reason,
				Now:          t1,
			})
			if err != nil {
				t.Fatalf("close 1 %q: %v", reason, err)
			}
			if ch1.PromptTokens != 200_000 || ch1.CachedPromptTokens != 0 || ch1.CompletionTokens != 10_000 {
				t.Fatalf("expected full hold bounds, got %+v", ch1)
			}
			// Repeated close must return the same row without double-counting.
			ch2, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
				HoldID:       h.HoldID,
				UseBound:     true,
				SettleReason: reason,
				Now:          t1.Add(time.Second),
			})
			if err != nil || ch2.ChargeID != ch1.ChargeID {
				t.Fatalf("close 2 %q: %+v err=%v", reason, ch2, err)
			}
			wantUnits := int64(10_000 + 200_000*250_000/1_000_000) // 60,000
			afterUsage, afterReqs, afterHourly, _ := readUnlimitedUsageSummary(t, store, acct)
			if afterUsage-beforeUsage != wantUnits || afterHourly-beforeHourly != wantUnits || afterReqs != beforeReqs+1 {
				t.Fatalf("%q double-counted or wrong: usage=%d hourly=%d reqs=%d",
					reason, afterUsage-beforeUsage, afterHourly-beforeHourly, afterReqs-beforeReqs)
			}
			after := readPaceRow(t, store, acct)
			if after.ewma != before.ewma {
				t.Fatalf("%q ewma mutated %d -> %d", reason, before.ewma, after.ewma)
			}
		})
	}
}

func TestUnlimitedUseBoundTokensForCloseEdgeCases(t *testing.T) {
	// Negative estimates with observed=false fall back to bounds (never negative).
	p, c, o := unlimitedUseBoundTokensForClose("completed_without_usage", -10, -5, 1000, 500, false)
	if p != 1000 || c != 0 || o != 500 {
		t.Fatalf("negative fallback got %d/%d/%d, want 1000/0/500", p, c, o)
	}
	// Observed=true with (0, 0) records (0, 0, 0) instead of falling back to 131k bounds.
	p, c, o = unlimitedUseBoundTokensForClose("client_disconnect_without_usage", 0, 0, 900_000, 131_072, true)
	if p != 0 || c != 0 || o != 0 {
		t.Fatalf("observed zero got %d/%d/%d, want 0/0/0", p, c, o)
	}
	// Observed=true with negative values clamps to 0.
	p, c, o = unlimitedUseBoundTokensForClose("completed_without_usage", -10, -5, 1000, 500, true)
	if p != 0 || c != 0 || o != 0 {
		t.Fatalf("observed negative got %d/%d/%d, want 0/0/0", p, c, o)
	}
	// Observed estimates clamp to hold bounds.
	p, c, o = unlimitedUseBoundTokensForClose("client_disconnect_without_usage", 5000, 2000, 1000, 500, true)
	if p != 1000 || c != 0 || o != 500 {
		t.Fatalf("clamp got %d/%d/%d, want 1000/0/500", p, c, o)
	}
	// Zero bounds clamp to zero.
	p, c, o = unlimitedUseBoundTokensForClose("client_disconnect_without_usage", 50, 10, 0, 0, true)
	if p != 0 || c != 0 || o != 0 {
		t.Fatalf("zero bounds got %d/%d/%d, want 0/0/0", p, c, o)
	}
	// Only observed prompt supplied keeps completion at 0 (no 131k phantom).
	p, c, o = unlimitedUseBoundTokensForClose("client_disconnect_after_dispatch", 12_345, 0, 900_000, 131_072, false)
	if p != 12_345 || c != 0 || o != 0 {
		t.Fatalf("prompt-only got %d/%d/%d, want 12345/0/0", p, c, o)
	}
	// Observed=false with omitted prompt and non-zero completion falls back prompt to maxPrompt.
	p, c, o = unlimitedUseBoundTokensForClose("completed_without_usage", 0, 500, 900_000, 131_072, false)
	if p != 900_000 || c != 0 || o != 500 {
		t.Fatalf("omitted prompt fallback got %d/%d/%d, want 900000/0/500", p, c, o)
	}
	// Observed=false with (0, 0) preserves full-bound fallback for reaper/recovery/legacy closes.
	for _, reason := range []string{"stale_hold_reaped", "crash_recovery", "completed_without_usage"} {
		p, c, o = unlimitedUseBoundTokensForClose(reason, 0, 0, 900_000, 131_072, false)
		if p != 900_000 || c != 0 || o != 131_072 {
			t.Fatalf("%q unobserved zero fallback got %d/%d/%d, want 900000/0/131072", reason, p, c, o)
		}
	}
}

// Non-Unlimited prepaid holds closed with UseBound: true on non-upstream-fault,
// non-observed-disconnect reasons ignore caller token estimates and bill full
// BoundCredits and bounds.
func TestUnlimitedUseBoundPrepaidUnaffected(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	for _, reason := range []string{"completed_without_usage", "crash_recovery", "stale_hold_reaped"} {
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
				HoldID:           hold.HoldID,
				PromptTokens:     100,
				CompletionTokens: 10,
				UseBound:         true,
				SettleReason:     reason,
				Now:              now.Add(time.Second),
			})
			if err != nil {
				t.Fatalf("close prepaid hold: %v", err)
			}
			if ch.GrossCredits != hold.BoundCredits || ch.GrossCredits == 0 || ch.PromptTokens != 900_000 || ch.CompletionTokens != 131_072 {
				t.Fatalf("prepaid %q got %+v, want full bound=%d (900k/131072)", reason, ch, hold.BoundCredits)
			}
		})
	}
}
