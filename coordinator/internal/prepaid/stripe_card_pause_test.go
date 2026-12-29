package prepaid

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
)

type fakeCheckoutPage struct{ customer, account, mode, status, plan string }

// fakePauseStripe adds Checkout pages and charges to fakeUnlimitedStripe.
type fakePauseStripe struct {
	mu    sync.Mutex
	next  http.Handler
	pages map[string]*fakeCheckoutPage
	// reasons is the billing_reason of each charge's invoice; a charge that is
	// missing has no invoice.
	reasons map[string]string
	// failList, failExpire and failCharge answer that many calls with a 500.
	failList, failExpire, failCharge int
	chargeStatus                     int
	lookups, lists, expires          int
	refuseExpire                     bool // answers every close of an open page with a 403
	onCreate                         func()
}

func (f *fakePauseStripe) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	reply := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	fail := func(n *int) bool {
		if *n == 0 {
			return false
		}
		*n--
		w.WriteHeader(http.StatusInternalServerError)
		return true
	}
	path := strings.TrimPrefix(r.URL.Path, "/v1/")
	if id, ok := strings.CutPrefix(path, "charges/"); ok {
		f.lookups++
		if f.chargeStatus != 0 {
			w.WriteHeader(f.chargeStatus)
			return
		}
		if fail(&f.failCharge) {
			return
		}
		// Only the pinned version still has charge.invoice.
		if r.Header.Get("Stripe-Version") != stripeUnlimitedAPIVersion || r.URL.Query().Get("expand[]") != "invoice" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		out := map[string]any{"id": id, "invoice": nil}
		if reason := f.reasons[id]; reason != "" {
			out["invoice"] = map[string]any{"id": "in_" + id, "billing_reason": reason}
		}
		reply(out)
		return
	}
	switch {
	case path == "checkout/sessions" && r.Method == http.MethodPost:
		_ = r.ParseForm()
		id := fmt.Sprintf("cs_%d", len(f.pages)+1)
		f.pages[id] = &fakeCheckoutPage{r.Form.Get("customer"), r.Form.Get("metadata[account_id]"), r.Form.Get("mode"), "open", r.Form.Get("metadata[activate_plan]")}
		if f.onCreate != nil {
			f.onCreate()
		}
		reply(map[string]any{"id": id, "url": "https://checkout.stripe.com/c/pay/" + id})
	case path == "checkout/sessions":
		f.lists++
		if fail(&f.failList) {
			return
		}
		data := []any{}
		for id, p := range f.pages {
			if p.customer == r.URL.Query().Get("customer") && p.status == r.URL.Query().Get("status") {
				data = append(data, map[string]any{"id": id, "status": p.status, "metadata": map[string]any{"account_id": p.account, "activate_plan": p.plan}})
			}
		}
		reply(map[string]any{"object": "list", "data": data})
	case strings.HasPrefix(path, "checkout/sessions/"):
		id, expire := strings.CutSuffix(strings.TrimPrefix(path, "checkout/sessions/"), "/expire")
		p := f.pages[id]
		if expire {
			f.expires++
			if fail(&f.failExpire) {
				return
			}
			if f.refuseExpire && p.status == "open" {
				w.WriteHeader(http.StatusForbidden)
				reply(map[string]any{"error": map[string]any{"type": "invalid_request_error"}})
				return
			}
			if p.status != "open" {
				w.WriteHeader(http.StatusBadRequest)
				reply(map[string]any{"error": map[string]any{"type": "invalid_request_error"}})
				return
			}
			p.status = "expired"
		}
		reply(map[string]any{"id": id, "status": p.status})
	default:
		f.next.ServeHTTP(w, r)
	}
}

func (f *fakePauseStripe) page(id, customer, account, mode, status string) {
	f.pages[id] = &fakeCheckoutPage{customer, account, mode, status, ""}
}

func newPauseService(t *testing.T) (*Service, *billing.Store, *fakePauseStripe, *time.Time) {
	t.Helper()
	svc, store, inner, now := newUnlimitedTestService(t)
	fake := &fakePauseStripe{next: inner, pages: map[string]*fakeCheckoutPage{}, reasons: map[string]string{}}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	svc.stripeClient = newStripeAPIClient(srv.URL, "sk_test_123456")
	for a, c := range map[string]string{"acct_1": "cus_1", "acct_2": "cus_2"} {
		if _, err := store.BindStripeCustomer(context.Background(), a, c, *now); err != nil {
			t.Fatal(err)
		}
	}
	return svc, store, fake, now
}

