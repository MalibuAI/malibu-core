package router

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
)

func wantModelsOnboarding() map[string]string {
	return map[string]string{
		"skill_url":            "https://get.malibu.tech/skill.md",
		"llms_url":             "https://malibu.tech/llms.txt",
		"rate_card_url":        "https://api.malibu.tech/v1/rate-card",
		"plans_url":            "https://malibu.tech/plans",
		"wallet_challenge_url": "https://api.malibu.tech/v1/auth/wallet/challenge",
		"wallet_verify_url":    "https://api.malibu.tech/v1/auth/wallet/verify",
		"console_url":          "https://malibu.tech/console/",
	}
}

func assertModelsOnboardingPayload(t *testing.T, body []byte, wantModels []string) {
	t.Helper()
	var decoded struct {
		Object     string            `json:"object"`
		Data       []map[string]any  `json:"data"`
		Onboarding map[string]string `json:"onboarding"`
	}
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatalf("decode /v1/models JSON: %v\nbody=%s", err, string(body))
	}
	if decoded.Object != "list" {
		t.Fatalf("object=%q, want list", decoded.Object)
	}
	if !reflect.DeepEqual(decoded.Onboarding, wantModelsOnboarding()) {
		t.Fatalf("onboarding=%#v, want %#v", decoded.Onboarding, wantModelsOnboarding())
	}
	gotIDs := make(map[string]bool, len(decoded.Data))
	for _, entry := range decoded.Data {
		if id, _ := entry["id"].(string); id != "" {
			gotIDs[id] = true
		}
	}
	for _, want := range wantModels {
		if !gotIDs[want] {
			t.Fatalf("model %q missing from /v1/models data: %s", want, string(body))
		}
	}
}

func TestModelsPublicDiscoveryIncludesOnboarding(t *testing.T) {
	var upstreamModelsCalls int
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/v1/models":
			upstreamModelsCalls++
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{"object":"list","data":[{"id":"qwen3-coder","object":"model"}]}`), nil
		case "/internal/routing":
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{}`), nil
		default:
			t.Fatalf("unexpected upstream request %s", r.URL.Path)
			return nil, nil
		}
	})}
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.RouterBackend.Enabled = true
		cfg.RouterBackend.BaseURL = "https://router.example.invalid"
		cfg.RouterBackend.APIKey = "rk-test"
		cfg.RouterBackend.Models = []config.RouterBackendModelConfig{{
			ID: "deepseek-v4.1-flash",
		}}
	}, WithHTTPClient(client))

	// Unauthenticated GET /v1/models succeeds and advertises onboarding metadata + local/routed catalog.
	unauthReq := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	unauthRec := httptest.NewRecorder()
	h.ServeHTTP(unauthRec, unauthReq)
	if unauthRec.Code != http.StatusOK {
		t.Fatalf("unauth /v1/models status=%d body=%s", unauthRec.Code, unauthRec.Body.String())
	}
	assertModelsOnboardingPayload(t, unauthRec.Body.Bytes(), []string{"qwen3-coder", "deepseek-v4.1-flash"})
	varyJoined := strings.Join(unauthRec.Header().Values("Vary"), ", ")
	for _, wantVary := range []string{"Authorization", "X-Demo-Token", "X-Api-Key", poolSelectHeader} {
		if !strings.Contains(varyJoined, wantVary) {
			t.Fatalf("Vary header %q missing %q", varyJoined, wantVary)
		}
	}

	// Authenticated Bearer GET /v1/models also includes the exact onboarding block.
	apiKey := createAccountAndKey(t, store, cfg, "acct_models_onboarding_bearer")
	authRec := assertStatus(t, h, http.MethodGet, "/v1/models", apiKey, "", "1.2.3.4", http.StatusOK)
	assertModelsOnboardingPayload(t, authRec.Body.Bytes(), []string{"qwen3-coder", "deepseek-v4.1-flash"})

	// Demo session GET /v1/models includes the onboarding block as well.
	demoIssue := httptest.NewRequest(http.MethodPost, "/auth/demo-session", nil)
	demoIssue.Header.Set("X-Real-IP", "1.2.3.4")
	demoIssueRec := httptest.NewRecorder()
	h.ServeHTTP(demoIssueRec, demoIssue)
	if demoIssueRec.Code != http.StatusCreated {
		t.Fatalf("demo session status=%d body=%s", demoIssueRec.Code, demoIssueRec.Body.String())
	}
	var demoBody struct {
		DemoToken string `json:"demo_token"`
	}
	if err := json.Unmarshal(demoIssueRec.Body.Bytes(), &demoBody); err != nil {
		t.Fatalf("decode demo token: %v", err)
	}
	demoRec := assertStatus(t, h, http.MethodGet, "/v1/models", "", demoBody.DemoToken, "1.2.3.4", http.StatusOK)
	assertModelsOnboardingPayload(t, demoRec.Body.Bytes(), []string{"qwen3-coder"})

	if upstreamModelsCalls != 3 {
		t.Fatalf("upstream /v1/models hits=%d, want 3", upstreamModelsCalls)
	}
}

