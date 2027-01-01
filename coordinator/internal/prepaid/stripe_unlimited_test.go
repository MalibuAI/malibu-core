package prepaid

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/billing/billingtest"
	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/requestlog"
	"github.com/rs/zerolog"
)

// fakeUnlimitedStripe is an in-memory Stripe for Unlimited card flows.
type fakeUnlimitedStripe struct {
	onRenewalChange func() // runs after a cancel_at_period_end write
	onCheckout      func() // runs after a Checkout page is made
	openPages       []any  // the answer to a list of open Checkout pages
	// loseRenewalReply and failDelete apply that many cancel_at_period_end
	// writes, or refuse that many deletes, and answer 500.
	loseRenewalReply, failDelete int
	mu                           sync.Mutex
	prices                       map[string]map[string]any
	coupons                      map[string]map[string]any
	subs                         map[string]map[string]any
	invoices                     map[string]map[string]any
	forms                        map[string][]url.Values
	deleted                      []string
	refunds                      []string
	refundKey                    []string
	versions                     map[string]bool
	// customers holds each created customer's email; custKeys the
	// Idempotency-Key of each customer create.
	customers    map[string]string
	custKeys     []string
	checkoutKeys []string
	// failRefunds makes that many refund calls fail with a 500 first.
	failRefunds int
	// refuseRefund answers refunds with a 400 of this code; refundForm is the
	// last accepted one.
	refuseRefund string
	refundForm   url.Values
	// failFinalize makes that many finalize calls fail with a 500 first;
	// declinePay makes invoice pay calls fail as a card decline.
	failFinalize int
	// failCheckout makes checkout session creation return this HTTP status.
	failCheckout     int
	checkoutSessions map[string]string
	declinePay       bool
	// payDelay holds the pay reply after Stripe has applied the payment.
	payDelay time.Duration
	// invoiceKeys holds the Idempotency-Key of each finalize and pay call;
	// idemReplies replays the first reply to a key, errors included, as
	// Stripe does for 24 hours.
	invoiceKeys []string
	idemReplies map[string]idemReply
	// failListInvoices and failVoid make that many open invoice lists, or
	// invoice voids, fail with a 500 first; voided holds each voided id.
	failListInvoices, failVoid int
	voided                     []string
	// refuseVoid makes that many invoice voids fail with a 400 while the
	// invoice stays open.
	refuseVoid int
	// now stamps the end of a subscription.
	now func() time.Time
}

type idemReply struct {
	code int
	body []byte
}

func newFakeUnlimitedStripe() *fakeUnlimitedStripe {
	return &fakeUnlimitedStripe{
		prices: map[string]map[string]any{
			"price_month": {"id": "price_month", "active": true, "currency": "usd", "unit_amount": billing.UnlimitedMonthlyCentsPerSeat, "type": "recurring", "recurring": map[string]any{"interval": "month", "interval_count": 1, "usage_type": "licensed"}},
			"price_year":  {"id": "price_year", "active": true, "currency": "usd", "unit_amount": billing.UnlimitedAnnualCentsPerSeat, "type": "recurring", "recurring": map[string]any{"interval": "year", "interval_count": 1}},
			"price_trial": {"id": "price_trial", "active": true, "currency": "usd", "unit_amount": billing.UnlimitedTrialFeeCents, "type": "one_time"},
		},
		coupons:   map[string]map[string]any{},
		subs:      map[string]map[string]any{},
		invoices:  map[string]map[string]any{},
		forms:     map[string][]url.Values{},
		versions:  map[string]bool{},
		customers: map[string]string{},
	}
}