// topUpCharge is a failed charge of a top-up page: Stripe copies the metadata
// of the PaymentIntent to it.
func topUpCharge(id string, at time.Time) map[string]any {
	return map[string]any{
		"id": id, "customer": "cus_1", "currency": "usd", "amount": 900, "created": at.Unix(), "outcome": map[string]any{"type": "issuer_declined"},
		"metadata":               map[string]any{"account_id": "acct_1", "credits": "9000000", "source": "checkout", "product": "balance_topup"},
		"payment_method_details": map[string]any{"type": "card", "card": map[string]any{"fingerprint": "fp_" + id}},
	}
}

// subscriptionCharge is a failed charge of a subscription invoice, which names
// only the Stripe customer.
func subscriptionCharge(id string, at time.Time) map[string]any {
	c := topUpCharge(id, at)
	c["metadata"] = map[string]any{}
	return c
}

func postFailed(t *testing.T, svc *Service, now time.Time, charge map[string]any, status int, ignored bool) {
	t.Helper()
	rec := postStripeEvent(t, svc, now, fmt.Sprint("evt_", charge["id"]), "charge.failed", charge)
	if rec.Code != status || status == http.StatusOK && !strings.Contains(rec.Body.String(), fmt.Sprintf(`"ignored":%t`, ignored)) {
		t.Fatalf("%v: %d %s", charge["id"], rec.Code, rec.Body)
	}
}

func startUnlimited(svc *Service, account string) error {
	_, err := svc.CreateUnlimitedCheckout(context.Background(), UnlimitedCheckoutRequest{AccountID: account, Mode: "trial", Seats: 1, SuccessURL: "https://malibu.tech/s", CancelURL: "https://malibu.tech/c"})
	return err
}

func isPaused(err error) bool {
	var p *billing.CardPaymentsPausedError
	return errors.As(err, &p)
}

// Top-up, trial and plan payments share one count; the fourth failure closes
// every open page and refuses new ones for a day.
func TestFourFailedCardPaymentsPauseCheckouts(t *testing.T) {
	svc, _, fake, now := newPauseService(t)
	fake.reasons["ch_trial"], fake.reasons["ch_plan"] = "subscription_create", "subscription_create"
	if rec := postCheckout(svc, "acct_1", `{"amount_usd":9}`); rec.Code != http.StatusCreated {
		t.Fatalf("checkout: %d %s", rec.Code, rec.Body)
	}
	if err := startUnlimited(svc, "acct_1"); err != nil {
		t.Fatal(err)
	}
	fake.page("cs_other", "cus_2", "acct_2", "payment", "open")
	fake.page("cs_foreign", "cus_1", "", "payment", "open")
	start := *now
	for _, c := range []map[string]any{topUpCharge("ch_1", start), subscriptionCharge("ch_trial", start), subscriptionCharge("ch_plan", start)} {
		postFailed(t, svc, *now, c, 200, false)
		postFailed(t, svc, *now, c, 200, false) // delivered twice, counted once
	}
	if fake.lists != 0 || fake.pages["cs_1"].status != "open" {
		t.Fatal("three failures must not close anything")
	}
	postFailed(t, svc, *now, topUpCharge("ch_4", start), 200, false)
	for id, want := range map[string]string{"cs_1": "expired", "cs_2": "expired", "cs_other": "open", "cs_foreign": "open"} {
		if got := fake.pages[id].status; got != want {
			t.Errorf("%s is %s, want %s", id, got, want)
		}
	}
	pages := len(fake.pages)
	requireTopUpError(t, postCheckout(svc, "acct_1", `{"amount_usd":9}`), "card_payments_paused", "after 2026-12-18 12:00 UTC. Crypto top-ups still work")
	if err := startUnlimited(svc, "acct_1"); !isPaused(err) {
		t.Fatalf("unlimited: %v", err)
	}
	if len(fake.pages) != pages {
		t.Fatal("a refused checkout must not create a page")
	}
	if rec := postCheckout(svc, "acct_2", `{"amount_usd":9}`); rec.Code != http.StatusCreated {
		t.Fatalf("another account: %d %s", rec.Code, rec.Body)
	}
	// Unpaid plans still reach the portal, and the operator gate is untouched.
	if _, err := svc.CreateUnlimitedPortal(context.Background(), "acct_1", "https://malibu.tech/console/"); isPaused(err) {
		t.Fatal(err)
	}
	if err := svc.store.(StripeStore).CardPaymentsAllowed(context.Background(), "acct_1"); err != nil {
		t.Fatalf("the pause must not reach auto-recharge: %v", err)
	}
	*now = start.Add(24 * time.Hour)
	if rec := postCheckout(svc, "acct_1", `{"amount_usd":9}`); rec.Code != http.StatusCreated {
		t.Fatalf("after the pause: %d %s", rec.Code, rec.Body)
	}
	if err := startUnlimited(svc, "acct_1"); err != nil {
		t.Fatalf("after the pause: %v", err)
	}
}

