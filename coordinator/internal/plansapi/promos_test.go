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

type stubCryptoAnchor struct {
	block     uint64
	tronTSMs  int64
	baseCalls int
	tronCalls int
	err       error
}

func (s *stubCryptoAnchor) CurrentBaseBlockNumber(context.Context) (uint64, error) {
	s.baseCalls++
	return s.block, s.err
}

func (s *stubCryptoAnchor) CurrentTronBlockTimestampMs(context.Context) (int64, error) {
	s.tronCalls++
	return s.tronTSMs, s.err
}

func TestPromosPaygAdminValidateClaimActiveCancel(t *testing.T) {
	store := openTestBillingStore(t)
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	// PAYG crypto promo creates cleanly WITHOUT a Stripe CouponVerifier.
	adminH := NewPromosAdminHandler(PromosAdminDeps{
		OperatorKey: "op-secret", Store: store,
		Logger: zerolog.Nop(), Now: func() time.Time { return now },
	})
	req := httptest.NewRequest(http.MethodPost, "/admin/promos", bytes.NewBufferString(`{
		"code":"crypto20",
		"kind":"bonus_percent",
		"applies_to":"payg_topup",
		"allowed_rails":"base_usdc,tron_trc20",
		"bonus_bps":2000,
		"min_deposit_credits":10000000,
		"max_bonus_credits":25000000
	}`))
	req.Header.Set("Authorization", "Bearer op-secret")
	rec := httptest.NewRecorder()
	adminH.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("payg admin create status=%d body=%s", rec.Code, rec.Body.String())
	}

	anchor := &stubCryptoAnchor{block: 123456, tronTSMs: now.Add(5 * time.Second).UnixMilli()}
	intH := NewPromosInternalHandler(PromosInternalDeps{
		GatewayServiceToken: "gw-token", Store: store,
		CryptoAnchor: anchor,
		Logger:       zerolog.Nop(), Now: func() time.Time { return now },
	})

	// Validate with amount_usd.
	req = httptest.NewRequest(http.MethodPost, "/internal/promos/validate", bytes.NewBufferString(`{"code":"crypto20","applies_to":"payg_topup","rail":"base_usdc","amount_usd":"20"}`))
	req.Header.Set("Authorization", "Bearer gw-token")
	req.Header.Set(AccountIDHeader, "acct_p1")
	rec = httptest.NewRecorder()
	intH.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte(`"bonus_credits":4000000`)) {
		t.Fatalf("payg validate amount_usd status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Below minimum deposit returns 400 promo_min_deposit_not_met.
	req = httptest.NewRequest(http.MethodPost, "/internal/promos/validate", bytes.NewBufferString(`{"code":"crypto20","applies_to":"payg_topup","rail":"base_usdc","amount_credits":5000000}`))
	req.Header.Set("Authorization", "Bearer gw-token")
	req.Header.Set(AccountIDHeader, "acct_p1")
	rec = httptest.NewRecorder()
	intH.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest || !bytes.Contains(rec.Body.Bytes(), []byte("promo_min_deposit_not_met")) {
		t.Fatalf("below min status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Claim on base_usdc fails closed (503) when CryptoAnchor is nil.
	noAnchorH := NewPromosInternalHandler(PromosInternalDeps{
		GatewayServiceToken: "gw-token", Store: store,
		Logger: zerolog.Nop(), Now: func() time.Time { return now },
	})
	req = httptest.NewRequest(http.MethodPost, "/internal/promos/claim", bytes.NewBufferString(`{"code":"crypto20","rail":"base_usdc"}`))
	req.Header.Set("Authorization", "Bearer gw-token")
	req.Header.Set(AccountIDHeader, "acct_p1")
	rec = httptest.NewRecorder()
	noAnchorH.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("nil anchor base claim status=%d body=%s want 503", rec.Code, rec.Body.String())
	}

	// Claim on base_usdc with anchor returns 201 and base_from_block.
	req = httptest.NewRequest(http.MethodPost, "/internal/promos/claim", bytes.NewBufferString(`{"code":"crypto20","rail":"base_usdc"}`))
	req.Header.Set("Authorization", "Bearer gw-token")
	req.Header.Set(AccountIDHeader, "acct_p1")
	rec = httptest.NewRecorder()
	intH.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated || !bytes.Contains(rec.Body.Bytes(), []byte(`"base_from_block":123456`)) {
		t.Fatalf("base claim status=%d body=%s", rec.Code, rec.Body.String())
	}
	var claimed struct {
		ClaimID string `json:"claim_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &claimed); err != nil || claimed.ClaimID == "" {
		t.Fatalf("decode claim: %v body=%s", err, rec.Body.String())
	}

	// Invalid promo code fails in DB pre-check WITHOUT calling Base/Tron RPC anchors.
	beforeBaseCalls := anchor.baseCalls
	req = httptest.NewRequest(http.MethodPost, "/internal/promos/claim", bytes.NewBufferString(`{"code":"NOPE99","rail":"base_usdc"}`))
	req.Header.Set("Authorization", "Bearer gw-token")
	req.Header.Set(AccountIDHeader, "acct_p1")
	rec = httptest.NewRecorder()
	intH.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest || anchor.baseCalls != beforeBaseCalls {
		t.Fatalf("invalid claim status=%d baseCalls=%d (before=%d) body=%s", rec.Code, anchor.baseCalls, beforeBaseCalls, rec.Body.String())
	}

	// Claim on tron_trc20 fails closed (503) when CryptoAnchor is nil.
	req = httptest.NewRequest(http.MethodPost, "/internal/promos/claim", bytes.NewBufferString(`{"code":"crypto20","rail":"tron_trc20"}`))
	req.Header.Set("Authorization", "Bearer gw-token")
	req.Header.Set(AccountIDHeader, "acct_p1")
	rec = httptest.NewRecorder()
	noAnchorH.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("nil anchor tron claim status=%d body=%s want 503", rec.Code, rec.Body.String())
	}

	// Claim on tron_trc20 anchors to max(now.UnixMilli(), CurrentTronBlockTimestampMs).
	req = httptest.NewRequest(http.MethodPost, "/internal/promos/claim", bytes.NewBufferString(`{"code":"crypto20","rail":"tron_trc20"}`))
	req.Header.Set("Authorization", "Bearer gw-token")
	req.Header.Set(AccountIDHeader, "acct_p1")
	rec = httptest.NewRecorder()
	intH.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated || anchor.tronCalls != 1 {
		t.Fatalf("tron claim status=%d tronCalls=%d body=%s", rec.Code, anchor.tronCalls, rec.Body.String())
	}
	var tronClaim struct {
		TronCreatedAtMs int64 `json:"tron_created_at_ms"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &tronClaim); err != nil || tronClaim.TronCreatedAtMs != anchor.tronTSMs {
		t.Fatalf("tron anchor=%d want %d (err=%v)", tronClaim.TronCreatedAtMs, anchor.tronTSMs, err)
	}

	// Malformed claim_id rejected with 400 at coordinator internal API.
	req = httptest.NewRequest(http.MethodDelete, "/internal/promos/claim/bad!id", nil)
	req.Header.Set("Authorization", "Bearer gw-token")
	req.Header.Set(AccountIDHeader, "acct_p1")
	rec = httptest.NewRecorder()
	intH.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("malformed internal claim_id status=%d want 400 body=%s", rec.Code, rec.Body.String())
	}

	// GET active returns both claims.
	req = httptest.NewRequest(http.MethodGet, "/internal/promos/active", nil)
	req.Header.Set("Authorization", "Bearer gw-token")
	req.Header.Set(AccountIDHeader, "acct_p1")
	rec = httptest.NewRecorder()
	intH.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte(claimed.ClaimID)) || !bytes.Contains(rec.Body.Bytes(), []byte(`"pending_grants":`)) {
		t.Fatalf("active status=%d body=%s", rec.Code, rec.Body.String())
	}

	// DELETE claim cancels it; repeat returns 404 promo_claim_not_found.
	req = httptest.NewRequest(http.MethodDelete, "/internal/promos/claim/"+claimed.ClaimID, nil)
	req.Header.Set("Authorization", "Bearer gw-token")
	req.Header.Set(AccountIDHeader, "acct_p1")
	rec = httptest.NewRecorder()
	intH.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte(`"cancelled":true`)) {
		t.Fatalf("delete claim status=%d body=%s", rec.Code, rec.Body.String())
	}
	req = httptest.NewRequest(http.MethodDelete, "/internal/promos/claim/"+claimed.ClaimID, nil)
	req.Header.Set("Authorization", "Bearer gw-token")
	req.Header.Set(AccountIDHeader, "acct_p1")
	rec = httptest.NewRecorder()
	intH.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound || !bytes.Contains(rec.Body.Bytes(), []byte("promo_claim_not_found")) {
		t.Fatalf("repeat delete claim status=%d body=%s", rec.Code, rec.Body.String())
	}
}