func (f *fakeUnlimitedStripe) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.versions[r.Header.Get("Stripe-Version")] = true
	raw, _ := io.ReadAll(r.Body)
	form, _ := url.ParseQuery(string(raw))
	key := r.Method + " " + r.URL.Path
	f.forms[key] = append(f.forms[key], form)
	write := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/v1/customers":
		id := "cus_" + form.Get("metadata[account_id]")
		f.customers[id] = form.Get("email")
		f.custKeys = append(f.custKeys, r.Header.Get("Idempotency-Key"))
		write(map[string]any{"id": id})
	case len(parts) == 3 && parts[1] == "customers":
		email, ok := f.customers[parts[2]]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			write(map[string]any{"error": map[string]any{"code": "resource_missing"}})
			return
		}
		if r.Method == http.MethodPost {
			email = form.Get("email")
			f.customers[parts[2]] = email
		}
		var e any
		if email != "" {
			e = email
		}
		write(map[string]any{"id": parts[2], "email": e})
	case r.Method == http.MethodGet && len(parts) == 3 && parts[1] == "prices":
		if p, ok := f.prices[parts[2]]; ok {
			write(p)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	case r.Method == http.MethodGet && len(parts) == 3 && parts[1] == "coupons":
		if cp, ok := f.coupons[parts[2]]; ok {
			write(cp)
			return
		}
		w.WriteHeader(http.StatusNotFound)
		write(map[string]any{"error": map[string]any{"code": "resource_missing"}})
	case r.Method == http.MethodPost && r.URL.Path == "/v1/checkout/sessions":
		idem := r.Header.Get("Idempotency-Key")
		f.checkoutKeys = append(f.checkoutKeys, idem)
		if f.failCheckout > 0 {
			w.WriteHeader(f.failCheckout)
			write(map[string]any{"error": map[string]any{"type": "api_error", "code": "upstream_error"}})
			return
		}
		if f.checkoutSessions == nil {
			f.checkoutSessions = map[string]string{}
		}
		sessID := ""
		if idem != "" {
			sessID = f.checkoutSessions[idem]
		}
		if sessID == "" {
			sessID = fmt.Sprintf("cs_%d", len(f.checkoutSessions)+1)
			if idem != "" {
				f.checkoutSessions[idem] = sessID
			}
		}
		if f.onCheckout != nil {
			f.onCheckout()
		}
		write(map[string]any{"id": sessID, "url": "https://checkout.stripe.com/c/pay/" + sessID})
	case r.Method == http.MethodGet && r.URL.Path == "/v1/checkout/sessions" && f.openPages != nil:
		write(map[string]any{"object": "list", "data": f.openPages, "has_more": false})
	case len(parts) == 3 && parts[1] == "subscriptions":
		sub, ok := f.subs[parts[2]]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			write(map[string]any{"error": map[string]any{"code": "resource_missing"}})
			return
		}
		switch r.Method {
		case http.MethodDelete:
			if f.failDelete > 0 {
				f.failDelete--
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			sub["status"] = "canceled"
			if f.now != nil {
				sub["ended_at"] = f.now().Unix()
			}
			f.deleted = append(f.deleted, parts[2])
			// Like Stripe: canceling turns automatic collection off on the
			// subscription's draft and open invoices.
			for _, inv := range f.invoices {
				if inv["subscription"] == parts[2] && (inv["status"] == "draft" || inv["status"] == "open") {
					inv["auto_advance"] = false
				}
			}
		case http.MethodPost:
			if v := form.Get("cancel_at_period_end"); v != "" {
				// Like Stripe: the flag sets and clears cancel_at too.
				sub["cancel_at_period_end"], sub["cancel_at"] = v == "true", nil
				if v == "true" {
					sub["cancel_at"] = sub["current_period_end"]
				}
				if f.onRenewalChange != nil {
					f.onRenewalChange()
				}
				if f.loseRenewalReply > 0 {
					f.loseRenewalReply--
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
			}
			if q := form.Get("items[0][quantity]"); q != "" {
				var n int
				_, _ = fmt.Sscan(q, &n)
				sub["items"].(map[string]any)["data"].([]any)[0].(map[string]any)["quantity"] = n
			}
		}
		write(sub)
	case r.Method == http.MethodPost && len(parts) == 4 && parts[1] == "invoices" && (parts[3] == "finalize" || parts[3] == "pay"):
		inv, ok := f.invoices[parts[2]]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		idemKey := r.Header.Get("Idempotency-Key")
		f.invoiceKeys = append(f.invoiceKeys, idemKey)
		if rep, ok := f.idemReplies[idemKey]; ok {
			w.WriteHeader(rep.code)
			_, _ = w.Write(rep.body)
			return
		}
		rec := httptest.NewRecorder()
		defer func() {
			if f.idemReplies == nil {
				f.idemReplies = map[string]idemReply{}
			}
			f.idemReplies[idemKey] = idemReply{rec.Code, rec.Body.Bytes()}
			w.WriteHeader(rec.Code)
			_, _ = w.Write(rec.Body.Bytes())
		}()
		w := rec
		write := func(v any) { _ = json.NewEncoder(w).Encode(v) }
		stripeErr := func(code int, typ, c string) {
			w.WriteHeader(code)
			write(map[string]any{"error": map[string]any{"type": typ, "code": c}})
		}
		if parts[3] == "finalize" {
			if f.failFinalize > 0 {
				f.failFinalize--
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			if inv["status"] != "draft" {
				stripeErr(http.StatusBadRequest, "invalid_request_error", "invoice_not_editable")
				return
			}
			inv["status"], inv["payment_intent"], inv["auto_advance"] = "open", "pi_"+parts[2], form.Get("auto_advance") == "true"
			write(inv)
			return
		}
		if inv["status"] != "open" {
			stripeErr(http.StatusBadRequest, "invalid_request_error", "invoice_not_open")
			return
		}
		inv["attempt_count"] = inv["attempt_count"].(int) + 1
		if f.declinePay {
			stripeErr(http.StatusPaymentRequired, "card_error", "card_declined")
			return
		}
		inv["status"], inv["paid"], inv["amount_paid"] = "paid", true, inv["amount_due"]
		inv["charge"] = map[string]any{"id": "ch_" + parts[2], "payment_method_details": map[string]any{"card": map[string]any{"fingerprint": "fp_" + parts[2]}}}
		if f.payDelay > 0 {
			f.mu.Unlock()
			time.Sleep(f.payDelay)
			f.mu.Lock()
		}
		write(inv)
	case r.Method == http.MethodGet && len(parts) == 2 && parts[1] == "invoices":
		if f.failListInvoices > 0 {
			f.failListInvoices--
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		q := r.URL.Query()
		ids := make([]string, 0, len(f.invoices))
		for id := range f.invoices {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		// Like a cursor Stripe cannot place: refuse one naming an invoice
		// outside the filtered list, so voidOpenUnlimitedInvoices is held
		// to anchoring on invoices it left open.
		if a := q.Get("starting_after"); a != "" {
			if inv, ok := f.invoices[a]; !ok || (q.Get("status") != "" && inv["status"] != q.Get("status")) {
				w.WriteHeader(http.StatusBadRequest)
				write(map[string]any{"error": map[string]any{"type": "invalid_request_error", "code": "resource_missing"}})
				return
			}
		}
		limit, _ := strconv.Atoi(q.Get("limit"))
		if limit <= 0 {
			limit = 10
		}
		data, more, started := []any{}, false, q.Get("starting_after") == ""
		for _, id := range ids {
			if !started {
				started = id == q.Get("starting_after")
				continue
			}
			inv := f.invoices[id]
			if (q.Get("subscription") == "" || inv["subscription"] == q.Get("subscription")) && (q.Get("status") == "" || inv["status"] == q.Get("status")) {
				if len(data) == limit {
					more = true
					break
				}
				data = append(data, inv)
			}
		}
		write(map[string]any{"object": "list", "data": data, "has_more": more})
	case r.Method == http.MethodPost && len(parts) == 4 && parts[1] == "invoices" && parts[3] == "void":
		inv, ok := f.invoices[parts[2]]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if f.failVoid > 0 {
			f.failVoid--
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if f.refuseVoid > 0 {
			f.refuseVoid--
			w.WriteHeader(http.StatusBadRequest)
			write(map[string]any{"error": map[string]any{"type": "invalid_request_error", "code": "invoice_not_voidable"}})
			return
		}
		if inv["status"] != "open" {
			w.WriteHeader(http.StatusBadRequest)
			write(map[string]any{"error": map[string]any{"type": "invalid_request_error", "code": "invoice_not_open"}})
			return
		}
		inv["status"] = "void"
		f.voided = append(f.voided, parts[2])
		write(inv)
	case r.Method == http.MethodGet && len(parts) == 3 && parts[1] == "invoices":
		if inv, ok := f.invoices[parts[2]]; ok {
			write(inv)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	case r.Method == http.MethodPost && r.URL.Path == "/v1/refunds":
		if f.failRefunds > 0 {
			f.failRefunds--
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if f.refuseRefund != "" {
			w.WriteHeader(http.StatusBadRequest)
			write(map[string]any{"error": map[string]any{"type": "invalid_request_error", "code": f.refuseRefund}})
			return
		}
		f.refundForm = form
		f.refunds = append(f.refunds, form.Get("payment_intent"))
		f.refundKey = append(f.refundKey, r.Header.Get("Idempotency-Key"))
		write(map[string]any{"id": "re_1"})
	case r.Method == http.MethodPost && r.URL.Path == "/v1/billing_portal/sessions":
		if form.Get("configuration") != "bpc_test" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		write(map[string]any{"url": "https://billing.stripe.com/p/session/1"})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (f *fakeUnlimitedStripe) addSub(id, account, mode, status string, qty int, start, end time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.subs[id] = map[string]any{
		"id": id, "status": status, "customer": "cus_" + account, "cancel_at_period_end": false,
		"collection_method": "charge_automatically", "pause_collection": nil,
		"current_period_start": start.Unix(), "current_period_end": end.Unix(), "trial_end": 0,
		"metadata": map[string]any{"account_id": account, "malibu_product": "unlimited", "mode": mode},
		"items":    map[string]any{"data": []any{map[string]any{"id": "si_" + id, "quantity": qty, "price": map[string]any{"id": "price_month"}}}},
	}
	if status == "trialing" {
		f.subs[id]["trial_end"] = end.Unix()
	}
}

func (f *fakeUnlimitedStripe) addInvoice(id, sub, account, pi, reason, fingerprint string, cents int64, qty int, start, end time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	lines := []any{map[string]any{"amount": cents, "quantity": qty, "proration": false, "period": map[string]any{"start": start.Unix(), "end": end.Unix()}, "price": map[string]any{"id": "price_month", "recurring": map[string]any{"interval": "month"}}}}
	if reason == "trial" {
		reason = "subscription_create"
		lines = []any{
			map[string]any{"amount": cents, "quantity": 1, "proration": false, "period": map[string]any{"start": start.Unix(), "end": start.Unix()}, "price": map[string]any{"id": "price_trial"}},
			map[string]any{"amount": 0, "quantity": 1, "proration": false, "period": map[string]any{"start": start.Unix(), "end": end.Unix()}, "price": map[string]any{"id": "price_month", "recurring": map[string]any{"interval": "month"}}},
		}
	}
	if reason == "subscription_update" {
		lines = []any{
			map[string]any{"amount": -cents, "quantity": qty - 1, "proration": true, "period": map[string]any{"start": start.Unix(), "end": end.Unix()}, "price": map[string]any{"id": "price_month", "recurring": map[string]any{"interval": "month"}}},
			map[string]any{"amount": 2 * cents, "quantity": qty, "proration": true, "period": map[string]any{"start": start.Unix(), "end": end.Unix()}, "price": map[string]any{"id": "price_month", "recurring": map[string]any{"interval": "month"}}},
		}
	}
	f.invoices[id] = map[string]any{
		"id": id, "status": "paid", "paid": true, "customer": "cus_" + account, "subscription": sub, "payment_intent": pi,
		"billing_reason": reason, "currency": "usd", "amount_paid": cents,
		"charge": map[string]any{"id": "ch_" + id, "payment_method_details": map[string]any{"card": map[string]any{"fingerprint": fingerprint}}},
		"lines":  map[string]any{"data": lines, "has_more": false},
	}
}

// addDraftRenewal adds a subscription_cycle invoice in Stripe's draft state,
// as Stripe creates it when a period (or a trial) ends.
func (f *fakeUnlimitedStripe) addDraftRenewal(id, sub, account string, cents int64, start, end time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.invoices[id] = map[string]any{
		"id": id, "status": "draft", "paid": false, "customer": "cus_" + account, "subscription": sub, "payment_intent": nil,
		"billing_reason": "subscription_cycle", "currency": "usd", "amount_paid": 0, "amount_due": cents, "attempt_count": 0, "charge": nil,
		"auto_advance": true, "collection_method": "charge_automatically",
		"lines": map[string]any{"data": []any{map[string]any{"amount": cents, "quantity": 1, "proration": false, "period": map[string]any{"start": start.Unix(), "end": end.Unix()}, "price": map[string]any{"id": "price_month", "recurring": map[string]any{"interval": "month"}}}}, "has_more": false},
	}
}

func (f *fakeUnlimitedStripe) invoiceCalls() (finalize, pay int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for k, v := range f.forms {
		switch {
		case strings.HasSuffix(k, "/finalize"):
			finalize += len(v)
		case strings.HasSuffix(k, "/pay"):
			pay += len(v)
		}
	}
	return finalize, pay
}

func newUnlimitedTestService(t *testing.T) (*Service, *billing.Store, *fakeUnlimitedStripe, *time.Time) {
	t.Helper()
	store := openTestBillingStore(t)
	svc, fake, now := newUnlimitedTestServiceOn(t, store)
	return svc, store, fake, now
}

func newUnlimitedTestServiceOn(t *testing.T, store *billing.Store) (*Service, *fakeUnlimitedStripe, *time.Time) {
	t.Helper()
	fake := newFakeUnlimitedStripe()
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	cfg := config.DefaultUnlimitedPlanConfig()
	cfg.SalesEnabled, cfg.RevocationEnabled, cfg.TrialEnabled, cfg.AnnualEnabled, cfg.WalletEnabled = true, true, true, true, true
	store.SetUnlimitedPlanConfig(cfg)
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	svc := New(Config{
		GatewayServiceToken: "gw-secret",
		Stripe: StripeConfig{
			SecretKey: "sk_test_123456", WebhookSecret: "whsec_test_secret_123", APIBaseURL: srv.URL,
			MinTopUpCredits: 9_000_000, MaxTopUpCredits: 500_000_000, AutoRechargeMaxMonthlyCapCredits: 10_000_000_000,
			WebhookTolerance:        300 * time.Second,
			UnlimitedMonthlyPriceID: "price_month", UnlimitedAnnualPriceID: "price_year", UnlimitedTrialFeePriceID: "price_trial", UnlimitedPortalConfigurationID: "bpc_test",
		},
		Logger: zerolog.Nop(),
	}, store)
	svc.now = func() time.Time { return now }
	fake.now = svc.now
	return svc, fake, &now
}

func postStripeEvent(t *testing.T, svc *Service, now time.Time, id, typ string, obj map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"id": id, "type": typ, "livemode": false, "data": map[string]any{"object": obj}})
	req := httptest.NewRequest(http.MethodPost, Prefix+"stripe/webhook", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer gw-secret")
	req.Header.Set("Stripe-Signature", signStripePayload(t, body, "whsec_test_secret_123", now))
	rec := httptest.NewRecorder()
	svc.ServeHTTP(rec, req)
	return rec
}

func TestUnlimitedCheckoutSessionShape(t *testing.T) {
	svc, _, fake, nowp := newUnlimitedTestService(t)
	now := *nowp
	ctx := context.Background()
	res, err := svc.CreateUnlimitedCheckout(ctx, UnlimitedCheckoutRequest{AccountID: "acct_t", Mode: "trial", Seats: 1, Src: "vs-x", SuccessURL: "https://malibu.tech/ok", CancelURL: "https://malibu.tech/no"})
	if err != nil || res.URL == "" {
		t.Fatalf("checkout: %v %+v", err, res)
	}
	f := fake.forms["POST /v1/checkout/sessions"][0]
	for k, want := range map[string]string{
		"mode": "subscription", "customer": "cus_acct_t", "line_items[0][price]": "price_month", "line_items[0][quantity]": "1",
		"line_items[1][price]": "price_trial", "subscription_data[trial_period_days]": "1", "payment_method_collection": "always",
		"payment_method_types[0]": "card", "subscription_data[metadata][account_id]": "acct_t", "subscription_data[metadata][malibu_product]": "unlimited",
		"subscription_data[metadata][mode]": "trial", "subscription_data[metadata][src]": "vs-x", "success_url": "https://malibu.tech/ok",
	} {
		if got := f.Get(k); got != want {
			t.Fatalf("%s = %q want %q", k, got, want)
		}
	}
	if got, want := f.Get("expires_at"), strconv.FormatInt(now.Add(unlimitedCheckoutSessionTTL).Unix(), 10); got != want {
		t.Fatalf("expires_at = %q want %q", got, want)
	}
	msg := f.Get("custom_text[submit][message]")
	if !strings.Contains(msg, formatCentsUSD(billing.UnlimitedTrialFeeCents)) || !strings.Contains(msg, formatCentsUSD(billing.UnlimitedMonthlyCentsPerSeat)) || !strings.Contains(msg, "every month") {
		t.Fatalf("renewal text %q", msg)
	}
	if !fake.versions[stripeUnlimitedAPIVersion] {
		t.Fatal("Stripe-Version not pinned")
	}
	// Annual, 2 seats.
	if _, err := svc.CreateUnlimitedCheckout(ctx, UnlimitedCheckoutRequest{AccountID: "acct_y", Mode: "annual", Seats: 2, SuccessURL: "https://malibu.tech/ok", CancelURL: "https://malibu.tech/no"}); err != nil {
		t.Fatal(err)
	}
	f = fake.forms["POST /v1/checkout/sessions"][1]
	if f.Get("line_items[0][price]") != "price_year" || f.Get("line_items[0][quantity]") != "2" || f.Get("subscription_data[trial_period_days]") != "" {
		t.Fatalf("annual form %v", f)
	}
	// A price that does not match the code price refuses checkout.
	fake.mu.Lock()
	fake.prices["price_month"]["unit_amount"] = billing.UnlimitedMonthlyCentsPerSeat + 400
	fake.mu.Unlock()
	svc.unlimitedPrices = stripePriceCache{}
	if _, err := svc.CreateUnlimitedCheckout(ctx, UnlimitedCheckoutRequest{AccountID: "acct_m", Mode: "monthly", Seats: 1}); !errors.Is(err, ErrUnlimitedCardUnavailable) {
		t.Fatalf("mismatched price: %v", err)
	}
	// Unconfigured mode.
	svc.cfg.Stripe.UnlimitedAnnualPriceID = ""
	if _, err := svc.CreateUnlimitedCheckout(ctx, UnlimitedCheckoutRequest{AccountID: "acct_m", Mode: "annual", Seats: 1}); !errors.Is(err, ErrUnlimitedCardUnavailable) {
		t.Fatalf("unconfigured annual: %v", err)
	}
}

func TestUnlimitedWebhookTrialGrantAndDuplicateCard(t *testing.T) {
	svc, store, fake, now := newUnlimitedTestService(t)
	ctx := context.Background()
	end := now.Add(24 * time.Hour)
	fake.addSub("sub_a", "acct_a", "trial", "trialing", 1, *now, end)
	fake.addInvoice("in_a", "sub_a", "acct_a", "pi_a", "trial", "fp_same", billing.UnlimitedTrialFeeCents, 1, *now, end)

	if rec := postStripeEvent(t, svc, *now, "evt_cs_a", "checkout.session.completed", map[string]any{"id": "cs_a", "mode": "subscription", "subscription": "sub_a"}); rec.Code != 200 {
		t.Fatalf("checkout completed %d %s", rec.Code, rec.Body)
	}
	for i := 0; i < 2; i++ { // replay is idempotent
		if rec := postStripeEvent(t, svc, *now, "evt_inv_a", "invoice.paid", map[string]any{"id": "in_a"}); rec.Code != 200 {
			t.Fatalf("invoice.paid %d %s", rec.Code, rec.Body)
		}
	}
	st, err := store.GetUnlimitedStatus(ctx, "acct_a", *now)
	if err != nil || !st.Active || !st.TrialActive || st.SubscriptionMode != "trial" || st.TrialEligible {
		t.Fatalf("trial status %+v %v", st, err)
	}
	if len(fake.refunds) != 0 || len(fake.deleted) != 0 {
		t.Fatal("granted trial must not be refunded or canceled")
	}

	// Same card on another account: no grant, $1 refunded, subscription ended.
	fake.addSub("sub_b", "acct_b", "trial", "trialing", 1, *now, end)
	fake.addInvoice("in_b", "sub_b", "acct_b", "pi_b", "trial", "fp_same", billing.UnlimitedTrialFeeCents, 1, *now, end)
	for i := 0; i < 2; i++ {
		if rec := postStripeEvent(t, svc, *now, fmt.Sprintf("evt_inv_b%d", i), "invoice.paid", map[string]any{"id": "in_b"}); rec.Code != 200 {
			t.Fatalf("dup trial invoice.paid %d %s", rec.Code, rec.Body)
		}
	}
	if st, _ := store.GetUnlimitedStatus(ctx, "acct_b", *now); st.Active {
		t.Fatal("duplicate-card trial must not grant")
	}
	if len(fake.refunds) != 2 || fake.refunds[0] != "pi_b" || fake.refundKey[0] != fake.refundKey[1] || fake.refundKey[0] != "unlim-refund:in_b" {
		t.Fatalf("refunds %v keys %v", fake.refunds, fake.refundKey)
	}
	if len(fake.deleted) != 1 || fake.deleted[0] != "sub_b" {
		t.Fatalf("deleted %v", fake.deleted)
	}
	// acct_b never had a trial, so checkout stays open for it; its card is
	// refused again when a trial invoice is paid, as on any other account.
	if _, err := store.UnlimitedCheckoutPrecheck(ctx, "acct_b", "trial", 1, now.Add(48*time.Hour)); err != nil {
		t.Fatalf("precheck after a refused trial: %v", err)
	}
	// acct_a, which had the trial, is refused.
	if _, err := store.UnlimitedCheckoutPrecheck(ctx, "acct_a", "trial", 1, now.Add(48*time.Hour)); !errors.Is(err, billing.ErrUnlimitedTrialUsed) && !errors.Is(err, billing.ErrUnlimitedStripeSubscriptionActive) {
		t.Fatalf("precheck after a used trial: %v", err)
	}
}

func TestUnlimitedWebhookRenewalSeatsCancelRefund(t *testing.T) {
	svc, store, fake, now := newUnlimitedTestService(t)
	ctx := context.Background()
	end := now.Add(30 * 24 * time.Hour)
	fake.addSub("sub_m", "acct_m", "monthly", "active", 1, *now, end)
	fake.addInvoice("in_m1", "sub_m", "acct_m", "pi_m1", "subscription_create", "fp_m", billing.UnlimitedMonthlyCentsPerSeat, 1, *now, end)
	if rec := postStripeEvent(t, svc, *now, "evt_m1", "invoice.paid", map[string]any{"id": "in_m1"}); rec.Code != 200 {
		t.Fatalf("invoice.paid %d %s", rec.Code, rec.Body)
	}
	if st, _ := store.GetUnlimitedStatus(ctx, "acct_m", *now); !st.Active || st.Agents != 1 || st.SubscriptionStatus != "active" {
		t.Fatalf("monthly %+v", st)
	}

	// Seats 1 -> 2: prorated, applied once the update invoice is paid.
	status, err := svc.ChangeUnlimitedSeats(ctx, "acct_m", 2)
	if err != nil || status != UnlimitedSeatsApplied {
		t.Fatalf("seats: %v %s", err, status)
	}
	sf := fake.forms["POST /v1/subscriptions/sub_m"]
	if f := sf[len(sf)-1]; f.Get("proration_behavior") != "always_invoice" || f.Get("payment_behavior") != "pending_if_incomplete" || f.Get("items[0][quantity]") != "2" {
		t.Fatalf("seat form %v", f)
	}
	fake.addInvoice("in_m2", "sub_m", "acct_m", "pi_m2", "subscription_update", "fp_m", billing.UnlimitedMonthlyCentsPerSeat/2, 2, *now, end)
	if rec := postStripeEvent(t, svc, *now, "evt_m2", "invoice.paid", map[string]any{"id": "in_m2"}); rec.Code != 200 {
		t.Fatalf("seat invoice.paid %d %s", rec.Code, rec.Body)
	}
	if st, _ := store.GetUnlimitedStatus(ctx, "acct_m", *now); st.Agents != 2 {
		t.Fatalf("after seat invoice %+v", st)
	}
	if _, err := svc.ChangeUnlimitedSeats(ctx, "acct_m", 2); err != nil {
		t.Fatal(err)
	}
	if s, _ := svc.ChangeUnlimitedSeats(ctx, "acct_m", 1); s != UnlimitedSeatsScheduled {
		t.Fatalf("decrease %s", s)
	}
	sf = fake.forms["POST /v1/subscriptions/sub_m"]
	if f := sf[len(sf)-1]; f.Get("payment_behavior") != "" || f.Get("proration_behavior") != "none" {
		t.Fatal("decrease must not use pending_if_incomplete")
	}

	// Cancel at period end.
	if err := svc.CancelUnlimited(ctx, "acct_m"); err != nil {
		t.Fatal(err)
	}
	if st, _ := store.GetUnlimitedStatus(ctx, "acct_m", *now); !st.CancelAtPeriodEnd || !st.Active {
		t.Fatalf("cancel %+v", st)
	}
	if u, err := svc.CreateUnlimitedPortal(ctx, "acct_m", "https://malibu.tech/console/"); err != nil || u == "" {
		t.Fatalf("portal %v", err)
	}

	// Refund of the base payment revokes everything and ends the subscription.
	if rec := postStripeEvent(t, svc, *now, "evt_r1", "charge.refunded", map[string]any{"payment_intent": "pi_m1", "currency": "usd", "amount_refunded": billing.UnlimitedMonthlyCentsPerSeat}); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"recheck_free_tier":true`) {
		t.Fatalf("refund %d %s", rec.Code, rec.Body)
	}
	if st, _ := store.GetUnlimitedStatus(ctx, "acct_m", *now); st.Active || st.SubscriptionStatus != "canceled" {
		t.Fatalf("after refund %+v", st)
	}
	if len(fake.deleted) != 1 || fake.deleted[0] != "sub_m" {
		t.Fatalf("deleted %v", fake.deleted)
	}
	// Redelivery stays a no-op and does not cancel twice.
	if rec := postStripeEvent(t, svc, *now, "evt_r1", "charge.refunded", map[string]any{"payment_intent": "pi_m1", "currency": "usd", "amount_refunded": billing.UnlimitedMonthlyCentsPerSeat}); rec.Code != 200 || len(fake.deleted) != 1 {
		t.Fatalf("refund replay %d deleted=%v", rec.Code, fake.deleted)
	}
	// subscription.deleted converges the row.
	if rec := postStripeEvent(t, svc, *now, "evt_del", "customer.subscription.deleted", map[string]any{"id": "sub_m"}); rec.Code != 200 {
		t.Fatalf("deleted event %d %s", rec.Code, rec.Body)
	}
}

func TestUnlimitedWebhookDisputeAndRevocationDisabled(t *testing.T) {
	svc, store, fake, now := newUnlimitedTestService(t)
	ctx := context.Background()
	end := now.Add(30 * 24 * time.Hour)
	fake.addSub("sub_d", "acct_d", "monthly", "active", 1, *now, end)
	fake.addInvoice("in_d", "sub_d", "acct_d", "pi_d", "subscription_create", "fp_d", billing.UnlimitedMonthlyCentsPerSeat, 1, *now, end)
	if rec := postStripeEvent(t, svc, *now, "evt_d1", "invoice.paid", map[string]any{"id": "in_d"}); rec.Code != 200 {
		t.Fatalf("invoice.paid %d %s", rec.Code, rec.Body)
	}
	cfg := config.DefaultUnlimitedPlanConfig()
	cfg.SalesEnabled = true
	store.SetUnlimitedPlanConfig(cfg)
	disp := map[string]any{"id": "dp_1", "payment_intent": "pi_d", "currency": "usd", "amount": billing.UnlimitedMonthlyCentsPerSeat}
	if rec := postStripeEvent(t, svc, *now, "evt_dp", "charge.dispute.created", disp); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("revocation disabled must ask for retry, got %d", rec.Code)
	}
	if st, _ := store.GetUnlimitedStatus(ctx, "acct_d", *now); !st.Active {
		t.Fatal("nothing should change while revocation is disabled")
	}
	cfg.RevocationEnabled = true
	store.SetUnlimitedPlanConfig(cfg)
	if rec := postStripeEvent(t, svc, *now, "evt_dp", "charge.dispute.created", disp); rec.Code != 200 ||
		!strings.Contains(rec.Body.String(), `"revoke_free_tier":true`) || !strings.Contains(rec.Body.String(), `"account_id":"acct_d"`) {
		t.Fatalf("dispute retry %d %s", rec.Code, rec.Body)
	}
	if st, _ := store.GetUnlimitedStatus(ctx, "acct_d", *now); st.Active {
		t.Fatal("dispute must revoke")
	}
	if len(fake.deleted) != 1 {
		t.Fatalf("dispute must end the Stripe subscription: %v", fake.deleted)
	}
	// A refund for a payment that is not a subscription stays on the PAYG path.
	if rec := postStripeEvent(t, svc, *now, "evt_payg", "charge.refunded", map[string]any{"payment_intent": "pi_unknown", "currency": "usd", "amount_refunded": 100}); rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "not yet recorded") {
		t.Fatalf("PAYG path %d %s", rec.Code, rec.Body)
	}
	// Non-Unlimited subscriptions are ignored.
	fake.mu.Lock()
	fake.subs["sub_x"] = map[string]any{"id": "sub_x", "status": "active", "metadata": map[string]any{}, "items": map[string]any{"data": []any{}}}
	fake.mu.Unlock()
	if rec := postStripeEvent(t, svc, *now, "evt_x", "customer.subscription.updated", map[string]any{"id": "sub_x"}); rec.Code != 200 || !strings.Contains(rec.Body.String(), "ignored") {
		t.Fatalf("foreign sub %d %s", rec.Code, rec.Body)
	}
}

func TestUnlimitedWebhookUnmintableInvoiceIsRefundedAndEnded(t *testing.T) {
	svc, store, fake, now := newUnlimitedTestService(t)
	ctx := context.Background()
	end := now.Add(30 * 24 * time.Hour)
	// An amount no plan price matches (a coupon or tax changed it) can never
	// mint: it is stored without a grant, refunded, and the subscription ends.
	fake.addSub("sub_x", "acct_x", "monthly", "active", 1, *now, end)
	fake.addInvoice("in_x", "sub_x", "acct_x", "pi_x", "subscription_create", "fp_x", billing.UnlimitedMonthlyCentsPerSeat-1, 1, *now, end)
	for i := 0; i < 2; i++ {
		if rec := postStripeEvent(t, svc, *now, fmt.Sprintf("evt_x%d", i), "invoice.paid", map[string]any{"id": "in_x"}); rec.Code != 200 {
			t.Fatalf("invoice.paid %d %s", rec.Code, rec.Body)
		}
	}
	if st, _ := store.GetUnlimitedStatus(ctx, "acct_x", *now); st.Active {
		t.Fatal("an unmintable invoice must not grant")
	}
	g, err := store.GetUnlimitedInvoiceGrant(ctx, "in_x")
	if err != nil || !g.Found || g.Granted {
		t.Fatalf("grant %+v %v", g, err)
	}
	if len(fake.refunds) == 0 || fake.refunds[0] != "pi_x" || fake.refundKey[0] != "unlim-refund:in_x" {
		t.Fatalf("refunds %v keys %v", fake.refunds, fake.refundKey)
	}
	if len(fake.deleted) == 0 || fake.deleted[0] != "sub_x" {
		t.Fatalf("deleted %v", fake.deleted)
	}
	if sub, found, _ := store.GetUnlimitedSubscriptionByID(ctx, "sub_x"); !found || sub.Status != "canceled" {
		t.Fatalf("sub %+v found=%v", sub, found)
	}
}

func TestUnlimitedWebhookRenewalMismatchRetriesWithoutRefund(t *testing.T) {
	svc, store, fake, now := newUnlimitedTestService(t)
	ctx := context.Background()
	end := now.Add(30 * 24 * time.Hour)
	fake.addSub("sub_r", "acct_r", "monthly", "active", 1, *now, end)
	fake.addInvoice("in_r1", "sub_r", "acct_r", "pi_r1", "subscription_create", "fp_r", billing.UnlimitedMonthlyCentsPerSeat, 1, *now, end)
	if rec := postStripeEvent(t, svc, *now, "evt_r1", "invoice.paid", map[string]any{"id": "in_r1"}); rec.Code != 200 {
		t.Fatalf("first invoice %d %s", rec.Code, rec.Body)
	}
	// A renewal at an amount no plan price matches (price drift on our side)
	// is retried for operator review: never refunded or canceled.
	end2 := end.Add(30 * 24 * time.Hour)
	fake.addInvoice("in_r2", "sub_r", "acct_r", "pi_r2", "subscription_cycle", "fp_r", billing.UnlimitedMonthlyCentsPerSeat+400, 1, end, end2)
	*now = end
	if rec := postStripeEvent(t, svc, *now, "evt_r2", "invoice.paid", map[string]any{"id": "in_r2"}); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("renewal mismatch must retry, got %d %s", rec.Code, rec.Body)
	}
	if len(fake.refunds) != 0 || len(fake.deleted) != 0 {
		t.Fatalf("renewal mismatch must not refund or cancel: refunds %v deleted %v", fake.refunds, fake.deleted)
	}
	if g, _ := store.GetUnlimitedInvoiceGrant(ctx, "in_r2"); g.Found {
		t.Fatalf("renewal mismatch must not be recorded: %+v", g)
	}
}

func TestUnlimitedSubscriptionEventAppliesDroppedPaidInvoice(t *testing.T) {
	svc, store, fake, now := newUnlimitedTestService(t)
	ctx := context.Background()
	end := now.Add(30 * 24 * time.Hour)
	fake.addSub("sub_h", "acct_h", "monthly", "active", 1, *now, end)
	fake.addInvoice("in_h", "sub_h", "acct_h", "pi_h", "subscription_create", "fp_h", billing.UnlimitedMonthlyCentsPerSeat, 1, *now, end)
	fake.mu.Lock()
	fake.subs["sub_h"]["latest_invoice"] = "in_h"
	fake.mu.Unlock()
	// invoice.paid never arrived (an older colour acknowledged it); the next
	// subscription event applies it.
	if rec := postStripeEvent(t, svc, *now, "evt_h", "customer.subscription.updated", map[string]any{"id": "sub_h"}); rec.Code != 200 {
		t.Fatalf("subscription.updated %d %s", rec.Code, rec.Body)
	}
	if st, _ := store.GetUnlimitedStatus(ctx, "acct_h", *now); !st.Active {
		t.Fatalf("dropped paid invoice must be applied: %+v", st)
	}
	// A repeat event is a no-op.
	if rec := postStripeEvent(t, svc, *now, "evt_h2", "customer.subscription.updated", map[string]any{"id": "sub_h"}); rec.Code != 200 {
		t.Fatalf("repeat %d %s", rec.Code, rec.Body)
	}
	if len(fake.refunds) != 0 {
		t.Fatalf("refunds %v", fake.refunds)
	}
}

func TestUnlimitedReversedChargeNeverGrants(t *testing.T) {
	svc, store, fake, now := newUnlimitedTestService(t)
	ctx := context.Background()
	end := now.Add(30 * 24 * time.Hour)
	fake.addSub("sub_v", "acct_v", "monthly", "active", 1, *now, end)
	fake.addInvoice("in_v", "sub_v", "acct_v", "pi_v", "subscription_create", "fp_v", billing.UnlimitedMonthlyCentsPerSeat, 1, *now, end)
	fake.mu.Lock()
	fake.subs["sub_v"]["latest_invoice"] = "in_v"
	fake.invoices["in_v"]["charge"].(map[string]any)["disputed"] = true
	fake.mu.Unlock()
	// The invoice was disputed before the ledger saw it; a later subscription
	// event (or a resent invoice.paid) must not grant it.
	if rec := postStripeEvent(t, svc, *now, "evt_v1", "customer.subscription.updated", map[string]any{"id": "sub_v"}); rec.Code != 200 {
		t.Fatalf("subscription.updated %d %s", rec.Code, rec.Body)
	}
	if rec := postStripeEvent(t, svc, *now, "evt_v2", "invoice.paid", map[string]any{"id": "in_v"}); rec.Code != 200 {
		t.Fatalf("invoice.paid %d %s", rec.Code, rec.Body)
	}
	if st, _ := store.GetUnlimitedStatus(ctx, "acct_v", *now); st.Active {
		t.Fatal("a disputed payment must not grant")
	}
	if g, _ := store.GetUnlimitedInvoiceGrant(ctx, "in_v"); !g.Found || g.Granted {
		t.Fatalf("grant %+v", g)
	}
	if len(fake.refunds) != 0 {
		t.Fatalf("a disputed charge must not be refunded again: %v", fake.refunds)
	}
	if len(fake.deleted) == 0 || fake.deleted[0] != "sub_v" {
		t.Fatalf("deleted %v", fake.deleted)
	}

	// An old reversed invoice resent after the subscription renewed records
	// no grant and leaves the subscription alone.
	fake.addSub("sub_w", "acct_w", "monthly", "active", 1, *now, end)
	fake.addInvoice("in_w1", "sub_w", "acct_w", "pi_w1", "subscription_create", "fp_w", billing.UnlimitedMonthlyCentsPerSeat, 1, *now, end)
	fake.mu.Lock()
	fake.subs["sub_w"]["latest_invoice"] = "in_w2"
	fake.invoices["in_w1"]["charge"].(map[string]any)["refunded"] = true
	fake.mu.Unlock()
	deleted := len(fake.deleted)
	if rec := postStripeEvent(t, svc, *now, "evt_w1", "invoice.paid", map[string]any{"id": "in_w1"}); rec.Code != 200 {
		t.Fatalf("old invoice.paid %d %s", rec.Code, rec.Body)
	}
	if len(fake.deleted) != deleted {
		t.Fatalf("an old reversed invoice must not cancel the subscription: %v", fake.deleted)
	}
}

func TestUnlimitedRejectRefundRetriesOnce(t *testing.T) {
	svc, store, fake, now := newUnlimitedTestService(t)
	ctx := context.Background()
	end := now.Add(30 * 24 * time.Hour)
	fake.addSub("sub_f", "acct_f", "monthly", "active", 1, *now, end)
	fake.addInvoice("in_f", "sub_f", "acct_f", "pi_f", "subscription_create", "fp_f", billing.UnlimitedMonthlyCentsPerSeat-1, 1, *now, end)
	fake.mu.Lock()
	fake.failRefunds = 1
	fake.mu.Unlock()
	// The invoice is recorded, then the refund fails: Stripe must retry.
	if rec := postStripeEvent(t, svc, *now, "evt_f1", "invoice.paid", map[string]any{"id": "in_f"}); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("failed refund must ask for a retry, got %d %s", rec.Code, rec.Body)
	}
	if g, _ := store.GetUnlimitedInvoiceGrant(ctx, "in_f"); !g.Found || g.Granted {
		t.Fatalf("grant after first try %+v", g)
	}
	// The retry replays the record step and refunds once, with the same key.
	if rec := postStripeEvent(t, svc, *now, "evt_f2", "invoice.paid", map[string]any{"id": "in_f"}); rec.Code != 200 {
		t.Fatalf("retry %d %s", rec.Code, rec.Body)
	}
	if len(fake.refunds) != 1 || fake.refunds[0] != "pi_f" || fake.refundKey[0] != "unlim-refund:in_f" {
		t.Fatalf("refunds %v keys %v", fake.refunds, fake.refundKey)
	}
	if len(fake.deleted) != 1 {
		t.Fatalf("deleted %v", fake.deleted)
	}
}

func TestUnlimitedWebhookManualInvoiceMismatchRetries(t *testing.T) {
	svc, _, fake, now := newUnlimitedTestService(t)
	end := now.Add(30 * 24 * time.Hour)
	fake.addSub("sub_mn", "acct_mn", "monthly", "active", 1, *now, end)
	fake.addInvoice("in_mn1", "sub_mn", "acct_mn", "pi_mn1", "subscription_create", "fp_mn", billing.UnlimitedMonthlyCentsPerSeat, 1, *now, end)
	if rec := postStripeEvent(t, svc, *now, "evt_mn1", "invoice.paid", map[string]any{"id": "in_mn1"}); rec.Code != 200 {
		t.Fatalf("first invoice %d %s", rec.Code, rec.Body)
	}
	fake.addInvoice("in_mn2", "sub_mn", "acct_mn", "pi_mn2", "manual", "fp_mn", 700, 1, *now, end)
	if rec := postStripeEvent(t, svc, *now, "evt_mn2", "invoice.paid", map[string]any{"id": "in_mn2"}); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("manual invoice mismatch must retry, got %d %s", rec.Code, rec.Body)
	}
	if len(fake.refunds) != 0 || len(fake.deleted) != 0 {
		t.Fatalf("a running subscription must not be refunded or canceled: %v %v", fake.refunds, fake.deleted)
	}
}

func TestUnlimitedCheckoutPutsBuyerEmailOnCustomer(t *testing.T) {
	svc, store, fake, nowp := newUnlimitedTestService(t)
	ctx := context.Background()
	ok := func(acct, email string) {
		t.Helper()
		if _, err := svc.CreateUnlimitedCheckout(ctx, UnlimitedCheckoutRequest{AccountID: acct, Mode: "monthly", Seats: 1, SuccessURL: "https://malibu.tech/ok", CancelURL: "https://malibu.tech/no", BuyerEmail: email}); err != nil {
			t.Fatalf("checkout %s: %v", acct, err)
		}
	}

	// New customer: created with the same idempotency key as a card top-up
	// (so the two replay one customer), then the email is set on it; the
	// email update's key carries a hash, never the address.
	ok("acct_e", "buyer@example.com")
	if got := fake.customers["cus_acct_e"]; got != "buyer@example.com" {
		t.Fatalf("new customer email = %q", got)
	}
	if k := fake.custKeys[len(fake.custKeys)-1]; k != "customer:acct_e" {
		t.Fatalf("customer idempotency key %q", k)
	}
	if f := fake.forms["POST /v1/customers"]; f[len(f)-1].Get("email") != "" {
		t.Fatal("create must not carry the email (top-up path uses the same key)")
	}

	// No email: no email field and no update call.
	ok("acct_n", "")
	if len(fake.forms["GET /v1/customers/cus_acct_n"]) != 0 {
		t.Fatal("no email must not read the customer")
	}
	if got := fake.customers["cus_acct_n"]; got != "" {
		t.Fatalf("no-email customer email = %q", got)
	}
	if k := fake.custKeys[len(fake.custKeys)-1]; k != "customer:acct_n" {
		t.Fatalf("no-email idempotency key %q", k)
	}

	// Existing customer with no email (e.g. from a card top-up): filled in.
	fake.mu.Lock()
	fake.customers["cus_old"] = ""
	fake.mu.Unlock()
	if _, err := store.BindStripeCustomer(ctx, "acct_old", "cus_old", *nowp); err != nil {
		t.Fatal(err)
	}
	ok("acct_old", "old@example.com")
	if got := fake.customers["cus_old"]; got != "old@example.com" {
		t.Fatalf("existing customer email = %q", got)
	}

	// Existing customer with an email: never overwritten.
	fake.mu.Lock()
	fake.customers["cus_kept"] = "kept@example.com"
	fake.mu.Unlock()
	if _, err := store.BindStripeCustomer(ctx, "acct_kept", "cus_kept", *nowp); err != nil {
		t.Fatal(err)
	}
	posts := len(fake.forms["POST /v1/customers/cus_kept"])
	ok("acct_kept", "other@example.com")
	if got := fake.customers["cus_kept"]; got != "kept@example.com" || len(fake.forms["POST /v1/customers/cus_kept"]) != posts {
		t.Fatalf("existing email overwritten: %q", got)
	}

	// A failed email update does not block checkout.
	if _, err := store.BindStripeCustomer(ctx, "acct_gone", "cus_gone", *nowp); err != nil {
		t.Fatal(err)
	}
	ok("acct_gone", "gone@example.com")
}

func TestUnlimitedWebhookAndCancelPersistSubscriptionTimestamps(t *testing.T) {
	fake := newFakeUnlimitedStripe()
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	rl, err := requestlog.OpenStore(billingtest.MigratedPath(t))
	if err != nil {
		t.Fatalf("requestlog.Open: %v", err)
	}
	t.Cleanup(func() { _ = rl.Close() })
	db := rl.DB()
	store, err := billing.NewStore(db)
	if err != nil {
		t.Fatalf("billing.NewStore: %v", err)
	}
	cfg := config.DefaultUnlimitedPlanConfig()
	cfg.SalesEnabled, cfg.RevocationEnabled, cfg.TrialEnabled, cfg.AnnualEnabled, cfg.WalletEnabled = true, true, true, true, true
	store.SetUnlimitedPlanConfig(cfg)
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	nowp := &now
	svc := New(Config{
		GatewayServiceToken: "gw-secret",
		Stripe: StripeConfig{
			SecretKey: "sk_test_123456", WebhookSecret: "whsec_test_secret_123", APIBaseURL: srv.URL,
			MinTopUpCredits: 9_000_000, MaxTopUpCredits: 500_000_000, AutoRechargeMaxMonthlyCapCredits: 10_000_000_000,
			WebhookTolerance:        300 * time.Second,
			UnlimitedMonthlyPriceID: "price_month", UnlimitedAnnualPriceID: "price_year", UnlimitedTrialFeePriceID: "price_trial", UnlimitedPortalConfigurationID: "bpc_test",
		},
		Logger: zerolog.Nop(),
	}, store)
	svc.now = func() time.Time { return now }
	ctx := context.Background()
	end := now.Add(30 * 24 * time.Hour)
	evCreated := now.Add(2 * time.Hour)
	canceledAt := now.Add(90 * time.Minute)
	cancelAt := end

	fake.addSub("sub_ts", "acct_ts", "monthly", "active", 1, now, end)
	fake.addInvoice("in_ts", "sub_ts", "acct_ts", "pi_ts", "subscription_create", "fp_ts", billing.UnlimitedMonthlyCentsPerSeat, 1, now, end)
	if rec := postStripeEvent(t, svc, now, "evt_ts_paid", "invoice.paid", map[string]any{"id": "in_ts"}); rec.Code != 200 {
		t.Fatalf("invoice.paid %d %s", rec.Code, rec.Body)
	}

	// Console cancel records cancel_requested_at_ms and console.cancel_requested event.
	cancelReqAt := now.Add(15 * time.Minute)
	*nowp = cancelReqAt
	if err := svc.CancelUnlimited(ctx, "acct_ts"); err != nil {
		t.Fatalf("CancelUnlimited: %v", err)
	}
	// Repeating CancelUnlimited when cancel_at_period_end is already true must not append a duplicate event.
	*nowp = cancelReqAt.Add(time.Minute)
	if err := svc.CancelUnlimited(ctx, "acct_ts"); err != nil {
		t.Fatalf("second CancelUnlimited: %v", err)
	}
	*nowp = cancelReqAt
	var cancelReqMs int64
	if err := db.QueryRowContext(ctx, `SELECT cancel_requested_at_ms FROM unlimited_subscriptions WHERE stripe_subscription_id='sub_ts'`).Scan(&cancelReqMs); err != nil {
		t.Fatalf("query cancel_requested_at_ms: %v", err)
	}
	if cancelReqMs != cancelReqAt.UnixMilli() {
		t.Fatalf("cancel_requested_at_ms = %d, want %d", cancelReqMs, cancelReqAt.UnixMilli())
	}
	var consoleEvID string
	var consoleEvCount int64
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(MAX(event_id), '') FROM unlimited_subscription_events WHERE stripe_subscription_id='sub_ts' AND event_type='console.cancel_requested' AND cancel_at_period_end=1`).Scan(&consoleEvCount, &consoleEvID); err != nil || consoleEvCount != 1 {
		t.Fatalf("console.cancel_requested count = %d, err=%v", consoleEvCount, err)
	}
	wantConsoleEvID := fmt.Sprintf("console:cancel:sub_ts:%d", cancelReqAt.UnixMilli())
	if consoleEvID != wantConsoleEvID {
		t.Fatalf("console.cancel_requested event_id = %q, want %q", consoleEvID, wantConsoleEvID)
	}

	// Delayed customer.subscription.created with an earlier created timestamp must not backdate cancel_requested_at_ms.
	staleBody, _ := json.Marshal(map[string]any{
		"id": "evt_ts_stale_created", "type": "customer.subscription.created", "created": now.Unix(), "livemode": false,
		"data": map[string]any{"object": map[string]any{"id": "sub_ts"}},
	})
	staleReq := httptest.NewRequest(http.MethodPost, Prefix+"stripe/webhook", bytes.NewReader(staleBody))
	staleReq.Header.Set("Authorization", "Bearer gw-secret")
	staleReq.Header.Set("Stripe-Signature", signStripePayload(t, staleBody, "whsec_test_secret_123", now))
	staleRec := httptest.NewRecorder()
	svc.ServeHTTP(staleRec, staleReq)
	if staleRec.Code != 200 {
		t.Fatalf("stale created webhook %d %s", staleRec.Code, staleRec.Body)
	}
	if err := db.QueryRowContext(ctx, `SELECT cancel_requested_at_ms FROM unlimited_subscriptions WHERE stripe_subscription_id='sub_ts'`).Scan(&cancelReqMs); err != nil {
		t.Fatalf("re-query cancel_requested_at_ms: %v", err)
	}
	if cancelReqMs != cancelReqAt.UnixMilli() {
		t.Fatalf("stale created backdated cancel_requested_at_ms: got %d, want %d", cancelReqMs, cancelReqAt.UnixMilli())
	}

	// Console resume clears cancel_requested_at_ms and records one event; a repeat is a no-op.
	*nowp = cancelReqAt.Add(time.Minute)
	for i := 0; i < 2; i++ {
		if err := svc.ResumeUnlimited(ctx, "acct_ts"); err != nil {
			t.Fatalf("ResumeUnlimited %d: %v", i, err)
		}
	}
	var resumeEvents int64
	if err := db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM unlimited_subscription_events WHERE stripe_subscription_id='sub_ts' AND event_type='console.resume_requested' AND cancel_at_period_end=0), cancel_requested_at_ms FROM unlimited_subscriptions WHERE stripe_subscription_id='sub_ts'`).Scan(&resumeEvents, &cancelReqMs); err != nil || resumeEvents != 1 || cancelReqMs != 0 {
		t.Fatalf("resume events=%d cancel_requested_at_ms=%d err=%v", resumeEvents, cancelReqMs, err)
	}
	// A second cancel in the same period is logged too.
	*nowp = cancelReqAt.Add(2 * time.Minute)
	if err := svc.CancelUnlimited(ctx, "acct_ts"); err != nil {
		t.Fatalf("cancel after resume: %v", err)
	}
	cancelReqMs = nowp.UnixMilli()
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM unlimited_subscription_events WHERE stripe_subscription_id='sub_ts' AND event_type='console.cancel_requested'`).Scan(&consoleEvCount); err != nil || consoleEvCount != 2 {
		t.Fatalf("console.cancel_requested after a second cancel = %d, err=%v", consoleEvCount, err)
	}

	// eventSignalsCancelTransition only accepts live cancel_at_period_end false->true transitions.
	if eventSignalsCancelTransition("customer.subscription.updated", json.RawMessage(`{"status":"active","cancel_at_period_end":true}`), json.RawMessage(`{"trial_end":123}`)) {
		t.Fatal("unrelated updated event without cancel_at_period_end transition must not signal cancel")
	}
	if !eventSignalsCancelTransition("customer.subscription.updated", json.RawMessage(`{"status":"active","cancel_at_period_end":true}`), json.RawMessage(`{"cancel_at_period_end":false}`)) {
		t.Fatal("updated event transitioning cancel_at_period_end false->true must signal cancel")
	}
	if eventSignalsCancelTransition("customer.subscription.deleted", json.RawMessage(`{"status":"canceled"}`), nil) {
		t.Fatal("deleted event must not overwrite cancel_requested_at_ms")
	}
	if eventSignalsCancelTransition("customer.subscription.updated", json.RawMessage(`{"status":"canceled","cancel_at_period_end":true}`), json.RawMessage(`{"cancel_at_period_end":false}`)) {
		t.Fatal("updated event with status=canceled must not overwrite cancel_requested_at_ms")
	}

	// Stripe customer.subscription.updated with created + canceled_at + cancel_at.
	fake.mu.Lock()
	fake.subs["sub_ts"]["status"] = "canceled"
	fake.subs["sub_ts"]["cancel_at_period_end"] = false
	fake.subs["sub_ts"]["canceled_at"] = canceledAt.Unix()
	fake.subs["sub_ts"]["cancel_at"] = cancelAt.Unix()
	fake.mu.Unlock()
	*nowp = evCreated
	postEv := func(id string) {
		t.Helper()
		body, _ := json.Marshal(map[string]any{
			"id": id, "type": "customer.subscription.updated", "created": evCreated.Unix(), "livemode": false,
			"data": map[string]any{"object": map[string]any{"id": "sub_ts"}},
		})
		req := httptest.NewRequest(http.MethodPost, Prefix+"stripe/webhook", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer gw-secret")
		req.Header.Set("Stripe-Signature", signStripePayload(t, body, "whsec_test_secret_123", *nowp))
		rec := httptest.NewRecorder()
		svc.ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("subscription.updated %d %s", rec.Code, rec.Body)
		}
	}
	postEv("evt_ts_upd")
	postEv("evt_ts_upd") // redelivery is idempotent

	var gotCancelReq, gotCanceledAt int64
	if err := db.QueryRowContext(ctx, `SELECT cancel_requested_at_ms, canceled_at_ms FROM unlimited_subscriptions WHERE stripe_subscription_id='sub_ts'`).Scan(&gotCancelReq, &gotCanceledAt); err != nil {
		t.Fatalf("query sub timestamps: %v", err)
	}
	if gotCancelReq != cancelReqMs || gotCanceledAt != canceledAt.Unix()*1000 {
		t.Fatalf("sub timestamps = (%d, %d), want (%d, %d)", gotCancelReq, gotCanceledAt, cancelReqMs, canceledAt.Unix()*1000)
	}
	var evCount, evCreatedMs, evCanceledAtMs, evCancelAtMs int64
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*), MAX(event_created_ms), MAX(canceled_at_ms), MAX(cancel_at_ms) FROM unlimited_subscription_events WHERE event_id='evt_ts_upd'`).Scan(&evCount, &evCreatedMs, &evCanceledAtMs, &evCancelAtMs); err != nil {
		t.Fatalf("query event row: %v", err)
	}
	if evCount != 1 || evCreatedMs != evCreated.Unix()*1000 || evCanceledAtMs != canceledAt.Unix()*1000 || evCancelAtMs != cancelAt.Unix()*1000 {
		t.Fatalf("event row = (count=%d, created=%d, canceled=%d, cancel_at=%d)", evCount, evCreatedMs, evCanceledAtMs, evCancelAtMs)
	}

	// Event snapshot recorded from webhook data.object, not later re-read live Stripe state.
	snapBody, _ := json.Marshal(map[string]any{
		"id": "evt_ts_snap", "type": "customer.subscription.updated", "created": now.Add(20 * time.Minute).Unix(), "livemode": false,
		"data": map[string]any{
			"object": map[string]any{
				"id": "sub_ts", "status": "active", "cancel_at_period_end": true,
				"canceled_at": 0, "cancel_at": cancelAt.Unix(),
				"items": map[string]any{"data": []map[string]any{{"id": "si_snap", "quantity": 2}}},
			},
			"previous_attributes": map[string]any{"cancel_at_period_end": false},
		},
	})
	snapReq := httptest.NewRequest(http.MethodPost, Prefix+"stripe/webhook", bytes.NewReader(snapBody))
	snapReq.Header.Set("Authorization", "Bearer gw-secret")
	snapReq.Header.Set("Stripe-Signature", signStripePayload(t, snapBody, "whsec_test_secret_123", *nowp))
	snapRec := httptest.NewRecorder()
	svc.ServeHTTP(snapRec, snapReq)
	if snapRec.Code != 200 {
		t.Fatalf("snap webhook %d %s", snapRec.Code, snapRec.Body)
	}
	var snapStatus string
	var snapCancelEnd, snapAgents, snapCanceledAt int64
	if err := db.QueryRowContext(ctx, `SELECT status, cancel_at_period_end, agents, canceled_at_ms FROM unlimited_subscription_events WHERE event_id='evt_ts_snap'`).Scan(&snapStatus, &snapCancelEnd, &snapAgents, &snapCanceledAt); err != nil {
		t.Fatalf("query snap event: %v", err)
	}
	if snapStatus != "active" || snapCancelEnd != 1 || snapAgents != 2 || snapCanceledAt != 0 {
		t.Fatalf("snap event = (status=%q, cancel_at_period_end=%d, agents=%d, canceled_at=%d), want (active, 1, 2, 0)", snapStatus, snapCancelEnd, snapAgents, snapCanceledAt)
	}

	// Duplicate non-live subscription must not call CancelSubscriptionNow and must record its actual status.
	fake.addSub("sub_ts_dup_dead", "acct_ts", "monthly", "incomplete_expired", 1, now, end)
	fake.mu.Lock()
	deleteCallsBefore := len(fake.deleted)
	fake.mu.Unlock()
	dupBody, _ := json.Marshal(map[string]any{
		"id": "evt_ts_dup_dead", "type": "customer.subscription.updated", "created": evCreated.Unix(), "livemode": false,
		"data": map[string]any{"object": map[string]any{"id": "sub_ts_dup_dead", "status": "incomplete_expired"}},
	})
	dupReq := httptest.NewRequest(http.MethodPost, Prefix+"stripe/webhook", bytes.NewReader(dupBody))
	dupReq.Header.Set("Authorization", "Bearer gw-secret")
	dupReq.Header.Set("Stripe-Signature", signStripePayload(t, dupBody, "whsec_test_secret_123", *nowp))
	dupRec := httptest.NewRecorder()
	svc.ServeHTTP(dupRec, dupReq)
	if dupRec.Code != 200 {
		t.Fatalf("dup dead webhook %d %s", dupRec.Code, dupRec.Body)
	}
	fake.mu.Lock()
	deleteCallsAfter := len(fake.deleted)
	fake.mu.Unlock()
	if deleteCallsAfter != deleteCallsBefore {
		t.Fatalf("duplicate non-live subscription called CancelSubscriptionNow (%d -> %d)", deleteCallsBefore, deleteCallsAfter)
	}
	var dupStatus string
	if err := db.QueryRowContext(ctx, `SELECT status FROM unlimited_subscription_events WHERE event_id='evt_ts_dup_dead'`).Scan(&dupStatus); err != nil {
		t.Fatalf("query dup dead event: %v", err)
	}
	if dupStatus != "canceled" {
		t.Fatalf("dup dead event status = %q, want normalized canceled", dupStatus)
	}
}

// delinquentCancelFixture is a granted monthly subscription in Stripe with one
// paid invoice, one open unpaid renewal invoice and one open partly paid
// invoice.
type delinquentCancelFixture struct {
	svc   *Service
	store *billing.Store
	db    *sql.DB
	fake  *fakeUnlimitedStripe
	now   *time.Time
}

func newDelinquentCancelFixture(t *testing.T, acct, sub string) delinquentCancelFixture {
	t.Helper()
	store, db := openTestBillingStoreDB(t)
	svc, fake, now := newUnlimitedTestServiceOn(t, store)
	start, end := *now, now.Add(30*24*time.Hour)
	fake.addSub(sub, acct, "monthly", "active", 1, start, end)
	fake.addInvoice("in_paid_"+sub, sub, acct, "pi_paid_"+sub, "subscription_create", "fp_"+sub, billing.UnlimitedMonthlyCentsPerSeat, 1, start, end)
	if rec := postStripeEvent(t, svc, *now, "evt_paid_"+sub, "invoice.paid", map[string]any{"id": "in_paid_" + sub}); rec.Code != 200 {
		t.Fatalf("invoice.paid %d %s", rec.Code, rec.Body)
	}
	fake.addDraftRenewal("in_open_"+sub, sub, acct, billing.UnlimitedMonthlyCentsPerSeat, end, end.Add(30*24*time.Hour))
	fake.addDraftRenewal("in_part_"+sub, sub, acct, billing.UnlimitedMonthlyCentsPerSeat, end, end.Add(30*24*time.Hour))
	fake.mu.Lock()
	fake.invoices["in_open_"+sub]["status"] = "open"
	fake.invoices["in_part_"+sub]["status"], fake.invoices["in_part_"+sub]["amount_paid"] = "open", 100
	fake.mu.Unlock()
	return delinquentCancelFixture{svc: svc, store: store, db: db, fake: fake, now: now}
}

// setStatus sets the subscription status in Stripe and, when local is not
// empty, in the ledger.
func (f delinquentCancelFixture) setStatus(t *testing.T, sub, stripeStatus, local string, cancelAtPeriodEnd bool) {
	t.Helper()
	f.fake.mu.Lock()
	f.fake.subs[sub]["status"], f.fake.subs[sub]["cancel_at_period_end"] = stripeStatus, cancelAtPeriodEnd
	f.fake.mu.Unlock()
	if local != "" {
		if err := f.store.SetUnlimitedSubscriptionStatus(context.Background(), sub, local, cancelAtPeriodEnd, 0, 0, 0, 1, *f.now); err != nil {
			t.Fatalf("set local status %s: %v", local, err)
		}
	}
}

func (f delinquentCancelFixture) calls(key string) int {
	f.fake.mu.Lock()
	defer f.fake.mu.Unlock()
	return len(f.fake.forms[key])
}

func (f delinquentCancelFixture) invoiceStatus(id string) any {
	f.fake.mu.Lock()
	defer f.fake.mu.Unlock()
	return f.fake.invoices[id]["status"]
}

// assertEndedAndVoided checks the subscription was deleted once, only its
// open unpaid invoice was voided and the ledger holds it canceled with a
// console cancel event.
func (f delinquentCancelFixture) assertEndedAndVoided(t *testing.T, acct, sub string) {
	t.Helper()
	f.fake.mu.Lock()
	deleted, voided := append([]string(nil), f.fake.deleted...), append([]string(nil), f.fake.voided...)
	f.fake.mu.Unlock()
	if len(deleted) != 1 || deleted[0] != sub {
		t.Fatalf("deleted = %v, want [%s]", deleted, sub)
	}
	if len(voided) != 1 || voided[0] != "in_open_"+sub {
		t.Fatalf("voided = %v, want [in_open_%s]", voided, sub)
	}
	if got := f.invoiceStatus("in_paid_" + sub); got != "paid" {
		t.Fatalf("paid invoice status = %v", got)
	}
	if got := f.invoiceStatus("in_part_" + sub); got != "open" {
		t.Fatalf("partly paid invoice status = %v, want open", got)
	}
	ctx := context.Background()
	if _, found, err := f.store.GetUnlimitedCardSubscription(ctx, acct); err != nil || found {
		t.Fatalf("live subscription after cancel: found=%v err=%v", found, err)
	}
	var status string
	var canceledAtMs int64
	if err := f.db.QueryRowContext(ctx, `SELECT status, canceled_at_ms FROM unlimited_subscriptions WHERE stripe_subscription_id=?`, sub).Scan(&status, &canceledAtMs); err != nil {
		t.Fatalf("query row: %v", err)
	}
	if status != "canceled" || canceledAtMs <= 0 {
		t.Fatalf("ledger row = (%s, canceled_at_ms=%d), want canceled with a time", status, canceledAtMs)
	}
	var events int
	if err := f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM unlimited_subscription_events WHERE stripe_subscription_id=? AND event_type='console.cancel_requested' AND status='canceled'`, sub).Scan(&events); err != nil || events != 1 {
		t.Fatalf("console.cancel_requested canceled events = %d, err=%v", events, err)
	}
	if err := f.svc.ResumeUnlimited(ctx, acct); !errors.Is(err, ErrUnlimitedNoSubscription) {
		t.Fatalf("resume after immediate cancel = %v, want ErrUnlimitedNoSubscription", err)
	}
}

func TestUnlimitedCancelDelinquentEndsNowAndVoidsOpenInvoices(t *testing.T) {
	for _, status := range []string{"past_due", "unpaid", "incomplete", "paused"} {
		t.Run(status, func(t *testing.T) {
			f := newDelinquentCancelFixture(t, "acct_dl", "sub_dl")
			f.setStatus(t, "sub_dl", status, status, false)
			if err := f.svc.CancelUnlimited(context.Background(), "acct_dl"); err != nil {
				t.Fatalf("CancelUnlimited: %v", err)
			}
			if n := f.calls("POST /v1/subscriptions/sub_dl"); n != 0 {
				t.Fatalf("cancel_at_period_end writes = %d, want 0", n)
			}
			f.assertEndedAndVoided(t, "acct_dl", "sub_dl")
		})
	}
}

func TestUnlimitedCancelPaidPeriodKeepsCancelAtPeriodEnd(t *testing.T) {
	for _, status := range []string{"trialing", "active"} {
		t.Run(status, func(t *testing.T) {
			f := newDelinquentCancelFixture(t, "acct_pp", "sub_pp")
			f.setStatus(t, "sub_pp", status, status, false)
			if err := f.svc.CancelUnlimited(context.Background(), "acct_pp"); err != nil {
				t.Fatalf("CancelUnlimited: %v", err)
			}
			f.fake.mu.Lock()
			deleted, voided := len(f.fake.deleted), len(f.fake.voided)
			stripeCancel := f.fake.subs["sub_pp"]["cancel_at_period_end"]
			f.fake.mu.Unlock()
			if deleted != 0 || voided != 0 || f.calls("GET /v1/invoices") != 0 {
				t.Fatalf("deleted=%d voided=%d invoice lists=%d, want none", deleted, voided, f.calls("GET /v1/invoices"))
			}
			if stripeCancel != true {
				t.Fatalf("stripe cancel_at_period_end = %v", stripeCancel)
			}
			sub, found, err := f.store.GetUnlimitedCardSubscription(context.Background(), "acct_pp")
			if err != nil || !found || sub.Status != status || !sub.CancelAtPeriodEnd {
				t.Fatalf("ledger = %+v found=%v err=%v, want %s ending at period end", sub, found, err, status)
			}
		})
	}
}

// The ledger still says active or trialing, but the renewal payment fails
// between Stripe's read and the cancel_at_period_end write.
func TestUnlimitedCancelStaleLedgerRaceEndsNow(t *testing.T) {
	for _, local := range []string{"trialing", "active"} {
		t.Run(local, func(t *testing.T) {
			f := newDelinquentCancelFixture(t, "acct_rc", "sub_rc")
			f.setStatus(t, "sub_rc", local, local, false)
			f.fake.onRenewalChange = func() { f.fake.subs["sub_rc"]["status"] = "past_due" }
			if err := f.svc.CancelUnlimited(context.Background(), "acct_rc"); err != nil {
				t.Fatalf("CancelUnlimited: %v", err)
			}
			f.assertEndedAndVoided(t, "acct_rc", "sub_rc")
		})
	}
	// Stripe already past_due while the ledger says active: Stripe decides.
	f := newDelinquentCancelFixture(t, "acct_rs", "sub_rs")
	f.setStatus(t, "sub_rs", "past_due", "", false)
	if err := f.svc.CancelUnlimited(context.Background(), "acct_rs"); err != nil {
		t.Fatalf("CancelUnlimited: %v", err)
	}
	if n := f.calls("POST /v1/subscriptions/sub_rs"); n != 0 {
		t.Fatalf("cancel_at_period_end writes = %d, want 0", n)
	}
	f.assertEndedAndVoided(t, "acct_rs", "sub_rs")
}

// A ledger that still says past_due after the renewal was paid must not end
// the period the buyer just paid for.
func TestUnlimitedCancelStaleDelinquentLedgerKeepsPaidPeriod(t *testing.T) {
	f := newDelinquentCancelFixture(t, "acct_rp", "sub_rp")
	f.setStatus(t, "sub_rp", "active", "past_due", false)
	if err := f.svc.CancelUnlimited(context.Background(), "acct_rp"); err != nil {
		t.Fatalf("CancelUnlimited: %v", err)
	}
	f.fake.mu.Lock()
	deleted, voided := len(f.fake.deleted), len(f.fake.voided)
	f.fake.mu.Unlock()
	if deleted != 0 || voided != 0 {
		t.Fatalf("deleted=%d voided=%d, want none", deleted, voided)
	}
	sub, found, err := f.store.GetUnlimitedCardSubscription(context.Background(), "acct_rp")
	if err != nil || !found || sub.Status != "active" || !sub.CancelAtPeriodEnd {
		t.Fatalf("ledger = %+v found=%v err=%v, want active ending at period end", sub, found, err)
	}
}

// A past_due subscription canceled earlier at period end (before this fix)
// still ends now on a second cancel.
func TestUnlimitedCancelRepeatOnPastDueAtPeriodEndEndsNow(t *testing.T) {
	f := newDelinquentCancelFixture(t, "acct_rr", "sub_rr")
	f.setStatus(t, "sub_rr", "past_due", "past_due", true)
	if err := f.svc.CancelUnlimited(context.Background(), "acct_rr"); err != nil {
		t.Fatalf("CancelUnlimited: %v", err)
	}
	f.assertEndedAndVoided(t, "acct_rr", "sub_rr")
}

func TestUnlimitedCancelRetryAfterPartialFailureVoids(t *testing.T) {
	for _, tc := range []struct {
		name string
		arm  func(*fakeUnlimitedStripe)
	}{
		{"void fails", func(s *fakeUnlimitedStripe) { s.failVoid = 1 }},
		{"list fails", func(s *fakeUnlimitedStripe) { s.failListInvoices = 1 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDelinquentCancelFixture(t, "acct_pf", "sub_pf")
			f.setStatus(t, "sub_pf", "past_due", "past_due", false)
			f.fake.mu.Lock()
			tc.arm(f.fake)
			f.fake.mu.Unlock()
			ctx := context.Background()
			if err := f.svc.CancelUnlimited(ctx, "acct_pf"); !errors.Is(err, ErrStripeUpstream) {
				t.Fatalf("first CancelUnlimited = %v, want ErrStripeUpstream", err)
			}
			if got := f.invoiceStatus("in_open_sub_pf"); got != "open" {
				t.Fatalf("open invoice after failure = %v", got)
			}
			// The subscription is gone in Stripe but the ledger keeps it live,
			// so the retry finds it and finishes the voiding.
			if _, found, err := f.store.GetUnlimitedCardSubscription(ctx, "acct_pf"); err != nil || !found {
				t.Fatalf("ledger lost the subscription after a partial failure: found=%v err=%v", found, err)
			}
			if err := f.svc.CancelUnlimited(ctx, "acct_pf"); err != nil {
				t.Fatalf("retry CancelUnlimited: %v", err)
			}
			f.assertEndedAndVoided(t, "acct_pf", "sub_pf")
		})
	}
}

// The subscription webhook of an ended subscription voids what a failed
// Console cancel left open, and asks for redelivery when it cannot.
func TestUnlimitedSubscriptionDeletedWebhookVoidsLeftoverInvoices(t *testing.T) {
	f := newDelinquentCancelFixture(t, "acct_wh", "sub_wh")
	f.setStatus(t, "sub_wh", "past_due", "past_due", false)
	f.fake.mu.Lock()
	f.fake.failVoid = 2
	f.fake.mu.Unlock()
	if err := f.svc.CancelUnlimited(context.Background(), "acct_wh"); !errors.Is(err, ErrStripeUpstream) {
		t.Fatalf("CancelUnlimited = %v, want ErrStripeUpstream", err)
	}
	if rec := postStripeEvent(t, f.svc, *f.now, "evt_wh_del1", "customer.subscription.deleted", map[string]any{"id": "sub_wh"}); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("deleted webhook with a failing void = %d %s, want 503", rec.Code, rec.Body)
	}
	if rec := postStripeEvent(t, f.svc, *f.now, "evt_wh_del2", "customer.subscription.deleted", map[string]any{"id": "sub_wh"}); rec.Code != 200 {
		t.Fatalf("deleted webhook = %d %s", rec.Code, rec.Body)
	}
	if got := f.invoiceStatus("in_open_sub_wh"); got != "void" {
		t.Fatalf("open invoice after webhook = %v, want void", got)
	}
	if got := f.invoiceStatus("in_part_sub_wh"); got != "open" {
		t.Fatalf("partly paid invoice after webhook = %v, want open", got)
	}
}

func TestUnlimitedResumeDelinquentNotResumable(t *testing.T) {
	for _, status := range []string{"past_due", "unpaid", "incomplete"} {
		t.Run(status, func(t *testing.T) {
			f := newDelinquentCancelFixture(t, "acct_rd", "sub_rd")
			f.setStatus(t, "sub_rd", status, status, true)
			if err := f.svc.ResumeUnlimited(context.Background(), "acct_rd"); !errors.Is(err, ErrUnlimitedNotResumable) {
				t.Fatalf("ResumeUnlimited = %v, want ErrUnlimitedNotResumable", err)
			}
			if n := f.calls("POST /v1/subscriptions/sub_rd"); n != 0 {
				t.Fatalf("subscription writes = %d, want 0", n)
			}
		})
	}
}

// renewalUnpaid makes the fixture subscription active in a new period whose
// renewal invoice (in_open_<sub>) is the latest invoice, in status invStatus
// with amountDue due and billing reason reason.
func (f delinquentCancelFixture) renewalUnpaid(t *testing.T, sub, invStatus, reason string, amountDue int64) {
	t.Helper()
	f.fake.mu.Lock()
	defer f.fake.mu.Unlock()
	inv := f.fake.invoices["in_open_"+sub]
	period := inv["lines"].(map[string]any)["data"].([]any)[0].(map[string]any)["period"].(map[string]any)
	st := f.fake.subs[sub]
	st["status"], st["current_period_start"], st["current_period_end"], st["latest_invoice"] = "active", period["start"], period["end"], "in_open_"+sub
	inv["status"], inv["billing_reason"], inv["amount_due"] = invStatus, reason, amountDue
}

func TestUnlimitedCancelActiveWithUnpaidRenewalEndsNow(t *testing.T) {
	for _, invStatus := range []string{"draft", "open"} {
		t.Run(invStatus, func(t *testing.T) {
			f := newDelinquentCancelFixture(t, "acct_ur", "sub_ur")
			f.renewalUnpaid(t, "sub_ur", invStatus, "subscription_cycle", billing.UnlimitedMonthlyCentsPerSeat)
			if err := f.svc.CancelUnlimited(context.Background(), "acct_ur"); err != nil {
				t.Fatalf("CancelUnlimited: %v", err)
			}
			if n := f.calls("POST /v1/subscriptions/sub_ur"); n != 0 {
				t.Fatalf("cancel_at_period_end writes = %d, want 0", n)
			}
			if invStatus == "open" {
				f.assertEndedAndVoided(t, "acct_ur", "sub_ur")
				return
			}
			f.fake.mu.Lock()
			deleted, voided := len(f.fake.deleted), len(f.fake.voided)
			autoAdvance := f.fake.invoices["in_open_sub_ur"]["auto_advance"]
			f.fake.mu.Unlock()
			if deleted != 1 || voided != 0 || autoAdvance != false {
				t.Fatalf("deleted=%d voided=%d draft auto_advance=%v, want 1, 0, false", deleted, voided, autoAdvance)
			}
			if _, found, err := f.store.GetUnlimitedCardSubscription(context.Background(), "acct_ur"); err != nil || found {
				t.Fatalf("live subscription after cancel: found=%v err=%v", found, err)
			}
		})
	}
}

// Seat change invoices, fully discounted renewals and paid renewals leave
// the paid period to run out.
func TestUnlimitedCancelActiveWithPaidPeriodKeepsCancelAtPeriodEnd(t *testing.T) {
	for _, tc := range []struct {
		name, status, reason string
		due                  int64
	}{
		{"seat invoice", "open", "subscription_update", billing.UnlimitedMonthlyCentsPerSeat},
		{"nothing due", "draft", "subscription_cycle", 0},
		{"paid renewal", "paid", "subscription_cycle", billing.UnlimitedMonthlyCentsPerSeat},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDelinquentCancelFixture(t, "acct_kp", "sub_kp")
			f.renewalUnpaid(t, "sub_kp", tc.status, tc.reason, tc.due)
			if err := f.svc.CancelUnlimited(context.Background(), "acct_kp"); err != nil {
				t.Fatalf("CancelUnlimited: %v", err)
			}
			f.fake.mu.Lock()
			deleted := len(f.fake.deleted)
			stripeCancel := f.fake.subs["sub_kp"]["cancel_at_period_end"]
			f.fake.mu.Unlock()
			if deleted != 0 || stripeCancel != true {
				t.Fatalf("deleted=%d cancel_at_period_end=%v, want 0, true", deleted, stripeCancel)
			}
		})
	}
}

