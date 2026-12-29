package plansapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/rs/zerolog"
)

type stubUnlimitedCanceler struct {
	calls [][]string
	err   error
	count int
}

func (s *stubUnlimitedCanceler) CancelUnlimitedSubscriptionsAtStripe(_ context.Context, _ string, subIDs []string) (int, error) {
	cp := append([]string(nil), subIDs...)
	s.calls = append(s.calls, cp)
	if s.err != nil {
		return 0, s.err
	}
	return s.count, nil
}

func TestAdminUnlimitedRevokeCancelsStripeAndRetriesIdempotently(t *testing.T) {
	ctx := context.Background()
	store := openTestBillingStore(t)
	cfg := config.DefaultUnlimitedPlanConfig()
	cfg.SalesEnabled = true
	cfg.RevocationEnabled = true
	cfg.MaxActiveSubscribers = 1
	store.SetUnlimitedPlanConfig(cfg)

	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	seedDeposit(t, store, "acct_sub_rev", "n1", billing.UnlimitedPriceCredits, now)
	if _, err := store.SubscribeUnlimited(ctx, "acct_sub_rev", "", now); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertUnlimitedSubscription(ctx, billing.UnlimitedSubscriptionWrite{
		AccountID:            "acct_sub_rev",
		StripeSubscriptionID: "sub_rev_1",
		StripeCustomerID:     "cus_rev_1",
		Mode:                 billing.UnlimitedModeMonthly,
		Agents:               1,
		Status:               "active",
	}, now); err != nil {
		t.Fatal(err)
	}

	canceler := &stubUnlimitedCanceler{err: errors.New("stripe down")}
	h := NewAdminHandler(AdminDeps{
		OperatorKey:       "op-secret",
		Store:             store,
		UnlimitedCanceler: canceler,
		Logger:            zerolog.Nop(),
		Now:               func() time.Time { return now.Add(time.Hour) },
	})
	body := `{"account_id":"acct_sub_rev","reason":"operator_abuse","restore_credits":false,"idempotency_key":"rev-stripe-1"}`
	call := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, AdminUnlimitedRevokePath, bytes.NewReader([]byte(body)))
		req.Header.Set("Authorization", "Bearer op-secret")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// First attempt revokes in ledger, fails Stripe cancel -> 502.
	rec := call()
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("first revoke expected 502, got %d: %s", rec.Code, rec.Body.String())
	}
	if len(canceler.calls) != 1 || len(canceler.calls[0]) != 1 || canceler.calls[0][0] != "sub_rev_1" {
		t.Fatalf("unexpected first cancel calls: %+v", canceler.calls)
	}

	// Idempotent retry replays RevokedSubscriptionIDs and cancels at Stripe -> 200.
	canceler.err = nil
	canceler.count = 1
	rec = call()
	if rec.Code != http.StatusOK {
		t.Fatalf("retry revoke expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if len(canceler.calls) != 2 || len(canceler.calls[1]) != 1 || canceler.calls[1][0] != "sub_rev_1" {
		t.Fatalf("unexpected retry cancel calls: %+v", canceler.calls)
	}
	var resp struct {
		billing.RevokeUnlimitedResult
		StripeCanceled bool `json:"stripe_canceled"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if !resp.StripeCanceled || len(resp.RevokedSubscriptionIDs) != 1 || resp.RevokedSubscriptionIDs[0] != "sub_rev_1" {
		t.Fatalf("unexpected retry response: %+v", resp)
	}
}
