package routedbilling

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

func TestRoutedBillingFreeAccessRateCardResolution(t *testing.T) {
	rates := map[string]config.RateCardEntry{
		"default": {
			PromptCreditsPerMtok:     500_000,
			CompletionCreditsPerMtok: 1_000_000,
		},
		"deepseek/deepseek-v4.1-flash-1214": {
			PromptCreditsPerMtok:     75_000,
			CompletionCreditsPerMtok: 300_000,
		},
		"deepseek/deepseek-v4.1-flash": {
			PromptCreditsPerMtok:     50_000,
			CompletionCreditsPerMtok: 200_000,
		},
	}
	svc, store := newTestService(t, rates)
	store.SetFreeAccessConfig(config.FreeAccessConfig{
		Enabled: true,
		Models: []config.FreeAccessModelConfig{
			{
				Model:               "deepseek-v4.1-flash-1214-free",
				MinTier:             config.FreeAccessTierTestDrive,
				GlobalDailyRequests: 1000,
			},
			{
				Model:               "deepseek-v4.1-flash-1017-free",
				PaidModel:           "deepseek-v4.1-flash",
				MinTier:             config.FreeAccessTierTestDrive,
				GlobalDailyRequests: 1000,
			},
		},
	})

	// 1. Free model resolves via stripped "-free" base against namespaced rate-card key.
	rec := doReq(t, svc, "svc-token-test", "admit", admitRequest{
		AccountID:            "acct-1",
		RequestID:            "req-free-1214",
		Model:                "deepseek-v4.1-flash-1214-free",
		Funding:              "auto",
		MaxPromptTokensBound: 1000,
		MaxOutputTokensBound: 1000,
		FreeAccess:           true,
		AccountVerified:      true,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("admit deepseek-v4.1-flash-1214-free got %d body=%s", rec.Code, rec.Body.String())
	}
	var resp admitResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if !resp.FreeAccessApplied || resp.BoundCredits != 0 {
		t.Fatalf("expected free zero-bound hold, got %+v", resp)
	}

	// 2. Free model resolves via configured paid_model against namespaced rate-card key.
	rec = doReq(t, svc, "svc-token-test", "admit", admitRequest{
		AccountID:            "acct-1",
		RequestID:            "req-free-1017",
		Model:                "deepseek-v4.1-flash-1017-free",
		Funding:              "auto",
		MaxPromptTokensBound: 1000,
		MaxOutputTokensBound: 1000,
		FreeAccess:           true,
		AccountVerified:      true,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("admit deepseek-v4.1-flash-1017-free got %d body=%s", rec.Code, rec.Body.String())
	}
	resp = admitResponse{}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if !resp.FreeAccessApplied || resp.BoundCredits != 0 {
		t.Fatalf("expected free zero-bound hold, got %+v", resp)
	}

	// 3. Unpriced non-free model still fails closed with 400 routed_model_unpriced.
	rec = doReq(t, svc, "svc-token-test", "admit", admitRequest{
		AccountID:            "acct-1",
		RequestID:            "req-nonfree-unpriced",
		Model:                "unknown/model",
		Funding:              "prepaid",
		MaxPromptTokensBound: 1000,
		MaxOutputTokensBound: 1000,
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 routed_model_unpriced, got %d body=%s", rec.Code, rec.Body.String())
	}
	var errResp struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &errResp); err != nil {
		t.Fatalf("decode error response: %v", err)
	}
	if errResp.Error.Code != "routed_model_unpriced" {
		t.Fatalf("error code = %q, want routed_model_unpriced", errResp.Error.Code)
	}

	// 4. Unconfigured -free spelling (even of a priced model) still fails closed with 400 routed_model_unpriced.
	rec = doReq(t, svc, "svc-token-test", "admit", admitRequest{
		AccountID:            "acct-1",
		RequestID:            "req-free-unconfigured",
		Model:                "deepseek-v4.1-flash-free",
		Funding:              "auto",
		MaxPromptTokensBound: 1000,
		MaxOutputTokensBound: 1000,
		FreeAccess:           true,
		AccountVerified:      true,
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for unconfigured free model, got %d body=%s", rec.Code, rec.Body.String())
	}

	// 5. Configured free model with free_access=false still fails closed with 400 routed_model_unpriced.
	rec = doReq(t, svc, "svc-token-test", "admit", admitRequest{
		AccountID:            "acct-1",
		RequestID:            "req-free-flag-false",
		Model:                "deepseek-v4.1-flash-1214-free",
		Funding:              "prepaid",
		MaxPromptTokensBound: 1000,
		MaxOutputTokensBound: 1000,
		FreeAccess:           false,
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for free model with free_access=false, got %d body=%s", rec.Code, rec.Body.String())
	}

	// 6. Configured free model with free_access=true but ineligible caller (no
	// verified identity or paid plan) must be refused and never billed at the paid rate.
	rec = doReq(t, svc, "svc-token-test", "admit", admitRequest{
		HoldID:               "rh_free_ineligible_0001",
		AccountID:            "acct-1",
		RequestID:            "req-free-ineligible",
		Model:                "deepseek-v4.1-flash-1017-free",
		Funding:              "auto",
		MaxPromptTokensBound: 1000,
		MaxOutputTokensBound: 1000,
		FreeAccess:           true,
		AccountVerified:      false,
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for ineligible free_access caller, got %d body=%s", rec.Code, rec.Body.String())
	}
	if _, found, err := store.LookupRoutedHold(t.Context(), "rh_free_ineligible_0001"); err != nil || found {
		t.Fatalf("expected no hold for ineligible free_access caller, found=%v err=%v", found, err)
	}
	bal, err := store.PrepaidBalanceFor(t.Context(), "acct-1")
	if err != nil {
		t.Fatalf("PrepaidBalanceFor: %v", err)
	}
	if bal.PaidCredits != 1000 || bal.SpentCredits != 0 || bal.HeldCredits != 0 {
		t.Fatalf("ineligible free_access request mutated balance: %+v", bal)
	}
}
