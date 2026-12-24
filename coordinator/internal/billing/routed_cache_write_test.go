package billing

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestRoutedCacheWriteRate(t *testing.T) {
	for _, tc := range []struct{ prompt, ppm, want int64 }{
		{1000, 0, 1000},
		{1000, 1_000_000, 1000},
		{1000, 1_250_000, 1250},
		{1_590_000, 1_250_000, 1_987_500},
		{3, 1_250_000, 4}, // 3.75 rounds up
		{0, 1_250_000, 0},
	} {
		if got := RoutedCacheWriteRate(tc.prompt, tc.ppm); got != tc.want {
			t.Fatalf("RoutedCacheWriteRate(%d, %d)=%d want %d", tc.prompt, tc.ppm, got, tc.want)
		}
	}
}

func TestComputeRoutedCreditsWithCacheWrite(t *testing.T) {
	rate := RateCardEntry{PromptCreditsPerMtok: 1000, CompletionCreditsPerMtok: 2000}
	rate.SetPromptCacheHitCreditsPerMtok(100)
	// 100k plain + 500k cached + 400k written + 50k completion, 1x:
	// (100_000*1000 + 500_000*100 + 400_000*1250 + 50_000*2000) / 1e6 = 750.
	got, err := ComputeRoutedCreditsWithCacheWrite(1_000_000, 500_000, 400_000, 50_000, rate, 1250, 1_000_000)
	if err != nil || got != 750 {
		t.Fatalf("got %d err=%v want 750", got, err)
	}
	// A write rate below the prompt rate prices writes as prompt.
	got, err = ComputeRoutedCreditsWithCacheWrite(1_000_000, 0, 400_000, 0, rate, 10, 1_000_000)
	if err != nil || got != 1000 {
		t.Fatalf("low write rate: got %d err=%v want 1000", got, err)
	}
	if _, err := ComputeRoutedCreditsWithCacheWrite(1000, 600, 401, 0, rate, 1250, 1_000_000); !errors.Is(err, ErrRoutedInvalid) {
		t.Fatalf("cached+write > prompt: err=%v", err)
	}
	if _, err := ComputeRoutedCreditsWithCacheWrite(1000, 0, -1, 0, rate, 1250, 1_000_000); !errors.Is(err, ErrRoutedInvalid) {
		t.Fatalf("negative write: err=%v", err)
	}
}

func TestRoutedBillingCacheWriteBoundAndClose(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	seedPrepaidAccount(t, store, "acct-cw", 100_000)

	admit := func(reqID string, ppm int64) RoutedHold {
		t.Helper()
		h, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
			AccountID:                 "acct-cw",
			RequestID:                 reqID,
			Model:                     "anthropic/claude-sonnet-5.5",
			NormalizedModel:           "anthropic/claude-sonnet-5.5",
			Funding:                   RoutedFundingPrepaid,
			MaxPromptTokens:           1_000_000,
			MaxOutputTokens:           50_000,
			PromptRatePerMtok:         1000,
			PromptCacheHitRatePerMtok: 100,
			CompletionRateMtok:        2000,
			GlobalMultiplierPPM:       1_000_000,
			PromptCacheWritePPM:       ppm,
			Now:                       now,
		})
		if err != nil {
			t.Fatalf("AdmitRoutedHold %s: %v", reqID, err)
		}
		return h
	}

	// The bound reserves every prompt token at the cache-write rate:
	// (1_000_000*1250 + 50_000*2000) / 1e6 = 1350 (1100 without writes).
	h := admit("req-cw", 1_250_000)
	if h.BoundCredits != 1350 || h.PromptCacheWritePPM != 1_250_000 {
		t.Fatalf("hold=%+v, want bound 1350 ppm 1.25e6", h)
	}
	if plain := admit("req-plain", 0); plain.BoundCredits != 1100 || plain.PromptCacheWritePPM != 0 {
		t.Fatalf("plain hold=%+v, want bound 1100", plain)
	}

	// Every prompt token written (the case the buyer controls): the charge
	// is the full write price, within the bound.
	c, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
		HoldID:                 h.HoldID,
		PromptTokens:           1_000_000,
		CacheWritePromptTokens: 1_000_000,
		CompletionTokens:       1,
		SettleReason:           "completed",
		Now:                    now.Add(time.Second),
	})
	if err != nil {
		t.Fatalf("CloseRoutedHold: %v", err)
	}
	// ceil((1_000_000*1250 + 1*2000)/1e6) = 1251.
	if c.GrossCredits != 1251 || c.CacheWritePromptTokens != 1_000_000 || c.PromptCacheWriteRatePerMtok != 1250 {
		t.Fatalf("charge=%+v, want gross 1251 write 1e6 rate 1250", c)
	}
	again, found, err := scanRoutedChargeByHoldID(ctx, store.db, h.HoldID)
	if err != nil || !found || again.CacheWritePromptTokens != c.CacheWritePromptTokens || again.PromptCacheWriteRatePerMtok != 1250 || again.GrossCredits != 1251 {
		t.Fatalf("persisted charge=%+v found=%v err=%v", again, found, err)
	}

	// Writes are clamped to the uncached prompt tokens.
	h2 := admit("req-cw-clamp", 1_250_000)
	c2, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
		HoldID:                 h2.HoldID,
		PromptTokens:           1000,
		CachedPromptTokens:     800,
		CacheWritePromptTokens: 900,
		SettleReason:           "completed",
		Now:                    now.Add(2 * time.Second),
	})
	if err != nil {
		t.Fatalf("CloseRoutedHold clamp: %v", err)
	}
	if c2.CacheWritePromptTokens != 200 {
		t.Fatalf("clamped write=%d, want 200", c2.CacheWritePromptTokens)
	}

	// On a hold admitted without cache_write, reported writes price as plain
	// prompt tokens (the behaviour before cache-write pricing).
	h3 := admit("req-no-cw", 0)
	c3, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
		HoldID:                 h3.HoldID,
		PromptTokens:           1_000_000,
		CacheWritePromptTokens: 1_000_000,
		SettleReason:           "completed",
		Now:                    now.Add(3 * time.Second),
	})
	if err != nil {
		t.Fatalf("CloseRoutedHold no cw: %v", err)
	}
	if c3.GrossCredits != 1000 {
		t.Fatalf("charge without cache_write=%+v, want 1000", c3)
	}

	// A use_bound close charges the bound and records no writes.
	h4 := admit("req-cw-bound", 1_250_000)
	c4, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
		HoldID:                 h4.HoldID,
		CacheWritePromptTokens: 5,
		UseBound:               true,
		SettleReason:           "crash_recovery",
		Now:                    now.Add(4 * time.Second),
	})
	if err != nil {
		t.Fatalf("CloseRoutedHold bound: %v", err)
	}
	if c4.GrossCredits != 1350 || c4.CacheWritePromptTokens != 0 || c4.PromptCacheWriteRatePerMtok != 0 {
		t.Fatalf("bound charge=%+v", c4)
	}
}

