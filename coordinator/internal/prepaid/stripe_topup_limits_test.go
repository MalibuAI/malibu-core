package prepaid

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/billing/billingtest"
	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/requestlog"
)

// topUpStripe answers the Stripe calls of a checkout and an off-session
// charge, and keeps the forms it received by path.
func topUpStripe(t *testing.T) (*httptest.Server, map[string][]url.Values) {
	t.Helper()
	forms := map[string][]url.Values{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		forms[r.URL.Path] = append(forms[r.URL.Path], r.PostForm)
		reply := map[string]any{"id": "cus_1"}
		switch r.URL.Path {
		case "/v1/checkout/sessions":
			reply = map[string]any{"id": "cs_1", "url": "https://checkout.stripe.com/pay/cs_1"}
		case "/v1/payment_intents":
			reply = map[string]any{"id": "pi_auto", "status": "succeeded", "amount_received": 2500, "currency": "usd"}
		}
		_ = json.NewEncoder(w).Encode(reply)
	}))
	t.Cleanup(srv.Close)
	return srv, forms
}

func postCheckout(svc *Service, account, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, Prefix+"stripe/checkout", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer gw-secret")
	req.Header.Set(AccountIDHeader, account)
	rec := httptest.NewRecorder()
	svc.ServeHTTP(rec, req)
	return rec
}

