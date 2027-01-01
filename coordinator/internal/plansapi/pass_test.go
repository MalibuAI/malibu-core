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
	"github.com/augstar/macprovider-coordinator/internal/prepaid"
	"github.com/rs/zerolog"
)

type stubPassCard struct {
	revokeRes         billing.PassRevokeResult
	stripeCanceled    bool
	refunded          bool
	revokeErr         error
	cancelAtEndCalls  int
	cancelAtEndSubIDs []string
	cancelAtEndErr    error
}

func (s *stubPassCard) CreatePassCheckout(_ context.Context, _ prepaid.PassCheckoutRequest) (prepaid.UnlimitedCheckoutResult, error) {
	return prepaid.UnlimitedCheckoutResult{}, nil
}

func (s *stubPassCard) CancelPass(_ context.Context, _ string) error { return nil }

func (s *stubPassCard) SetPassCancelAtPeriodEnd(_ context.Context, subID string, cancel bool) error {
	if cancel {
		s.cancelAtEndCalls++
		s.cancelAtEndSubIDs = append(s.cancelAtEndSubIDs, subID)
	}
	return s.cancelAtEndErr
}

func (s *stubPassCard) RevokePassAtStripe(_ context.Context, _ billing.PassRevokeInput) (billing.PassRevokeResult, bool, bool, error) {
	return s.revokeRes, s.stripeCanceled, s.refunded, s.revokeErr
}

