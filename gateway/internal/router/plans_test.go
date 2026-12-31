package router

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

func TestGatewayPlansCORSPreflightAndOriginHeaders(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{"plans":[]}`), nil
	})}
	h, _, _, _ := newRetryHarness(t, client, nil)

	// OPTIONS preflight on /v1/plans with Origin: https://malibu.tech
	pre := httptest.NewRequest(http.MethodOptions, "/v1/plans", nil)
	pre.Header.Set("Origin", "https://malibu.tech")
	pre.Header.Set("Access-Control-Request-Method", http.MethodGet)
	preRec := httptest.NewRecorder()
	h.ServeHTTP(preRec, pre)
	if preRec.Code != http.StatusNoContent {
		t.Fatalf("preflight /v1/plans status=%d", preRec.Code)
	}
	if got := preRec.Header().Get("Access-Control-Allow-Origin"); got != "https://malibu.tech" {
		t.Fatalf("preflight /v1/plans allow-origin=%q", got)
	}
	if got := preRec.Header().Get("Access-Control-Allow-Methods"); !strings.Contains(got, http.MethodGet) {
		t.Fatalf("preflight /v1/plans allow-methods=%q", got)
	}

	// OPTIONS preflight on /v1/plans/subscribe with Origin: https://malibu.tech
	subPre := httptest.NewRequest(http.MethodOptions, "/v1/plans/subscribe", nil)
	subPre.Header.Set("Origin", "https://malibu.tech")
	subPre.Header.Set("Access-Control-Request-Method", http.MethodPost)
	subPre.Header.Set("Access-Control-Request-Headers", "Authorization, Content-Type, Idempotency-Key")
	subPreRec := httptest.NewRecorder()
	h.ServeHTTP(subPreRec, subPre)
	if subPreRec.Code != http.StatusNoContent {
		t.Fatalf("preflight /v1/plans/subscribe status=%d", subPreRec.Code)
	}
	if got := subPreRec.Header().Get("Access-Control-Allow-Origin"); got != "https://malibu.tech" {
		t.Fatalf("preflight /v1/plans/subscribe allow-origin=%q", got)
	}
	if got := subPreRec.Header().Get("Access-Control-Allow-Headers"); !strings.Contains(got, "Idempotency-Key") {
		t.Fatalf("preflight /v1/plans/subscribe allow-headers=%q missing Idempotency-Key", got)
	}

	// GET /v1/plans with Origin: https://malibu.tech emits CORS header + public cache header.
	getReq := httptest.NewRequest(http.MethodGet, "/v1/plans", nil)
	getReq.Header.Set("Origin", "https://malibu.tech")
	getRec := httptest.NewRecorder()
	h.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET /v1/plans status=%d body=%s", getRec.Code, getRec.Body.String())
	}
	if got := getRec.Header().Get("Access-Control-Allow-Origin"); got != "https://malibu.tech" {
		t.Fatalf("GET /v1/plans allow-origin=%q", got)
	}
	if got := getRec.Header().Get("Cache-Control"); got != "public, max-age=300" {
		t.Fatalf("GET /v1/plans Cache-Control=%q, want public, max-age=300", got)
	}
}

func TestGatewayPlansSpoofOverwriteIdempotencyAndOversizedBody(t *testing.T) {
	var mu sync.Mutex
	var gotAcct, gotIdem, gotGH, gotPath string
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Body != nil {
			_, _ = io.ReadAll(r.Body)
		}
		mu.Lock()
		gotAcct = r.Header.Get(affiliateAccountHeader)
		gotIdem = r.Header.Get("Idempotency-Key")
		gotGH = r.Header.Get(affiliateGitHubHeader)
		gotPath = r.URL.Path
		mu.Unlock()
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{"active":true}`), nil
	})}

	h, store, _, cfg := newRetryHarness(t, client, nil)
	key := createAccountAndKey(t, store, cfg, "acct_real_buyer")

	// Client attempts to spoof X-MacProvider-Affiliate-Account-ID and passes Idempotency-Key.
	req := httptest.NewRequest(http.MethodPost, "/v1/plans/subscribe", strings.NewReader(`{"tier":"builder"}`))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set(affiliateAccountHeader, "acct_victim_spoofed")
	req.Header.Set("Idempotency-Key", "idem-gw-123")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /v1/plans/subscribe status=%d body=%s", rec.Code, rec.Body.String())
	}
	mu.Lock()
	if gotPath != "/internal/plans/subscribe" {
		t.Fatalf("upstream path=%q, want /internal/plans/subscribe", gotPath)
	}
	if gotAcct != "acct_real_buyer" {
		t.Fatalf("expected spoofed account header overwritten to acct_real_buyer, got %q", gotAcct)
	}
	if gotIdem != "idem-gw-123" {
		t.Fatalf("expected Idempotency-Key forwarded, got %q", gotIdem)
	}
	if gotGH != "" {
		t.Fatalf("expected no redundant GitHub identity header on plans proxy, got %q", gotGH)
	}
	mu.Unlock()

	// Oversized body (> 16 KiB) on /v1/plans/subscribe and /v1/plans/cancel returns 413.
	oversized := `{"tier":"` + strings.Repeat("x", plansProxyMaxBody+128) + `"}`
	for _, path := range []string{"/v1/plans/subscribe", "/v1/plans/cancel"} {
		bigReq := httptest.NewRequest(http.MethodPost, path, strings.NewReader(oversized))
		bigReq.Header.Set("Authorization", "Bearer "+key)
		bigRec := httptest.NewRecorder()
		h.ServeHTTP(bigRec, bigReq)
		if bigRec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("POST %s oversized expected 413, got %d body=%s", path, bigRec.Code, bigRec.Body.String())
		}
	}

	// Internal identity headers are stripped by isInternalMacProviderHeader.
	for _, hdr := range []string{
		"X-MacProvider-Affiliate-Account-ID",
		"X-MacProvider-GitHub-User-ID",
		"X-MacProvider-Prepaid-Account-ID",
		"X-MacProvider-Prepaid-Resource-URL",
	} {
		if !isInternalMacProviderHeader(hdr) {
			t.Fatalf("expected %s to be classified as internal header", hdr)
		}
	}
}

