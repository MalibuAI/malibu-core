package routedbilling

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/config"
)

// SPEC-005 §2.1d item 6 wire contract: admit snapshot fields and
// POST /internal/routed-billing/late-admit.

const svcLateHold = "rh_00112233445566778899aabbccddeeff"

func lateRates() map[string]config.RateCardEntry {
	return map[string]config.RateCardEntry{
		"qwen-4-35b-a3b-uncensored": {PromptCreditsPerMtok: 1_000_000, CompletionCreditsPerMtok: 1_000_000},
	}
}

func lateBody(acct, req, hold string, bound int64) map[string]any {
	return map[string]any{
		"hold_id": hold, "account_id": acct, "request_id": req, "model": "qwen/qwen-4-35b-a3b-uncensored",
		"funding": "prepaid", "max_prompt_tokens_bound": 600, "max_output_tokens_bound": 600,
		"key_id": "key_svc", "offline_bound_credits": bound, "offline_admitted_at": "2026-12-06T14:30:00Z",
	}
}

func errCode(t *testing.T, body []byte) string {
	t.Helper()
	var e struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &e); err != nil {
		t.Fatalf("error body %s: %v", body, err)
	}
	return e.Error.Code
}

func TestRoutedBillingServiceAdmitOfflineSnapshotWire(t *testing.T) {
	svc, store := newTestService(t, lateRates())
	admit := func(req string) map[string]any {
		t.Helper()
		rec := doReq(t, svc, "svc-token-test", "admit", map[string]any{
			"account_id": "acct-1", "request_id": req, "model": "qwen/qwen-4-35b-a3b-uncensored",
			"funding": "prepaid", "max_prompt_tokens_bound": 100, "max_output_tokens_bound": 100,
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("admit: %d %s", rec.Code, rec.Body.String())
		}
		var raw map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
			t.Fatal(err)
		}
		return raw
	}
	// routed_billing.late_admit.enabled is the single switch: off (the
	// default), no account is offline-eligible; the numbers still flow.
	raw := admit("snap-off")
	if _, ok := raw["offline_eligible"]; ok || raw["prepaid_available_credits"] != float64(800) {
		t.Fatalf("snapshot with late admit off: %v", raw)
	}
	// cmd/coordinator sets both from the same config value.
	svc.cfg.LateAdmit = config.RoutedLateAdmitConfig{Enabled: true, MaxCredits: 1_000}
	store.SetRoutedLateAdmitEnabled(true)
	raw = admit("snap-on")
	if raw["offline_eligible"] != true || raw["prepaid_available_credits"] != float64(600) {
		t.Fatalf("snapshot fields: %v", raw)
	}
	if _, ok := raw["key_remaining_credits"]; ok {
		t.Fatalf("key_remaining_credits must be omitted without a key budget: %v", raw)
	}
	// Offline admit v2: the version, the coordinator's late-admit cap and
	// its long-context tiers (an empty list when none, so the gateway can
	// tell "no tiers" from an older coordinator that sends nothing).
	if raw["offline_admit_version"] != float64(billing.RoutedOfflineAdmitVersion) || raw["late_admit_max_credits"] != float64(1_000) {
		t.Fatalf("v2 fields: %v", raw)
	}
	if tiers, ok := raw["long_context_prefill_tiers"].([]any); !ok || len(tiers) != 0 {
		t.Fatalf("tiers without config: %v", raw["long_context_prefill_tiers"])
	}
	store.SetLongContextPrefillTiers([]config.LongContextPrefillTier{{MinPromptTokens: 1_000, PromptMultiplierPPM: 2_000_000}})
	raw = admit("snap-tiers")
	tiers, _ := raw["long_context_prefill_tiers"].([]any)
	if len(tiers) != 1 {
		t.Fatalf("tiers: %v", raw["long_context_prefill_tiers"])
	}
	if tier, _ := tiers[0].(map[string]any); tier["min_prompt_tokens"] != float64(1_000) || tier["prompt_multiplier_ppm"] != float64(2_000_000) {
		t.Fatalf("tier: %v", tiers[0])
	}
	// Late admit off again: no v2 fields at all.
	svc.cfg.LateAdmit.Enabled = false
	raw = admit("snap-off-2")
	for _, k := range []string{"offline_admit_version", "late_admit_max_credits", "long_context_prefill_tiers", "unlimited_offline_units", "free_access_remaining_requests"} {
		if _, ok := raw[k]; ok {
			t.Fatalf("%s sent with late admit off: %v", k, raw)
		}
	}
}