func postTopUpWebhook(t *testing.T, svc *Service, payload string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, Prefix+"stripe/webhook", strings.NewReader(payload))
	req.Header.Set("Authorization", "Bearer gw-secret")
	req.Header.Set("Stripe-Signature", signStripePayload(t, []byte(payload), "whsec_test_secret_123", svc.now()))
	rec := httptest.NewRecorder()
	svc.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("webhook status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func requireTopUpError(t *testing.T, rec *httptest.ResponseRecorder, code, message string) {
	t.Helper()
	var env struct {
		Error struct{ Type, Code, Message string }
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusForbidden || env.Error.Code != code || !strings.Contains(env.Error.Message, message) {
		t.Fatalf("status=%d body=%s, want 403 %s %q", rec.Code, rec.Body.String(), code, message)
	}
}

// SPEC-052-R008: a checkout over a limit is refused before any Stripe call;
// a webhook for money already received credits it all the same.
func TestStripeCheckoutTopUpLimits(t *testing.T) {
	srv, forms := topUpStripe(t)
	svc, store, _ := newTestStripeService(t, srv.URL)
	svc.cfg.Stripe.TopUpLimit24hCredits = 100_000_000
	svc.cfg.Stripe.TopUpLimit30dCredits = 120_000_000

	requireTopUpError(t, postCheckout(svc, "acct_1", `{"amount_usd":100.01}`), "topup_limit_reached", "$100.000000 per 24 hours; $100.000000 can be added now")
	if len(forms) != 0 {
		t.Fatalf("a refused checkout called Stripe: %v", forms)
	}
	if rec := postCheckout(svc, "acct_1", `{"amount_usd":100}`); rec.Code != http.StatusCreated {
		t.Fatalf("checkout at the limit: %d %s", rec.Code, rec.Body.String())
	}

	postTopUpWebhook(t, svc, `{"id":"evt_1","type":"payment_intent.succeeded","livemode":false,"data":{"object":{"id":"pi_1","customer":"cus_1","currency":"usd","amount_received":11000,"metadata":{"account_id":"acct_1","credits":"110000000","source":"checkout","product":"balance_topup"}}}}`)
	requireTopUpError(t, postCheckout(svc, "acct_1", `{"amount_usd":9}`), "topup_limit_reached", "no further top-up fits now")
	postTopUpWebhook(t, svc, `{"id":"evt_2","type":"payment_intent.succeeded","livemode":false,"data":{"object":{"id":"pi_2","customer":"cus_1","currency":"usd","amount_received":40000,"metadata":{"account_id":"acct_1","credits":"400000000","source":"checkout","product":"balance_topup"}}}}`)
	if bal, err := store.PrepaidBalanceFor(context.Background(), "acct_1"); err != nil || bal.PaidCredits != 510_000_000 {
		t.Fatalf("balance %+v err %v", bal, err)
	}
}

func TestStripeCheckoutRefusesADisputedCard(t *testing.T) {
	srv, _ := topUpStripe(t)
	svc, store, now := newTestStripeService(t, srv.URL)
	ctx := context.Background()
	for _, account := range []string{"acct_a", "acct_b"} {
		if _, err := store.CreditStripeDeposit(ctx, billing.StripeDepositInput{
			EventID: "evt_" + account, EventType: "payment_intent.succeeded", PaymentIntentID: "pi_" + account, AccountID: account,
			StripeCustomerID: "cus_" + account, AmountCredits: 20_000_000, CardFingerprint: "fpShared1",
		}, *now); err != nil {
			t.Fatal(err)
		}
	}
	if rec := postCheckout(svc, "acct_b", `{"amount_usd":25}`); rec.Code != http.StatusCreated {
		t.Fatalf("before the dispute: %d %s", rec.Code, rec.Body.String())
	}
	if _, err := store.ApplyStripeDisputeCreated(ctx, "evt_d", "dp_1", "pi_acct_a", 20_000_000, *now); err != nil {
		t.Fatal(err)
	}
	requireTopUpError(t, postCheckout(svc, "acct_b", `{"amount_usd":25}`), "stripe_account_frozen", "Card payments are suspended")
}

// Every top-up session and PaymentIntent carries the product marker.
func TestStripeTopUpsCarryTheProductMarker(t *testing.T) {
	srv, forms := topUpStripe(t)
	svc, _, _ := newTestStripeService(t, srv.URL)
	if rec := postCheckout(svc, "acct_1", `{"amount_usd":25}`); rec.Code != http.StatusCreated {
		t.Fatalf("checkout: %d %s", rec.Code, rec.Body.String())
	}
	if _, _, err := svc.stripeClient.CreateOffSessionPaymentIntent(context.Background(), stripeOffSessionPIReq{AccountID: "acct_1", CustomerID: "cus_1", PaymentMethodID: "pm_1", AmountCents: 2500, Credits: 25_000_000, AttemptID: "a1"}); err != nil {
		t.Fatal(err)
	}
	for path, keys := range map[string][]string{
		"/v1/checkout/sessions": {"metadata[product]", "payment_intent_data[metadata][product]"},
		"/v1/payment_intents":   {"metadata[product]"},
	} {
		for _, key := range keys {
			if len(forms[path]) != 1 || forms[path][0].Get(key) != "balance_topup" {
				t.Fatalf("%s %s: %v", path, key, forms[path])
			}
		}
	}
}

// A payment without the marker is credited and logged.
func TestStripeWebhookCreditsUnmarkedTopUps(t *testing.T) {
	const warning = "without the top-up product marker"
	for _, tc := range []struct {
		name, metadata string
		want           string
	}{
		{"marked", `"credits":"25000000","source":"checkout","product":"balance_topup"`, ""},
		{"known shape", `"credits":"25000000","source":"checkout"`, `"known_topup_shape":true`},
		{"account only", `"promo":"x"`, `"known_topup_shape":false`},
	} {
		for _, event := range []string{
			`{"id":"evt_1","type":"payment_intent.succeeded","livemode":false,"data":{"object":{"id":"pi_1","customer":"cus_1","currency":"usd","amount_received":2500,"metadata":{"account_id":"acct_1",%s}}}}`,
			`{"id":"evt_1","type":"checkout.session.completed","livemode":false,"data":{"object":{"id":"cs_1","customer":"cus_1","payment_intent":"pi_1","payment_status":"paid","currency":"usd","amount_total":2500,"metadata":{"account_id":"acct_1",%s}}}}`,
		} {
			t.Run(tc.name, func(t *testing.T) {
				srv, _ := topUpStripe(t)
				svc, store, _ := newTestStripeService(t, srv.URL)
				var logs bytes.Buffer
				svc.cfg.Logger = zerolog.New(&logs)
				postTopUpWebhook(t, svc, strings.Replace(event, "%s", tc.metadata, 1))
				if bal, err := store.PrepaidBalanceFor(context.Background(), "acct_1"); err != nil || bal.PaidCredits != 25_000_000 {
					t.Fatalf("balance %+v err %v", bal, err)
				}
				if got := strings.Contains(logs.String(), warning); got != (tc.want != "") || !strings.Contains(logs.String(), tc.want) {
					t.Fatalf("log %q, want %q", logs.String(), tc.want)
				}
			})
		}
	}
}

// checkoutStripe is a Stripe that numbers its sessions and refuses to expire
// the ones in paid.
func checkoutStripe(t *testing.T, svcFail *bool, paid map[string]bool) (*httptest.Server, *[]string, *[]url.Values) {
	t.Helper()
	var expired []string
	var forms []url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if id, ok := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, "/v1/checkout/sessions/"), "/expire"); ok {
			if paid[id] {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"type":"invalid_request_error","message":"not open"}}`))
				return
			}
			expired = append(expired, id)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "status": "expired"})
			return
		}
		if r.URL.Path == "/v1/checkout/sessions" {
			if *svcFail {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			forms = append(forms, r.PostForm)
			id := fmt.Sprintf("cs_%d", len(forms))
			_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "url": "https://checkout.stripe.com/pay/" + id})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "cus_1"})
	}))
	t.Cleanup(srv.Close)
	return srv, &expired, &forms
}

// SPEC-052-R008: started checkouts count. A new checkout that fits only
// without the account's unpaid ones expires and replaces them.
func TestStripeCheckoutReplacesAnUnpaidOne(t *testing.T) {
	fail, paid := false, map[string]bool{}
	srv, expired, forms := checkoutStripe(t, &fail, paid)
	svc, _, now := newTestStripeService(t, srv.URL)
	svc.cfg.Stripe.TopUpLimit24hCredits = 100_000_000
	ok := func(body string) {
		t.Helper()
		if rec := postCheckout(svc, "acct_1", body); rec.Code != http.StatusCreated {
			t.Fatalf("%s: %d %s", body, rec.Code, rec.Body)
		}
	}
	// Several open checkouts stand side by side while they fit.
	ok(`{"amount_usd":40}`)
	ok(`{"amount_usd":40}`)
	if len(*expired) != 0 {
		t.Fatalf("expired %v although both fit", *expired)
	}
	form := (*forms)[0]
	if form.Get("expires_at") != fmt.Sprint(now.Add(billing.CardCheckoutSessionTTL).Unix()) || form.Get("metadata[reservation_id]") == "" ||
		form.Get("metadata[reservation_id]") != form.Get("payment_intent_data[metadata][reservation_id]") {
		t.Fatalf("session form %v", form)
	}
	ok(`{"amount_usd":60}`)
	if strings.Join(*expired, ",") != "cs_1,cs_2" && strings.Join(*expired, ",") != "cs_2,cs_1" {
		t.Fatalf("expired %v, want both earlier sessions", *expired)
	}

	// A session that was just paid keeps its amount.
	paid["cs_3"] = true
	requireTopUpError(t, postCheckout(svc, "acct_1", `{"amount_usd":60}`), "topup_limit_reached", "$40.000000 can be added now")
	postTopUpWebhook(t, svc, `{"id":"evt_1","type":"checkout.session.completed","livemode":false,"data":{"object":{"id":"cs_3","customer":"cus_1","payment_intent":"pi_1","payment_status":"paid","currency":"usd","amount_total":6000,"metadata":{"account_id":"acct_1","credits":"60000000","source":"checkout","product":"balance_topup"}}}}`)
	ok(`{"amount_usd":40}`)
	requireTopUpError(t, postCheckout(svc, "acct_1", `{"amount_usd":41}`), "topup_limit_reached", "$40.000000 can be added now")

	// Stripe's expiry event frees the amount.
	paid["cs_4"] = true
	requireTopUpError(t, postCheckout(svc, "acct_1", `{"amount_usd":30}`), "topup_limit_reached", "24 hours")
	postTopUpWebhook(t, svc, `{"id":"evt_x","type":"checkout.session.expired","livemode":false,"data":{"object":{"id":"cs_4","mode":"payment","customer":"cus_1","metadata":{"account_id":"acct_1"}}}}`)

	// So does a session Stripe refused to create.
	fail = true
	if rec := postCheckout(svc, "acct_1", `{"amount_usd":40}`); rec.Code != http.StatusBadGateway {
		t.Fatalf("failed creation: %d", rec.Code)
	}
	fail = false
	ok(`{"amount_usd":40}`)
}

func postCheckoutKey(ctx context.Context, svc *Service, account, key, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, Prefix+"stripe/checkout", strings.NewReader(body)).WithContext(ctx)
	req.Header.Set("Authorization", "Bearer gw-secret")
	req.Header.Set(AccountIDHeader, account)
	req.Header.Set("Idempotency-Key", key)
	rec := httptest.NewRecorder()
	svc.ServeHTTP(rec, req)
	return rec
}

// keyedStripe is a Stripe that keeps one session per idempotency key and
// answers a creation with status when that is not 0.
type keyedStripe struct {
	mu      sync.Mutex
	status  int
	errType string
	hold    chan struct{}
	arrived chan struct{}
	// lose answers a creation with 500 although the session exists.
	lose bool
	// broken keys answer every creation with 500 and have no session.
	broken       map[string]bool
	breakNew     bool
	reservations map[string]string
	sessions     map[string]string
	expired      []string
	ended        map[string]bool
}

func (k *keyedStripe) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	if id, ok := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, "/v1/checkout/sessions/"), "/expire"); ok {
		k.mu.Lock()
		defer k.mu.Unlock()
		if k.ended[id] {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		k.expired = append(k.expired, id)
		_ = json.NewEncoder(w).Encode(map[string]any{"id": id})
		return
	}
	if id, ok := strings.CutPrefix(r.URL.Path, "/v1/checkout/sessions/"); ok {
		k.mu.Lock()
		defer k.mu.Unlock()
		status := "open"
		if k.ended[id] || slices.Contains(k.expired, id) {
			status = "expired"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "status": status})
		return
	}
	if r.URL.Path == "/v1/checkout/sessions" && r.Method == http.MethodGet {
		k.mu.Lock()
		defer k.mu.Unlock()
		data := []map[string]any{}
		for id, reservation := range k.reservations {
			data = append(data, map[string]any{"id": id, "url": "https://checkout.stripe.com/pay/" + id, "metadata": map[string]string{"reservation_id": reservation}})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": data})
		return
	}
	if r.URL.Path != "/v1/checkout/sessions" {
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "cus_1"})
		return
	}
	if k.arrived != nil {
		k.arrived <- struct{}{}
		<-k.hold
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.status != 0 {
		w.WriteHeader(k.status)
		_, _ = fmt.Fprintf(w, `{"error":{"type":%q}}`, k.errType)
		return
	}
	key := r.Header.Get("Idempotency-Key")
	if k.breakNew && k.sessions[key] == "" {
		if k.broken == nil {
			k.broken = map[string]bool{}
		}
		k.broken[key] = true
	}
	if k.broken[key] {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	if k.sessions[key] == "" {
		k.sessions[key] = fmt.Sprintf("cs_%d", len(k.sessions)+1)
		if k.reservations == nil {
			k.reservations = map[string]string{}
		}
		k.reservations[k.sessions[key]] = r.PostForm.Get("metadata[reservation_id]")
	}
	id := k.sessions[key]
	if k.lose {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "url": "https://checkout.stripe.com/pay/" + id})
}

// Two requests with one key share a session and its reservation, also when the
// first buyer connection is gone before Stripe answers.
func TestStripeCheckoutSharedKeyWithACancelledRequest(t *testing.T) {
	stripe := &keyedStripe{sessions: map[string]string{}, hold: make(chan struct{}), arrived: make(chan struct{}, 2)}
	srv := httptest.NewServer(stripe)
	t.Cleanup(srv.Close)
	svc, _, _ := newTestStripeService(t, srv.URL)
	svc.cfg.Stripe.TopUpLimit24hCredits = 100_000_000
	ctx, cancel := context.WithCancel(context.Background())
	recs := make([]*httptest.ResponseRecorder, 2)
	var wg sync.WaitGroup
	for i, c := range []context.Context{ctx, context.Background()} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			recs[i] = postCheckoutKey(c, svc, "acct_1", "key-1", `{"amount_usd":60}`)
		}()
		<-stripe.arrived
	}
	cancel()
	close(stripe.hold)
	wg.Wait()
	stripe.arrived = nil
	if recs[1].Code != http.StatusCreated || !strings.Contains(recs[1].Body.String(), `"cs_1"`) || len(stripe.sessions) != 1 {
		t.Fatalf("second request: %d %s, sessions %v", recs[1].Code, recs[1].Body, stripe.sessions)
	}
	// 60 is counted once, so 40 fits beside it and nothing is replaced.
	if rec := postCheckoutKey(context.Background(), svc, "acct_1", "key-2", `{"amount_usd":40}`); rec.Code != http.StatusCreated || len(stripe.expired) != 0 {
		t.Fatalf("beside it: %d %s, expired %v", rec.Code, rec.Body, stripe.expired)
	}
	rec := postCheckoutKey(context.Background(), svc, "acct_1", "key-1", `{"amount_usd":61}`)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "idempotency_key_reused") {
		t.Fatalf("another amount: %d %s", rec.Code, rec.Body)
	}
}

// Only a definite refusal by Stripe gives the amount back at once.
func TestStripeCheckoutKeepsTheAmountWhenTheOutcomeIsUnknown(t *testing.T) {
	for _, tc := range []struct {
		status  int
		errType string
		freed   bool
	}{
		{http.StatusBadRequest, "invalid_request_error", true},
		{http.StatusBadRequest, "idempotency_error", false},
		{http.StatusConflict, "invalid_request_error", false},
		{http.StatusTooManyRequests, "invalid_request_error", false},
		{http.StatusInternalServerError, "api_error", false},
	} {
		stripe := &keyedStripe{sessions: map[string]string{}, status: tc.status, errType: tc.errType}
		srv := httptest.NewServer(stripe)
		svc, _, _ := newTestStripeService(t, srv.URL)
		svc.cfg.Stripe.TopUpLimit24hCredits = 100_000_000
		if rec := postCheckout(svc, "acct_1", `{"amount_usd":60}`); rec.Code != http.StatusBadGateway {
			t.Fatalf("%+v: %d", tc, rec.Code)
		}
		stripe.status = 0
		if rec := postCheckout(svc, "acct_1", `{"amount_usd":60}`); (rec.Code == http.StatusCreated) != tc.freed {
			t.Fatalf("%+v: next checkout %d %s", tc, rec.Code, rec.Body)
		}
		srv.Close()
	}
}

// While the outcome of a checkout is unknown, a refusal names it and its end,
// and the same key gets its session.
func TestStripeCheckoutPendingAfterALostAnswer(t *testing.T) {
	stripe := &keyedStripe{sessions: map[string]string{}, ended: map[string]bool{}, lose: true}
	srv := httptest.NewServer(stripe)
	t.Cleanup(srv.Close)
	svc, _, now := newTestStripeService(t, srv.URL)
	svc.cfg.Stripe.TopUpLimit24hCredits = 100_000_000
	try := func(key, body string) *httptest.ResponseRecorder {
		return postCheckoutKey(context.Background(), svc, "acct_1", key, body)
	}
	if rec := try("k1", `{"amount_usd":60}`); rec.Code != http.StatusBadGateway {
		t.Fatalf("lost answer: %d", rec.Code)
	}
	stripe.lose = false
	requireTopUpError(t, try("k2", `{"amount_usd":60}`), "topup_limit_reached", "An earlier card top-up is still pending. It counts toward the limit of $100.000000 per 24 hours until it is paid or ends, at the latest at 2026-12-11 12:50 UTC; $40.000000 can be added now")
	requireTopUpError(t, try("k2", `{"amount_usd":101}`), "topup_limit_reached", "Card top-ups are limited to")
	if rec := try("k1", `{"amount_usd":60,"save_payment_method":true}`); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "idempotency_key_reused") {
		t.Fatalf("other options: %d %s", rec.Code, rec.Body)
	}
	*now = now.Add(10 * time.Minute)
	if rec := try("k1", `{"amount_usd":60}`); rec.Code != http.StatusCreated || !strings.Contains(rec.Body.String(), `"cs_1"`) {
		t.Fatalf("resume: %d %s", rec.Code, rec.Body)
	}
	// The session ended without an event: the key starts another, and a
	// checkout with another key replaces that one the same way.
	stripe.ended["cs_1"] = true
	if rec := try("k1", `{"amount_usd":60}`); rec.Code != http.StatusCreated || !strings.Contains(rec.Body.String(), `"cs_2"`) {
		t.Fatalf("after the end: %d %s", rec.Code, rec.Body)
	}
	stripe.ended["cs_2"] = true
	if rec := try("k3", `{"amount_usd":60}`); rec.Code != http.StatusCreated || !strings.Contains(rec.Body.String(), `"cs_3"`) {
		t.Fatalf("another key: %d %s", rec.Code, rec.Body)
	}
}

// Stripe repeats a stored server error under the same key. Two minutes later
// the sessions at Stripe say whether there is one to return; without one the
// key starts another, and only that one counts.
func TestStripeCheckoutRetriesAfterAStoredError(t *testing.T) {
	stripe := &keyedStripe{sessions: map[string]string{}, ended: map[string]bool{}, breakNew: true}
	srv := httptest.NewServer(stripe)
	t.Cleanup(srv.Close)
	svc, _, now := newTestStripeService(t, srv.URL)
	svc.cfg.Stripe.TopUpLimit24hCredits = 100_000_000
	try := func(key, body string, code int, session string) {
		t.Helper()
		if rec := postCheckoutKey(context.Background(), svc, "acct_1", key, body); rec.Code != code || !strings.Contains(rec.Body.String(), session) {
			t.Fatalf("%s: %d %s, want %d %s", key, rec.Code, rec.Body, code, session)
		}
	}
	try("k1", `{"amount_usd":60}`, http.StatusBadGateway, "")
	stripe.breakNew = false
	*now = now.Add(time.Minute)
	try("k1", `{"amount_usd":60}`, http.StatusBadGateway, "")
	*now = now.Add(time.Minute)
	try("k1", `{"amount_usd":60}`, http.StatusCreated, `"cs_1"`)
	try("k2", `{"amount_usd":40}`, http.StatusCreated, `"cs_2"`)
	// The answer is an error although the session exists: it is found, counted
	// and returned.
	*now = now.Add(48 * time.Hour)
	stripe.lose = true
	try("k3", `{"amount_usd":60}`, http.StatusBadGateway, "")
	*now = now.Add(2 * time.Minute)
	try("k3", `{"amount_usd":60}`, http.StatusCreated, `"cs_3"`)
	if len(stripe.sessions) != 3 {
		t.Fatalf("sessions %v", stripe.sessions)
	}
}

// rechargeStripe records the charges it receives and answers them with 500.
type rechargeStripe struct {
	charges  []string
	payments []map[string]any
	canceled []string
	// now is the state a cancel finds, by payment; "" lets it succeed.
	now                map[string]string
	refunded, disputed bool
	down, huge         bool
	ok                 bool
}

func (f *rechargeStripe) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	id, one := strings.CutPrefix(r.URL.Path, "/v1/payment_intents/")
	id, cancel := strings.CutSuffix(id, "/cancel")
	switch {
	case r.URL.Path == "/v1/payment_intents" && r.Method == http.MethodPost:
		f.charges = append(f.charges, r.PostForm.Get("payment_method")+":"+r.PostForm.Get("amount")+":"+r.Header.Get("Idempotency-Key"))
		if !f.ok {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "pi_new", "status": "succeeded", "amount_received": 1000})
	case f.down:
		w.WriteHeader(http.StatusInternalServerError)
	case r.URL.Path == "/v1/payment_intents":
		if f.huge {
			_, _ = w.Write([]byte(`{"object":"list","data":[],"pad":"` + strings.Repeat("x", stripeListMaxResponseBytes) + `"}`))
			return
		}
		limit, _ := strconv.Atoi(r.Form.Get("limit"))
		from := 0
		for i, p := range f.payments {
			if p["id"] == r.Form.Get("starting_after") {
				from = i + 1
			}
		}
		end := min(from+limit, len(f.payments))
		_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": f.payments[from:end], "has_more": end < len(f.payments)})
	case one && cancel && f.now[id] == "":
		f.canceled = append(f.canceled, id)
		_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "status": "canceled"})
	case one && cancel:
		w.WriteHeader(http.StatusBadRequest)
	case one:
		_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "status": f.now[id], "amount_received": 2500})
	case r.URL.Path == "/v1/charges":
		refunded := 0
		if f.refunded {
			refunded = 100
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": []map[string]any{{"id": "ch_1", "status": "succeeded", "amount_refunded": refunded, "disputed": f.disputed}}})
	default:
		w.WriteHeader(http.StatusInternalServerError)
	}
}

// An attempt without a known outcome is repeated unchanged for 23 hours only.
// After that, or when its card or the setting is gone, its outcome is read at
// Stripe. The next attempt uses the current settings and starts only when an
// unpaid payment is cancelled, or when there is none a day after the request.
func TestAutoRechargeEndsAnOldAttempt(t *testing.T) {
	const first, second = "autorecharge:ar_acct_1_0", "autorecharge:ar_acct_1_1"
	set := func(on bool, recharge, monthly int64) billing.AutoRechargePatch {
		trigger := int64(30_000_000)
		return billing.AutoRechargePatch{Enabled: &on, TriggerCredits: &trigger, RechargeCredits: &recharge, MonthlyCapCredits: &monthly}
	}
	payment := func(status string) map[string]any {
		return map[string]any{"id": "pi_old", "status": status, "amount_received": 2500, "metadata": map[string]string{"attempt_id": "ar_acct_1_0"}}
	}
	type env struct {
		stripe *rechargeStripe
		patch  func(on bool, recharge, monthly int64)
		card   func(pm string)
		pass   func(after time.Duration)
		credit func()
	}
	requireCharges := func(stripe *rechargeStripe, n int) {
		t.Helper()
		if len(stripe.charges) != n {
			t.Fatalf("charges %v, want %d", stripe.charges, n)
		}
	}
	for _, tc := range []struct {
		name string
		run  func(e env)
		want string // the charges after the first one
		paid int64  // credits at the end; 10M at the start
	}{
		{name: "repeat in time", run: func(e env) { e.patch(true, 10_000_000, 100_000_000); e.pass(22 * time.Hour) }, want: "pm_old:2500:" + first, paid: 10_000_000},
		{name: "lowered amount", run: func(e env) {
			e.patch(true, 10_000_000, 100_000_000)
			e.stripe.ok = true
			e.pass(23 * time.Hour)
			e.pass(time.Hour)
			e.pass(0)
		}, want: "pm_old:1000:" + second, paid: 20_000_000},
		{name: "lowered cap", run: func(e env) {
			e.patch(true, 10_000_000, 10_000_000)
			e.pass(time.Hour)
			e.stripe.ok = true
			e.pass(23 * time.Hour)
			e.pass(0)
		}, want: "pm_old:1000:" + second, paid: 20_000_000},
		{name: "replaced card", run: func(e env) {
			e.card("pm_new")
			for _, after := range []time.Duration{0, time.Hour, 0, 22 * time.Hour} {
				e.pass(after)
			}
			requireCharges(e.stripe, 1)
			e.pass(time.Hour)
			e.pass(0)
		}, want: "pm_new:2500:" + second, paid: 10_000_000},
		{name: "replaced card, payment appears late", run: func(e env) {
			e.card("pm_new")
			e.pass(time.Hour)
			e.stripe.payments = append(e.stripe.payments, payment("succeeded"))
			e.pass(time.Hour)
			e.pass(24 * time.Hour)
		}, paid: 35_000_000},
		{name: "replaced card, unpaid payment", run: func(e env) {
			e.card("pm_new")
			e.stripe.payments = append(e.stripe.payments, payment("requires_confirmation"))
			e.pass(time.Hour)
			if strings.Join(e.stripe.canceled, ",") != "pi_old" {
				t.Fatalf("canceled %v", e.stripe.canceled)
			}
			e.pass(0)
		}, want: "pm_new:2500:" + second, paid: 10_000_000},
		{name: "switched off", run: func(e env) { e.patch(false, 25_000_000, 100_000_000); e.pass(time.Hour); e.pass(48 * time.Hour) }, paid: 10_000_000},
		{name: "switched off and on", run: func(e env) {
			e.patch(false, 25_000_000, 100_000_000)
			e.patch(true, 10_000_000, 100_000_000)
			e.pass(0)
			e.pass(time.Hour)
			e.pass(22 * time.Hour)
			requireCharges(e.stripe, 1)
			e.pass(time.Hour)
			e.pass(0)
		}, want: "pm_old:1000:" + second, paid: 10_000_000},
		{name: "credited late", run: func(e env) {
			e.patch(true, 10_000_000, 10_000_000)
			e.credit()
			e.pass(24 * time.Hour)
			e.pass(time.Minute)
		}, paid: 35_000_000},
		{name: "paid without an event", run: func(e env) {
			e.stripe.payments = append(e.stripe.payments, payment("succeeded"))
			e.pass(24 * time.Hour)
			e.pass(time.Hour)
		}, paid: 35_000_000},
		{name: "refused at Stripe", run: func(e env) {
			e.stripe.payments = append(e.stripe.payments, payment("requires_payment_method"))
			e.pass(24 * time.Hour)
			e.pass(0)
		}, want: "pm_old:2500:" + second, paid: 10_000_000},
		{name: "paid before the cancel", run: func(e env) {
			e.stripe.payments = append(e.stripe.payments, payment("requires_capture"))
			e.stripe.now = map[string]string{"pi_old": "succeeded"}
			e.pass(24 * time.Hour)
			e.pass(time.Hour)
		}, paid: 35_000_000},
		{name: "cancel refused", run: func(e env) {
			e.stripe.payments = append(e.stripe.payments, payment("requires_action"))
			e.stripe.now = map[string]string{"pi_old": "requires_action"}
			e.pass(24 * time.Hour)
			e.pass(time.Hour)
		}, paid: 10_000_000},
		{name: "refunded", run: func(e env) {
			e.stripe.payments, e.stripe.refunded = append(e.stripe.payments, payment("succeeded")), true
			e.pass(24 * time.Hour)
			e.pass(time.Hour)
		}, paid: 10_000_000},
		{name: "disputed, then its event", run: func(e env) {
			e.stripe.payments, e.stripe.disputed = append(e.stripe.payments, payment("succeeded")), true
			e.pass(24 * time.Hour)
			e.credit()
			e.pass(time.Hour)
		}, paid: 35_000_000},
		{name: "on a later page", run: func(e env) {
			for i := 0; i < 2*stripeListPageSize; i++ {
				e.stripe.payments = append(e.stripe.payments, map[string]any{"id": fmt.Sprintf("pi_%d", i), "status": "succeeded"})
			}
			e.stripe.payments = append(e.stripe.payments, payment("succeeded"))
			e.pass(24 * time.Hour)
		}, paid: 35_000_000},
		{name: "answer too long", run: func(e env) {
			e.stripe.huge = true
			e.pass(24 * time.Hour)
			e.pass(time.Hour)
		}, paid: 10_000_000},
		{name: "still processing", run: func(e env) {
			e.stripe.payments = append(e.stripe.payments, payment("processing"))
			e.pass(24 * time.Hour)
			e.pass(time.Hour)
		}, paid: 10_000_000},
		{name: "Stripe unreachable", run: func(e env) {
			e.stripe.down = true
			for i := 0; i < 5; i++ {
				e.pass(24 * time.Hour)
			}
			if len(e.stripe.charges) != 1 {
				t.Fatalf("charged without an outcome: %v", e.stripe.charges)
			}
			e.stripe.down = false
			e.pass(time.Hour)
			e.pass(0)
		}, want: "pm_old:2500:" + second, paid: 10_000_000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stripe := &rechargeStripe{}
			srv := httptest.NewServer(stripe)
			t.Cleanup(srv.Close)
			svc, _, now := newTestStripeService(t, srv.URL)
			store, db := withTestDB(t, svc)
			ctx := context.Background()
			credit := func(pi, source, reservation string, credits int64) {
				if _, err := store.CreditStripeDeposit(ctx, billing.StripeDepositInput{
					EventID: "evt_" + pi, EventType: "payment_intent.succeeded", PaymentIntentID: pi, Source: source, ReservationID: reservation,
					AccountID: "acct_1", StripeCustomerID: "cus_1", AmountCredits: credits, SavePaymentMethod: source == "checkout", PaymentMethodID: "pm_old",
				}, *now); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := store.BindStripeCustomer(ctx, "acct_1", "cus_1", *now); err != nil {
				t.Fatal(err)
			}
			credit("pi_start", "checkout", "", 10_000_000)
			e := env{stripe: stripe,
				patch: func(on bool, recharge, monthly int64) {
					if _, err := store.PatchAutoRechargeSettings(ctx, "acct_1", set(on, recharge, monthly), svc.stripeAutoRechargeLimits(), *now); err != nil {
						t.Fatal(err)
					}
				},
				card: func(pm string) {
					if _, err := db.Exec(`UPDATE prepaid_stripe_customers SET default_payment_method_id = ?`, pm); err != nil {
						t.Fatal(err)
					}
					if _, err := db.Exec(`UPDATE prepaid_stripe_auto_recharge SET cooldown_until_utc = ''`); err != nil {
						t.Fatal(err)
					}
				},
				pass: func(after time.Duration) {
					*now = now.Add(after)
					svc.reconcileAutoRecharges(ctx, store)
				},
				credit: func() { credit("pi_old", "auto_recharge", "ar_acct_1_0", 25_000_000) },
			}
			e.patch(true, 25_000_000, 100_000_000)
			e.pass(0)
			if got := strings.Join(stripe.charges, ","); got != "pm_old:2500:"+first {
				t.Fatalf("first charge %q", got)
			}
			tc.run(e)
			if got := strings.Join(stripe.charges[1:], ","); got != tc.want {
				t.Fatalf("later charges %q, want %q", got, tc.want)
			}
			if bal, err := store.PrepaidBalanceFor(ctx, "acct_1"); err != nil || bal.PaidCredits != tc.paid {
				t.Fatalf("balance %+v err %v, want %d", bal, err, tc.paid)
			}
		})
	}
}

// failAttach is a store that cannot record a session.
type failAttach struct{ *billing.Store }

func (failAttach) AttachCardTopUpSession(context.Context, string, string, billing.CardTopUpLimits, time.Time) error {
	return errors.New("not recorded")
}

// A session the limits do not see is ended and never returned.
func TestStripeCheckoutEndsASessionItCannotRecord(t *testing.T) {
	stripe := &keyedStripe{sessions: map[string]string{}}
	srv := httptest.NewServer(stripe)
	t.Cleanup(srv.Close)
	svc, store, _ := newTestStripeService(t, srv.URL)
	svc.store = failAttach{store}
	rec := postCheckout(svc, "acct_1", `{"amount_usd":60}`)
	if rec.Code != http.StatusServiceUnavailable || strings.Contains(rec.Body.String(), "checkout.stripe.com") || strings.Join(stripe.expired, ",") != "cs_1" {
		t.Fatalf("%d %s, expired %v", rec.Code, rec.Body, stripe.expired)
	}
	// A repeat under the same key gets a new session, not the ended one.
	for i, want := range []int{http.StatusServiceUnavailable, http.StatusCreated} {
		if i == 1 {
			svc.store = store
		}
		rec := postCheckoutKey(context.Background(), svc, "acct_1", "k", `{"amount_usd":60}`)
		if rec.Code != want || want == http.StatusCreated && !strings.Contains(rec.Body.String(), `"cs_3"`) {
			t.Fatalf("try %d: %d %s, expired %v", i, rec.Code, rec.Body, stripe.expired)
		}
	}
}

// withTestDB gives svc a billing store whose database the test can reach.
func withTestDB(t *testing.T, svc *Service) (*billing.Store, *sql.DB) {
	t.Helper()
	rl, err := requestlog.OpenStore(billingtest.MigratedPath(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rl.Close() })
	store, err := billing.NewStore(rl.DB())
	if err != nil {
		t.Fatal(err)
	}
	svc.store = store
	return store, rl.DB()
}

// Every hold pages when it starts, with amounts and without the account. One
// that had nothing unpaid pages again when a running request is charged after
// it; a lost dispute pages too, and an undecided hold is repeated daily.
func TestCardHoldPages(t *testing.T) {
	srv, _ := topUpStripe(t)
	svc, _, now := newTestStripeService(t, srv.URL)
	store, db := withTestDB(t, svc)
	*now = time.Now().UTC()
	ctx := context.Background()
	var logs bytes.Buffer
	svc.cfg.Logger = zerolog.New(&logs)
	dispute := func(event, id, pi string) {
		t.Helper()
		postTopUpWebhook(t, svc, `{"id":"`+event+`","type":"charge.dispute.created","livemode":false,"data":{"object":{"id":"`+id+`","payment_intent":"`+pi+`","currency":"usd","amount":2000}}}`)
	}
	events := func(name string) []string {
		var out []string
		for _, line := range strings.Split(logs.String(), "\n") {
			if strings.Contains(line, `"event":"`+name+`"`) {
				if strings.Contains(line, "acct_") {
					t.Fatalf("the event names an account: %s", line)
				}
				out = append(out, line)
			}
		}
		return out
	}
	for _, account := range []string{"acct_quiet", "acct_busy"} {
		if _, err := store.CreditStripeDeposit(context.Background(), billing.StripeDepositInput{
			EventID: "evt_" + account, EventType: "payment_intent.succeeded", PaymentIntentID: "pi_" + account, AccountID: account,
			StripeCustomerID: "cus_" + account, AmountCredits: 20_000_000,
		}, svc.now()); err != nil {
			t.Fatal(err)
		}
	}
	for _, stmt := range []string{
		`INSERT INTO ledger_request_credits (
    request_id, attempt_n, provider_id, provider_assigned_id, ts_utc, model, status, stream, usage_source,
    prompt_rate_per_mtok, completion_rate_per_mtok, global_multiplier_ppm, gross_credits, provider_share_bps,
    provider_credits, fault_flag, recovery_source, created_at_utc)
