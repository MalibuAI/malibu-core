package router

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestGatewayPlansProxy(t *testing.T) {
	var mu sync.Mutex
	var recorded []struct {
		method string
		path   string
		acct   string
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
			body   string
		}{
			method: r.Method,
			path:   r.URL.Path,
			acct:   r.Header.Get(affiliateAccountHeader),
			body:   string(raw),
		})
		mu.Unlock()
		switch r.URL.Path {
		case "/internal/plans/catalog":
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{"plans":[{"tier":"starter"},{"tier":"builder"},{"tier":"pro"},{"tier":"max"}]}`), nil
		case "/internal/plans/me":
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{"account_id":"acct_gw_plans","active":true,"daily_bonus_tokens":3000000}`), nil
		case "/internal/plans/subscribe":
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{"account_id":"acct_gw_plans","active":true,"daily_bonus_tokens":3000000}`), nil
		case "/internal/plans/cancel":
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{"account_id":"acct_gw_plans","active":true,"daily_bonus_tokens":3000000}`), nil
		default:
			return responseWithBody(http.StatusNotFound, http.Header{"Content-Type": []string{"application/json"}}, `{"error":{"code":"not_found"}}`), nil
		}
	})}

	h, store, _, cfg := newRetryHarness(t, client, nil)
	key := createAccountAndKey(t, store, cfg, "acct_gw_plans")

	// 1. GET /v1/plans is public and requires no auth.
	catReq := httptest.NewRequest(http.MethodGet, "/v1/plans", nil)
	catRec := httptest.NewRecorder()
	h.ServeHTTP(catRec, catReq)
	if catRec.Code != http.StatusOK {
		t.Fatalf("public GET /v1/plans status=%d body=%s", catRec.Code, catRec.Body.String())
	}

	// 2. Unauthenticated /v1/plans/me is rejected with 401.
	unauthRec := httptest.NewRecorder()
	h.ServeHTTP(unauthRec, httptest.NewRequest(http.MethodGet, "/v1/plans/me", nil))
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauthenticated /v1/plans/me, got %d", unauthRec.Code)
	}

	// 3. Demo & wallet session tokens are rejected on /v1/plans/subscribe.
	for _, tc := range []struct {
		name string
		hdrs map[string]string
	}{
		{"demo", map[string]string{"X-Demo-Token": "demo-tok"}},
		{"wallet_session", map[string]string{"Authorization": "Bearer " + walletSessionBearerPrefix + "abc"}},
	} {
		req := httptest.NewRequest(http.MethodPost, "/v1/plans/subscribe", strings.NewReader(`{"tier":"builder"}`))
		for k, v := range tc.hdrs {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s token should be rejected with 403, got %d", tc.name, rec.Code)
		}
	}

	// 4. Authenticated /v1/plans/me, /v1/plans/subscribe, /v1/plans/cancel proxy cleanly.
	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/v1/plans/me", ""},
		{http.MethodPost, "/v1/plans/subscribe", `{"tier":"builder"}`},
		{http.MethodPost, "/v1/plans/cancel", `{}`},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		req.Header.Set("Authorization", "Bearer "+key)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s %s status=%d body=%s", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}

	// 5. Wrong HTTP method returns 405.
	badMethodRec := httptest.NewRecorder()
	badMethodReq := httptest.NewRequest(http.MethodGet, "/v1/plans/subscribe", nil)
	badMethodReq.Header.Set("Authorization", "Bearer "+key)
	h.ServeHTTP(badMethodRec, badMethodReq)
	if badMethodRec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405 on GET /v1/plans/subscribe, got %d", badMethodRec.Code)
	}

	// Verify coordinator received expected paths and account headers.
	mu.Lock()
	defer mu.Unlock()
	if len(recorded) != 4 {
		t.Fatalf("expected 4 upstream requests, got %d: %+v", len(recorded), recorded)
	}
	if recorded[0].path != "/internal/plans/catalog" || recorded[0].acct != "" {
		t.Fatalf("unexpected catalog upstream call: %+v", recorded[0])
	}
	for i, wantPath := range []string{"/internal/plans/me", "/internal/plans/subscribe", "/internal/plans/cancel"} {
		got := recorded[i+1]
		if got.path != wantPath || got.acct != "acct_gw_plans" {
			t.Fatalf("upstream call %d mismatch: got %+v, want path=%s acct=acct_gw_plans", i+1, got, wantPath)
		}
	}
}