func TestRoutedBillingCacheWriteMultipleValidated(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	seedPrepaidAccount(t, store, "acct-cw-bad", 100_000)
	for _, ppm := range []int64{1, 999_999, 10_000_001, -1} {
		_, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
			AccountID: "acct-cw-bad", RequestID: "req-bad", Model: "m", NormalizedModel: "m",
			Funding: RoutedFundingPrepaid, MaxPromptTokens: 10, MaxOutputTokens: 10,
			PromptRatePerMtok: 1000, CompletionRateMtok: 2000, GlobalMultiplierPPM: 1_000_000,
			PromptCacheWritePPM: ppm, Now: now,
		})
		if !errors.Is(err, ErrRoutedInvalid) {
			t.Fatalf("ppm %d: err=%v, want ErrRoutedInvalid", ppm, err)
		}
	}
	_, err := store.LateAdmitRoutedHold(ctx, RoutedLateAdmission{
		RoutedHoldAdmission: RoutedHoldAdmission{
			HoldID: "rh_" + "0123456789abcdef0123456789abcdef", AccountID: "acct-cw-bad", RequestID: "req-late", Model: "m", NormalizedModel: "m",
			Funding: RoutedFundingPrepaid, MaxPromptTokens: 10, MaxOutputTokens: 10,
			PromptRatePerMtok: 1000, CompletionRateMtok: 2000, GlobalMultiplierPPM: 1_000_000,
			PromptCacheWritePPM: 1_250_000, Now: now,
		},
		OfflineBoundCredits: 10,
		OfflineAdmittedAt:   now,
		CapCredits:          100,
	})
	if !errors.Is(err, ErrRoutedInvalid) {
		t.Fatalf("late admit with cache write: err=%v, want ErrRoutedInvalid", err)
	}
}

func TestRoutedCacheSavingsWithCacheWrite(t *testing.T) {
	// prompt 1000 (500 cached at 100, 300 written at 1250), completion 0,
	// gross = ceil((200*1000 + 500*100 + 300*1250)/1e6) = 1; without the
	// cache read: ceil((700*1000 + 300*1250)/1e6) = 2.
	got := routedCacheSavings(1000, 500, 300, 0, 1000, 100, 1250, 2000, 1_000_000, 0, 100, 1)
	if got == nil || *got != 1 {
		t.Fatalf("savings=%v, want 1", got)
	}
}
