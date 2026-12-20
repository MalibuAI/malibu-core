package routedbilling

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/requestlog"
)

func newMergedRoutedOnlyService(t *testing.T, routed config.RoutedRateCard) (*Service, *billing.Store, time.Time) {
	t.Helper()
	reqStore, err := requestlog.OpenStore(filepath.Join(t.TempDir(), "plans-unlimited-routed.db"))
	if err != nil {
		t.Fatalf("requestlog.OpenStore: %v", err)
	}
	t.Cleanup(func() { _ = reqStore.Close() })
	store, err := billing.NewStore(reqStore.DB())
	if err != nil {
		t.Fatalf("billing.NewStore: %v", err)
	}
	rewards := config.RewardsConfig{
		GlobalMultiplier: 1.0,
		ProviderShare:    0.9,
		RateCard: map[string]config.RateCardEntry{
			// Only default stays in rewards.rate_card; all Plans and Unlimited
			// models live strictly in billing.routed_rate_card.
			"default": {
				PromptCreditsPerMtok:     500_000,
				CompletionCreditsPerMtok: 1_000_000,
			},
		},
	}
	svc := New(Config{
		GatewayServiceToken: "svc-token-test",
		RewardsConfig: func() config.RewardsConfig {
			return billing.EffectiveRewardsConfig(rewards, routed)
		},
	}, store)
	fixed := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	svc.now = func() time.Time { return fixed }
	return svc, store, fixed
}

func seedPrepaidCredits(t *testing.T, store *billing.Store, accountID, nonce string, amount int64, now time.Time) {
	t.Helper()
	ctx := context.Background()
	if _, err := store.BeginPrepaidPayment(ctx, billing.PrepaidPayment{
		Payer:         "0xpayer",
		Nonce:         nonce,
		AccountID:     accountID,
		PayTo:         "0xpayto",
		AmountCredits: amount,
		FromBlock:     1,
		ValidBefore:   now.Add(time.Hour).Unix(),
	}, now); err != nil {
		t.Fatalf("BeginPrepaidPayment(%s): %v", accountID, err)
	}
	if err := store.CreditPrepaidPayment(ctx, "0xpayer", nonce, "0xhash-"+nonce, now); err != nil {
		t.Fatalf("CreditPrepaidPayment(%s): %v", accountID, err)
	}
}

func routedEntry(prompt, cacheHit, completion int64) config.RateCardEntry {
	e := config.RateCardEntry{
		PromptCreditsPerMtok:     prompt,
		CompletionCreditsPerMtok: completion,
	}
	e.SetPromptCacheHitCreditsPerMtok(cacheHit)
	return e
}