VALUES ('req-1', 0, 'provider-a', 'assigned', '2026-12-11T11:00:00Z', 'model-a', 200, 0, 'provider_reported', 1, 1, 1000000, 1000, 9000, 900, 'none', 'hot_path', '2026-12-11T11:00:00Z')`,
		`INSERT INTO card_funded_request_credits (request_credit_id, buyer_account_id, created_at_utc) SELECT id, 'acct_busy', created_at_utc FROM ledger_request_credits`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	dispute("evt_1", "dp_quiet", "pi_acct_quiet")
	if got := events("card_hold_started"); len(got) != 1 || !strings.Contains(got[0], `"severity":"PAGE"`) || !strings.Contains(got[0], `"dp_quiet"`) || !strings.Contains(got[0], `"unsettled_provider_credits":0`) {
		t.Fatalf("a hold with nothing unpaid: %v", got)
	}
	// A failed read loses nothing: the next tick pages.
	svc.store = failHoldRead{store}
	dispute("evt_2", "dp_busy", "pi_acct_busy")
	if got := events("card_hold_started"); len(got) != 1 {
		t.Fatalf("paged without the read: %v", got)
	}
	svc.store = store
	svc.reportCardHoldsIfDue(ctx)
	dispute("evt_2", "dp_busy", "pi_acct_busy")
	if got := events("card_hold_started"); len(got) != 2 || !strings.Contains(got[1], `"unsettled_provider_credits":900`) {
		t.Fatalf("want one page for the second hold: %v", got)
	}

	if _, err := db.Exec(`INSERT INTO ledger_request_credits (
    request_id, attempt_n, provider_id, provider_assigned_id, ts_utc, model, status, stream, usage_source,
    prompt_rate_per_mtok, completion_rate_per_mtok, global_multiplier_ppm, gross_credits, provider_share_bps,
    provider_credits, fault_flag, recovery_source, created_at_utc)