func TestAutomaticAndForeignFailuresDoNotCount(t *testing.T) {
	svc, store, fake, now := newPauseService(t)
	with := func(id, key string, v any) map[string]any {
		c := topUpCharge(id, *now)
		c[key] = v
		return c
	}
	n := 0
	for range 5 {
		for _, reason := range []string{"subscription_cycle", "subscription_update", "manual", ""} {
			n++
			id := fmt.Sprintf("ch_auto_%d", n)
			fake.reasons[id] = reason
			postFailed(t, svc, *now, subscriptionCharge(id, *now), 200, true)
		}
		n++
		lookups := fake.lookups
		postFailed(t, svc, *now, with(fmt.Sprintf("ch_%d", n), "metadata", map[string]any{"account_id": "acct_1", "source": "auto_recharge", "attempt_id": "a"}), 200, true)
		postFailed(t, svc, *now, with(fmt.Sprintf("ch_ali_%d", n), "payment_method_details", map[string]any{"type": "alipay"}), 200, true)
		postFailed(t, svc, *now, with(fmt.Sprintf("ch_cus_%d", n), "customer", "cus_2"), 200, true)
		if fake.lookups != lookups {
			t.Fatal("a charge that names its source needs no lookup")
		}
	}
	for _, a := range []string{"acct_1", "acct_2"} {
		if err := store.CardPaymentsNotPaused(context.Background(), a, *now); err != nil {
			t.Fatalf("%s: %v", a, err)
		}
	}
	// A charge Stripe will not return is dropped; an outage is retried.
	fake.reasons["ch_x"] = "subscription_create"
	fake.chargeStatus = http.StatusNotFound
	postFailed(t, svc, *now, subscriptionCharge("ch_x", *now), 200, true)
	fake.chargeStatus, fake.failCharge = 0, 1
	postFailed(t, svc, *now, subscriptionCharge("ch_x", *now), 503, false)
	postFailed(t, svc, *now, subscriptionCharge("ch_x", *now), 200, false)
}

// A card refused only for its earlier trial works for anything else.
func TestUsedTrialCardRefusalsDoNotCount(t *testing.T) {
	svc, store, fake, now := newPauseService(t)
	if _, err := store.BindStripeCustomer(context.Background(), "acct_a", "cus_acct_a", *now); err != nil {
		t.Fatal(err)
	}
	inner := fake.next.(*fakeUnlimitedStripe)
	grantTestTrial(t, svc, inner, *now, "a")
	refused := func(id, fingerprint string) map[string]any {
		c := subscriptionCharge(id, *now)
		fake.reasons[id] = "subscription_create"
		c["amount"], c["outcome"] = billing.UnlimitedTrialFeeCents, map[string]any{"type": "blocked"}
		c["payment_method_details"] = map[string]any{"type": "card", "card": map[string]any{"fingerprint": fingerprint}}
		return c
	}
	for i := range 5 {
		postFailed(t, svc, *now, refused(fmt.Sprintf("ch_used_%d", i), "fp_a"), 200, false)
	}
	if err := store.CardPaymentsNotPaused(context.Background(), "acct_1", *now); err != nil {
		t.Fatal(err)
	}
	if st, err := store.GetUnlimitedStatus(context.Background(), "acct_1", *now); err != nil || st.TrialCardRefusedUTC == "" {
		t.Fatalf("the refusal notice must stay: %+v %v", st, err)
	}
	// Radar blocks for any other reason do count.
	for i := range 4 {
		postFailed(t, svc, *now, refused(fmt.Sprintf("ch_risk_%d", i), "fp_new"), 200, false)
	}
	if err := store.CardPaymentsNotPaused(context.Background(), "acct_1", *now); !isPaused(err) {
		t.Fatalf("blocked cards: %v", err)
	}
}

