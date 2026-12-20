package plansapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/rs/zerolog"
)

type stubCouponVerifier struct {
	err   error
	calls int
}

func (s *stubCouponVerifier) VerifyUnlimitedPromoCoupon(context.Context, billing.PromoCode) error {
	s.calls++
	return s.err
}

func TestPromosAdminAndInternalValidate(t *testing.T) {
	store := openTestBillingStore(t)
	cfg := config.DefaultUnlimitedPlanConfig()
	cfg.SalesEnabled, cfg.RevocationEnabled, cfg.TrialEnabled, cfg.AnnualEnabled = true, true, true, true
	store.SetUnlimitedPlanConfig(cfg)
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	verifier := &stubCouponVerifier{}
	adminH := NewPromosAdminHandler(PromosAdminDeps{
		OperatorKey: "op-secret", Store: store, CouponVerifier: verifier,
		Logger: zerolog.Nop(), Now: func() time.Time { return now },
	})
	// Unauthorized without operator key.
	req := httptest.NewRequest(http.MethodGet, "/admin/promos", nil)
	rec := httptest.NewRecorder()
	adminH.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauth status=%d want 401", rec.Code)
	}
	// Invalid local fields (fractional discount_bps) fail BEFORE calling Stripe CouponVerifier.
	req = httptest.NewRequest(http.MethodPost, "/admin/promos", bytes.NewBufferString(`{"code":"badfrac","kind":"stripe_percent_off","discount_bps":1550,"stripe_coupon_id":"cpn_bad"}`))
	req.Header.Set("Authorization", "Bearer op-secret")
	rec = httptest.NewRecorder()
	adminH.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid fractional promo status=%d body=%s", rec.Code, rec.Body.String())
	}
	if verifier.calls != 0 {
		t.Fatalf("CouponVerifier must not be called for invalid local fields, calls=%d", verifier.calls)
	}
	// Create promo.
	req = httptest.NewRequest(http.MethodPost, "/admin/promos", bytes.NewBufferString(`{"code":"launch20","kind":"stripe_percent_off","discount_bps":2000,"stripe_coupon_id":"cpn_launch20"}`))
	req.Header.Set("Authorization", "Bearer op-secret")
	rec = httptest.NewRecorder()
	adminH.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status=%d body=%s", rec.Code, rec.Body.String())
	}
	if verifier.calls != 1 {
		t.Fatalf("expected CouponVerifier called once, got %d", verifier.calls)
	}
	// Validate via internal handler.
	intH := NewPromosInternalHandler(PromosInternalDeps{
		GatewayServiceToken: "gw-token", Store: store,
		Logger: zerolog.Nop(), Now: func() time.Time { return now },
	})
	req = httptest.NewRequest(http.MethodPost, "/internal/promos/validate", bytes.NewBufferString(`{"code":"launch20","mode":"monthly","seats":1}`))
	req.Header.Set("Authorization", "Bearer gw-token")
	req.Header.Set(AccountIDHeader, "acct_b1")
	rec = httptest.NewRecorder()
	intH.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("validate status=%d body=%s", rec.Code, rec.Body.String())
	}
	var out struct {
		Valid         bool   `json:"valid"`
		Code          string `json:"code"`
		SubtotalCents int64  `json:"subtotal_cents"`
		DiscountCents int64  `json:"discount_cents"`
		NetCents      int64  `json:"net_cents"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode validate: %v", err)
	}
	if !out.Valid || out.Code != "LAUNCH20" || out.SubtotalCents != 2900 || out.DiscountCents != 580 || out.NetCents != 2320 {
		t.Fatalf("unexpected validate resp: %+v", out)
	}
	// Trial mode rejected cleanly.
	req = httptest.NewRequest(http.MethodPost, "/internal/promos/validate", bytes.NewBufferString(`{"code":"LAUNCH20","mode":"trial","seats":1}`))
	req.Header.Set("Authorization", "Bearer gw-token")
	req.Header.Set(AccountIDHeader, "acct_b1")
	rec = httptest.NewRecorder()
	intH.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest || !bytes.Contains(rec.Body.Bytes(), []byte("promo_trial_unsupported")) {
		t.Fatalf("trial validate status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Disable promo -> validate fails.
	req = httptest.NewRequest(http.MethodPost, "/admin/promos/launch20/disable", nil)
	req.Header.Set("Authorization", "Bearer op-secret")
	rec = httptest.NewRecorder()
	adminH.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("disable status=%d body=%s", rec.Code, rec.Body.String())
	}
	req = httptest.NewRequest(http.MethodPost, "/internal/promos/validate", bytes.NewBufferString(`{"code":"LAUNCH20","mode":"monthly","seats":1}`))
	req.Header.Set("Authorization", "Bearer gw-token")
	req.Header.Set(AccountIDHeader, "acct_b1")
	rec = httptest.NewRecorder()
	intH.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("disabled validate status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Report returns the code.
	req = httptest.NewRequest(http.MethodGet, "/admin/promos/report", nil)
	req.Header.Set("Authorization", "Bearer op-secret")
	rec = httptest.NewRecorder()
	adminH.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte("LAUNCH20")) {
		t.Fatalf("report status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Create fails closed when CouponVerifier is absent.
	noVerifierH := NewPromosAdminHandler(PromosAdminDeps{
		OperatorKey: "op-secret", Store: store,
		Logger: zerolog.Nop(), Now: func() time.Time { return now },
	})
	req = httptest.NewRequest(http.MethodPost, "/admin/promos", bytes.NewBufferString(`{"code":"unverified20","kind":"stripe_percent_off","discount_bps":2000,"stripe_coupon_id":"cpn_unv"}`))
	req.Header.Set("Authorization", "Bearer op-secret")
	rec = httptest.NewRecorder()
	noVerifierH.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("nil verifier create status=%d body=%s want 503", rec.Code, rec.Body.String())
	}
}