func TestPassAdminRevokeHandler(t *testing.T) {
	store := openTestBillingStore(t)
	card := &stubPassCard{
		revokeRes: billing.PassRevokeResult{
			AccountID: "acct_pr1", SubscriptionID: "sub_pr1", Tier: billing.PassTierStandard,
			Status: "revoked", BannedCard: true, RefundCents: 499,
		},
		stripeCanceled: true,
		refunded:       true,
	}
	h := NewPassAdminHandler(AdminDeps{
		OperatorKey: "op-secret",
		Store:       store,
		PassCard:    card,
		Logger:      zerolog.Nop(),
	})
	call := func(bearer, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, AdminPassRevokePath, bytes.NewReader([]byte(body)))
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	if rec := call("", `{"account_id":"acct_pr1","reason":"fraud"}`); rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing bearer: got %d", rec.Code)
	}
	if rec := call("op-secret", `{"account_id":"acct_pr1","reason":"fraud","refund_cents":-1}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("negative refund: got %d", rec.Code)
	}
	card.revokeErr = prepaid.ErrStripeUpstream
	if rec := call("op-secret", `{"account_id":"acct_pr1","reason":"fraud"}`); rec.Code != http.StatusBadGateway {
		t.Fatalf("stripe upstream error: got %d", rec.Code)
	}
	card.revokeErr = nil
	rec := call("op-secret", `{"account_id":"acct_pr1","reason":"fraud","refund_cents":499,"ban_card":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp["stripe_canceled"] != true || resp["refunded"] != true || resp["banned_card"] != true {
		t.Fatalf("unexpected response: %+v", resp)
	}
}

func TestPassInviteCheckRateLimiter(t *testing.T) {
	now := time.Date(2026, 12, 30, 0, 0, 0, 0, time.UTC)
	acct := "acct_inv_rl_" + now.Format("150405")
	for i := 0; i < passInviteCheckMaxPerKey; i++ {
		if !allowPassInviteCheck(acct, now) {
			t.Fatalf("attempt %d should be allowed", i)
		}
	}
	if allowPassInviteCheck(acct, now) {
		t.Fatal("attempt beyond cap should be rate-limited")
	}
	if !allowPassInviteCheck(acct, now.Add(passInviteCheckWindow+time.Second)) {
		t.Fatal("attempt after window should be allowed")
	}
}

func TestPassPaceEndpointsAndFollowUps(t *testing.T) {
	store, ctx, now := openTestBillingStore(t), context.Background(), time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	cfg := store.PassPlanConfig()
	cfg.SalesEnabled, cfg.RevocationEnabled, cfg.ReputationGate.InviteCodesEnabled = true, true, true
	cfg.AbusePacing.Enabled, cfg.AbusePacing.AutoNonRenewOnDeep = true, true
	store.SetPassPlanConfig(cfg)
	if _, _, err := store.CheckAndMintPassInvoice(ctx, billing.PassInvoiceInput{
		InvoiceID: "in_p2b_1", SubscriptionID: "sub_p2b_1", AccountID: "acct_p2b", CustomerID: "cus_p2b",
		Tier: billing.PassTierStandard, PaymentIntentID: "pi_p2b_1", AmountCents: cfg.Tiers.Pass.PriceCents,
		PeriodStartMs: now.UnixMilli(), PeriodEndMs: now.Add(30 * 24 * time.Hour).UnixMilli(),
		Card: billing.PassCardTelemetry{Fingerprint: "fp_p2b_1"},
	}, now); err != nil {
		t.Fatal(err)
	}
	if err := store.CreatePassInviteCode(ctx, billing.HashPassInviteCode("INV-HDR-1"), "op", 1, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	card := &stubPassCard{}
	intH := NewHandler(Deps{GatewayServiceToken: "gw-tok", Store: store, PassCard: card, Logger: zerolog.Nop(), Now: func() time.Time { return now }})
	admH := NewPassAdminHandler(AdminDeps{OperatorKey: "op-tok", Store: store, PassCard: card, Logger: zerolog.Nop(), Now: func() time.Time { return now }})
	callInt := func(method, path, body, hdr string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, bytes.NewReader([]byte(body)))
		req.Header.Set("Authorization", "Bearer gw-tok")
		req.Header.Set(AccountIDHeader, "acct_p2b")
		if hdr != "" {
			req.Header.Set(PassInviteCodeHeader, hdr)
		}
		rec := httptest.NewRecorder()
		intH.ServeHTTP(rec, req)
		return rec
	}
	if rec := callInt(http.MethodPost, "/internal/plans/pass/payg-fallback", `{}`, ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("omitted enabled expected 400, got %d", rec.Code)
	}
	if rec := callInt(http.MethodPost, "/internal/plans/pass/payg-fallback", `{"enabled":false}`, ""); rec.Code != http.StatusOK {
		t.Fatalf("enabled=false expected 200, got %d", rec.Code)
	}
	for _, tc := range []struct{ m, b, h string }{{http.MethodGet, "", "INV-HDR-1"}, {http.MethodPost, `{"invite_code":"INV-HDR-1"}`, ""}} {
		rec := callInt(tc.m, "/internal/plans/pass/reputation", tc.b, tc.h)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		if rec.Code != http.StatusOK || out["invite_valid"] != true {
			t.Fatalf("%s expected valid invite, got %d %+v", tc.m, rec.Code, out)
		}
	}
	if rec := callInt(http.MethodPost, "/internal/plans/pass/pace", `{"tier":"none"}`, ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("internal none expected 400, got %d", rec.Code)
	}
	if rec := callInt(http.MethodPost, "/internal/plans/pass/pace", `{"tier":"soft"}`, ""); rec.Code != http.StatusOK || card.cancelAtEndCalls != 0 {
		t.Fatalf("soft expected 200/0, got %d/%d", rec.Code, card.cancelAtEndCalls)
	}
	card.cancelAtEndErr = prepaid.ErrStripeUpstream
	if rec := callInt(http.MethodPost, "/internal/plans/pass/pace", `{"tier":"deep"}`, ""); rec.Code != http.StatusOK || card.cancelAtEndCalls != 1 {
		t.Fatalf("deep expected 200/1, got %d/%d", rec.Code, card.cancelAtEndCalls)
	}
	card.cancelAtEndErr = nil
	if rec := callInt(http.MethodPost, "/internal/plans/pass/pace", `{"tier":"deep"}`, ""); rec.Code != http.StatusOK || card.cancelAtEndCalls != 2 {
		t.Fatalf("retry deep should retry pending non_renew, got %d/%d", rec.Code, card.cancelAtEndCalls)
	}
	// Disabled coordinator pacing is a safe no-op.
	cfg.AbusePacing.Enabled = false
	store.SetPassPlanConfig(cfg)
	if rec := callInt(http.MethodPost, "/internal/plans/pass/pace", `{"tier":"deep"}`, ""); rec.Code != http.StatusOK || card.cancelAtEndCalls != 2 {
		t.Fatalf("disabled pacing should no-op, got %d/%d", rec.Code, card.cancelAtEndCalls)
	}
	// An operator who sets the same tier again retries it too.
	cfg.AbusePacing.Enabled = true
	store.SetPassPlanConfig(cfg)
	reqD, recD := httptest.NewRequest(http.MethodPost, AdminPassPacePath, bytes.NewReader([]byte(`{"account_id":"acct_p2b","tier":"deep"}`))), httptest.NewRecorder()
	reqD.Header.Set("Authorization", "Bearer op-tok")
	admH.ServeHTTP(recD, reqD)
	if recD.Code != http.StatusOK || card.cancelAtEndCalls != 3 {
		t.Fatalf("operator deep again should retry, got %d/%d", recD.Code, card.cancelAtEndCalls)
	}
	reqU, recU := httptest.NewRequest(http.MethodPost, AdminPassPacePath, bytes.NewReader([]byte(`{"account_id":"acct_p2b","tier":"none"}`))), httptest.NewRecorder()
	admH.ServeHTTP(recU, reqU)
	if recU.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", recU.Code)
	}
	reqA, recA := httptest.NewRequest(http.MethodPost, AdminPassPacePath, bytes.NewReader([]byte(`{"account_id":"acct_p2b","tier":"none"}`))), httptest.NewRecorder()
	reqA.Header.Set("Authorization", "Bearer op-tok")
	admH.ServeHTTP(recA, reqA)
	if sub, ok, _ := store.GetPassSubscriptionByID(ctx, "sub_p2b_1"); recA.Code != http.StatusOK || !ok || sub.Status != "active" || sub.AbusePaceTier != billing.PassAbusePaceNone {
		t.Fatalf("admin clear failed: %d %+v", recA.Code, sub)
	}
}