SELECT 'req-late', 0, provider_id, provider_assigned_id, ts_utc, model, status, stream, usage_source, 1, 1, 1000000, 1000, 9000, 700, 'none', 'hot_path', created_at_utc FROM ledger_request_credits`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO card_funded_request_credits (request_credit_id, buyer_account_id, created_at_utc) SELECT id, 'acct_quiet', created_at_utc FROM ledger_request_credits WHERE request_id = 'req-late'`); err != nil {
		t.Fatal(err)
	}
	svc.reportCardHoldsIfDue(ctx)
	if got := events("card_hold_started"); len(got) != 2 {
		t.Fatal("the tick looks more than once a minute")
	}
	for i := 0; i < 3; i++ {
		*now = now.Add(cardHoldReportEvery)
		svc.reportCardHoldsIfDue(ctx)
	}
	if got := events("card_hold_started"); len(got) != 3 || !strings.Contains(got[2], `"unsettled_provider_credits":700`) {
		t.Fatalf("want one more page for the late charge: %v", got)
	}

	for i := 0; i < 2; i++ {
		postTopUpWebhook(t, svc, `{"id":"evt_3","type":"charge.dispute.closed","livemode":false,"data":{"object":{"id":"dp_busy","status":"lost"}}}`)
	}
	if got := events("card_dispute_lost"); len(got) != 1 || !strings.Contains(got[0], `"severity":"PAGE"`) || !strings.Contains(got[0], `"dp_busy"`) {
		t.Fatalf("lost dispute: %v", got)
	}
	if got := events("card_hold_decision_due"); len(got) != 0 {
		t.Fatalf("reminded on the first day: %v", got)
	}
	for i := 0; i < 5; i++ {
		*now = now.Add(12 * time.Hour)
		svc.reportCardHoldsIfDue(ctx)
	}
	if got := events("card_hold_decision_due"); len(got) != 2 || !strings.Contains(got[0], `"held_accounts":2`) || !strings.Contains(got[0], `"unsettled_provider_credits":1600`) {
		t.Fatalf("daily reminder: %v", got)
	}

	// An early fraud warning and an owed clawback start a hold too.
	postTopUpWebhook(t, svc, `{"id":"evt_w","type":"radar.early_fraud_warning.created","livemode":false,"data":{"object":{"id":"issfr_1","payment_intent":"pi_acct_quiet","fraud_type":"misc"}}}`)
	if got := events("card_hold_started"); len(got) != 4 || !strings.Contains(got[3], `"early_fraud_warning"`) {
		t.Fatalf("warning: %v", got)
	}
	if _, err := db.Exec(`UPDATE prepaid_stripe_customers SET clawback_owed_credits = 5 WHERE account_id = 'acct_busy'`); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(cardHoldReportEvery)
	svc.reportCardHoldsIfDue(ctx)
	if got := events("card_hold_started"); len(got) != 5 || !strings.Contains(got[4], `"clawback_owed"`) {
		t.Fatalf("clawback: %v", got)
	}
}

