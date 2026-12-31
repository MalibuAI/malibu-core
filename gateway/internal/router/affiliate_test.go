package router

import (
	"context"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/auth"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

func TestGatewayAffiliateAndPayoutProxy(t *testing.T) {
	var mu sync.Mutex
	var recorded []struct {
		method string
		path   string
		acct   string
		gh     string
		body   string
	}
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		var raw []byte
		if r.Body != nil {
			raw, _ = io.ReadAll(r.Body)
		}
		mu.Lock()
		recorded = append(recorded, struct {
			method string
			path   string
			acct   string
			gh     string
			body   string
		}{
			method: r.Method,
			path:   r.URL.Path,
			acct:   r.Header.Get(affiliateAccountHeader),
			gh:     r.Header.Get(affiliateGitHubHeader),
			body:   string(raw),
		})
		mu.Unlock()
		switch r.URL.Path {
		case "/internal/affiliate/click":
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{"recorded":true}`), nil
		case "/internal/affiliate/me":
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{"code":"drj","tier":"partner"}`), nil
		case "/internal/affiliate/convert-to-credit":
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{"credit_balance":"11.000000"}`), nil
		case "/internal/payout-account/summary":
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{"eligible":true,"total_withdrawable_usdc":"25.000000"}`), nil
		case "/internal/prepaid/deposit-tx":
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{"status":"credited","credited_usdc":"10.000000"}`), nil
		default:
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{"ok":true}`), nil
		}
	})}

	h, store, _, cfg := newRetryHarness(t, client, nil)
	key := createAccountAndKey(t, store, cfg, "acct_gw_aff")
	if err := store.AddAccountIdentity(context.Background(), storage.AccountIdentity{
		AccountID:      "acct_gw_aff",
		Provider:       "github",
		ProviderUserID: "424242",
		CreatedAt:      fixedNow(),
	}); err != nil {
		t.Fatalf("AddAccountIdentity: %v", err)
	}

	// 1. Public unauthenticated click endpoint works without API key.
	clickReq := httptest.NewRequest(http.MethodPost, "/v1/affiliate/click", strings.NewReader(`{"code":"drj"}`))
	clickRec := httptest.NewRecorder()
	h.ServeHTTP(clickRec, clickReq)
	if clickRec.Code != http.StatusOK {
		t.Fatalf("public click status=%d body=%s", clickRec.Code, clickRec.Body.String())
	}

	// 2. Demo & wallet session tokens are rejected on affiliate/payout/deposit endpoints.
	for _, tc := range []struct {
		name string
		hdrs map[string]string
	}{
		{"demo", map[string]string{"X-Demo-Token": "demo-tok"}},
		{"wallet_session", map[string]string{"Authorization": "Bearer " + walletSessionBearerPrefix + "abc"}},
	} {
		req := httptest.NewRequest(http.MethodPost, "/v1/affiliate/convert-to-credit", strings.NewReader(`{}`))
		for k, v := range tc.hdrs {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s token should be rejected with 403, got %d", tc.name, rec.Code)
		}
	}

	// 3. Authenticated affiliate dashboard, convert-to-credit (marks prepaid routing), payout summary, and direct deposit-tx proxy cleanly.
	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/v1/affiliate/me", ""},
		{http.MethodPost, "/v1/affiliate/convert-to-credit", `{}`},
		{http.MethodGet, "/v1/payout/summary", ""},
		{http.MethodPost, "/v1/balance/deposit-tx", `{"tx_hash":"0x` + strings.Repeat("aa", 32) + `"}`},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		req.Header.Set("Authorization", "Bearer "+key)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s %s status=%d body=%s", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}

	// Convert-to-credit & credited deposit-tx mark prepaid routing active in gateway allowance store.
	if active, err := store.AllowanceDayActive(context.Background(), "acct_gw_aff", prepaidMarker); err != nil || !active {
		t.Fatalf("expected prepaid marker active after convert-to-credit / deposit-tx: active=%v err=%v", active, err)
	}

	// 4. OAuth handoff exchange accepts optional ?ref and forwards best-effort attribution.
	handoffRaw := "handoff-ref-token"
	if err := store.StoreOAuthHandoff(context.Background(), storage.OAuthHandoff{
		TokenHash: auth.StateHash(handoffRaw),
		AccountID: "acct_gw_aff",
		Action:    "mint",
		ExpiresAt: fixedNow().Add(300),
		CreatedAt: fixedNow(),
	}); err != nil {
		t.Fatal(err)
	}
	exReq := httptest.NewRequest(http.MethodPost, "/auth/handoff/exchange", strings.NewReader(`{"handoff":"`+handoffRaw+`","ref":"drj"}`))
	exRec := httptest.NewRecorder()
	h.ServeHTTP(exRec, exReq)
	if exRec.Code != http.StatusOK {
		t.Fatalf("handoff exchange status=%d body=%s", exRec.Code, exRec.Body.String())
	}
	var exResp map[string]any
	if err := json.Unmarshal(exRec.Body.Bytes(), &exResp); err != nil || exResp["api_key"] == "" {
		t.Fatalf("unexpected handoff exchange response: %s", exRec.Body.String())
	}

	mu.Lock()
	sawHandoffAttr := false
	for _, r := range recorded {
		if r.path == "/internal/affiliate/attribute" && r.acct == "acct_gw_aff" && strings.Contains(r.body, `"code":"drj"`) {
			sawHandoffAttr = true
		}
	}
	mu.Unlock()
	if !sawHandoffAttr {
		t.Fatalf("expected handoff exchange to forward attribution to coordinator, recorded=%+v", recorded)
	}

	// 5. Public click endpoint enforces per-IP rate limiting (M5).
	hit429 := false
	for i := 0; i < publicStatsRPM+5; i++ {
		r := httptest.NewRequest(http.MethodPost, "/v1/affiliate/click", strings.NewReader(`{"code":"drj"}`))
		r.RemoteAddr = "198.51.100.42:12345"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code == http.StatusTooManyRequests {
			hit429 = true
			break
		}
	}
	if !hit429 {
		t.Fatalf("expected /v1/affiliate/click to enforce per-IP rate limit with 429")
	}
}