func TestGatewayPlansCatalogFiveMinuteCache(t *testing.T) {
	var upstreamHits atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		n := upstreamHits.Add(1)
		body := `{"plans":[{"tier":"starter"}],"hit":` + string(rune('0'+n)) + `}`
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, body), nil
	})}

	currentNow := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	var nowMu sync.Mutex
	nowFn := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return currentNow
	}

	h, _, _, _ := newTestHarness(t, fakeOAuth{}, WithHTTPClient(client), WithNow(nowFn))

	// First request populates cache.
	rec1 := httptest.NewRecorder()
	h.ServeHTTP(rec1, httptest.NewRequest(http.MethodGet, "/v1/plans", nil))
	if rec1.Code != http.StatusOK {
		t.Fatalf("first GET /v1/plans status=%d", rec1.Code)
	}
	if got := rec1.Header().Get("Cache-Control"); got != "public, max-age=300" {
		t.Fatalf("first Cache-Control=%q", got)
	}
	if upstreamHits.Load() != 1 {
		t.Fatalf("expected 1 upstream hit, got %d", upstreamHits.Load())
	}

	// Second request 2 minutes later is served from cache.
	nowMu.Lock()
	currentNow = currentNow.Add(2 * time.Minute)
	nowMu.Unlock()
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/v1/plans", nil))
	if rec2.Code != http.StatusOK || rec2.Body.String() != rec1.Body.String() {
		t.Fatalf("cached GET /v1/plans mismatch: code=%d body=%s", rec2.Code, rec2.Body.String())
	}
	if upstreamHits.Load() != 1 {
		t.Fatalf("expected cache hit (still 1 upstream hit), got %d", upstreamHits.Load())
	}

	// Third request after 5 minutes refreshes from upstream.
	nowMu.Lock()
	currentNow = currentNow.Add(4 * time.Minute)
	nowMu.Unlock()
	rec3 := httptest.NewRecorder()
	h.ServeHTTP(rec3, httptest.NewRequest(http.MethodGet, "/v1/plans", nil))
	if rec3.Code != http.StatusOK {
		t.Fatalf("refreshed GET /v1/plans status=%d", rec3.Code)
	}
	if upstreamHits.Load() != 2 {
		t.Fatalf("expected cache refresh (2 upstream hits), got %d", upstreamHits.Load())
	}
}