// failHoldRead is a store whose hold read fails.
type failHoldRead struct{ *billing.Store }

func (failHoldRead) DueCardHoldStarts(context.Context) ([]billing.CardHoldPage, error) {
	return nil, errors.New("not read")
}

// The tick does not wait for a card lookup that hangs.
func TestTickDoesNotWaitForCardLookups(t *testing.T) {
	hang, asked := make(chan struct{}), make(chan struct{}, 8)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/v1/payment_methods/") {
			asked <- struct{}{}
			<-hang
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	svc, _, _ := newTestStripeService(t, srv.URL)
	postTopUpWebhook(t, svc, `{"id":"evt_1","type":"payment_intent.succeeded","livemode":false,"data":{"object":{"id":"pi_1","customer":"cus_1","currency":"usd","amount_received":2500,"metadata":{"account_id":"acct_1","credits":"25000000","source":"checkout","product":"balance_topup"}}}}`)
	store, db := withTestDB(t, svc)
	if _, err := store.CreditStripeDeposit(context.Background(), billing.StripeDepositInput{
		EventID: "evt_1", EventType: "payment_intent.succeeded", PaymentIntentID: "pi_1", AccountID: "acct_1", StripeCustomerID: "cus_1", AmountCredits: 20_000_000,
	}, svc.now()); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE prepaid_stripe_payments SET card_lookup_method_id = 'pm_1'`); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		svc.tick(context.Background())
	}
	<-asked
	if len(asked) != 0 {
		t.Fatal("more than one lookup pass at a time")
	}
	close(hang)
	svc.background.Wait()
}

// A payment with a disputed card is logged whichever of its events comes first.
func TestDisputedCardReuseIsLoggedInEitherOrder(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"card":{"brand":"visa","last4":"4242","fingerprint":"fpShared1"}}`))
	}))
	t.Cleanup(srv.Close)
	const metadata = `"metadata":{"account_id":"acct_b","credits":"25000000","source":"checkout","product":"balance_topup"}`
	session := `{"id":"evt_1","type":"checkout.session.completed","livemode":false,"data":{"object":{"id":"cs_1","customer":"cus_b","payment_intent":"pi_b","payment_status":"paid","currency":"usd","amount_total":2500,` + metadata + `}}}`
	intent := `{"id":"evt_2","type":"payment_intent.succeeded","livemode":false,"data":{"object":{"id":"pi_b","customer":"cus_b","currency":"usd","amount_received":2500,"payment_method":"pm_1",` + metadata + `}}}`
	for _, events := range [][]string{{session, intent, intent}, {intent, session, intent}} {
		svc, store, now := newTestStripeService(t, srv.URL)
		var logs bytes.Buffer
		svc.cfg.Logger = zerolog.New(&logs)
		if _, err := store.CreditStripeDeposit(context.Background(), billing.StripeDepositInput{
			EventID: "evt_a", EventType: "payment_intent.succeeded", PaymentIntentID: "pi_a", AccountID: "acct_a",
			StripeCustomerID: "cus_a", AmountCredits: 20_000_000, CardFingerprint: "fpShared1",
		}, *now); err != nil {
			t.Fatal(err)
		}
		if _, err := store.ApplyStripeDisputeCreated(context.Background(), "evt_d", "dp_1", "pi_a", 20_000_000, *now); err != nil {
			t.Fatal(err)
		}
		for _, event := range events {
			postTopUpWebhook(t, svc, event)
		}
		if got := strings.Count(logs.String(), `"event":"card_dispute_card_reused"`); got != 1 {
			t.Fatalf("logged %d times, want once: %s", got, logs.String())
		}
	}
}

