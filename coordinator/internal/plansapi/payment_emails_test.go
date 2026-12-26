package plansapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/rs/zerolog"
)

func TestRecentPaymentEventsHandler(t *testing.T) {
	store := openTestBillingStore(t)
	now := time.Date(2026, 12, 26, 3, 0, 0, 0, time.UTC)
	token := "svc-token-payments"

	h := NewRecentPaymentEventsHandler(RecentPaymentEventsDeps{
		GatewayServiceToken: token,
		Store:               store,
		Logger:              zerolog.Nop(),
		Now:                 func() time.Time { return now },
	})

	do := func(method, path, bearer string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, nil)
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	if rec := do(http.MethodGet, RecentPaymentEventsPath, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing auth: %d", rec.Code)
	}
	if rec := do(http.MethodGet, RecentPaymentEventsPath, "wrong"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong auth: %d", rec.Code)
	}
	if rec := do(http.MethodPost, RecentPaymentEventsPath, token); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST: %d", rec.Code)
	}
	for _, bad := range []string{
		"?max_age_minutes=4",
		"?max_age_minutes=1381",
		"?max_age_minutes=abc",
		"?limit=0",
		"?limit=501",
		"?limit=nope",
		"?after_ts=2026-12-26T02:00:00Z",
		"?after_event_id=plan:1",
		"?after_ts=not-a-time&after_event_id=plan:1",
	} {
		if rec := do(http.MethodGet, RecentPaymentEventsPath+bad, token); rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: got %d, want 400", bad, rec.Code)
		}
	}

	// Empty list.
	rec := do(http.MethodGet, RecentPaymentEventsPath, token)
	if rec.Code != http.StatusOK {
		t.Fatalf("empty GET: %d %s", rec.Code, rec.Body.String())
	}
	var emptyOut struct {
		Object string                       `json:"object"`
		Events []billing.RecentPaymentEvent `json:"events"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &emptyOut); err != nil {
		t.Fatal(err)
	}
	if emptyOut.Object != "list" || emptyOut.Events == nil || len(emptyOut.Events) != 0 {
		t.Fatalf("empty = %+v", emptyOut)
	}

	// Insert one credited payment and verify response shape contains no PII.
	ctx := context.Background()
	_, err := store.CreditStripeDeposit(ctx, billing.StripeDepositInput{
		EventID:           "evt_1",
		EventType:         "payment_intent.succeeded",
		PaymentIntentID:   "pi_handler_1",
		AccountID:         "acct_pay_1",
		StripeCustomerID:  "cus_pay_1",
		CheckoutSessionID: "cs_pay_1",
		Source:            "checkout",
		AmountCredits:     19_000_000,
	}, now.Add(-5*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	rec = do(http.MethodGet, RecentPaymentEventsPath+"?max_age_minutes=60&limit=10", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET: %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, leak := range []string{"email", "@", "cus_pay_1", "cs_pay_1"} {
		if strings.Contains(body, leak) {
			t.Fatalf("unexpected field/value %q in response: %s", leak, body)
		}
	}
	var out struct {
		Events []billing.RecentPaymentEvent `json:"events"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Events) != 1 || out.Events[0].EventID != "prepaid:stripe:tx:stripe:pi_handler_1" || out.Events[0].Rail != "card" {
		t.Fatalf("events = %+v", out.Events)
	}
}
