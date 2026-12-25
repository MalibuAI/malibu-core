package billing

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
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

func TestRoutedBillingCacheWriteBoundVariants(t *testing.T) {
	const writePPM int64 = 1_250_000
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)

	// assertMaxWriteWithinBound closes with max write tokens (== maxPrompt,
	// cached == 0) and completion == hold.MaxOutputTokens, checking that the
	// un-clamped formula equals the charge and never exceeds hold.BoundCredits.
	assertMaxWriteWithinBound := func(t *testing.T, store *Store, hold RoutedHold, closePromptRate, expectedWriteRate int64) {
		t.Helper()
		ctx := context.Background()
		c, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
			HoldID:                 hold.HoldID,
			PromptTokens:           hold.MaxPromptTokens,
			CachedPromptTokens:     0,
			CacheWritePromptTokens: hold.MaxPromptTokens,
			CompletionTokens:       hold.MaxOutputTokens,
			SettleReason:           "completed",
			Now:                    now.Add(time.Second),
		})
		if err != nil {
			t.Fatalf("CloseRoutedHold: %v", err)
		}
		rate := RateCardEntry{PromptCreditsPerMtok: closePromptRate, CompletionCreditsPerMtok: hold.CompletionRateMtok}
		rate.SetPromptCacheHitCreditsPerMtok(hold.PromptCacheHitRatePerMtok)
		writeRate := RoutedCacheWriteRate(closePromptRate, hold.PromptCacheWritePPM)
		if writeRate != expectedWriteRate {
			t.Fatalf("writeRate=%d want %d (closePromptRate=%d ppm=%d)", writeRate, expectedWriteRate, closePromptRate, hold.PromptCacheWritePPM)
		}
		wantGross, err := ComputeRoutedCreditsWithCacheWrite(
			hold.MaxPromptTokens, 0, hold.MaxPromptTokens, hold.MaxOutputTokens,
			rate, writeRate, hold.GlobalMultiplierPPM,
		)
		if err != nil {
			t.Fatalf("ComputeRoutedCreditsWithCacheWrite: %v", err)
		}
		if wantGross > hold.BoundCredits {
			t.Fatalf("unclamped gross %d exceeds bound %d (silent clamp would under-bill)", wantGross, hold.BoundCredits)
		}
		if c.GrossCredits != wantGross || c.GrossCredits > hold.BoundCredits {
			t.Fatalf("charge gross=%d want=%d bound=%d", c.GrossCredits, wantGross, hold.BoundCredits)
		}
	}

	t.Run("wholesale", func(t *testing.T) {
		store := openTestBillingStore(t)
		ctx := context.Background()
		seedAdditionalPrepaidDeposit(t, store, "acct-cw-ws", "nonce_cw_ws", 9_000_000, now)
		if _, err := store.SubscribePlan(ctx, "acct-cw-ws", "starter", true, now); err != nil {
			t.Fatalf("SubscribePlan: %v", err)
		}
		h, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
			AccountID: "acct-cw-ws", RequestID: "req-cw-ws",
			Model: "deepseek/deepseek-v4.1-flash", NormalizedModel: "deepseek/deepseek-v4.1-flash",
			Funding: RoutedFundingPrepaid, MaxPromptTokens: 1_000_000, MaxOutputTokens: 100_000,
			PromptRatePerMtok: 100_000, PromptCacheHitRatePerMtok: 10_000, CompletionRateMtok: 500_000,
			GlobalMultiplierPPM: 1_000_000, PromptCacheWritePPM: writePPM, Now: now.Add(time.Minute),
		})
		if err != nil {
			t.Fatalf("AdmitRoutedHold: %v", err)
		}
		if !h.WholesaleApplied {
			t.Fatalf("expected wholesale hold, got %+v", h)
		}
		assertMaxWriteWithinBound(t, store, h, h.PromptRatePerMtok, RoutedCacheWriteRate(h.PromptRatePerMtok, writePPM))
	})

	t.Run("long_context_tier", func(t *testing.T) {
		store := openTestBillingStore(t)
		store.SetLongContextPrefillTiers([]config.LongContextPrefillTier{
			{MinPromptTokens: 100_000, PromptMultiplierPPM: 2_000_000},
		})
		seedPrepaidAccount(t, store, "acct-cw-lc", 100_000)
		h, err := store.AdmitRoutedHold(context.Background(), RoutedHoldAdmission{
			AccountID: "acct-cw-lc", RequestID: "req-cw-lc",
			Model: "anthropic/claude-sonnet-5.5", NormalizedModel: "anthropic/claude-sonnet-5.5",
			Funding: RoutedFundingPrepaid, MaxPromptTokens: 200_000, MaxOutputTokens: 50_000,
			PromptRatePerMtok: 1000, PromptCacheHitRatePerMtok: 100, CompletionRateMtok: 2000,
			GlobalMultiplierPPM: 1_000_000, PromptCacheWritePPM: writePPM, Now: now,
		})
		if err != nil {
			t.Fatalf("AdmitRoutedHold: %v", err)
		}
		// Base rate stays 1000 on the hold while the bound reserves at the
		// 2x long-context tier (2000) x 1.25 cache-write (2500): 200k*2500 + 50k*2000 = 600.
		if h.BoundCredits != 600 {
			t.Fatalf("expected long-context cache-write bound 600, got %d", h.BoundCredits)
		}
		assertMaxWriteWithinBound(t, store, h, 2000, 2500)
	})

	t.Run("long_context_tier_clamped", func(t *testing.T) {
		store := openTestBillingStore(t)
		store.SetLongContextPrefillTiers([]config.LongContextPrefillTier{
			{MinPromptTokens: 100_000, PromptMultiplierPPM: 2_000_000},
		})
		// Scaled prompt write cost alone = 150k * 2500 / 1e6 = 375.
		// Output rate = 1000/mtok, max output = 100k (100 credits -> total 475).
		// Balance 400 must clamp output using the scaled 2500 write rate (<=25k
		// output), not the unscaled 1250 rate (which would wrongly allow 100k).
		seedPrepaidAccount(t, store, "acct-cw-lc-clamp", 400)
		h, err := store.AdmitRoutedHold(context.Background(), RoutedHoldAdmission{
			AccountID: "acct-cw-lc-clamp", RequestID: "req-cw-lc-clamp",
			Model: "anthropic/claude-sonnet-5.5", NormalizedModel: "anthropic/claude-sonnet-5.5",
			Funding: RoutedFundingPrepaid, ClampOutputTokens: true,
			MaxPromptTokens: 150_000, MaxOutputTokens: 100_000,
			PromptRatePerMtok: 1000, PromptCacheHitRatePerMtok: 100, CompletionRateMtok: 1000,
			GlobalMultiplierPPM: 1_000_000, PromptCacheWritePPM: writePPM, Now: now,
		})
		if err != nil {
			t.Fatalf("AdmitRoutedHold: %v", err)
		}
		if h.MaxOutputTokens > 25_000 || h.MaxOutputTokens <= 0 {
			t.Fatalf("expected long-context clamped output <= 25000, got %d (bound=%d)", h.MaxOutputTokens, h.BoundCredits)
		}
		assertMaxWriteWithinBound(t, store, h, 2000, 2500)
	})

	t.Run("balance_clamped", func(t *testing.T) {
		store := openTestBillingStore(t)
		// Prompt write cost alone = 1_000_000 * 1250 / 1e6 = 1250.
		// Full completion cost = 1_000_000 * 2000 / 1e6 = 2000 (total 3250).
		// Balance of 1500 forces clamping output tokens at the write rate.
		seedPrepaidAccount(t, store, "acct-cw-clamp", 1500)
		h, err := store.AdmitRoutedHold(context.Background(), RoutedHoldAdmission{
			AccountID: "acct-cw-clamp", RequestID: "req-cw-clamp",
			Model: "anthropic/claude-sonnet-5.5", NormalizedModel: "anthropic/claude-sonnet-5.5",
			Funding: RoutedFundingPrepaid, ClampOutputTokens: true,
			MaxPromptTokens: 1_000_000, MaxOutputTokens: 1_000_000,
			PromptRatePerMtok: 1000, PromptCacheHitRatePerMtok: 100, CompletionRateMtok: 2000,
			GlobalMultiplierPPM: 1_000_000, PromptCacheWritePPM: writePPM, Now: now,
		})
		if err != nil {
			t.Fatalf("AdmitRoutedHold: %v", err)
		}
		if h.MaxOutputTokens >= 1_000_000 || h.MaxOutputTokens <= 0 {
			t.Fatalf("expected clamped output tokens in (0, 1e6), got %d", h.MaxOutputTokens)
		}
		assertMaxWriteWithinBound(t, store, h, h.PromptRatePerMtok, 1250)
	})

	t.Run("allowance_capped", func(t *testing.T) {
		store := openTestBillingStore(t)
		day := now.Format("2006-01-02")
		// Allowance remaining (1500) forces clamping output tokens at write rate.
		seedAllowanceGrant(t, store, "acct-cw-allow", day, 1500)
		h, err := store.AdmitRoutedHold(context.Background(), RoutedHoldAdmission{
			AccountID: "acct-cw-allow", RequestID: "req-cw-allow",
			Model: "anthropic/claude-sonnet-5.5", NormalizedModel: "anthropic/claude-sonnet-5.5",
			Funding: RoutedFundingAllowance, Day: day, ClampOutputTokens: true,
			MaxPromptTokens: 1_000_000, MaxOutputTokens: 1_000_000,
			PromptRatePerMtok: 1000, PromptCacheHitRatePerMtok: 100, CompletionRateMtok: 2000,
			GlobalMultiplierPPM: 1_000_000, PromptCacheWritePPM: writePPM, Now: now,
		})
		if err != nil {
			t.Fatalf("AdmitRoutedHold: %v", err)
		}
		if h.Funding != RoutedFundingAllowance || h.MaxOutputTokens >= 1_000_000 || h.MaxOutputTokens <= 0 {
			t.Fatalf("expected clamped allowance hold, got %+v", h)
		}
		assertMaxWriteWithinBound(t, store, h, h.PromptRatePerMtok, 1250)
	})

	t.Run("promo_capped", func(t *testing.T) {
		store := openTestBillingStore(t)
		if _, err := store.db.Exec(`INSERT INTO promo_credit_balances (account_id, granted_credits, spent_credits) VALUES ('acct-cw-promo', 1500, 0)`); err != nil {
			t.Fatalf("seed promo: %v", err)
		}
		h, err := store.AdmitRoutedHold(context.Background(), RoutedHoldAdmission{
			AccountID: "acct-cw-promo", RequestID: "req-cw-promo",
			Model: "anthropic/claude-sonnet-5.5", NormalizedModel: "anthropic/claude-sonnet-5.5",
			Funding: RoutedFundingPrepaid, ClampOutputTokens: true,
			MaxPromptTokens: 1_000_000, MaxOutputTokens: 1_000_000,
			PromptRatePerMtok: 1000, PromptCacheHitRatePerMtok: 100, CompletionRateMtok: 2000,
			GlobalMultiplierPPM: 1_000_000, PromptCacheWritePPM: writePPM, Now: now,
		})
		if err != nil {
			t.Fatalf("AdmitRoutedHold: %v", err)
		}
		if h.MaxOutputTokens >= 1_000_000 || h.MaxOutputTokens <= 0 {
			t.Fatalf("expected clamped promo hold, got %+v", h)
		}
		assertMaxWriteWithinBound(t, store, h, h.PromptRatePerMtok, 1250)
	})

	t.Run("late_admit_offline", func(t *testing.T) {
		store := openTestBillingStore(t)
		seedPrepaidAccount(t, store, "acct-cw-late", 10_000)
		h, err := store.LateAdmitRoutedHold(context.Background(), RoutedLateAdmission{
			RoutedHoldAdmission: RoutedHoldAdmission{
				HoldID: "rh_0123456789abcdef0123456789abcdef", AccountID: "acct-cw-late", RequestID: "req-cw-late",
				Model: "anthropic/claude-sonnet-5.5", NormalizedModel: "anthropic/claude-sonnet-5.5",
				Funding: RoutedFundingPrepaid, MaxPromptTokens: 1_000_000, MaxOutputTokens: 50_000,
				PromptRatePerMtok: 1000, PromptCacheHitRatePerMtok: 100, CompletionRateMtok: 2000,
				GlobalMultiplierPPM: 1_000_000, PromptCacheWritePPM: 0, Now: now,
			},
			OfflineBoundCredits: 1100,
			OfflineAdmittedAt:   now,
			CapCredits:          50_000,
		})
		if err != nil {
			t.Fatalf("LateAdmitRoutedHold: %v", err)
		}
		assertMaxWriteWithinBound(t, store, h, h.PromptRatePerMtok, 1000)
	})
}