// A payment without a card notes the Alipay or WeChat Pay account that paid.
func TestStripePayerWalletIsNoted(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1/payment_methods/pm_1":
			_, _ = w.Write([]byte(`{"type":"alipay","alipay":{}}`))
		case r.URL.Path == "/v1/payment_intents/pi_1" && r.URL.Query().Get("expand[]") == "latest_charge":
			_, _ = w.Write([]byte(`{"id":"pi_1","latest_charge":{"payment_method_details":{"type":"alipay","alipay":{"fingerprint":"AbC123"}}}}`))
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "cus_1"})
		}
	}))
	t.Cleanup(srv.Close)
	svc, _, now := newTestStripeService(t, srv.URL)
	store, db := withTestDB(t, svc)
	store.SetAffiliateConfig(config.AffiliateConfig{Enabled: true, NewTermsSinceUTC: "2026-01-01T00:00:00Z"})
	postTopUpWebhook(t, svc, `{"id":"evt_1","type":"payment_intent.succeeded","livemode":false,"data":{"object":{"id":"pi_1","customer":"cus_1","currency":"usd","amount_received":2500,"payment_method":"pm_1","metadata":{"account_id":"acct_1","credits":"25000000","source":"checkout","product":"balance_topup"}}}}`)
	svc.reconcileCardLookups(context.Background(), store)
	var wallet string
	if err := db.QueryRow(`SELECT wallet_key FROM account_payer_wallets WHERE account_id = 'acct_1'`).Scan(&wallet); err != nil || wallet != "alipay:abc123" {
		t.Fatalf("wallet %q err %v", wallet, err)
	}
	if rows, err := store.PendingStripeCardLookups(context.Background(), 10, now.Add(time.Hour)); err != nil || len(rows) != 0 {
		t.Fatalf("still pending: %v %v", rows, err)
	}
}