func TestStripeCheckoutStripsSpoofedPrepaidHeadersAndInjectsGatewayResourceURL(t *testing.T) {
	var (
		mu          sync.Mutex
		gotPath     string
		gotAcct     string
		gotResource string
	)
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Body != nil {
			_, _ = io.Copy(io.Discard, r.Body)
		}
		if strings.HasPrefix(r.URL.Path, "/internal/prepaid/key-budgets/") && r.Method == http.MethodGet {
			return responseWithBody(http.StatusNotFound, http.Header{"Content-Type": []string{"application/json"}}, `{}`), nil
		}
		if r.URL.Path != "/internal/prepaid/stripe/checkout" {
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{"keys":[]}`), nil
		}
		mu.Lock()
		gotPath = r.URL.Path
		gotAcct = r.Header.Get(prepaidAccountHeader)
		gotResource = r.Header.Get(prepaidResourceHeader)
		mu.Unlock()
		return responseWithBody(http.StatusCreated, http.Header{"Content-Type": []string{"application/json"}}, `{"checkout_url":"https://checkout.stripe.com/c/pay/cs_test"}`), nil
	})}

	h, store, _, cfg := newRetryHarness(t, client, func(cfg *config.Config) {
		cfg.Public.BaseURL = "https://staging.malibu.tech"
	})
	key := createAccountAndKey(t, store, cfg, "acct_real_stripe_buyer")

	req := httptest.NewRequest(http.MethodPost, "/v1/balance/stripe/checkout", strings.NewReader(`{"amount_usd":9}`))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("X-MacProvider-Prepaid-Account-ID", "acct_spoofed")
	req.Header.Set("X-MacProvider-Prepaid-Resource-URL", "https://evil.example/pwn")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /v1/balance/stripe/checkout status=%d body=%s", rec.Code, rec.Body.String())
	}
	mu.Lock()
	defer mu.Unlock()
	if gotPath != "/internal/prepaid/stripe/checkout" {
		t.Fatalf("upstream path=%q, want /internal/prepaid/stripe/checkout", gotPath)
	}
	if gotAcct != "acct_real_stripe_buyer" {
		t.Fatalf("expected spoofed account header stripped and overwritten to acct_real_stripe_buyer, got %q", gotAcct)
	}
	if gotResource != "https://staging.malibu.tech/v1/balance/stripe/checkout" {
		t.Fatalf("expected spoofed resource URL stripped and derived from BaseURL, got %q", gotResource)
	}
}

func TestGatewayBalanceProxiesStripeCardPresetAmounts(t *testing.T) {
	const coordBody = `{"paid":"0.000000","available":"0.000000","deposit_rails":["base_usdc","stripe_card"],"stripe_card":{"enabled":true,"currency":"USD","min_topup_usd":"9.000000","preset_amounts_usd":["9.000000","19.000000","49.000000","149.000000"]}}`
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/internal/prepaid/balance" {
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, coordBody), nil
		}
		return responseWithBody(http.StatusNotFound, nil, `{}`), nil
	})}
	h, store, _, cfg := newRetryHarness(t, client, nil)
	key := createAccountAndKey(t, store, cfg, "acct_balance_presets")
	req := httptest.NewRequest(http.MethodGet, "/v1/balance", nil)
	req.Header.Set("Authorization", "Bearer "+key)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /v1/balance status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"preset_amounts_usd":["9.000000","19.000000","49.000000","149.000000"]`) {
		t.Fatalf("GET /v1/balance dropped or rewrote stripe_card.preset_amounts_usd: %s", rec.Body.String())
	}
}