func TestAffiliateProgramProxyAndUnrestrictedKeyGate(t *testing.T) {
	var mu sync.Mutex
	var gotQueries []string
	var budgetsDown bool
	var largeTimeseries bool
	budgetsByKey := map[string]int64{}

	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		hdr := http.Header{"Content-Type": []string{"application/json"}}
		switch {
		case r.URL.Path == "/internal/prepaid/key-budgets" && r.Method == http.MethodGet:
			mu.Lock()
			down := budgetsDown
			var data []map[string]any
			for k, b := range budgetsByKey {
				data = append(data, map[string]any{"key_id": k, "budget_credits": b, "spent_credits": 0})
			}
			mu.Unlock()
			if down {
				return responseWithBody(http.StatusInternalServerError, hdr, `{}`), nil
			}
			raw, _ := json.Marshal(map[string]any{"data": data})
			return responseWithBody(http.StatusOK, hdr, string(raw)), nil
		case strings.HasPrefix(r.URL.Path, "/internal/affiliate/program/"):
			mu.Lock()
			gotQueries = append(gotQueries, r.URL.Path+"?"+r.URL.RawQuery)
			big := largeTimeseries && strings.HasSuffix(r.URL.Path, "/timeseries")
			mu.Unlock()
			if big {
				var b strings.Builder
				b.WriteString(`{"code":"botco","buckets":[`)
				for i := 0; i < 365; i++ {
					if i > 0 {
						b.WriteByte(',')
					}
					b.WriteString(`{"period":"2026-01-01","clicks":12,"attributed":3,"unlimited_paid_invoices":1,"unlimited_gross_cents":2900,"unlimited_share_cents":580,"payg_crypto_gross_credits":1000000,"payg_crypto_commission_credits":50000}`)
				}
				b.WriteString(`]}`)
				return responseWithBody(http.StatusOK, hdr, b.String()), nil
			}
			return responseWithBody(http.StatusOK, hdr, `{"code":"botco"}`), nil
		default:
			return responseWithBody(http.StatusNotFound, hdr, `{}`), nil
		}
	})}

	h, store, dbPath, cfg := newRetryHarness(t, client, nil)
	unrestrictedKey := createAccountAndKey(t, store, cfg, "acct_prog")

	// 1. Unrestricted key proxies all 4 endpoints and forwards only allowlisted query params.
	for _, tc := range []struct {
		reqPath  string
		wantTail string
	}{
		{"/v1/affiliate/program/me?evil=1", "/internal/affiliate/program/me?"},
		{"/v1/affiliate/program/summary?from=2026-12&to=2026-12&drop=x", "/internal/affiliate/program/summary?"},
		{"/v1/affiliate/program/statements?month=2026-12&foo=bar", "/internal/affiliate/program/statements?month=2026-12"},
		{"/v1/affiliate/program/timeseries?granularity=week&days=30&z=9", "/internal/affiliate/program/timeseries?days=30&granularity=week"},
	} {
		req := httptest.NewRequest(http.MethodGet, tc.reqPath, nil)
		req.Header.Set("Authorization", "Bearer "+unrestrictedKey)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d %s", tc.reqPath, rec.Code, rec.Body.String())
		}
		mu.Lock()
		got := gotQueries[len(gotQueries)-1]
		mu.Unlock()
		if got != tc.wantTail {
			t.Fatalf("GET %s upstream=%q want %q", tc.reqPath, got, tc.wantTail)
		}
	}

	// 1a. Overlong allowlisted query param is rejected with 400 + no-store.
	longReq := httptest.NewRequest(http.MethodGet, "/v1/affiliate/program/statements?month="+strings.Repeat("a", 40), nil)
	longReq.Header.Set("Authorization", "Bearer "+unrestrictedKey)
	longRec := httptest.NewRecorder()
	h.ServeHTTP(longRec, longReq)
	if longRec.Code != http.StatusBadRequest || !strings.Contains(longRec.Body.String(), "invalid_request") || !strings.Contains(longRec.Header().Get("Cache-Control"), "no-store") {
		t.Fatalf("overlong query param = %d cc=%q %s, want 400 invalid_request + no-store", longRec.Code, longRec.Header().Get("Cache-Control"), longRec.Body.String())
	}

	// 1b. 365-day daily timeseries payload (>75 KiB) passes without 502.
	mu.Lock()
	largeTimeseries = true
	mu.Unlock()
	bigReq := httptest.NewRequest(http.MethodGet, "/v1/affiliate/program/timeseries?granularity=day&days=365", nil)
	bigReq.Header.Set("Authorization", "Bearer "+unrestrictedKey)
	bigRec := httptest.NewRecorder()
	h.ServeHTTP(bigRec, bigReq)
	if bigRec.Code != http.StatusOK || len(bigRec.Body.Bytes()) <= stakeProxyMaxResult {
		t.Fatalf("365-day timeseries = %d len=%d (want 200 and >%d bytes)", bigRec.Code, len(bigRec.Body.Bytes()), stakeProxyMaxResult)
	}

	// 2. Non-GET is rejected with 405.
	postReq := httptest.NewRequest(http.MethodPost, "/v1/affiliate/program/me", nil)
	postReq.Header.Set("Authorization", "Bearer "+unrestrictedKey)
	postRec := httptest.NewRecorder()
	h.ServeHTTP(postRec, postReq)
	if postRec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST program/me = %d, want 405", postRec.Code)
	}

	// 3. Demo token & wallet session are rejected with 403.
	for _, hdrs := range []map[string]string{
		{"X-Demo-Token": "demo-tok"},
		{"Authorization": "Bearer " + walletSessionBearerPrefix + "abc"},
	} {
		req := httptest.NewRequest(http.MethodGet, "/v1/affiliate/program/me", nil)
		for k, v := range hdrs {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("ephemeral token %v = %d, want 403", hdrs, rec.Code)
		}
	}

	// 4. Budgeted key is rejected with 403 program_restricted_key and Cache-Control: no-store.
	budgetKey, budgetRec := issueKey(t, store, cfg, "acct_prog")
	mu.Lock()
	budgetsByKey[budgetRec.KeyID] = 5_000_000
	mu.Unlock()
	bReq := httptest.NewRequest(http.MethodGet, "/v1/affiliate/program/me", nil)
	bReq.Header.Set("Authorization", "Bearer "+budgetKey)
	bRec := httptest.NewRecorder()
	h.ServeHTTP(bRec, bReq)
	if bRec.Code != http.StatusForbidden || !strings.Contains(bRec.Body.String(), "program_restricted_key") || !strings.Contains(bRec.Header().Get("Cache-Control"), "no-store") {
		t.Fatalf("budgeted key = %d cc=%q %s", bRec.Code, bRec.Header().Get("Cache-Control"), bRec.Body.String())
	}

	// 5. Model-allowlist key is rejected with 403 program_restricted_key.
	allowKey, allowRec := issueKey(t, store, cfg, "acct_prog")
	db := openDeviceTestDB(t, dbPath)
	if _, err := db.Exec(`UPDATE api_key_allowed_models SET allowed_models_json = '["deepseek/deepseek-v4.1-flash"]' WHERE key_id = ?`, allowRec.KeyID); err != nil {
		t.Fatalf("set allowlist: %v", err)
	}
	aReq := httptest.NewRequest(http.MethodGet, "/v1/affiliate/program/summary", nil)
	aReq.Header.Set("Authorization", "Bearer "+allowKey)
	aRec := httptest.NewRecorder()
	h.ServeHTTP(aRec, aReq)
	if aRec.Code != http.StatusForbidden || !strings.Contains(aRec.Body.String(), "program_restricted_key") || !strings.Contains(aRec.Header().Get("Cache-Control"), "no-store") {
		t.Fatalf("allowlist key = %d cc=%q %s", aRec.Code, aRec.Header().Get("Cache-Control"), aRec.Body.String())
	}

	// Applications follow the same rule, to read and to submit, for every kind of
	// restricted key.
	tierKey, tierRec := issueKey(t, store, cfg, "acct_prog")
	if _, err := db.Exec(`UPDATE api_key_allowed_models SET default_trust_tier = 'tee' WHERE key_id = ?`, tierRec.KeyID); err != nil {
		t.Fatalf("set trust tier: %v", err)
	}
	for name, key := range map[string]string{"budgeted": budgetKey, "allowlist": allowKey, "trust tier": tierKey} {
		for _, route := range []string{"wallet", "wallet-challenge", "challenge"} {
			req := httptest.NewRequest(http.MethodPost, "/v1/payout/"+route, strings.NewReader(`{}`))
			req.Header.Set("Authorization", "Bearer "+key)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "payout_restricted_key") {
				t.Fatalf("%s key payout %s = %d %s", name, route, rec.Code, rec.Body.String())
			}
		}
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			req := httptest.NewRequest(method, "/v1/affiliate/program/application", strings.NewReader(`{}`))
			req.Header.Set("Authorization", "Bearer "+key)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "program_restricted_key") {
				t.Fatalf("%s key %s application = %d %s", name, method, rec.Code, rec.Body.String())
			}
		}
	}

	// 6. Key-budget lookup failure fails closed with 503 and Cache-Control: no-store.
	mu.Lock()
	budgetsDown = true
	mu.Unlock()
	dReq := httptest.NewRequest(http.MethodGet, "/v1/affiliate/program/me", nil)
	dReq.Header.Set("Authorization", "Bearer "+unrestrictedKey)
	dRec := httptest.NewRecorder()
	h.ServeHTTP(dRec, dReq)
	if dRec.Code != http.StatusServiceUnavailable || !strings.Contains(dRec.Header().Get("Cache-Control"), "no-store") {
		t.Fatalf("budgets down = %d cc=%q %s, want 503 + no-store", dRec.Code, dRec.Header().Get("Cache-Control"), dRec.Body.String())
	}

	// 7. Rate limit enforces 429 on /v1/affiliate/program/*.
	mu.Lock()
	budgetsDown = false
	mu.Unlock()
	hit429 := false
	for i := 0; i < programRateLimitRPM+5; i++ {
		r := httptest.NewRequest(http.MethodGet, "/v1/affiliate/program/me", nil)
		r.Header.Set("Authorization", "Bearer "+unrestrictedKey)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code == http.StatusTooManyRequests {
			hit429 = true
			if rec.Header().Get("Retry-After") == "" {
				t.Fatalf("429 missing Retry-After")
			}
			break
		}
	}
	if !hit429 {
		t.Fatalf("expected /v1/affiliate/program/* to enforce rate limit with 429")
	}

	// 8. Fallback rate limiter enforces 15 RPM even when plansLimits is nil.
	var bareSrv Server
	lim := bareSrv.programRateLimiter()
	if lim == nil || lim != bareSrv.programRateLimiter() {
		t.Fatalf("expected stable non-nil fallback limiter when plansLimits is nil")
	}
	now := time.Unix(1_700_000_000, 0).UTC()
	for i := 0; i < programRateLimitRPM; i++ {
		if !lim.allowPerMinute("acct_fb|affiliate_program", programRateLimitRPM, now).Admitted {
			t.Fatalf("fallback limiter rejected request %d within RPM", i+1)
		}
	}
	if lim.allowPerMinute("acct_fb|affiliate_program", programRateLimitRPM, now).Admitted {
		t.Fatalf("fallback limiter admitted request past RPM")
	}

	// 9. Pre-auth/method/ephemeral rejections on /v1/affiliate/program/* include Cache-Control: no-store.
	nsPostReq := httptest.NewRequest(http.MethodPost, "/v1/affiliate/program/me", nil)
	nsPostRec := httptest.NewRecorder()
	h.ServeHTTP(nsPostRec, nsPostReq)
	if nsPostRec.Code != http.StatusMethodNotAllowed || nsPostRec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("POST program/me = %d cc=%q, want 405 + no-store", nsPostRec.Code, nsPostRec.Header().Get("Cache-Control"))
	}
	nsDemoReq := httptest.NewRequest(http.MethodGet, "/v1/affiliate/program/me", nil)
	nsDemoReq.Header.Set("X-Demo-Token", "demo_tok")
	nsDemoRec := httptest.NewRecorder()
	h.ServeHTTP(nsDemoRec, nsDemoReq)
	if nsDemoRec.Code != http.StatusForbidden || nsDemoRec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("demo GET program/me = %d cc=%q, want 403 + no-store", nsDemoRec.Code, nsDemoRec.Header().Get("Cache-Control"))
	}
}