// A page that was just paid stays paid; Stripe errors are retried.
func TestPauseClosesPagesSafely(t *testing.T) {
	svc, store, fake, now := newPauseService(t)
	ctx := context.Background()
	if rec := postCheckout(svc, "acct_1", `{"amount_usd":9}`); rec.Code != http.StatusCreated {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	for i := range 3 {
		postFailed(t, svc, *now, topUpCharge(fmt.Sprintf("ch_%d", i), *now), 200, false)
	}
	last := topUpCharge("ch_last", *now)
	fake.failExpire = cardPauseTries
	postFailed(t, svc, *now, last, 503, false)
	if fake.pages["cs_1"].status != "open" || !isPaused(store.CardPaymentsNotPaused(ctx, "acct_1", *now)) {
		t.Fatal("new checkouts must be refused although the page could not be closed")
	}
	fake.failList = cardPauseTries
	postFailed(t, svc, *now, last, 503, false)
	fake.failExpire = 1 // one hiccup is repeated at once
	postFailed(t, svc, *now, last, 200, false)
	if fake.pages["cs_1"].status != "expired" {
		t.Fatal("page still open")
	}

	// Paid between the list and the close.
	fake.page("cs_paid", "cus_1", "acct_1", "payment", "complete")
	if err := svc.closeCheckout(ctx, store, "cs_paid"); err != nil || fake.pages["cs_paid"].status != "complete" {
		t.Fatalf("paid page: %v", err)
	}
	paid := map[string]any{"id": "cs_paid", "mode": "payment", "customer": "cus_1", "payment_intent": "pi_1", "payment_status": "paid", "currency": "usd", "amount_total": 900,
		"metadata": map[string]any{"account_id": "acct_1", "credits": "9000000", "source": "checkout", "product": "balance_topup"}}
	*now = now.Add(time.Minute)
	if rec := postStripeEvent(t, svc, *now, "evt_paid", "checkout.session.completed", paid); rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if bal, err := store.PrepaidBalanceFor(ctx, "acct_1"); err != nil || bal.PaidCredits != 9_000_000 {
		t.Fatalf("balance %+v %v", bal, err)
	}
	if err := store.CardPaymentsNotPaused(ctx, "acct_1", *now); err != nil {
		t.Fatalf("a payment must end the pause: %v", err)
	}
}

// The fourth failure can arrive while a page is being made.
func TestCheckoutMadeAsThePauseBeginsIsClosed(t *testing.T) {
	for name, start := range map[string]func(*Service) error{
		"unlimited": func(svc *Service) error { return startUnlimited(svc, "acct_1") },
		"topup": func(svc *Service) error {
			rec := postCheckout(svc, "acct_1", `{"amount_usd":9}`)
			if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "card_payments_paused") || strings.Contains(rec.Body.String(), "cs_1") {
				return fmt.Errorf("%d %s", rec.Code, rec.Body)
			}
			return &billing.CardPaymentsPausedError{}
		},
	} {
		t.Run(name, func(t *testing.T) {
			svc, store, fake, now := newPauseService(t)
			fake.onCreate = func() {
				for i := range billing.CardPaymentFailureLimit {
					if _, err := store.RecordCardPaymentFailure(context.Background(), billing.CardPaymentFailure{ChargeID: fmt.Sprint("ch_", i), CustomerID: "cus_1", At: *now}); err != nil {
						t.Error(err)
					}
				}
			}
			if err := start(svc); !isPaused(err) {
				t.Fatal(err)
			}
			if fake.pages["cs_1"].status != "expired" {
				t.Fatal("the new page stayed open")
			}
		})
	}
}