// A subscription already canceling at period end whose payment then fails is
// ended by its subscription webhook, and its open unpaid invoice voided.
func TestUnlimitedWebhookEndsCancelingSubscriptionGoneDelinquent(t *testing.T) {
	f := newDelinquentCancelFixture(t, "acct_wd", "sub_wd")
	f.setStatus(t, "sub_wd", "past_due", "", true)
	if rec := postStripeEvent(t, f.svc, *f.now, "evt_wd_upd", "customer.subscription.updated", map[string]any{"id": "sub_wd"}); rec.Code != 200 {
		t.Fatalf("updated webhook = %d %s", rec.Code, rec.Body)
	}
	f.fake.mu.Lock()
	deleted, voided := append([]string(nil), f.fake.deleted...), append([]string(nil), f.fake.voided...)
	f.fake.mu.Unlock()
	if len(deleted) != 1 || len(voided) != 1 || voided[0] != "in_open_sub_wd" {
		t.Fatalf("deleted=%v voided=%v", deleted, voided)
	}
	if got := f.invoiceStatus("in_part_sub_wd"); got != "open" {
		t.Fatalf("partly paid invoice = %v, want open", got)
	}
	var wdStatus string
	var wdCanceledAt int64
	if err := f.db.QueryRowContext(context.Background(), `SELECT status, canceled_at_ms FROM unlimited_subscriptions WHERE stripe_subscription_id='sub_wd'`).Scan(&wdStatus, &wdCanceledAt); err != nil || wdStatus != "canceled" || wdCanceledAt <= 0 {
		t.Fatalf("ledger row = (%s, canceled_at_ms=%d) err=%v, want canceled with a time", wdStatus, wdCanceledAt, err)
	}
	var wdEvents int
	if err := f.db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM unlimited_subscription_events WHERE event_id='evt_wd_upd'`).Scan(&wdEvents); err != nil || wdEvents != 1 {
		t.Fatalf("webhook event rows = %d err=%v, want 1", wdEvents, err)
	}
	// A past_due subscription that renews (not canceling) is left to dunning.
	g := newDelinquentCancelFixture(t, "acct_wn", "sub_wn")
	g.setStatus(t, "sub_wn", "past_due", "", false)
	if rec := postStripeEvent(t, g.svc, *g.now, "evt_wn_upd", "customer.subscription.updated", map[string]any{"id": "sub_wn"}); rec.Code != 200 {
		t.Fatalf("updated webhook = %d %s", rec.Code, rec.Body)
	}
	if n := g.calls("DELETE /v1/subscriptions/sub_wn"); n != 0 {
		t.Fatalf("renewing past_due subscription deleted %d times", n)
	}
}

func TestUnlimitedCancelVoidsOpenInvoicesAcrossPages(t *testing.T) {
	f := newDelinquentCancelFixture(t, "acct_pg", "sub_pg")
	f.setStatus(t, "sub_pg", "past_due", "past_due", false)
	f.fake.mu.Lock()
	tmpl := f.fake.invoices["in_open_sub_pg"]
	for i := 0; i < 2*stripeOpenInvoicePageLimit+5; i++ {
		inv := map[string]any{}
		for k, v := range tmpl {
			inv[k] = v
		}
		id := fmt.Sprintf("in_open_sub_pg_%03d", i)
		inv["id"] = id
		if i%7 == 3 {
			inv["amount_paid"] = 100 // partly paid: left open, so the cursor anchors on it
		}
		f.fake.invoices[id] = inv
	}
	f.fake.mu.Unlock()
	if err := f.svc.CancelUnlimited(context.Background(), "acct_pg"); err != nil {
		t.Fatalf("CancelUnlimited: %v", err)
	}
	f.fake.mu.Lock()
	voided := len(f.fake.voided)
	f.fake.mu.Unlock()
	partly := 0
	for i := 0; i < 2*stripeOpenInvoicePageLimit+5; i++ {
		if i%7 == 3 {
			partly++
		}
	}
	if want := 2*stripeOpenInvoicePageLimit + 6 - partly; voided != want {
		t.Fatalf("voided %d invoices, want %d", voided, want)
	}
	if lists := f.calls("GET /v1/invoices"); lists < 3 {
		t.Fatalf("invoice list calls = %d, want at least 3 pages", lists)
	}
	if got := f.invoiceStatus("in_part_sub_pg"); got != "open" {
		t.Fatalf("partly paid invoice = %v, want open", got)
	}
}

// An invoice Stripe definitively refuses to void is left for an operator:
// the cancel and the subscription webhook still finish instead of retrying
// forever.
func TestUnlimitedCancelVoidRefusalDoesNotBlock(t *testing.T) {
	f := newDelinquentCancelFixture(t, "acct_vr", "sub_vr")
	f.setStatus(t, "sub_vr", "past_due", "past_due", false)
	f.fake.mu.Lock()
	f.fake.refuseVoid = 1
	f.fake.mu.Unlock()
	if err := f.svc.CancelUnlimited(context.Background(), "acct_vr"); err != nil {
		t.Fatalf("CancelUnlimited: %v", err)
	}
	if got := f.invoiceStatus("in_open_sub_vr"); got != "open" {
		t.Fatalf("refused invoice = %v, want open", got)
	}
	row, found, err := f.store.GetUnlimitedSubscriptionByID(context.Background(), "sub_vr")
	if err != nil || !found || row.Status != "canceled" {
		t.Fatalf("ledger row = %+v found=%v err=%v, want canceled", row, found, err)
	}
	f.fake.mu.Lock()
	f.fake.refuseVoid = 1
	f.fake.mu.Unlock()
	if rec := postStripeEvent(t, f.svc, *f.now, "evt_vr_del", "customer.subscription.deleted", map[string]any{"id": "sub_vr"}); rec.Code != 200 {
		t.Fatalf("deleted webhook with a refused void = %d %s, want 200", rec.Code, rec.Body)
	}
}

// An open invoice an operator collects by hand is not voided.
func TestUnlimitedCancelLeavesManualCollectionInvoice(t *testing.T) {
	f := newDelinquentCancelFixture(t, "acct_mc", "sub_mc")
	f.setStatus(t, "sub_mc", "past_due", "past_due", false)
	f.fake.mu.Lock()
	f.fake.invoices["in_part_sub_mc"]["amount_paid"], f.fake.invoices["in_part_sub_mc"]["collection_method"] = 0, "send_invoice"
	f.fake.mu.Unlock()
	if err := f.svc.CancelUnlimited(context.Background(), "acct_mc"); err != nil {
		t.Fatalf("CancelUnlimited: %v", err)
	}
	if got := f.invoiceStatus("in_open_sub_mc"); got != "void" {
		t.Fatalf("automatic invoice = %v, want void", got)
	}
	if got := f.invoiceStatus("in_part_sub_mc"); got != "open" {
		t.Fatalf("manual-collection invoice = %v, want open", got)
	}
}

func TestUnlimitedDuplicateLiveSubscriptionRefundsPaidTrialInvoice(t *testing.T) {
	svc, store, fake, now := newUnlimitedTestService(t)
	ctx := context.Background()
	end := now.Add(24 * time.Hour)

	// Primary live subscription on acct_dup.
	fake.addSub("sub_dup_1", "acct_dup", "trial", "trialing", 1, *now, end)
	fake.addInvoice("in_dup_1", "sub_dup_1", "acct_dup", "pi_dup_1", "trial", "fp_dup_1", billing.UnlimitedTrialFeeCents, 1, *now, end)
	if rec := postStripeEvent(t, svc, *now, "evt_dup_cs1", "checkout.session.completed", map[string]any{"id": "cs_dup_1", "mode": "subscription", "subscription": "sub_dup_1"}); rec.Code != 200 {
		t.Fatalf("primary checkout %d %s", rec.Code, rec.Body)
	}
	if rec := postStripeEvent(t, svc, *now, "evt_dup_inv1", "invoice.paid", map[string]any{"id": "in_dup_1"}); rec.Code != 200 {
		t.Fatalf("primary invoice.paid %d %s", rec.Code, rec.Body)
	}

	// Duplicate live subscription with an already-paid $1 trial latest_invoice
	// (no separate invoice.paid event delivered).
	fake.addSub("sub_dup_2", "acct_dup", "trial", "trialing", 1, *now, end)
	fake.addInvoice("in_dup_2", "sub_dup_2", "acct_dup", "pi_dup_2", "trial", "fp_dup_2", billing.UnlimitedTrialFeeCents, 1, *now, end)
	fake.mu.Lock()
	fake.subs["sub_dup_2"]["latest_invoice"] = "in_dup_2"
	fake.mu.Unlock()

	if rec := postStripeEvent(t, svc, *now, "evt_dup_sub2", "customer.subscription.created", map[string]any{"id": "sub_dup_2"}); rec.Code != 200 {
		t.Fatalf("duplicate subscription.created %d %s", rec.Code, rec.Body)
	}
	if len(fake.deleted) != 1 || fake.deleted[0] != "sub_dup_2" {
		t.Fatalf("expected sub_dup_2 canceled, got %v", fake.deleted)
	}
	if len(fake.refunds) != 1 || fake.refunds[0] != "pi_dup_2" || fake.refundKey[0] != "unlim-refund:in_dup_2" {
		t.Fatalf("expected pi_dup_2 refunded once, got refunds=%v keys=%v", fake.refunds, fake.refundKey)
	}
	if g, err := store.GetUnlimitedInvoiceGrant(ctx, "in_dup_2"); err != nil || !g.Found || g.Granted {
		t.Fatalf("duplicate invoice grant row = %+v err=%v, want found & not granted", g, err)
	}

	// Replaying the duplicate subscription event uses the exact same idempotency
	// key (and Stripe skips already-refunded charges via chargeReversed()).
	if rec := postStripeEvent(t, svc, *now, "evt_dup_sub2_replay", "customer.subscription.updated", map[string]any{"id": "sub_dup_2"}); rec.Code != 200 {
		t.Fatalf("replay %d %s", rec.Code, rec.Body)
	}
	for i, k := range fake.refundKey {
		if fake.refunds[i] != "pi_dup_2" || k != "unlim-refund:in_dup_2" {
			t.Fatalf("unexpected refund call %d: pi=%q key=%q", i, fake.refunds[i], k)
		}
	}
}

func TestUnlimitedDuplicateCanceledSubscriptionRefundsPaidTrialInvoice(t *testing.T) {
	svc, store, fake, now := newUnlimitedTestService(t)
	ctx := context.Background()
	end := now.Add(24 * time.Hour)

	fake.addSub("sub_dupc_1", "acct_dupc", "trial", "trialing", 1, *now, end)
	fake.addInvoice("in_dupc_1", "sub_dupc_1", "acct_dupc", "pi_dupc_1", "trial", "fp_dupc_1", billing.UnlimitedTrialFeeCents, 1, *now, end)
	if rec := postStripeEvent(t, svc, *now, "evt_dupc_cs1", "checkout.session.completed", map[string]any{"id": "cs_dupc_1", "mode": "subscription", "subscription": "sub_dupc_1"}); rec.Code != 200 {
		t.Fatalf("primary checkout %d %s", rec.Code, rec.Body)
	}
	if rec := postStripeEvent(t, svc, *now, "evt_dupc_inv1", "invoice.paid", map[string]any{"id": "in_dupc_1"}); rec.Code != 200 {
		t.Fatalf("primary invoice.paid %d %s", rec.Code, rec.Body)
	}

	// Duplicate subscription is already canceled, but its $1 trial invoice was paid and never ingested.
	fake.addSub("sub_dupc_2", "acct_dupc", "trial", "canceled", 1, *now, end)
	fake.addInvoice("in_dupc_2", "sub_dupc_2", "acct_dupc", "pi_dupc_2", "trial", "fp_dupc_2", billing.UnlimitedTrialFeeCents, 1, *now, end)
	fake.mu.Lock()
	fake.subs["sub_dupc_2"]["latest_invoice"] = "in_dupc_2"
	fake.mu.Unlock()

	if rec := postStripeEvent(t, svc, *now, "evt_dupc_sub2", "customer.subscription.deleted", map[string]any{"id": "sub_dupc_2"}); rec.Code != 200 {
		t.Fatalf("duplicate canceled event %d %s", rec.Code, rec.Body)
	}
	if len(fake.refunds) != 1 || fake.refunds[0] != "pi_dupc_2" || fake.refundKey[0] != "unlim-refund:in_dupc_2" {
		t.Fatalf("expected pi_dupc_2 refunded once, got refunds=%v keys=%v", fake.refunds, fake.refundKey)
	}
	if g, err := store.GetUnlimitedInvoiceGrant(ctx, "in_dupc_2"); err != nil || !g.Found || g.Granted {
		t.Fatalf("duplicate invoice grant row = %+v err=%v, want found & not granted", g, err)
	}
}

func TestUnlimitedDuplicateLiveSubscriptionRetriesTransientRefund(t *testing.T) {
	svc, store, fake, now := newUnlimitedTestService(t)
	ctx := context.Background()
	end := now.Add(24 * time.Hour)

	fake.addSub("sub_dupr_1", "acct_dupr", "trial", "trialing", 1, *now, end)
	fake.addInvoice("in_dupr_1", "sub_dupr_1", "acct_dupr", "pi_dupr_1", "trial", "fp_dupr_1", billing.UnlimitedTrialFeeCents, 1, *now, end)
	if rec := postStripeEvent(t, svc, *now, "evt_dupr_cs1", "checkout.session.completed", map[string]any{"id": "cs_dupr_1", "mode": "subscription", "subscription": "sub_dupr_1"}); rec.Code != 200 {
		t.Fatalf("primary checkout %d %s", rec.Code, rec.Body)
	}
	if rec := postStripeEvent(t, svc, *now, "evt_dupr_inv1", "invoice.paid", map[string]any{"id": "in_dupr_1"}); rec.Code != 200 {
		t.Fatalf("primary invoice.paid %d %s", rec.Code, rec.Body)
	}

	fake.addSub("sub_dupr_2", "acct_dupr", "trial", "trialing", 1, *now, end)
	fake.addInvoice("in_dupr_2", "sub_dupr_2", "acct_dupr", "pi_dupr_2", "trial", "fp_dupr_2", billing.UnlimitedTrialFeeCents, 1, *now, end)
	fake.mu.Lock()
	fake.subs["sub_dupr_2"]["latest_invoice"] = "in_dupr_2"
	fake.failRefunds = 1
	fake.mu.Unlock()

	// First delivery hits a transient refund failure and must return non-200 so Stripe retries.
	if rec := postStripeEvent(t, svc, *now, "evt_dupr_sub2", "customer.subscription.created", map[string]any{"id": "sub_dupr_2"}); rec.Code < 500 {
		t.Fatalf("expected 5xx on transient duplicate refund failure, got %d %s", rec.Code, rec.Body)
	}
	if g, err := store.GetUnlimitedInvoiceGrant(ctx, "in_dupr_2"); err != nil || !g.Found || g.Granted {
		t.Fatalf("expected recorded ungranted invoice after transient refund error, got %+v err=%v", g, err)
	}

	// Retry succeeds and refunds the already-recorded ungranted invoice with the same idempotency key.
	if rec := postStripeEvent(t, svc, *now, "evt_dupr_sub2_r", "customer.subscription.created", map[string]any{"id": "sub_dupr_2"}); rec.Code != 200 {
		t.Fatalf("expected 200 on duplicate refund retry, got %d %s", rec.Code, rec.Body)
	}
	if len(fake.refunds) != 1 || fake.refunds[0] != "pi_dupr_2" || fake.refundKey[0] != "unlim-refund:in_dupr_2" {
		t.Fatalf("expected pi_dupr_2 refunded on retry, got refunds=%v keys=%v", fake.refunds, fake.refundKey)
	}
}
