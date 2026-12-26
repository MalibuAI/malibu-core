package prepaid

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/augstar/macprovider-coordinator/internal/billing"
)

func TestBuyerEmailFromHeaderValidation(t *testing.T) {
	valid := []string{
		"buyer@example.com",
		"first.last+tag@sub.example.co",
	}
	for _, v := range valid {
		req := httptest.NewRequest(http.MethodPost, "/", nil)
		req.Header.Set(BuyerEmailHeader, v)
		if got := BuyerEmailFromHeader(req); got != v {
			t.Fatalf("valid %q -> %q", v, got)
		}
	}
	invalid := [][]string{
		nil,
		{""},
		{" buyer@example.com"},
		{"buyer@example.com "},
		{"not-an-email"},
		{"a@b@c.com"},
		{"Name <buyer@example.com>"},
		{"a@b.com,c@d.com"},
		{strings.Repeat("a", 250) + "@b.com"},
		{"a@b.com", "c@d.com"},
		{"bad\x00@example.com"},
	}
	for _, vals := range invalid {
		req := httptest.NewRequest(http.MethodPost, "/", nil)
		for _, v := range vals {
			req.Header.Add(BuyerEmailHeader, v)
		}
		if got := BuyerEmailFromHeader(req); got != "" {
			t.Fatalf("invalid %v -> %q, want empty", vals, got)
		}
	}
}

