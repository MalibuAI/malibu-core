package router

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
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

func assertModelsResponseCacheAndVaryHeaders(t *testing.T, h http.Header) {
	t.Helper()
	if got := h.Values("Cache-Control"); len(got) != 1 || got[0] != "no-store" {
		t.Fatalf("Cache-Control=%v, want [no-store]", got)
	}
	if got := h.Get("Pragma"); got != "no-cache" {
		t.Fatalf("Pragma=%q, want no-cache", got)
	}
	if got := h.Get("Expires"); got != "0" {
		t.Fatalf("Expires=%q, want 0", got)
	}
	varyJoined := strings.Join(h.Values("Vary"), ", ")
	for _, want := range []string{
		"Origin",
		"Authorization",
		"X-Demo-Token",
		"X-Api-Key",
		poolSelectHeader,
		"X-MacProvider-Session-Signature",
		"X-MacProvider-Session-Timestamp",
		"Cookie",
	} {
		if !strings.Contains(varyJoined, want) {
			t.Fatalf("Vary %q missing %q", varyJoined, want)
		}
	}
}

func TestModelsPublicDiscoveryIncludesOnboardingAndHeaders(t *testing.T) {
	var upstreamModelsCalls int
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/v1/models":
			upstreamModelsCalls++
			hdr := http.Header{
				"Content-Type":                {"application/json"},
				"Cache-Control":               {"public, max-age=3600"},
				"ETag":                        {`"upstream-stale-etag"`},
				"Last-Modified":               {"Wed, 01 Jan 2025 00:00:00 GMT"},
				"Set-Cookie":                  {"upstream_cookie=bad"},
				"Access-Control-Allow-Origin": {"https://evil.example"},
			}
			// Return omitted "object" field to verify sanitizeModelsResponse defaults "object":"list".
			return responseWithBody(http.StatusOK, hdr, `{"data":[{"id":"qwen3-coder","object":"model"}]}`), nil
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

	// Unauthenticated GET /v1/models succeeds, advertises onboarding + local/routed catalog,
	// strips upstream cache/ETag/CORS/cookie headers, and sets no-store + complete Vary.
	unauthReq := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	unauthRec := httptest.NewRecorder()
	h.ServeHTTP(unauthRec, unauthReq)
	if unauthRec.Code != http.StatusOK {
		t.Fatalf("unauth /v1/models status=%d body=%s", unauthRec.Code, unauthRec.Body.String())
	}
	assertModelsOnboardingPayload(t, unauthRec.Body.Bytes(), []string{"qwen3-coder", "deepseek-v4.1-flash"})
	assertModelsResponseCacheAndVaryHeaders(t, unauthRec.Header())
	for _, forbidden := range []string{"ETag", "Last-Modified", "Set-Cookie", "Access-Control-Allow-Origin"} {
		if got := unauthRec.Header().Get(forbidden); got != "" {
			t.Fatalf("upstream header %s leaked: %q", forbidden, got)
		}
	}

	// Authenticated Bearer GET /v1/models also includes the exact onboarding block.
	apiKey := createAccountAndKey(t, store, cfg, "acct_models_onboarding_bearer")
	authRec := assertStatus(t, h, http.MethodGet, "/v1/models", apiKey, "", "1.2.3.4", http.StatusOK)
	assertModelsOnboardingPayload(t, authRec.Body.Bytes(), []string{"qwen3-coder", "deepseek-v4.1-flash"})
	assertModelsResponseCacheAndVaryHeaders(t, authRec.Header())

	// Demo session GET /v1/models includes onboarding and omits routed-only models.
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
	if strings.Contains(demoRec.Body.String(), "deepseek-v4.1-flash") {
		t.Fatalf("demo /v1/models exposed routed-only model: %s", demoRec.Body.String())
	}
	assertModelsResponseCacheAndVaryHeaders(t, demoRec.Header())

	if upstreamModelsCalls != 3 {
		t.Fatalf("upstream /v1/models hits=%d, want 3", upstreamModelsCalls)
	}
}