func TestPassCatalogSeatFieldsJSON(t *testing.T) {
	store := openTestBillingStore(t)
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	cfg := store.PassPlanConfig()
	cfg.Tiers.Pass.MaxActiveSubscribers = 10
	cfg.Tiers.PassPlus.MaxActiveSubscribers = 4
	store.SetPassPlanConfig(cfg)

	h := NewHandler(Deps{
		GatewayServiceToken: "gw-tok",
		Store:               store,
		Logger:              zerolog.Nop(),
		Now:                 func() time.Time { return now },
	})
	req := httptest.NewRequest(http.MethodGet, PlansPrefix+"catalog", nil)
	req.Header.Set("Authorization", "Bearer gw-tok")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("catalog status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Pass struct {
			Tiers []struct {
				Tier       string `json:"tier"`
				SeatsTotal *int   `json:"seats_total"`
				SeatsLeft  *int   `json:"seats_left"`
				SoldOut    *bool  `json:"sold_out"`
			} `json:"tiers"`
		} `json:"pass"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal catalog: %v", err)
	}
	if len(resp.Pass.Tiers) != 2 {
		t.Fatalf("expected 2 pass tiers, got %d", len(resp.Pass.Tiers))
	}
	p0 := resp.Pass.Tiers[0]
	if p0.Tier != billing.PassTierStandard || p0.SeatsTotal == nil || *p0.SeatsTotal != 10 || p0.SeatsLeft == nil || *p0.SeatsLeft != 10 || p0.SoldOut == nil || *p0.SoldOut {
		t.Fatalf("unexpected pass tier json: %+v", p0)
	}
	p1 := resp.Pass.Tiers[1]
	if p1.Tier != billing.PassTierPlus || p1.SeatsTotal == nil || *p1.SeatsTotal != 4 || p1.SeatsLeft == nil || *p1.SeatsLeft != 4 || p1.SoldOut == nil || *p1.SoldOut {
		t.Fatalf("unexpected pass_plus tier json: %+v", p1)
	}
}
