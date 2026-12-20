package router

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/storage"
)

func TestPromoValidateSignInGateAndRateLimits(t *testing.T) {
	var gotAcct, gotPath, gotBody string
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		gotAcct = r.Header.Get(affiliateAccountHeader)
		gotPath = r.URL.Path
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{"valid":true,"code":"SAVE20","discount_cents":580,"net_cents":2320}`), nil
	})}

	h, store, _, cfg := newRetryHarness(t, client, nil)
	verifiedKey := createAccountAndKey(t, store, cfg, "acct_promo_ok")
	if err := store.AddAccountIdentity(context.Background(), storage.AccountIdentity{
		AccountID:      "acct_promo_ok",
		Provider:       "github",
		ProviderUserID: "919191",
		CreatedAt:      fixedNow(),
	}); err != nil {
		t.Fatalf("AddAccountIdentity: %v", err)
	}
	instKey := createAccountAndKey(t, store, cfg, "acct_inst_farm1")

	// Unverified instant-signup account blocked with 403 promo_signin_required.
	req := httptest.NewRequest(http.MethodPost, "/v1/promos/validate", strings.NewReader(`{"code":"SAVE20","mode":"monthly"}`))
	req.Header.Set("Authorization", "Bearer "+instKey)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "promo_signin_required") {
		t.Fatalf("instant signup status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Verified account proxies cleanly.
	req = httptest.NewRequest(http.MethodPost, "/v1/promos/validate", strings.NewReader(`{"code":"SAVE20","mode":"monthly","seats":1}`))
	req.Header.Set("Authorization", "Bearer "+verifiedKey)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("verified validate status=%d body=%s", rec.Code, rec.Body.String())
	}
	if gotPath != "/internal/promos/validate" || gotAcct != "acct_promo_ok" || !strings.Contains(gotBody, "SAVE20") {
		t.Fatalf("unexpected upstream call: path=%q acct=%q body=%q", gotPath, gotAcct, gotBody)
	}

	// Per-account rate limit (10 RPM) rejects the 11th request.
	hit429 := false
	for i := 0; i < 12; i++ {
		r := httptest.NewRequest(http.MethodPost, "/v1/promos/validate", strings.NewReader(`{"code":"SAVE20","mode":"monthly"}`))
		r.Header.Set("Authorization", "Bearer "+verifiedKey)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code == http.StatusTooManyRequests {
			hit429 = true
			break
		}
	}
	if !hit429 {
		t.Fatal("expected /v1/promos/validate to enforce per-account rate limit (429)")
	}

	// Instant-signup account also hits 429 before identity lookups exhaust DB.
	instHit429 := false
	for i := 0; i < 15; i++ {
		r := httptest.NewRequest(http.MethodPost, "/v1/promos/validate", strings.NewReader(`{"code":"SAVE20","mode":"monthly"}`))
		r.Header.Set("Authorization", "Bearer "+instKey)
		r.RemoteAddr = "203.0.113.77:1234"
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code == http.StatusTooManyRequests {
			instHit429 = true
			break
		}
	}
	if !instHit429 {
		t.Fatal("expected instant-signup spam to hit 429 rate limit before identity gate")
	}
}

func TestPromoClaimActiveDeleteProxyAndGuards(t *testing.T) {
	var lastMethod, lastPath, lastAcct string
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		lastMethod = r.Method
		lastPath = r.URL.Path
		lastAcct = r.Header.Get(affiliateAccountHeader)
		switch r.Method {
		case http.MethodPost:
			return responseWithBody(http.StatusCreated, http.Header{"Content-Type": []string{"application/json"}}, `{"claim_id":"pclaim_abc123","promo_code":"CRYPTO20","rail":"base_usdc"}`), nil
		case http.MethodGet:
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{"claims":[{"claim_id":"pclaim_abc123"}]}`), nil
		case http.MethodDelete:
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{"cancelled":true,"claim_id":"pclaim_abc123"}`), nil
		default:
			return responseWithBody(http.StatusMethodNotAllowed, http.Header{}, `{}`), nil
		}
	})}

	h, store, _, cfg := newRetryHarness(t, client, nil)
	verifiedKey := createAccountAndKey(t, store, cfg, "acct_pclaim_ok")
	if err := store.AddAccountIdentity(context.Background(), storage.AccountIdentity{
		AccountID:      "acct_pclaim_ok",
		Provider:       "github",
		ProviderUserID: "828282",
		CreatedAt:      fixedNow(),
	}); err != nil {
		t.Fatalf("AddAccountIdentity: %v", err)
	}
	instKey := createAccountAndKey(t, store, cfg, "acct_inst_pclaim")

	// Unverified instant-signup blocked on claim, active, and delete.
	for _, tc := range []struct{ method, path string }{
		{http.MethodPost, "/v1/promos/claim"},
		{http.MethodGet, "/v1/promos/active"},
		{http.MethodDelete, "/v1/promos/claim/pclaim_abc123"},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(`{"code":"CRYPTO20","rail":"base_usdc"}`))
		req.Header.Set("Authorization", "Bearer "+instKey)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "promo_signin_required") {
			t.Fatalf("%s %s instant status=%d body=%s", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}

	// Unauthenticated malformed claim_id gets 401 before claim_id validation.
	req := httptest.NewRequest(http.MethodDelete, "/v1/promos/claim/bad%2Fid", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauth bad claim_id status=%d body=%s want 401", rec.Code, rec.Body.String())
	}

	// Bad claim_id rejected with 400 before proxying for authenticated verified caller.
	req = httptest.NewRequest(http.MethodDelete, "/v1/promos/claim/bad%2Fid", nil)
	req.Header.Set("Authorization", "Bearer "+verifiedKey)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad claim_id status=%d body=%s want 400", rec.Code, rec.Body.String())
	}

	// POST /v1/promos/claim proxies with no-store.
	req = httptest.NewRequest(http.MethodPost, "/v1/promos/claim", strings.NewReader(`{"code":"CRYPTO20","rail":"base_usdc"}`))
	req.Header.Set("Authorization", "Bearer "+verifiedKey)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated || lastMethod != http.MethodPost || lastPath != "/internal/promos/claim" || lastAcct != "acct_pclaim_ok" {
		t.Fatalf("POST claim status=%d method=%s path=%s acct=%s body=%s", rec.Code, lastMethod, lastPath, lastAcct, rec.Body.String())
	}
	if !strings.Contains(rec.Header().Get("Cache-Control"), "no-store") {
		t.Fatalf("expected no-store Cache-Control, got %q", rec.Header().Get("Cache-Control"))
	}

	// GET /v1/promos/active proxies with no-store.
	req = httptest.NewRequest(http.MethodGet, "/v1/promos/active", nil)
	req.Header.Set("Authorization", "Bearer "+verifiedKey)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || lastMethod != http.MethodGet || lastPath != "/internal/promos/active" {
		t.Fatalf("GET active status=%d method=%s path=%s body=%s", rec.Code, lastMethod, lastPath, rec.Body.String())
	}

	// DELETE /v1/promos/claim/{id} proxies cleanly.
	req = httptest.NewRequest(http.MethodDelete, "/v1/promos/claim/pclaim_abc123", nil)
	req.Header.Set("Authorization", "Bearer "+verifiedKey)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || lastMethod != http.MethodDelete || lastPath != "/internal/promos/claim/pclaim_abc123" {
		t.Fatalf("DELETE claim status=%d method=%s path=%s body=%s", rec.Code, lastMethod, lastPath, rec.Body.String())
	}
}
