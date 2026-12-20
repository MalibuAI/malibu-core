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