// offline_class on the late-admit wire: zero-bound classes accept a bound
// of 0; an unknown class is a 400; a class the account was not covered by
// at the offline time is 409 late_admit_not_eligible.
func TestRoutedBillingServiceLateAdmitOfflineClassWire(t *testing.T) {
	svc, _ := newTestService(t, lateRates())
	svc.cfg.LateAdmit = config.RoutedLateAdmitConfig{Enabled: true, MaxCredits: 1_100}
	b := lateBody("acct-1", "late-class-1", svcLateHold, 0)
	b["offline_class"] = "bogus"
	if rec := doReq(t, svc, "svc-token-test", "late-admit", b); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown class: %d %s", rec.Code, rec.Body.String())
	}
	// A prepaid record still needs a positive bound.
	if rec := doReq(t, svc, "svc-token-test", "late-admit", lateBody("acct-1", "late-class-2", svcLateHold, 0)); rec.Code != http.StatusBadRequest {
		t.Fatalf("prepaid zero bound: %d %s", rec.Code, rec.Body.String())
	}
	// acct-1 has no Unlimited Plan: the Unlimited class is not eligible.
	b = lateBody("acct-1", "late-class-3", svcLateHold, 0)
	b["offline_class"] = billing.RoutedOfflineClassUnlimited
	rec := doReq(t, svc, "svc-token-test", "late-admit", b)
	if rec.Code != http.StatusConflict || errCode(t, rec.Body.Bytes()) != "late_admit_not_eligible" {
		t.Fatalf("unlimited class without a plan: %d %s", rec.Code, rec.Body.String())
	}
}

// fixedErrStore answers every late admit with err.
type fixedErrStore struct {
	*billing.Store
	err error
}

func (f fixedErrStore) LateAdmitRoutedHold(context.Context, billing.RoutedLateAdmission) (billing.RoutedHold, error) {
	return billing.RoutedHold{}, f.err
}

func TestRoutedBillingServiceLateAdmitRefusalCodes(t *testing.T) {
	svc, store := newTestService(t, lateRates())
	svc.cfg.LateAdmit = config.RoutedLateAdmitConfig{Enabled: true, MaxCredits: 1_000}
	// A second offline hold id for a request with an open offline hold:
	// 409 routed_request_open_hold naming the open hold.
	if rec := doReq(t, svc, "svc-token-test", "late-admit", lateBody("acct-1", "open-1", svcLateHold, 100)); rec.Code != http.StatusOK {
		t.Fatalf("first late admit: %d %s", rec.Code, rec.Body.String())
	}
	rec := doReq(t, svc, "svc-token-test", "late-admit", lateBody("acct-1", "open-1", strings.Replace(svcLateHold, "00", "99", 1), 100))
	var body struct {
		HoldID string `json:"hold_id"`
	}
	if rec.Code != http.StatusConflict || errCode(t, rec.Body.Bytes()) != "routed_request_open_hold" ||
		json.Unmarshal(rec.Body.Bytes(), &body) != nil || body.HoldID != svcLateHold {
		t.Fatalf("open hold: %d %s", rec.Code, rec.Body.String())
	}
	// Unlimited-covered request: 409 late_admit_not_eligible.
	svc.store = fixedErrStore{store, billing.ErrRoutedLateAdmitNotEligible}
	rec = doReq(t, svc, "svc-token-test", "late-admit", lateBody("acct-1", "ul-1", strings.Replace(svcLateHold, "00", "88", 1), 100))
	if rec.Code != http.StatusConflict || errCode(t, rec.Body.Bytes()) != "late_admit_not_eligible" {
		t.Fatalf("not eligible: %d %s", rec.Code, rec.Body.String())
	}
	// routed_request_open_hold is never sent without a hold id: 503 instead.
	for _, bad := range []error{billing.ErrRoutedRequestOpenHold, &billing.RoutedOpenHoldError{}} {
		svc.store = fixedErrStore{store, bad}
		rec = doReq(t, svc, "svc-token-test", "late-admit", lateBody("acct-1", "oh-1", strings.Replace(svcLateHold, "00", "77", 1), 100))
		if rec.Code != http.StatusServiceUnavailable || errCode(t, rec.Body.Bytes()) != "routed_billing_unavailable" {
			t.Fatalf("open hold without id (%v): %d %s", bad, rec.Code, rec.Body.String())
		}
	}
}