func TestModelsPublicDiscoveryCachesCoalescesAndRateLimits(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	var modelsCalls atomic.Int32
	var routingCalls atomic.Int32
	releaseFetch := make(chan struct{})
	inFlightEntered := make(chan struct{})
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/v1/models":
			if modelsCalls.Add(1) == 1 {
				close(inFlightEntered)
				<-releaseFetch
			}
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{"object":"list","data":[{"id":"qwen3-coder","object":"model"}]}`), nil
		case "/internal/routing":
			routingCalls.Add(1)
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{}`), nil
		default:
			return responseWithBody(http.StatusNotFound, nil, `{}`), nil
		}
	})}
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
	}, WithHTTPClient(client), WithNow(func() time.Time { return now }))

	// Concurrent unauthenticated callers coalesce onto a single upstream coordinator fetch.
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
			req.Header.Set("X-Real-IP", "198.51.100.10")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Errorf("concurrent public /v1/models status=%d body=%s", rec.Code, rec.Body.String())
			}
			assertModelsOnboardingPayload(t, rec.Body.Bytes(), []string{"qwen3-coder"})
		}()
	}
	<-inFlightEntered
	close(releaseFetch)
	wg.Wait()
	if modelsCalls.Load() != 1 {
		t.Fatalf("concurrent public /v1/models made %d upstream calls, want 1", modelsCalls.Load())
	}

	// Authenticated caller still executes live fetch without hitting public cache.
	apiKey := createAccountAndKey(t, store, cfg, "acct_models_cache_bypass")
	authRec := assertStatus(t, h, http.MethodGet, "/v1/models", apiKey, "", "198.51.100.10", http.StatusOK)
	if authRec.Code != http.StatusOK || modelsCalls.Load() != 2 {
		t.Fatalf("authenticated caller calls=%d status=%d, want 2/200", modelsCalls.Load(), authRec.Code)
	}

	// Advancing clock past 5s expires public cache cleanly.
	now = now.Add(publicModelsCacheTTL + time.Second)
	rec := assertStatus(t, h, http.MethodGet, "/v1/models", "", "", "198.51.100.10", http.StatusOK)
	if rec.Code != http.StatusOK || modelsCalls.Load() != 3 {
		t.Fatalf("after TTL expiry calls=%d status=%d, want 3/200", modelsCalls.Load(), rec.Code)
	}

	// Per-IP rate limit triggers 429 rate_limited + Retry-After + Vary/no-store.
	now = now.Add(time.Minute)
	ip := "203.0.113.77"
	for i := 0; i < publicStatsRPM; i++ {
		okRec := assertStatus(t, h, http.MethodGet, "/v1/models", "", "", ip, http.StatusOK)
		assertModelsResponseCacheAndVaryHeaders(t, okRec.Header())
	}
	limitedRec := assertStatus(t, h, http.MethodGet, "/v1/models", "", "", ip, http.StatusTooManyRequests)
	assertErrorCode(t, limitedRec.Body.String(), "rate_limited")
	if limitedRec.Header().Get("Retry-After") == "" {
		t.Fatal("rate-limited /v1/models missing Retry-After")
	}
	assertModelsResponseCacheAndVaryHeaders(t, limitedRec.Header())
}

