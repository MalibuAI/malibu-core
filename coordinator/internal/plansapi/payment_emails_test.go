package plansapi

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/rs/zerolog"
)

func TestRecentPaymentEventsHandler(t *testing.T) {
	store, now, tok := openTestBillingStore(t), time.Date(2026, 12, 26, 3, 0, 0, 0, time.UTC), "svc-tok"
	h := NewRecentPaymentEventsHandler(RecentPaymentEventsDeps{GatewayServiceToken: tok, Store: store, Logger: zerolog.Nop(), Now: func() time.Time { return now }})
	do := func(m, p, b string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(m, p, nil)
		if b != "" {
			r.Header.Set("Authorization", "Bearer "+b)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	if do("GET", RecentPaymentEventsPath, "").Code != 401 || do("GET", RecentPaymentEventsPath, "bad").Code != 401 || do("POST", RecentPaymentEventsPath, tok).Code != 405 {
		t.Fatal("auth/method checks failed")
	}
	for _, q := range []string{"?max_age_minutes=4", "?max_age_minutes=1201", "?max_age_minutes=abc", "?limit=0", "?limit=501", "?after_ts=2026-12-26T02:00:00Z", "?after_event_id=plan:1", "?after_ts=bad&after_event_id=plan:1"} {
		if do("GET", RecentPaymentEventsPath+q, tok).Code != 400 {
			t.Fatalf("%s expected 400", q)
		}
	}
	if rec := do("GET", RecentPaymentEventsPath, tok); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"events":[]`) {
		t.Fatalf("empty: %d %s", rec.Code, rec.Body.String())
	}
	if _, err := store.CreditStripeDeposit(context.Background(), billing.StripeDepositInput{EventID: "e1", EventType: "payment_intent.succeeded", PaymentIntentID: "pi_h1", AccountID: "acct_1", StripeCustomerID: "cus_1", CheckoutSessionID: "cs_1", Source: "checkout", AmountCredits: 19e6}, now.Add(-5*time.Minute)); err != nil {
		t.Fatal(err)
	}
	rec := do("GET", RecentPaymentEventsPath+"?max_age_minutes=60&limit=10", tok)
	if rec.Code != 200 {
		t.Fatalf("GET: %d %s", rec.Code, rec.Body.String())
	}
	for _, leak := range []string{"email", "@", "cus_1", "cs_1"} {
		if strings.Contains(rec.Body.String(), leak) {
			t.Fatalf("leak %q: %s", leak, rec.Body.String())
		}
	}
	var out struct {
		Events []billing.RecentPaymentEvent `json:"events"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || len(out.Events) != 1 || out.Events[0].EventID != "prepaid:stripe:tx:stripe:pi_h1" || out.Events[0].Rail != "card" {
		t.Fatalf("events=%+v err=%v", out.Events, err)
	}
}