func TestGatewayUnlimitedCheckoutForwardsBuyerUserAgent(t *testing.T) {
	var gotUA string
	var hits int
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/internal/plans/unlimited/checkout" {
			hits++
			gotUA = r.Header.Get("User-Agent")
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{"checkout_url":"https://checkout.stripe.com/c/pay/cs_test","session_id":"cs_test","mode":"trial","seats":1}`), nil
		}
		return responseWithBody(http.StatusNotFound, nil, `{}`), nil
	})}
	h, store, _, cfg := newRetryHarness(t, client, nil)
	key := createAccountAndKey(t, store, cfg, "acct_ua_forward")

	const ua = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36"
	req := httptest.NewRequest(http.MethodPost, "/v1/plans/unlimited/checkout", strings.NewReader(`{"mode":"trial","seats":1}`))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("User-Agent", ua)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || hits != 1 {
		t.Fatalf("POST /v1/plans/unlimited/checkout status=%d hits=%d body=%s", rec.Code, hits, rec.Body.String())
	}
	if gotUA != ua {
		t.Fatalf("upstream User-Agent=%q, want %q", gotUA, ua)
	}

	// Verify >512-byte User-Agent truncates cleanly on a UTF-8 rune boundary.
	gotUA = ""
	longUA := strings.Repeat("a", 511) + "é" + "tail"
	req2 := httptest.NewRequest(http.MethodPost, "/v1/plans/unlimited/checkout", strings.NewReader(`{"mode":"trial","seats":1}`))
	req2.Header.Set("Authorization", "Bearer "+key)
	req2.Header.Set("User-Agent", longUA)
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK || hits != 2 {
		t.Fatalf("second POST status=%d hits=%d body=%s", rec2.Code, hits, rec2.Body.String())
	}
	if len(gotUA) != 511 || gotUA != strings.Repeat("a", 511) {
		t.Fatalf("truncated User-Agent len=%d want 511", len(gotUA))
	}

	// Verify invalid UTF-8 bytes are stripped before forwarding.
	if cleaned := truncateUTF8Bytes("ok\xff\xfe!", 512); cleaned != "ok!" {
		t.Fatalf("truncateUTF8Bytes invalid UTF-8 = %q, want %q", cleaned, "ok!")
	}
	// Verify multibyte-only inputs smaller than one rune return empty safely.
	for _, tc := range []struct {
		in   string
		max  int
		want string
	}{
		{"é", 1, ""},
		{"🎉", 3, ""},
		{"🎉", 4, "🎉"},
		{"ab", 0, ""},
	} {
		if got := truncateUTF8Bytes(tc.in, tc.max); got != tc.want {
			t.Fatalf("truncateUTF8Bytes(%q, %d) = %q, want %q", tc.in, tc.max, got, tc.want)
		}
	}
}

func TestGatewayUnlimitedCheckoutForwardsTrustedBuyerClientIP(t *testing.T) {
	var (
		gotPath string
		gotIP   string
	)
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		gotPath = r.URL.Path
		gotIP = r.Header.Get(plansBuyerClientIPHeader)
		if r.URL.Path == "/internal/plans/unlimited/checkout" {
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{"checkout_url":"https://checkout.stripe.com/c/pay/cs_test","session_id":"cs_test","mode":"trial","seats":1}`), nil
		}
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{}`), nil
	})}
	h, store, _, cfg := newRetryHarness(t, client, nil)
	key := createAccountAndKey(t, store, cfg, "acct_ip_forward")

	// Untrusted caller spoofing X-MacProvider-Buyer-IP and X-Real-IP:
	// gateway must ignore both and forward RemoteAddr.
	req := httptest.NewRequest(http.MethodPost, "/v1/plans/unlimited/checkout", strings.NewReader(`{"mode":"trial","seats":1}`))
	req.RemoteAddr = "1.1.1.1:54321"
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("X-MacProvider-Buyer-IP", "8.8.8.8")
	req.Header.Set("X-Real-IP", "9.9.9.9")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || gotPath != "/internal/plans/unlimited/checkout" {
		t.Fatalf("checkout status=%d path=%q body=%s", rec.Code, gotPath, rec.Body.String())
	}
	if gotIP != "1.1.1.1" {
		t.Fatalf("upstream %s=%q, want 1.1.1.1 (ignoring spoofed headers)", plansBuyerClientIPHeader, gotIP)
	}

	// Non-checkout plans routes must not forward buyer IP.
	gotIP = "sentinel"
	req2 := httptest.NewRequest(http.MethodGet, "/v1/plans/me", nil)
	req2.RemoteAddr = "1.1.1.1:54321"
	req2.Header.Set("Authorization", "Bearer "+key)
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK || gotIP != "" {
		t.Fatalf("GET /v1/plans/me status=%d gotIP=%q want empty", rec2.Code, gotIP)
	}
}

func TestGatewayPlansMeSetsAccountVerifiedHeaderAndIgnoresSpoof(t *testing.T) {
	var gotVerified string
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		gotVerified = r.Header.Get(plansAccountVerifiedHeader)
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{}`), nil
	})}
	h, store, _, cfg := newRetryHarness(t, client, nil)

	unverifiedKey := createAccountAndKey(t, store, cfg, "acct_unver")
	verifiedKey := createAccountAndKey(t, store, cfg, "acct_ver")
	if err := store.AddAccountIdentity(context.Background(), storage.AccountIdentity{
		AccountID:      "acct_ver",
		Provider:       "github",
		ProviderUserID: "12345",
		CreatedAt:      time.Now().UTC(),
	}); err != nil {
		t.Fatalf("AddAccountIdentity: %v", err)
	}

	// Unverified account spoofing duplicate X-MacProvider-Account-Verified: true must send false.
	req := httptest.NewRequest(http.MethodGet, "/v1/plans/me", nil)
	req.Header.Set("Authorization", "Bearer "+unverifiedKey)
	req.Header.Add(plansAccountVerifiedHeader, "true")
	req.Header.Add(plansAccountVerifiedHeader, "true")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || gotVerified != "false" {
		t.Fatalf("unverified /v1/plans/me status=%d header=%q want false", rec.Code, gotVerified)
	}

	// Verified OAuth account must send true.
	req2 := httptest.NewRequest(http.MethodGet, "/v1/plans/me", nil)
	req2.Header.Set("Authorization", "Bearer "+verifiedKey)
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK || gotVerified != "true" {
		t.Fatalf("verified /v1/plans/me status=%d header=%q want true", rec2.Code, gotVerified)
	}

	// Non-me plans routes must not forward X-MacProvider-Account-Verified.
	gotVerified = "sentinel"
	req3 := httptest.NewRequest(http.MethodPost, "/v1/plans/subscribe", strings.NewReader(`{"tier":"builder"}`))
	req3.Header.Set("Authorization", "Bearer "+verifiedKey)
	req3.Header.Set(plansAccountVerifiedHeader, "true")
	rec3 := httptest.NewRecorder()
	h.ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusOK || gotVerified != "" {
		t.Fatalf("non-me /v1/plans/subscribe status=%d header=%q want empty", rec3.Code, gotVerified)
	}
}