func TestStripeCheckoutAndAutoRechargeFillCustomerEmail(t *testing.T) {
	var mu sync.Mutex
	customers := map[string]string{}
	custKeys := map[string]string{}
	createForms := map[string]url.Values{}
	updatePosts := map[string]int{}
	failUpdateFor := map[string]bool{"cus_fail": true}

	mockStripe := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		vals, _ := url.ParseQuery(string(body))
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/customers":
			acct := vals.Get("metadata[account_id]")
			id := "cus_" + acct
			if _, ok := customers[id]; !ok {
				customers[id] = ""
			}
			custKeys[acct] = r.Header.Get("Idempotency-Key")
			createForms[acct] = vals
			_ = json.NewEncoder(w).Encode(map[string]any{"id": id})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/customers/"):
			id := strings.TrimPrefix(r.URL.Path, "/v1/customers/")
			if failUpdateFor[id] {
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": "boom"}})
				return
			}
			email, ok := customers[id]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": "missing"}})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "email": email})
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/v1/customers/"):
			id := strings.TrimPrefix(r.URL.Path, "/v1/customers/")
			updatePosts[id]++
			if failUpdateFor[id] {
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": "boom"}})
				return
			}
			customers[id] = vals.Get("email")
			_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "email": customers[id]})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/checkout/sessions":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "cs_1", "url": "https://checkout.stripe.com/pay/cs_1"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mockStripe.Close()

	svc, store, nowp := newTestStripeService(t, mockStripe.URL)
	ctx := context.Background()

	doCheckout := func(acct, email string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, Prefix+"stripe/checkout", bytes.NewBufferString(`{"amount_usd":19,"save_payment_method":false}`))
		if email != "" {
			req.Header.Set(BuyerEmailHeader, email)
		}
		rec := httptest.NewRecorder()
		svc.createStripeCheckout(rec, req, acct)
		return rec
	}

	// 1. New customer gets email set after bind without changing POST /v1/customers idempotency key or form.
	if rec := doCheckout("acct_new", "buyer@example.com"); rec.Code != http.StatusCreated {
		t.Fatalf("new checkout: %d %s", rec.Code, rec.Body.String())
	}
	mu.Lock()
	if customers["cus_acct_new"] != "buyer@example.com" {
		t.Fatalf("new customer email = %q", customers["cus_acct_new"])
	}
	if custKeys["acct_new"] != "customer:acct_new" {
		t.Fatalf("customer idempotency key = %q", custKeys["acct_new"])
	}
	if createForms["acct_new"].Get("email") != "" {
		t.Fatal("POST /v1/customers must not include email")
	}
	mu.Unlock()

	// 2. Existing customer with empty email gets filled.
	mu.Lock()
	customers["cus_empty"] = ""
	mu.Unlock()
	if _, err := store.BindStripeCustomer(ctx, "acct_empty", "cus_empty", *nowp); err != nil {
		t.Fatal(err)
	}
	if rec := doCheckout("acct_empty", "filled@example.com"); rec.Code != http.StatusCreated {
		t.Fatalf("empty checkout: %d %s", rec.Code, rec.Body.String())
	}
	mu.Lock()
	if customers["cus_empty"] != "filled@example.com" {
		t.Fatalf("existing empty email = %q", customers["cus_empty"])
	}
	mu.Unlock()

	// 3. Existing email is never overwritten.
	mu.Lock()
	customers["cus_keep"] = "kept@example.com"
	mu.Unlock()
	if _, err := store.BindStripeCustomer(ctx, "acct_keep", "cus_keep", *nowp); err != nil {
		t.Fatal(err)
	}
	if rec := doCheckout("acct_keep", "other@example.com"); rec.Code != http.StatusCreated {
		t.Fatalf("keep checkout: %d %s", rec.Code, rec.Body.String())
	}
	mu.Lock()
	if customers["cus_keep"] != "kept@example.com" || updatePosts["cus_keep"] != 0 {
		t.Fatalf("existing email overwritten: %q posts=%d", customers["cus_keep"], updatePosts["cus_keep"])
	}
	mu.Unlock()

	// 4. Failure setting customer email does not block checkout.
	if _, err := store.BindStripeCustomer(ctx, "acct_fail", "cus_fail", *nowp); err != nil {
		t.Fatal(err)
	}
	if rec := doCheckout("acct_fail", "fail@example.com"); rec.Code != http.StatusCreated {
		t.Fatalf("fail checkout blocked: %d %s", rec.Code, rec.Body.String())
	}

	// 5. patchAutoRecharge fills bound customer email without blocking.
	mu.Lock()
	customers["cus_ar"] = ""
	mu.Unlock()
	if _, err := store.BindStripeCustomer(ctx, "acct_ar", "cus_ar", *nowp); err != nil {
		t.Fatal(err)
	}
	arReq := httptest.NewRequest(http.MethodPatch, Prefix+"auto-recharge", bytes.NewBufferString(`{"trigger_usd":5,"recharge_usd":20,"monthly_cap_usd":100}`))
	arReq.Header.Set(BuyerEmailHeader, "ar@example.com")
	arRec := httptest.NewRecorder()
	svc.patchAutoRecharge(arRec, arReq, "acct_ar")
	if arRec.Code != http.StatusOK {
		t.Fatalf("patchAutoRecharge: %d %s", arRec.Code, arRec.Body.String())
	}
	mu.Lock()
	if customers["cus_ar"] != "ar@example.com" {
		t.Fatalf("auto-recharge customer email = %q", customers["cus_ar"])
	}
	mu.Unlock()

	// 5b. Cooldown prevents repeated empty PATCHes from amplifying Stripe GET calls.
	arEmpty := httptest.NewRequest(http.MethodPatch, Prefix+"auto-recharge", bytes.NewBufferString(`{}`))
	arEmpty.Header.Set(BuyerEmailHeader, "ar@example.com")
	arEmptyRec := httptest.NewRecorder()
	svc.patchAutoRecharge(arEmptyRec, arEmpty, "acct_ar")
	if arEmptyRec.Code != http.StatusOK {
		t.Fatalf("patchAutoRecharge empty: %d %s", arEmptyRec.Code, arEmptyRec.Body.String())
	}
	mu.Lock()
	if updatePosts["cus_ar"] != 1 {
		t.Fatalf("expected cooldown to skip repeat email fill, posts=%d", updatePosts["cus_ar"])
	}
	mu.Unlock()

	// 6. patchAutoRecharge with failing customer email update still succeeds.
	arFailReq := httptest.NewRequest(http.MethodPatch, Prefix+"auto-recharge", bytes.NewBufferString(`{"trigger_usd":5,"recharge_usd":20,"monthly_cap_usd":100}`))
	arFailReq.Header.Set(BuyerEmailHeader, "fail@example.com")
	arFailRec := httptest.NewRecorder()
	svc.patchAutoRecharge(arFailRec, arFailReq, "acct_fail")
	if arFailRec.Code != http.StatusOK {
		t.Fatalf("patchAutoRecharge fail blocked: %d %s", arFailRec.Code, arFailRec.Body.String())
	}

	// Ensure unused import guard stays clean if Store changes.
	var _ = billing.AutoRechargeSettings{}
}