func TestPlansWholesaleResolvesFromRoutedOnlyCard(t *testing.T) {
	routed := config.RoutedRateCard{
		"deepseek/deepseek-v4.1-flash":            routedEntry(42_000, 2_500, 175_000),
		"deepseek/deepseek-v4.1-flash-uncensored": routedEntry(150_000, 30_000, 560_000),
		"qwen-4-35b-a3b-uncensored":               routedEntry(120_000, 30_000, 720_000),
	}
	svc, store, now := newMergedRoutedOnlyService(t, routed)
	ctx := context.Background()

	seedPrepaidCredits(t, store, "acct-t1", "nonce-t1", 20_000_000, now)
	if _, err := store.SubscribePlan(ctx, "acct-t1", "starter", false, now); err != nil {
		t.Fatalf("SubscribePlan(starter): %v", err)
	}
	seedPrepaidCredits(t, store, "acct-t2", "nonce-t2", 30_000_000, now)
	if _, err := store.SubscribePlan(ctx, "acct-t2", "builder", false, now); err != nil {
		t.Fatalf("SubscribePlan(builder): %v", err)
	}
	seedPrepaidCredits(t, store, "acct-payg", "nonce-payg", 20_000_000, now)

	cases := []struct {
		name          string
		accountID     string
		model         string
		wantKey       string
		wantWholesale bool
		wantGross     int64
	}{
		{"t1 flash", "acct-t1", "deepseek/deepseek-v4.1-flash", "deepseek/deepseek-v4.1-flash", true, 16_000 + 110_000},
		{"t1 flash uncensored", "acct-t1", "deepseek/deepseek-v4.1-flash-uncensored", "deepseek/deepseek-v4.1-flash-uncensored", true, 135_000 + 510_000},
		{"t1 qwen alias", "acct-t1", "qwen/qwen-4-35b-a3b-uncensored", "qwen-4-35b-a3b-uncensored", true, 95_000 + 450_000},
		{"t2 flash", "acct-t2", "deepseek/deepseek-v4.1-flash", "deepseek/deepseek-v4.1-flash", true, 14_000 + 105_000},
		{"t2 flash uncensored", "acct-t2", "deepseek/deepseek-v4.1-flash-uncensored", "deepseek/deepseek-v4.1-flash-uncensored", true, 128_000 + 485_000},
		{"t2 qwen alias", "acct-t2", "qwen/qwen-4-35b-a3b-uncensored", "qwen-4-35b-a3b-uncensored", true, 82_000 + 280_000},
		{"payg flash", "acct-payg", "deepseek/deepseek-v4.1-flash", "deepseek/deepseek-v4.1-flash", false, 42_000 + 175_000},
		{"payg qwen alias", "acct-payg", "qwen/qwen-4-35b-a3b-uncensored", "qwen-4-35b-a3b-uncensored", false, 120_000 + 720_000},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := doReq(t, svc, "svc-token-test", "admit", admitRequest{
				AccountID:            tc.accountID,
				RequestID:            fmt.Sprintf("req-ws-routed-%d", i),
				Model:                tc.model,
				Funding:              "prepaid",
				MaxPromptTokensBound: 1_000_000,
				MaxOutputTokensBound: 1_000_000,
			})
			if rec.Code != http.StatusOK {
				t.Fatalf("admit got %d body=%s", rec.Code, rec.Body.String())
			}
			var admitted admitResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &admitted); err != nil {
				t.Fatal(err)
			}
			if admitted.NormalizedModel != tc.wantKey {
				t.Fatalf("normalized_model = %q, want %q", admitted.NormalizedModel, tc.wantKey)
			}
			if admitted.WholesaleApplied != tc.wantWholesale {
				t.Fatalf("wholesale_applied = %v, want %v", admitted.WholesaleApplied, tc.wantWholesale)
			}
			closeRec := doReq(t, svc, "svc-token-test", "close", closeRequest{
				HoldID:           admitted.HoldID,
				PromptTokens:     1_000_000,
				CompletionTokens: 1_000_000,
				SettleReason:     "completed",
			})
			if closeRec.Code != http.StatusOK {
				t.Fatalf("close got %d body=%s", closeRec.Code, closeRec.Body.String())
			}
			var closed closeResponse
			if err := json.Unmarshal(closeRec.Body.Bytes(), &closed); err != nil {
				t.Fatal(err)
			}
			if closed.GrossCredits != tc.wantGross {
				t.Fatalf("gross_credits = %d, want %d", closed.GrossCredits, tc.wantGross)
			}
		})
	}
}

func TestPlansWholesaleFloorWhenRoutedPaygIsLower(t *testing.T) {
	// Prompt leg below T2 wholesale (10k < 14k); completion leg above T2 wholesale (150k > 105k).
	// Both legs below T2 wholesale on uncensored (100k < 128k, 400k < 485k).
	routed := config.RoutedRateCard{
		"deepseek/deepseek-v4.1-flash":            routedEntry(10_000, 2_000, 150_000),
		"deepseek/deepseek-v4.1-flash-uncensored": routedEntry(100_000, 20_000, 400_000),
	}
	svc, store, now := newMergedRoutedOnlyService(t, routed)
	ctx := context.Background()

	seedPrepaidCredits(t, store, "acct-floor", "nonce-floor", 30_000_000, now)
	if _, err := store.SubscribePlan(ctx, "acct-floor", "builder", false, now); err != nil {
		t.Fatalf("SubscribePlan(builder): %v", err)
	}

	// Mixed leg: min(10k, 14k) prompt + min(150k, 105k) completion = 115k.
	rec := doReq(t, svc, "svc-token-test", "admit", admitRequest{
		AccountID:            "acct-floor",
		RequestID:            "req-floor-mixed",
		Model:                "deepseek/deepseek-v4.1-flash",
		Funding:              "prepaid",
		MaxPromptTokensBound: 1_000_000,
		MaxOutputTokensBound: 1_000_000,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("admit mixed got %d body=%s", rec.Code, rec.Body.String())
	}
	var mixed admitResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &mixed); err != nil {
		t.Fatal(err)
	}
	if !mixed.WholesaleApplied {
		t.Fatalf("expected wholesale_applied=true when completion leg is lowered")
	}
	closeRec := doReq(t, svc, "svc-token-test", "close", closeRequest{
		HoldID:           mixed.HoldID,
		PromptTokens:     1_000_000,
		CompletionTokens: 1_000_000,
		SettleReason:     "completed",
	})
	if closeRec.Code != http.StatusOK {
		t.Fatalf("close mixed got %d body=%s", closeRec.Code, closeRec.Body.String())
	}
	var mixedClosed closeResponse
	if err := json.Unmarshal(closeRec.Body.Bytes(), &mixedClosed); err != nil {
		t.Fatal(err)
	}
	if mixedClosed.GrossCredits != 10_000+105_000 {
		t.Fatalf("mixed gross_credits = %d, want %d", mixedClosed.GrossCredits, 10_000+105_000)
	}

	// Both legs cheaper on routed PAYG: wholesale_applied must be false.
	rec = doReq(t, svc, "svc-token-test", "admit", admitRequest{
		AccountID:            "acct-floor",
		RequestID:            "req-floor-payg-wins",
		Model:                "deepseek/deepseek-v4.1-flash-uncensored",
		Funding:              "prepaid",
		MaxPromptTokensBound: 1_000_000,
		MaxOutputTokensBound: 1_000_000,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("admit payg-wins got %d body=%s", rec.Code, rec.Body.String())
	}
	var paygWins admitResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &paygWins); err != nil {
		t.Fatal(err)
	}
	if paygWins.WholesaleApplied {
		t.Fatalf("expected wholesale_applied=false when routed PAYG beats wholesale on both legs")
	}
	closeRec = doReq(t, svc, "svc-token-test", "close", closeRequest{
		HoldID:           paygWins.HoldID,
		PromptTokens:     1_000_000,
		CompletionTokens: 1_000_000,
		SettleReason:     "completed",
	})
	if closeRec.Code != http.StatusOK {
		t.Fatalf("close payg-wins got %d body=%s", closeRec.Code, closeRec.Body.String())
	}
	var paygClosed closeResponse
	if err := json.Unmarshal(closeRec.Body.Bytes(), &paygClosed); err != nil {
		t.Fatal(err)
	}
	if paygClosed.GrossCredits != 100_000+400_000 {
		t.Fatalf("payg-wins gross_credits = %d, want %d", paygClosed.GrossCredits, 100_000+400_000)
	}
}