// While the affiliate program is off, no payment is read for its payer.
func TestStripePayerWalletIsNotReadWhileOff(t *testing.T) {
	read := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		read = read || r.URL.Path == "/v1/payment_intents/pi_1"
		if r.URL.Path == "/v1/payment_methods/pm_1" {
			_, _ = w.Write([]byte(`{"type":"alipay","alipay":{}}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "cus_1"})
	}))
	t.Cleanup(srv.Close)
	svc, _, now := newTestStripeService(t, srv.URL)
	store, _ := withTestDB(t, svc)
	postTopUpWebhook(t, svc, `{"id":"evt_1","type":"payment_intent.succeeded","livemode":false,"data":{"object":{"id":"pi_1","customer":"cus_1","currency":"usd","amount_received":2500,"payment_method":"pm_1","metadata":{"account_id":"acct_1","credits":"25000000","source":"checkout","product":"balance_topup"}}}}`)
	svc.reconcileCardLookups(context.Background(), store)
	if rows, err := store.PendingStripeCardLookups(context.Background(), 10, now.Add(time.Hour)); err != nil || len(rows) != 0 || read {
		t.Fatalf("pending %v, err %v, payment read %v", rows, err, read)
	}
}

// A card lookup that failed when its payment was credited is repeated.
func TestStripeCardLookupIsRepeated(t *testing.T) {
	status := http.StatusInternalServerError
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/payment_methods/pm_1" {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"card":{"brand":"visa","last4":"4242","fingerprint":"fpLate111"}}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "cus_1"})
	}))
	t.Cleanup(srv.Close)
	svc, _, now := newTestStripeService(t, srv.URL)
	store, db := withTestDB(t, svc)
	ctx := context.Background()
	postTopUpWebhook(t, svc, `{"id":"evt_1","type":"payment_intent.succeeded","livemode":false,"data":{"object":{"id":"pi_1","customer":"cus_1","currency":"usd","amount_received":2500,"payment_method":"pm_1","metadata":{"account_id":"acct_1","credits":"25000000","source":"checkout","product":"balance_topup"}}}}`)
	pending := func() int {
		t.Helper()
		rows, err := store.PendingStripeCardLookups(ctx, 10, *now)
		if err != nil {
			t.Fatal(err)
		}
		return len(rows)
	}
	svc.reconcileCardLookups(ctx, store)
	if pending() != 0 {
		t.Fatal("a failed lookup is repeated at once")
	}
	*now = now.Add(time.Minute)
	if pending() != 1 {
		t.Fatal("a failed lookup is not kept")
	}
	// The tries span more than a day, however often a pass runs.
	start := *now
	for pending() == 1 || now.Sub(start) < 24*time.Hour {
		if pending() == 0 && now.Sub(start) > 0 {
			var left int
			if err := db.QueryRow(`SELECT COUNT(*) FROM prepaid_stripe_payments WHERE card_lookup_tries < ?`, billing.StripeCardLookupMaxTries).Scan(&left); err != nil || left == 0 {
				t.Fatalf("given up after %s, err %v", now.Sub(start), err)
			}
		}
		svc.reconcileCardLookups(ctx, store)
		*now = now.Add(10 * time.Minute)
	}
	// The last try says so in the log.
	var logs bytes.Buffer
	svc.cfg.Logger = zerolog.New(&logs)
	for _, tries := range []int{billing.StripeCardLookupMaxTries - 2, billing.StripeCardLookupMaxTries - 1} {
		if _, err := db.Exec(`UPDATE prepaid_stripe_payments SET card_lookup_next_unix = 0, card_lookup_tries = ?`, tries); err != nil {
			t.Fatal(err)
		}
		svc.reconcileCardLookups(ctx, store)
		*now = now.Add(time.Hour)
		if last := tries+1 == billing.StripeCardLookupMaxTries; strings.Contains(logs.String(), "card lookup given up") != last || (pending() == 0) != last {
			t.Fatalf("after %d tries: %s", tries+1, logs.String())
		}
	}
	if _, err := db.Exec(`UPDATE prepaid_stripe_payments SET card_lookup_next_unix = 0, card_lookup_tries = 1`); err != nil {
		t.Fatal(err)
	}
	status = http.StatusOK
	svc.reconcileCardLookups(ctx, store)
	var card string
	if err := db.QueryRow(`SELECT card_fingerprint FROM prepaid_stripe_payments WHERE payment_intent_id = 'pi_1'`).Scan(&card); err != nil || card != "fpLate111" || pending() != 0 {
		t.Fatalf("card %q pending %d err %v", card, pending(), err)
	}
}