func TestModelsWalletSessionOnboardingDisclosureReplayAndAudit(t *testing.T) {
	const testPoolID = "aaaaaaaaaaaaaaaaaaaaaa"
	h, store, dbPath, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Public.BaseURL = "https://api.malibu.test"
		cfg.Auth.WalletSessions.Enabled = true
		cfg.Auth.WalletSessions.BearerHashKeys = map[string]string{"k1": strings.Repeat("b", 32)}
		cfg.Auth.WalletSessions.CurrentBearerHashKeyID = "k1"
		cfg.Auth.WalletSessions.WalletFingerprintSecret = strings.Repeat("f", 32)
		cfg.Auth.WalletSessions.MetadataRequestsPerMinute = 100
		cfg.Features.PrivacyClass.Enabled = true
	}, WithHTTPClient(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/poolz"):
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{
				"pool":[
					{"model_id":"model-a","state":"ready","slots_free":1,"slots_total":1,"max_context_tokens":4096,"auth_state":"bearer_validated"},
					{"model_id":"secret-hidden-model","state":"ready","slots_free":1,"slots_total":1,"max_context_tokens":4096,"auth_state":"bearer_validated"}
				]
			}`), nil
		case strings.HasSuffix(r.URL.Path, "/v1/models"):
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{
				"object":"list",
				"data":[
					{"id":"model-a","object":"model","hash_verified":true},
					{"id":"secret-hidden-model","object":"model","hash_verified":false}
				]
			}`), nil
		case strings.HasSuffix(r.URL.Path, "/internal/routing"):
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{
				"tier2":{"phase":1,"model_hash":{"active":true,"state":"partial"}},
				"privacy":{"enabled":true,"models":{"model-a":{"standard":1},"secret-hidden-model":{"constrained":2}}}
			}`), nil
		default:
			return responseWithBody(http.StatusNotFound, nil, `{}`), nil
		}
	})}), WithNow(fixedNow))

	apiKey := createAccountAndKey(t, store, cfg, "acct_models_onboarding_wallet")
	walletClient := registerWalletSessionViaAPI(t, h, cfg, apiKey, "acct_models_onboarding_wallet", []string{"model-a"})

	// Pool-selected wallet session fails 503 pool_unavailable WITHOUT consuming replay slot.
	poolReqID := "33333333-3333-4333-8333-333333333333"
	poolReq := signedWalletRequest(t, walletClient, http.MethodGet, "/v1/models", "/v1/models", poolReqID, nil)
	poolReq.Header.Add(poolSelectHeader, "")
	poolReq.Header.Add(poolSelectHeader, testPoolID)
	poolRec := httptest.NewRecorder()
	h.ServeHTTP(poolRec, poolReq)
	if poolRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("wallet multi-header pool status=%d, want 503 body=%s", poolRec.Code, poolRec.Body.String())
	}
	assertErrorCode(t, poolRec.Body.String(), "pool_unavailable")
	assertModelsResponseCacheAndVaryHeaders(t, poolRec.Header())

	// Same signed request ID without pool selector still succeeds AND hides secret-hidden-model from tier1_disclosure!
	signedReq := signedWalletRequest(t, walletClient, http.MethodGet, "/v1/models", "/v1/models", poolReqID, nil)
	signedReq.Header.Set("X-MacProvider-Internal-Conv", "conv:wallet-probe")
	signedRec := httptest.NewRecorder()
	h.ServeHTTP(signedRec, signedReq)
	if signedRec.Code != http.StatusOK {
		t.Fatalf("reused request_id wallet /v1/models status=%d body=%s", signedRec.Code, signedRec.Body.String())
	}
	assertModelsOnboardingPayload(t, signedRec.Body.Bytes(), []string{"model-a"})
	if strings.Contains(signedRec.Body.String(), "secret-hidden-model") {
		t.Fatalf("wallet session /v1/models leaked disallowed model into body/tier1_disclosure: %s", signedRec.Body.String())
	}
	var walletDecoded struct {
		Tier1Disclosure tier1Disclosure `json:"tier1_disclosure"`
	}
	if err := json.Unmarshal(signedRec.Body.Bytes(), &walletDecoded); err != nil {
		t.Fatalf("decode wallet response: %v", err)
	}
	if walletDecoded.Tier1Disclosure.Tier2 == nil || walletDecoded.Tier1Disclosure.Tier2.ModelHash.State != "all" {
		t.Fatalf("wallet tier1_disclosure.tier2 reflects unfiltered models instead of allowlisted model-a: %+v", walletDecoded.Tier1Disclosure.Tier2)
	}
	if got := countAuditEvents(t, dbPath, "internal_header_injection_stripped"); got != 1 {
		t.Fatalf("wallet session internal-header audit count = %d, want 1", got)
	}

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
		assertModelsResponseCacheAndVaryHeaders(t, rec.Header())
	}

	// Wallet-session Bearer with invalid or missing signature (even with valid X-Request-ID) stays 401.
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
	noSigReq.Header.Set("X-Request-ID", "44444444-4444-4444-8444-444444444444")
	noSigRec := httptest.NewRecorder()
	h.ServeHTTP(noSigRec, noSigReq)
	if noSigRec.Code != http.StatusUnauthorized {
		t.Fatalf("unsigned wallet bearer with valid request id status=%d, want 401 body=%s", noSigRec.Code, noSigRec.Body.String())
	}
}

func TestModelsPreservesCredentialAmbiguityPoolMultiHeadersAndRevokedAudit(t *testing.T) {
	const (
		testPoolID = "aaaaaaaaaaaaaaaaaaaaaa"
		poolBID    = "bbbbbbbbbbbbbbbbbbbbbb"
	)
	h, store, dbPath, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Features.TrustedPools.Enabled = true
		cfg.Features.TrustedPools.RejectionTimingFloorMS = 50
		cfg.Features.TrustedPools.AccountPools = map[string][]string{"acct_pool_owner": {testPoolID}}
	}, WithHTTPClient(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/internal/routing":
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{"pools":{"enabled":true,"routeable_pools":["`+testPoolID+`"]}}`), nil
		default:
			t.Fatalf("rejected /v1/models must not hit coordinator %s", r.URL.Path)
			return nil, nil
		}
	})}))

	// Invalid/empty/unsupported auth headers are rejected strictly with no-store + Vary.
	for _, tc := range []struct {
		name   string
		hdrs   []struct{ k, v string }
		status int
		code   string
	}{
		{"invalid_bearer", []struct{ k, v string }{{"Authorization", "Bearer mp_invalid_secret"}}, http.StatusUnauthorized, "invalid_api_key"},
		{"empty_authorization", []struct{ k, v string }{{"Authorization", ""}}, http.StatusUnauthorized, "missing_bearer_token"},
		{"blank_bearer", []struct{ k, v string }{{"Authorization", "Bearer   "}}, http.StatusUnauthorized, "missing_bearer_token"},
		{"blank_demo_token", []struct{ k, v string }{{"X-Demo-Token", "   "}}, http.StatusUnauthorized, "missing_bearer_token"},
		{"basic_auth", []struct{ k, v string }{{"Authorization", "Basic dXNlcjpwYXNz"}}, http.StatusUnauthorized, "missing_bearer_token"},
		{"bare_x_api_key", []struct{ k, v string }{{"X-Api-Key", "mp_some_key"}}, http.StatusUnauthorized, "missing_bearer_token"},
		{"bad_demo_token", []struct{ k, v string }{{"X-Demo-Token", "forged"}}, http.StatusUnauthorized, "invalid_demo_token"},
		{"pool_select_without_auth", []struct{ k, v string }{{poolSelectHeader, testPoolID}}, http.StatusUnauthorized, "missing_bearer_token"},
		{"empty_pool_select_without_auth", []struct{ k, v string }{{poolSelectHeader, ""}}, http.StatusUnauthorized, "missing_bearer_token"},
		{"blank_bearer_with_bad_demo_runs_demo", []struct{ k, v string }{{"Authorization", "Bearer   "}, {"X-Demo-Token", "forged"}}, http.StatusUnauthorized, "invalid_demo_token"},
		{"basic_auth_plus_demo", []struct{ k, v string }{{"Authorization", "Basic dXNlcjpwYXNz"}, {"X-Demo-Token", "forged"}}, http.StatusBadRequest, "ambiguous_credentials"},
		{"bearer_plus_x_api_key", []struct{ k, v string }{{"Authorization", "Bearer mp_foo"}, {"X-Api-Key", "mp_bar"}}, http.StatusBadRequest, "ambiguous_credentials"},
		{"duplicate_auth_empty_first", []struct{ k, v string }{{"Authorization", ""}, {"Authorization", "Bearer mp_foo"}}, http.StatusBadRequest, "ambiguous_credentials"},
		{"duplicate_demo_tokens", []struct{ k, v string }{{"X-Demo-Token", "a"}, {"X-Demo-Token", "b"}}, http.StatusBadRequest, "ambiguous_credentials"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
			req.Header.Set("X-Real-IP", "1.2.3.4")
			for _, h := range tc.hdrs {
				req.Header.Add(h.k, h.v)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.status {
				t.Fatalf("status=%d, want %d body=%s", rec.Code, tc.status, rec.Body.String())
			}
			assertErrorCode(t, rec.Body.String(), tc.code)
			assertModelsResponseCacheAndVaryHeaders(t, rec.Header())
		})
	}

	// Revoked API key + internal header must not write audit_events.
	revokedKey := createAccountAndKey(t, store, cfg, "acct_models_revoked")
	keys, err := store.ListAPIKeys(t.Context(), "acct_models_revoked")
	if err != nil || len(keys) == 0 {
		t.Fatalf("list keys: err=%v len=%d", err, len(keys))
	}
	if err := store.RevokeAPIKey(t.Context(), keys[0].KeyID, "test", "req_revoke_models"); err != nil {
		t.Fatalf("revoke key: %v", err)
	}
	revokedReq := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	revokedReq.Header.Set("Authorization", "Bearer "+revokedKey)
	revokedReq.Header.Set("X-MacProvider-Internal-Conv", "conv:revoked")
	revokedRec := httptest.NewRecorder()
	h.ServeHTTP(revokedRec, revokedReq)
	if revokedRec.Code != http.StatusForbidden {
		t.Fatalf("revoked key status=%d, want 403 body=%s", revokedRec.Code, revokedRec.Body.String())
	}
	if got := countAuditEvents(t, dbPath, "internal_header_injection_stripped"); got != 0 {
		t.Fatalf("revoked key wrote audit_events=%d, want 0", got)
	}

	// Multi-header X-MacProvider-Pool-Select with blank first header cannot bypass pool validation.
	apiKey := createAccountAndKey(t, store, cfg, "acct_models_pool_denied")
	poolReq := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	poolReq.Header.Set("Authorization", "Bearer "+apiKey)
	poolReq.Header.Add(poolSelectHeader, "   ")
	poolReq.Header.Add(poolSelectHeader, testPoolID)
	start := time.Now()
	poolRec := httptest.NewRecorder()
	h.ServeHTTP(poolRec, poolReq)
	elapsed := time.Since(start)
	if poolRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("unauthorized multi-header pool status=%d, want 503 body=%s", poolRec.Code, poolRec.Body.String())
	}
	assertErrorCode(t, poolRec.Body.String(), "pool_unavailable")
	if elapsed+5*time.Millisecond < 50*time.Millisecond {
		t.Fatalf("pool rejection elapsed=%s below 50ms timing floor", elapsed)
	}

	// Conflicting pool selectors fail with 400 pool_selection_invalid.
	conflictReq := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	conflictReq.Header.Set("Authorization", "Bearer "+apiKey)
	conflictReq.Header.Add(poolSelectHeader, "")
	conflictReq.Header.Add(poolSelectHeader, testPoolID)
	conflictReq.Header.Add(poolSelectHeader, poolBID)
	conflictRec := httptest.NewRecorder()
	h.ServeHTTP(conflictRec, conflictReq)
	if conflictRec.Code != http.StatusBadRequest {
		t.Fatalf("conflicting pool status=%d, want 400 body=%s", conflictRec.Code, conflictRec.Body.String())
	}
	assertErrorCode(t, conflictRec.Body.String(), "pool_selection_invalid")

	// Method not allowed also emits Vary and Cache-Control: no-store.
	postReq := httptest.NewRequest(http.MethodPost, "/v1/models", nil)
	postRec := httptest.NewRecorder()
	h.ServeHTTP(postRec, postReq)
	if postRec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /v1/models status=%d, want 405", postRec.Code)
	}
	assertModelsResponseCacheAndVaryHeaders(t, postRec.Header())
}