func TestModelsWalletSessionIncludesOnboardingAndPreservesSignatureEnforcement(t *testing.T) {
	h, store, _, cfg := newWalletSessionHarness(t, walletModelsClient())
	apiKey := createAccountAndKey(t, store, cfg, "acct_models_onboarding_wallet")
	walletClient := registerWalletSessionViaAPI(t, h, cfg, apiKey, "acct_models_onboarding_wallet", []string{"model-a"})

	signedReq := signedWalletRequest(t, walletClient, http.MethodGet, "/v1/models", "/v1/models", "11111111-1111-4111-8111-111111111111", nil)
	signedRec := httptest.NewRecorder()
	h.ServeHTTP(signedRec, signedReq)
	if signedRec.Code != http.StatusOK {
		t.Fatalf("signed wallet /v1/models status=%d body=%s", signedRec.Code, signedRec.Body.String())
	}
	assertModelsOnboardingPayload(t, signedRec.Body.Bytes(), []string{"model-a"})

	// Missing Bearer with wallet-session signature/timestamp headers stays strictly 401.
	for _, hdr := range []struct{ k, v string }{
		{"X-MacProvider-Session-Signature", "bogus"},
		{"X-MacProvider-Session-Timestamp", "1700000000"},
	} {
		req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
		req.Header.Set(hdr.k, hdr.v)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s without bearer status=%d, want 401 body=%s", hdr.k, rec.Code, rec.Body.String())
		}
		assertErrorCode(t, rec.Body.String(), "missing_bearer_token")
	}

	// Wallet-session Bearer with invalid or missing signature stays strictly 401.
	badSigReq := signedWalletRequest(t, walletClient, http.MethodGet, "/v1/models", "/v1/models", "22222222-2222-4222-8222-222222222222", nil)
	badSigReq.Header.Set("X-MacProvider-Session-Signature", "invalid-signature")
	badSigRec := httptest.NewRecorder()
	h.ServeHTTP(badSigRec, badSigReq)
	if badSigRec.Code != http.StatusUnauthorized {
		t.Fatalf("invalid wallet sig status=%d, want 401 body=%s", badSigRec.Code, badSigRec.Body.String())
	}
	assertErrorCode(t, badSigRec.Body.String(), "wallet_session_signature_invalid")

	noSigReq := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	noSigReq.Header.Set("Authorization", "Bearer "+walletClient.Bearer)
	noSigRec := httptest.NewRecorder()
	h.ServeHTTP(noSigRec, noSigReq)
	if noSigRec.Code != http.StatusBadRequest && noSigRec.Code != http.StatusUnauthorized {
		t.Fatalf("unsigned wallet bearer status=%d, want 400/401 body=%s", noSigRec.Code, noSigRec.Body.String())
	}
}

func TestModelsPreservesInvalidCredentialAndPoolSelectionEnforcement(t *testing.T) {
	const testPoolID = "aaaaaaaaaaaaaaaaaaaaaa"
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Features.TrustedPools.Enabled = true
		cfg.Features.TrustedPools.RejectionTimingFloorMS = 50
		cfg.Features.TrustedPools.AccountPools = map[string][]string{"acct_other": {testPoolID}}
	}, WithHTTPClient(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/internal/routing":
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{"pools":{"enabled":true,"routeable_pools":["`+testPoolID+`"]}}`), nil
		default:
			t.Fatalf("rejected /v1/models must not hit coordinator %s", r.URL.Path)
			return nil, nil
		}
	})}))

	// Invalid/empty/unsupported auth headers are still rejected strictly.
	for _, tc := range []struct {
		name string
		hdrs map[string]string
		code string
	}{
		{"invalid_bearer", map[string]string{"Authorization": "Bearer mp_invalid_secret"}, "invalid_api_key"},
		{"empty_authorization", map[string]string{"Authorization": ""}, "missing_bearer_token"},
		{"basic_auth", map[string]string{"Authorization": "Basic dXNlcjpwYXNz"}, "missing_bearer_token"},
		{"bare_x_api_key", map[string]string{"X-Api-Key": "mp_some_key"}, "missing_bearer_token"},
		{"bad_demo_token", map[string]string{"X-Demo-Token": "forged"}, "invalid_demo_token"},
		{"pool_select_without_auth", map[string]string{poolSelectHeader: testPoolID}, "missing_bearer_token"},
		{"empty_pool_select_without_auth", map[string]string{poolSelectHeader: ""}, "missing_bearer_token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
			req.Header.Set("X-Real-IP", "1.2.3.4")
			for k, v := range tc.hdrs {
				req.Header.Set(k, v)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("status=%d, want 401 body=%s", rec.Code, rec.Body.String())
			}
			assertErrorCode(t, rec.Body.String(), tc.code)
		})
	}

	// Authorized API key with unauthorized pool selector hits SPEC-006-R018 pool_unavailable + timing floor.
	apiKey := createAccountAndKey(t, store, cfg, "acct_models_pool_denied")
	poolReq := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	poolReq.Header.Set("Authorization", "Bearer "+apiKey)
	poolReq.Header.Set(poolSelectHeader, testPoolID)
	start := time.Now()
	poolRec := httptest.NewRecorder()
	h.ServeHTTP(poolRec, poolReq)
	elapsed := time.Since(start)
	if poolRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("unauthorized pool status=%d, want 503 body=%s", poolRec.Code, poolRec.Body.String())
	}
	assertErrorCode(t, poolRec.Body.String(), "pool_unavailable")
	if elapsed+5*time.Millisecond < 50*time.Millisecond {
		t.Fatalf("pool rejection elapsed=%s below 50ms timing floor", elapsed)
	}
}
