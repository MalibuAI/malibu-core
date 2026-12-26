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
	"time"
)

func TestBuyerEmailFromHeaderValidation(t *testing.T) {
	for _, v := range []string{"buyer@example.com", "a.b+tag@sub.example.co"} {
		req := httptest.NewRequest(http.MethodPost, "/", nil)
		req.Header.Set(BuyerEmailHeader, v)
		if got := BuyerEmailFromHeader(req); got != v {
			t.Fatalf("valid %q -> %q", v, got)
		}
	}
	for _, vals := range [][]string{nil, {""}, {" x@y.com"}, {"x@y.com "}, {"bad"}, {"a@b@c.com"}, {"N <a@b.com>"}, {"a@b.com,c@d.com"}, {strings.Repeat("a", 250) + "@b.com"}, {"a@b.com", "c@d.com"}, {"a\x00@b.com"}} {
		req := httptest.NewRequest(http.MethodPost, "/", nil)
		for _, v := range vals {
			req.Header.Add(BuyerEmailHeader, v)
		}
		if got := BuyerEmailFromHeader(req); got != "" {
			t.Fatalf("invalid %v -> %q", vals, got)
		}
	}
}

func TestStripeCheckoutAndAutoRechargeFillCustomerEmail(t *testing.T) {
	var mu sync.Mutex
	custs, keys, posts := map[string]string{}, map[string]string{}, map[string]int{}
	forms := map[string]url.Values{}
	stripeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		v, _ := url.ParseQuery(string(b))
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/customers":
			acct := v.Get("metadata[account_id]")
			id := "cus_" + acct
			keys[acct], forms[acct] = r.Header.Get("Idempotency-Key"), v
			_ = json.NewEncoder(w).Encode(map[string]any{"id": id})
		case strings.HasPrefix(r.URL.Path, "/v1/customers/"):
			id := strings.TrimPrefix(r.URL.Path, "/v1/customers/")
			if r.Method == http.MethodPost {
				posts[id]++
			}
			if id == "cus_fail" {
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": "boom"}})
				return
			}
			if r.Method == http.MethodPost {
				custs[id] = v.Get("email")
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "email": custs[id]})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/checkout/sessions":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "cs_1", "url": "https://checkout.stripe.com/pay/cs_1"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer stripeSrv.Close()

	svc, store, nowp := newTestStripeService(t, stripeSrv.URL)
	ctx := context.Background()
	co := func(acct, email string) {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, Prefix+"stripe/checkout", bytes.NewBufferString(`{"amount_usd":19,"save_payment_method":false}`))
		if email != "" {
			r.Header.Set(BuyerEmailHeader, email)
		}
		w := httptest.NewRecorder()
		svc.createStripeCheckout(w, r, acct)
		if w.Code != http.StatusCreated {
			t.Fatalf("checkout %s: %d %s", acct, w.Code, w.Body.String())
		}
	}

	co("acct_new", "buyer@example.com")
	if custs["cus_acct_new"] != "buyer@example.com" || keys["acct_new"] != "customer:acct_new" || forms["acct_new"].Get("email") != "" {
		t.Fatalf("new: email=%q key=%q", custs["cus_acct_new"], keys["acct_new"])
	}
	for acct, email := range map[string]string{"acct_empty": "", "acct_keep": "kept@example.com", "acct_fail": "", "acct_ar": ""} {
		id := strings.Replace(acct, "acct_", "cus_", 1)
		custs[id] = email
		if _, err := store.BindStripeCustomer(ctx, acct, id, *nowp); err != nil {
			t.Fatal(err)
		}
	}
	co("acct_empty", "filled@example.com")
	co("acct_keep", "other@example.com")
	co("acct_fail", "fail@example.com")
	if custs["cus_empty"] != "filled@example.com" || custs["cus_keep"] != "kept@example.com" || posts["cus_keep"] != 0 {
		t.Fatalf("existing: empty=%q keep=%q posts=%d", custs["cus_empty"], custs["cus_keep"], posts["cus_keep"])
	}

	patch := func(acct, body, email string) {
		t.Helper()
		r := httptest.NewRequest(http.MethodPatch, Prefix+"auto-recharge", bytes.NewBufferString(body))
		r.Header.Set(BuyerEmailHeader, email)
		w := httptest.NewRecorder()
		svc.patchAutoRecharge(w, r, acct)
		if w.Code != http.StatusOK {
			t.Fatalf("patch %s: %d %s", acct, w.Code, w.Body.String())
		}
	}
	patch("acct_ar", `{"trigger_usd":5,"recharge_usd":20,"monthly_cap_usd":100}`, "ar@example.com")
	patch("acct_ar", `{}`, "ar@example.com")
	patch("acct_fail", `{"trigger_usd":5}`, "fail@example.com")
	svc.background.Wait()
	if custs["cus_ar"] != "ar@example.com" || posts["cus_ar"] != 1 {
		t.Fatalf("ar: email=%q posts=%d", custs["cus_ar"], posts["cus_ar"])
	}
	// Cooldown expires after 10m, shortens to 1m on failure, and evicts at 4096 entries.
	t0 := *nowp
	if !svc.allowCustomerEmailFill("acct_cd", t0) || svc.allowCustomerEmailFill("acct_cd", t0.Add(9*time.Minute)) || !svc.allowCustomerEmailFill("acct_cd", t0.Add(10*time.Minute)) {
		t.Fatal("10m cooldown expiry mismatch")
	}
	svc.shortenCustomerEmailCooldown("acct_cd", t0.Add(10*time.Minute))
	if svc.allowCustomerEmailFill("acct_cd", t0.Add(10*time.Minute+30*time.Second)) || !svc.allowCustomerEmailFill("acct_cd", t0.Add(11*time.Minute)) {
		t.Fatal("1m failure cooldown mismatch")
	}
	// At capacity with active entries, new fills are skipped instead of clearing active cooldowns.
	for i := 0; i < stripeCustomerEmailMaxCache; i++ {
		svc.allowCustomerEmailFill("acct_ev_"+strings.Repeat("x", i%4)+time.Duration(i).String(), t0.Add(20*time.Minute))
	}
	if svc.allowCustomerEmailFill("acct_overflow", t0.Add(20*time.Minute)) {
		t.Fatal("expected full active cache to skip new fill instead of clearing")
	}
	if len(svc.emailFillUntilByAcct) != stripeCustomerEmailMaxCache {
		t.Fatalf("expected active cache preserved at cap, got %d", len(svc.emailFillUntilByAcct))
	}
	if !svc.allowCustomerEmailFill("acct_overflow", t0.Add(31*time.Minute)) {
		t.Fatal("expected expired entries to sweep out after cooldown")
	}
	if len(svc.emailFillUntilByAcct) != 1 {
		t.Fatalf("expected expired entries evicted leaving 1 entry, got %d", len(svc.emailFillUntilByAcct))
	}
}