func TestRoutedBillingServiceLateAdmit(t *testing.T) {
	svc, _ := newTestService(t, lateRates())

	// Off by default -> 404 late_admit_disabled.
	rec := doReq(t, svc, "svc-token-test", "late-admit", lateBody("acct-1", "late-1", svcLateHold, 400))
	if rec.Code != http.StatusNotFound || errCode(t, rec.Body.Bytes()) != "late_admit_disabled" {
		t.Fatalf("disabled: %d %s", rec.Code, rec.Body.String())
	}
	// Same auth as admit.
	if rec := doReq(t, svc, "", "late-admit", lateBody("acct-1", "late-1", svcLateHold, 400)); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated: %d", rec.Code)
	}

	svc.cfg.LateAdmit = config.RoutedLateAdmitConfig{Enabled: true, MaxCredits: 1_100}

	for name, mut := range map[string]func(map[string]any){
		"missing hold":    func(b map[string]any) { delete(b, "hold_id") },
		"missing bound":   func(b map[string]any) { delete(b, "offline_bound_credits") },
		"negative bound":  func(b map[string]any) { b["offline_bound_credits"] = -1 },
		"missing time":    func(b map[string]any) { delete(b, "offline_admitted_at") },
		"bad time":        func(b map[string]any) { b["offline_admitted_at"] = "2026-12-06 14:30" },
		"unknown field":   func(b map[string]any) { b["surprise"] = 1 },
		"bad hold shape":  func(b map[string]any) { b["hold_id"] = "rh_short" },
		"allowance lane":  func(b map[string]any) { b["funding"] = "allowance" },
		"unpriced model":  func(b map[string]any) { b["model"] = "unknown/model" },
		"missing account": func(b map[string]any) { delete(b, "account_id") },
	} {
		b := lateBody("acct-1", "late-1", svcLateHold, 400)
		mut(b)
		if rec := doReq(t, svc, "svc-token-test", "late-admit", b); rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: want 400, got %d %s", name, rec.Code, rec.Body.String())
		}
	}

	rec = doReq(t, svc, "svc-token-test", "late-admit", lateBody("acct-nobody", "late-x", svcLateHold, 400))
	if rec.Code != http.StatusNotFound || errCode(t, rec.Body.Bytes()) != "account_not_found" {
		t.Fatalf("unknown account: %d %s", rec.Code, rec.Body.String())
	}

	// acct-1 holds 1000 credits; the offline bound 5000 is capped at 1100.
	rec = doReq(t, svc, "svc-token-test", "late-admit", lateBody("acct-1", "late-1", svcLateHold, 5_000))
	if rec.Code != http.StatusOK {
		t.Fatalf("late admit: %d %s", rec.Code, rec.Body.String())
	}
	var got admitResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.HoldID != svcLateHold || !got.Offline || got.BoundCredits != 1_100 || got.Funding != "prepaid" || got.Day != "2026-12-06" || got.OfflineEligible {
		t.Fatalf("late admit response: %+v", got)
	}
	// Idempotent repeat: 200, same shape.
	rec = doReq(t, svc, "svc-token-test", "late-admit", lateBody("acct-1", "late-1", svcLateHold, 5_000))
	var again admitResponse
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &again) != nil || again != got {
		t.Fatalf("repeat: %d %s", rec.Code, rec.Body.String())
	}
	// Same hold id, another request -> 409 routed_hold_conflict.
	rec = doReq(t, svc, "svc-token-test", "late-admit", lateBody("acct-1", "late-2", svcLateHold, 100))
	if rec.Code != http.StatusConflict || errCode(t, rec.Body.Bytes()) != "routed_hold_conflict" {
		t.Fatalf("conflict: %d %s", rec.Code, rec.Body.String())
	}

	// Close past the balance reports the overdraft.
	cls := mustClose(t, svc, svcLateHold, 600, 500, "", "", "", 0)
	if cls.GrossCredits != 1_100 || cls.OverdraftCredits != 100 {
		t.Fatalf("close: %+v", cls)
	}
	// The request is settled: a late admit under another hold id -> 409.
	rec = doReq(t, svc, "svc-token-test", "late-admit", lateBody("acct-1", "late-1", strings.Replace(svcLateHold, "00", "99", 1), 100))
	if rec.Code != http.StatusConflict || errCode(t, rec.Body.Bytes()) != "routed_request_already_settled" {
		t.Fatalf("already settled: %d %s", rec.Code, rec.Body.String())
	}
}