func TestUnlimitedDefaultModelResolvesFromRoutedOnlyCard(t *testing.T) {
	routed := config.RoutedRateCard{
		"deepseek/deepseek-v4.1-flash":            routedEntry(42_000, 2_500, 175_000),
		"deepseek/deepseek-v4.1-flash-uncensored": routedEntry(150_000, 30_000, 560_000),
	}
	svc, store, now := newMergedRoutedOnlyService(t, routed)
	ctx := context.Background()

	cfg := config.DefaultUnlimitedPlanConfig()
	cfg.SalesEnabled = true
	cfg.Model = "" // exercises default UnlimitedModel ("deepseek/deepseek-v4.1-flash")
	store.SetUnlimitedPlanConfig(cfg)

	// Fund exact subscription price so available prepaid balance is 0 afterward.
	seedPrepaidCredits(t, store, "acct-unlim", "nonce-unlim", billing.UnlimitedPriceCredits, now)
	if _, err := store.SubscribeUnlimited(ctx, "acct-unlim", "", now); err != nil {
		t.Fatalf("SubscribeUnlimited: %v", err)
	}

	// Covered default model admits with zero bound and closes at zero credits.
	rec := doReq(t, svc, "svc-token-test", "admit", admitRequest{
		AccountID:            "acct-unlim",
		RequestID:            "req-unlim-covered",
		Model:                "deepseek/deepseek-v4.1-flash",
		Funding:              "prepaid",
		MaxPromptTokensBound: 1_000_000,
		MaxOutputTokensBound: 1_000_000,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("admit covered got %d body=%s", rec.Code, rec.Body.String())
	}
	var covered admitResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &covered); err != nil {
		t.Fatal(err)
	}
	if !covered.UnlimitedApplied || covered.BoundCredits != 0 || covered.NormalizedModel != billing.UnlimitedModel {
		t.Fatalf("unexpected covered unlimited admit: %+v", covered)
	}
	closeRec := doReq(t, svc, "svc-token-test", "close", closeRequest{
		HoldID:           covered.HoldID,
		PromptTokens:     500_000,
		CompletionTokens: 250_000,
		SettleReason:     "completed",
	})
	if closeRec.Code != http.StatusOK {
		t.Fatalf("close covered got %d body=%s", closeRec.Code, closeRec.Body.String())
	}
	var coveredClosed closeResponse
	if err := json.Unmarshal(closeRec.Body.Bytes(), &coveredClosed); err != nil {
		t.Fatal(err)
	}
	if coveredClosed.GrossCredits != 0 {
		t.Fatalf("covered gross_credits = %d, want 0", coveredClosed.GrossCredits)
	}

	// Non-covered routed-only model must NOT get unlimited_applied and fails with 402 at $0 balance.
	uncRec := doReq(t, svc, "svc-token-test", "admit", admitRequest{
		AccountID:            "acct-unlim",
		RequestID:            "req-unlim-uncensored",
		Model:                "deepseek/deepseek-v4.1-flash-uncensored",
		Funding:              "prepaid",
		MaxPromptTokensBound: 1_000_000,
		MaxOutputTokensBound: 1_000_000,
	})
	if uncRec.Code != http.StatusPaymentRequired {
		t.Fatalf("admit non-covered got %d body=%s, want 402", uncRec.Code, uncRec.Body.String())
	}
}