// Closing a page frees the top-up amount and the promo code it held.
func TestPauseReleasesReservations(t *testing.T) {
	svc, store, fake, now := newPauseService(t)
	ctx := context.Background()
	fake.next.(*fakeUnlimitedStripe).coupons["cpn_once"] = map[string]any{"id": "cpn_once", "valid": true, "duration": "once", "percent_off": 20}
	one := int64(1)
	if _, err := store.CreatePromoCode(ctx, billing.CreatePromoCodeInput{Code: "ONCE20", Kind: billing.PromoKindStripePercentOff, DiscountBps: 2000, MaxRedemptionsTotal: &one, StripeCouponID: "cpn_once"}, *now); err != nil {
		t.Fatal(err)
	}
	usePromo := func(account string) error {
		_, err := svc.CreateUnlimitedCheckout(ctx, UnlimitedCheckoutRequest{AccountID: account, Mode: "monthly", Seats: 1, PromoCode: "ONCE20", SuccessURL: "https://malibu.tech/s", CancelURL: "https://malibu.tech/c"})
		return err
	}
	reserve := func(id string) error {
		_, err := store.ReserveCardTopUp(ctx, id, "acct_1", "", 9_000_000, billing.CardTopUpLimits{Per24hCredits: 9_000_000, Per30dCredits: 9_000_000}, *now)
		return err
	}
	if rec := postCheckout(svc, "acct_1", `{"amount_usd":9}`); rec.Code != http.StatusCreated {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if err := usePromo("acct_1"); err != nil {
		t.Fatal(err)
	}
	var limit *billing.CardTopUpLimitError
	if err := reserve("before"); !errors.As(err, &limit) {
		t.Fatalf("the open page must hold its amount: %v", err)
	}
	if err := usePromo("acct_2"); !errors.Is(err, billing.ErrPromoUsedUp) {
		t.Fatalf("the open page must hold the code: %v", err)
	}
	for i := range billing.CardPaymentFailureLimit {
		postFailed(t, svc, *now, topUpCharge(fmt.Sprintf("ch_%d", i), *now), 200, false)
	}
	if err := reserve("after"); err != nil {
		t.Fatalf("top-up amount still held: %v", err)
	}
	if err := usePromo("acct_2"); err != nil {
		t.Fatalf("promo code still held: %v", err)
	}
}

// Failures are dated by Stripe, so the fourth can arrive after its pause is over.
func TestLateFailuresStartNoPause(t *testing.T) {
	svc, store, fake, now := newPauseService(t)
	failedAt := *now
	*now = now.Add(billing.CardPaymentPauseTTL)
	fake.page("cs_open", "cus_1", "acct_1", "payment", "open")
	for i := range billing.CardPaymentFailureLimit {
		postFailed(t, svc, *now, topUpCharge(fmt.Sprintf("ch_%d", i), failedAt), 200, false)
	}
	if err := store.CardPaymentsNotPaused(context.Background(), "acct_1", *now); err != nil {
		t.Fatal(err)
	}
	if fake.lists != 0 || fake.pages["cs_open"].status != "open" {
		t.Fatal("a pause that is over must close nothing")
	}
}

// Stripe's redeliveries for a page that cannot be closed stop when the page ends.
func TestUnclosablePageRetriesEndWithThePage(t *testing.T) {
	svc, store, fake, now := newPauseService(t)
	if rec := postCheckout(svc, "acct_1", `{"amount_usd":9}`); rec.Code != http.StatusCreated {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	ends := now.Add(billing.CardCheckoutSessionTTL)
	for i := range billing.CardPaymentFailureLimit - 1 {
		postFailed(t, svc, *now, topUpCharge(fmt.Sprintf("ch_%d", i), *now), 200, false)
	}
	last := topUpCharge("ch_last", *now)
	fake.refuseExpire = true // for good, as for a key without the permission
	for range 3 {
		before := fake.expires
		postFailed(t, svc, *now, last, 503, false)
		if tries := fake.expires - before; tries != cardPauseTries {
			t.Fatalf("one delivery tried to close the page %d times, want %d", tries, cardPauseTries)
		}
		*now = now.Add(10 * time.Minute)
	}
	*now = ends
	fake.pages["cs_1"].status = "expired" // Stripe ends the page at its expires_at
	before := fake.expires
	postFailed(t, svc, *now, last, 200, false)
	if fake.expires != before {
		t.Fatal("an ended page must not be closed again")
	}
	if !isPaused(store.CardPaymentsNotPaused(context.Background(), "acct_1", *now)) {
		t.Fatal("the pause must outlast the page")
	}
}