// A catalog is not kept across the start of a Pass sale.
func TestPlansCatalogTTLFollowsPassSale(t *testing.T) {
	now := time.Date(2027, 1, 2, 9, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		sale string
		want time.Duration
	}{
		{`null`, plansCatalogCacheTTL},
		{`{"phase":"planned","starts_at_utc":"2027-01-03T09:00:00Z"}`, plansCatalogCacheTTL},
		{`{"phase":"planned","starts_at_utc":"2027-01-02T09:02:00Z"}`, 2 * time.Minute},
		{`{"phase":"planned","starts_at_utc":"2027-01-02T09:00:01Z"}`, plansCatalogMinTTL},
		{`{"phase":"planned","starts_at_utc":"2027-01-02T08:59:30Z"}`, plansCatalogSaleTTL},
		{`{"phase":"line","starts_at_utc":"2027-01-01T09:00:00Z"}`, plansCatalogSaleTTL},
		{`{"phase":"planned","starts_at_utc":"soon"}`, plansCatalogCacheTTL},
	} {
		payload := []byte(`{"pass":{"tiers":[{"tier":"pass"},{"tier":"pass_plus","sale":` + tc.sale + `}]}}`)
		if got := plansCatalogTTL(payload, now); got != tc.want {
			t.Errorf("%s: %s, want %s", tc.sale, got, tc.want)
		}
	}
}