func TestModelsRejectsOversizedUpstreamBody(t *testing.T) {
	oversized := `{"object":"list","data":[{"id":"m1","description":"` + strings.Repeat("a", maxModelsUpstreamBytes+64) + `"}]}`
	h, _, _, _ := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
	}, WithHTTPClient(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, oversized), nil
	})}))

	rec := assertStatus(t, h, http.MethodGet, "/v1/models", "", "", "1.2.3.4", http.StatusBadGateway)
	assertErrorCode(t, rec.Body.String(), "coordinator_models_error")
	assertModelsResponseCacheAndVaryHeaders(t, rec.Header())
}

func TestModelsPublicFlightDecoupledFromLeaderCancelAndAuditGuards(t *testing.T) {
	release := make(chan struct{})
	entered := make(chan struct{})
	var upstreamCalls atomic.Int32
	h, store, dbPath, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
	}, WithHTTPClient(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/v1/models":
			if upstreamCalls.Add(1) == 1 {
				close(entered)
				<-release
			}
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{"object":"list","data":[{"id":"qwen3-coder","object":"model"}]}`), nil
		case "/internal/routing":
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{}`), nil
		default:
			return responseWithBody(http.StatusNotFound, nil, `{}`), nil
		}
	})}))

	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	leaderDone := make(chan struct{})
	go func() {
		defer close(leaderDone)
		req := httptest.NewRequest(http.MethodGet, "/v1/models", nil).WithContext(leaderCtx)
		req.Header.Set("X-Real-IP", "198.51.100.11")
		h.ServeHTTP(httptest.NewRecorder(), req)
	}()
	<-entered

	// Cancel leader client mid-flight while a follower waits; follower must still succeed cleanly
	// and populate the 5s public cache via a single upstream call.
	cancelLeader()
	followerDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
		req.Header.Set("X-Real-IP", "198.51.100.12")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		followerDone <- rec
	}()
	close(release)
	<-leaderDone
	followerRec := <-followerDone
	if followerRec.Code != http.StatusOK {
		t.Fatalf("follower after leader cancel status=%d body=%s", followerRec.Code, followerRec.Body.String())
	}
	assertModelsOnboardingPayload(t, followerRec.Body.Bytes(), []string{"qwen3-coder"})
	if upstreamCalls.Load() != 1 {
		t.Fatalf("upstream calls=%d, want 1 after decoupled coalesced fill", upstreamCalls.Load())
	}

	// Valid Bearer + conflicting X-Api-Key + internal header must not write audit_events.
	apiKey := createAccountAndKey(t, store, cfg, "acct_ambiguous_audit")
	ambigReq := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	ambigReq.Header.Set("Authorization", "Bearer "+apiKey)
	ambigReq.Header.Set("X-Api-Key", "mp_other")
	ambigReq.Header.Set("X-MacProvider-Internal-Conv", "conv:ambig")
	ambigRec := httptest.NewRecorder()
	h.ServeHTTP(ambigRec, ambigReq)
	if ambigRec.Code != http.StatusBadRequest {
		t.Fatalf("ambiguous creds status=%d, want 400 body=%s", ambigRec.Code, ambigRec.Body.String())
	}
	if got := countAuditEvents(t, dbPath, "internal_header_injection_stripped"); got != 0 {
		t.Fatalf("ambiguous credentials wrote audit_events=%d, want 0", got)
	}
}

func TestEHBPMultiHeaderPoolSelectorFailsClosed(t *testing.T) {
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Features.EHBP.Enabled = true
	}, WithHTTPClient(noopClient()))
	apiKey := createAccountAndKey(t, store, cfg, "acct_ehbp_multi_pool")

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("ciphertext"))
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Ehbp-Encapsulated-Key", strings.Repeat("ab", 32))
	req.Header.Add(poolSelectHeader, "")
	req.Header.Add(poolSelectHeader, "aaaaaaaaaaaaaaaaaaaaaa")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("EHBP multi-header pool status=%d, want 400 body=%s", rec.Code, rec.Body.String())
	}
	assertErrorCode(t, rec.Body.String(), "ehbp_pool_unsupported")
}
