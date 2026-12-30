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
	revokeRes      billing.PassRevokeResult
	stripeCanceled bool
	refunded       bool
	revokeErr      error
}

func (s *stubPassCard) CreatePassCheckout(_ context.Context, _ prepaid.PassCheckoutRequest) (prepaid.UnlimitedCheckoutResult, error) {
	return prepaid.UnlimitedCheckoutResult{}, nil
}

func (s *stubPassCard) CancelPass(_ context.Context, _ string) error { return nil }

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