func TestGatewayAffiliateGoogleHeaderForwardingAndParity(t *testing.T) {
	var gotGoogle string
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		gotGoogle = r.Header.Get(affiliateGoogleHeader)
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{"code":"gg"}`), nil
	})}
	h, store, _, cfg := newRetryHarness(t, client, nil)
	key := createAccountAndKey(t, store, cfg, "acct_gw_gg")
	if err := store.AddAccountIdentity(context.Background(), storage.AccountIdentity{
		AccountID:      "acct_gw_gg",
		Provider:       "google",
		ProviderUserID: "google-sub-12345",
		CreatedAt:      fixedNow(),
	}); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/v1/affiliate/me", nil)
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set(affiliateGoogleHeader, "spoofed-google-id")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || gotGoogle != "google-sub-12345" {
		t.Fatalf("status=%d gotGoogle=%q, want 200 + google-sub-12345", rec.Code, gotGoogle)
	}

	// Enforce ADR-002 header constant parity directly against coordinator affiliateapi/handler.go.
	const handlerPath = "../../../coordinator/internal/affiliateapi/handler.go"
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, handlerPath, nil, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", handlerPath, err)
	}
	var coordHeader string
	for _, decl := range file.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok || len(vs.Names) != 1 || len(vs.Values) != 1 || vs.Names[0].Name != "GoogleUserIDHeader" {
				continue
			}
			lit, ok := vs.Values[0].(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				t.Fatalf("GoogleUserIDHeader must be a string literal")
			}
			coordHeader, err = strconv.Unquote(lit.Value)
			if err != nil {
				t.Fatalf("unquote GoogleUserIDHeader: %v", err)
			}
		}
	}
	if coordHeader != affiliateGoogleHeader {
		t.Fatalf("gateway affiliateGoogleHeader %q != coordinator GoogleUserIDHeader %q", affiliateGoogleHeader, coordHeader)
	}
}

func TestGatewayPartnerApplicationProxy(t *testing.T) {
	var got []string
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		hdr := http.Header{"Content-Type": []string{"application/json"}}
		if r.URL.Path != "/internal/affiliate/program/application" {
			return responseWithBody(http.StatusNotFound, hdr, `{}`), nil
		}
		var raw []byte
		if r.Body != nil {
			raw, _ = io.ReadAll(r.Body)
		}
		got = append(got, r.Method+" "+r.Header.Get(affiliateAccountHeader)+" "+string(raw))
		return responseWithBody(http.StatusOK, hdr, `{"ok":true}`), nil
	})}
	h, store, _, cfg := newRetryHarness(t, client, nil)
	key := createAccountAndKey(t, store, cfg, "acct_apply")
	do := func(method, body string, hdrs map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/v1/affiliate/program/application", strings.NewReader(body))
		// A caller cannot apply for another account.
		req.Header.Set(affiliateAccountHeader, "acct_victim")
		for k, v := range hdrs {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s: Cache-Control %q", method, rec.Header().Get("Cache-Control"))
		}
		return rec
	}
	signedIn := map[string]string{"Authorization": "Bearer " + key}
	if rec := do(http.MethodPost, `{"path":"api_reseller"}`, signedIn); rec.Code != http.StatusOK {
		t.Fatalf("POST = %d %s", rec.Code, rec.Body)
	}
	if rec := do(http.MethodGet, "", signedIn); rec.Code != http.StatusOK {
		t.Fatalf("GET = %d %s", rec.Code, rec.Body)
	}
	if want := []string{`POST acct_apply {"path":"api_reseller"}`, "GET acct_apply "}; strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("upstream got %q, want %q", got, want)
	}
	if rec := do(http.MethodDelete, "", signedIn); rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != "GET, POST" {
		t.Fatalf("DELETE = %d allow=%q", rec.Code, rec.Header().Get("Allow"))
	}
	if rec := do(http.MethodPost, `{}`, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("signed out = %d", rec.Code)
	}
	if rec := do(http.MethodPost, `{}`, map[string]string{"X-Demo-Token": "demo"}); rec.Code != http.StatusForbidden {
		t.Fatalf("demo = %d", rec.Code)
	}
	if rec := do(http.MethodPost, strings.Repeat("a", affiliateProxyMaxBody+1), signedIn); rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized = %d", rec.Code)
	}
	if len(got) != 2 {
		t.Fatalf("a refused request reached the coordinator: %q", got)
	}
}
