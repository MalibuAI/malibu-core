package routedbilling

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/config"
)

func TestRoutedBillingServicePassOfflineSnapshotAndLateAdmitWire(t *testing.T) {
	model := "deepseek/deepseek-v4.1-flash"
	svc, store := newTestService(t, map[string]config.RateCardEntry{
		model: {PromptCreditsPerMtok: 1_000_000, CompletionCreditsPerMtok: 1_000_000},
	})
	passCfg := config.DefaultPassPlanConfig()
	passCfg.Model = model
	passCfg.Tiers.Pass.UnitsPerPeriod = 50_000
	passCfg.Tiers.Pass.Rolling1hUnitsCap = 10_000
	passCfg.Tiers.Pass.Rolling24hUnitsCap = 20_000
	passCfg.Tiers.Pass.Rolling7dUnitsCap = 30_000
	passCfg.Tiers.Pass.Day1UnitsCap = 40_000
	passCfg.Tiers.Pass.MaxConcurrentSlots = 2
	passCfg.Tiers.Pass.FairUseInputWeightPPM = 250_000
	passCfg.Tiers.Pass.FairUseCachedWeightPPM = 5_000
	store.SetPassPlanConfig(passCfg)

	now := svc.now()
	if _, _, err := store.CheckAndMintPassInvoice(context.Background(), billing.PassInvoiceInput{
		InvoiceID: "in_svc_pass_1", SubscriptionID: "sub_svc_pass_1", AccountID: "acct-pass-svc", CustomerID: "cus_svc_1",
		Tier: billing.PassTierStandard, PaymentIntentID: "pi_svc_pass_1", AmountCents: passCfg.Tiers.Pass.PriceCents,
		PeriodStartMs: now.Add(-time.Hour).UnixMilli(), PeriodEndMs: now.Add(29 * 24 * time.Hour).UnixMilli(),
		Card: billing.PassCardTelemetry{Fingerprint: "fp_svc_pass_1"},
	}, now); err != nil {
		t.Fatal(err)
	}

	// Late admit off: Pass snapshot fields must be omitted.
	recOff := doReq(t, svc, "svc-token-test", "admit", map[string]any{
		"account_id": "acct-pass-svc", "request_id": "pass-snap-off", "model": model,
		"funding": "prepaid", "max_prompt_tokens_bound": 2_000, "max_output_tokens_bound": 500,
	})
	if recOff.Code != http.StatusOK {
		t.Fatalf("admit off: %d %s", recOff.Code, recOff.Body.String())
	}
	var rawOff map[string]any
	if err := json.Unmarshal(recOff.Body.Bytes(), &rawOff); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"offline_eligible", "pass_offline_units", "pass_input_weight_ppm", "pass_cached_weight_ppm", "pass_max_concurrent_slots"} {
		if _, ok := rawOff[k]; ok {
			t.Fatalf("%s must be omitted when late_admit.enabled=false: %v", k, rawOff)
		}
	}
	if offHoldID, _ := rawOff["hold_id"].(string); offHoldID != "" {
		if _, err := store.CloseRoutedHold(context.Background(), billing.RoutedCloseInput{HoldID: offHoldID, SettleReason: "completed", Now: now}); err != nil {
			t.Fatal(err)
		}
	}

	// Enable late admit and verify v3 Pass snapshot fields on live admit.
	svc.cfg.LateAdmit = config.RoutedLateAdmitConfig{Enabled: true, MaxCredits: 1_000_000}
	store.SetRoutedLateAdmitEnabled(true)

	rec := doReq(t, svc, "svc-token-test", "admit", map[string]any{
		"account_id": "acct-pass-svc", "request_id": "pass-snap-1", "model": model,
		"funding": "prepaid", "max_prompt_tokens_bound": 2_000, "max_output_tokens_bound": 500,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("admit: %d %s", rec.Code, rec.Body.String())
	}
	var raw map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	if raw["pass_applied"] != true || raw["offline_eligible"] != true || raw["offline_admit_version"] != float64(3) {
		t.Fatalf("unexpected v3 Pass admit snapshot: %v", raw)
	}
	if raw["pass_offline_units"] != float64(9_000) ||
		raw["pass_input_weight_ppm"] != float64(250_000) ||
		raw["pass_cached_weight_ppm"] != float64(5_000) ||
		raw["pass_max_concurrent_slots"] != float64(2) {
		t.Fatalf("unexpected Pass offline fields: %v", raw)
	}

	// Late admit with non-zero bound must return 400.
	badBody := map[string]any{
		"hold_id": svcLateHold, "account_id": "acct-pass-svc", "request_id": "pass-late-bad", "model": model,
		"funding": "prepaid", "max_prompt_tokens_bound": 1_000, "max_output_tokens_bound": 200,
		"offline_bound_credits": 10, "offline_admitted_at": now.Format(time.RFC3339),
		"offline_class": billing.RoutedOfflineClassPass,
	}
	if badRec := doReq(t, svc, "svc-token-test", "late-admit", badBody); badRec.Code != http.StatusBadRequest {
		t.Fatalf("non-zero pass bound: want 400, got %d %s", badRec.Code, badRec.Body.String())
	}

	// Late admit with offline_class="pass" and bound=0 succeeds and returns pass_applied=true.
	goodBody := map[string]any{
		"hold_id": svcLateHold, "account_id": "acct-pass-svc", "request_id": "pass-late-1", "model": model,
		"funding": "prepaid", "max_prompt_tokens_bound": 1_000, "max_output_tokens_bound": 200,
		"offline_bound_credits": 0, "offline_admitted_at": now.Format(time.RFC3339),
		"offline_class": billing.RoutedOfflineClassPass,
	}
	lateRec := doReq(t, svc, "svc-token-test", "late-admit", goodBody)
	if lateRec.Code != http.StatusOK {
		t.Fatalf("pass late admit: %d %s", lateRec.Code, lateRec.Body.String())
	}
	var got admitResponse
	if err := json.Unmarshal(lateRec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if !got.PassApplied || got.PassTier != billing.PassTierStandard || !got.Offline || got.OfflineClass != billing.RoutedOfflineClassPass || got.BoundCredits != 0 {
		t.Fatalf("unexpected pass late admit response: %+v", got)
	}
	// Assert persisted routed_holds row for card-only account.
	persisted, found, err := store.LookupRoutedHold(context.Background(), svcLateHold)
	if err != nil || !found || !persisted.PassApplied || !persisted.Offline || persisted.BoundCredits != 0 {
		t.Fatalf("persisted Pass hold mismatch: found=%v hold=%+v err=%v", found, persisted, err)
	}

	// Non-Pass account gets 409 late_admit_not_eligible.
	noPass := map[string]any{
		"hold_id": "rh_11112233445566778899aabbccddeeff", "account_id": "acct-1", "request_id": "pass-late-none", "model": model,
		"funding": "prepaid", "max_prompt_tokens_bound": 1_000, "max_output_tokens_bound": 200,
		"offline_bound_credits": 0, "offline_admitted_at": now.Format(time.RFC3339),
		"offline_class": billing.RoutedOfflineClassPass,
	}
	npRec := doReq(t, svc, "svc-token-test", "late-admit", noPass)
	if npRec.Code != http.StatusConflict || errCode(t, npRec.Body.Bytes()) != "late_admit_not_eligible" {
		t.Fatalf("non-pass late admit: %d %s", npRec.Code, npRec.Body.String())
	}
}
