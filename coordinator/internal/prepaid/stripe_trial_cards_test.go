package prepaid

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/rs/zerolog"
)

const testTrialList = "rsl_trial"

// fakeRadarList is Stripe's value list API. fail answers that status to every
// add; refuse answers 400 for one value that is not on the list.
type fakeRadarList struct {
	mu     sync.Mutex
	items  map[string]bool
	posts  int
	fail   int
	refuse string
}

func (f *fakeRadarList) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if id, ok := strings.CutPrefix(r.URL.Path, "/v1/radar/value_list_items/rsli_"); ok && r.Method == http.MethodDelete {
		delete(f.items, id)
		_, _ = w.Write([]byte(`{"deleted":true}`))
		return
	}
	if r.URL.Path != "/v1/radar/value_list_items" || r.FormValue("value_list") != testTrialList {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	v := r.FormValue("value")
	if r.Method == http.MethodGet {
		data := []any{}
		for it := range f.items { // like Stripe, a loose match
			if strings.HasPrefix(it, v) {
				data = append(data, map[string]any{"id": "rsli_" + it, "value": it})
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
		return
	}
	f.posts++
	switch {
	case f.fail != 0:
		w.WriteHeader(f.fail)
	case f.items[v] || v == f.refuse:
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"type":"invalid_request_error"}}`))
	default:
		f.items[v] = true
		_, _ = w.Write([]byte(`{"id":"rsli_1"}`))
	}
}

func newTrialCardService(t *testing.T) (*Service, *billing.Store, *fakeUnlimitedStripe, *fakeRadarList, *time.Time) {
	t.Helper()
	svc, store, fake, now := newUnlimitedTestService(t)
	radar := &fakeRadarList{items: map[string]bool{}}
	mux := http.NewServeMux()
	mux.Handle("/v1/radar/", radar)
	mux.Handle("/", fake)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	svc.stripeClient = newStripeAPIClient(srv.URL, "sk_test_123456")
	svc.cfg.Stripe.UnlimitedTrialCardListID = testTrialList
	return svc, store, fake, radar, now
}

func grantTestTrial(t *testing.T, svc *Service, fake *fakeUnlimitedStripe, now time.Time, name string) {
	t.Helper()
	end := now.Add(24 * time.Hour)
	fake.addSub("sub_"+name, "acct_"+name, "trial", "trialing", 1, now, end)
	fake.addInvoice("in_"+name, "sub_"+name, "acct_"+name, "pi_"+name, "trial", "fp_"+name, billing.UnlimitedTrialFeeCents, 1, now, end)
	if rec := postStripeEvent(t, svc, now, "evt_"+name, "invoice.paid", map[string]any{"id": "in_" + name}); rec.Code != 200 {
		t.Fatalf("grant %s: %d %s", name, rec.Code, rec.Body)
	}
}

func runTrialCardPass(svc *Service) {
	svc.startTrialCardListing(context.Background())
	svc.background.Wait()
}

func TestTrialCardsListedOnceIncludingEarlierOnes(t *testing.T) {
	svc, store, fake, radar, now := newTrialCardService(t)
	svc.cfg.Stripe.UnlimitedTrialCardListID = ""
	grantTestTrial(t, svc, fake, *now, "a")
	grantTestTrial(t, svc, fake, *now, "b")
	runTrialCardPass(svc)
	if radar.posts != 0 {
		t.Fatal("no list configured: nothing may be sent")
	}
	svc.cfg.Stripe.UnlimitedTrialCardListID = testTrialList
	radar.items["fp_a"] = true // added earlier, but the ledger missed it
	runTrialCardPass(svc)
	if !radar.items["fp_a"] || !radar.items["fp_b"] || radar.posts != 2 {
		t.Fatalf("items %v posts %d", radar.items, radar.posts)
	}
	runTrialCardPass(svc)
	if radar.posts != 2 {
		t.Fatal("listed cards must not be sent again")
	}
	grantTestTrial(t, svc, fake, *now, "c")
	runTrialCardPass(svc)
	if !radar.items["fp_c"] || radar.posts != 3 {
		t.Fatalf("a new trial card must be added: %v posts %d", radar.items, radar.posts)
	}
	if left, err := store.UnlistedUnlimitedTrialCards(context.Background(), "rsl_other", *now, 10); err != nil || len(left) != 3 {
		t.Fatalf("a new list needs every card: %v %v", left, err)
	}
}

func TestTrialCardListingFailuresRetryLaterWithoutLoggingCards(t *testing.T) {
	svc, store, fake, radar, now := newTrialCardService(t)
	var logs bytes.Buffer
	svc.cfg.Logger = zerolog.New(&logs)
	grantTestTrial(t, svc, fake, *now, "a")
	grantTestTrial(t, svc, fake, *now, "b")

	radar.fail = http.StatusForbidden
	runTrialCardPass(svc)
	runTrialCardPass(svc)
	if radar.posts != 1 {
		t.Fatalf("a refused key must stop the pass and wait: posts %d", radar.posts)
	}
	// One card Stripe will not take does not hold back the others.
	radar.fail, radar.refuse = 0, "fp_a"
	radar.items["fp_a_longer"] = true
	*now = now.Add(trialCardRetryWait)
	runTrialCardPass(svc)
	if left, err := store.UnlistedUnlimitedTrialCards(context.Background(), testTrialList, *now, 10); err != nil || len(left) != 1 || left[0] != "fp_a" {
		t.Fatalf("left %v %v", left, err)
	}
	// It waits on its own, while a new card is added on the next pass.
	grantTestTrial(t, svc, fake, *now, "c")
	posts := radar.posts
	runTrialCardPass(svc)
	if !radar.items["fp_c"] || radar.posts != posts+1 {
		t.Fatalf("items %v posts %d", radar.items, radar.posts-posts)
	}
	*now = now.Add(trialCardRefusedWait)
	radar.refuse = ""
	runTrialCardPass(svc)
	if !radar.items["fp_a"] {
		t.Fatal("a refused card must be tried again")
	}
	// Stripe unreachable.
	grantTestTrial(t, svc, fake, *now, "d")
	svc.stripeClient = newStripeAPIClient("http://127.0.0.1:1", "sk_test_123456")
	*now = now.Add(trialCardRetryWait)
	runTrialCardPass(svc)
	if s := logs.String(); !strings.Contains(s, "retrying later") || strings.Contains(s, "fp_") {
		t.Fatalf("logs: %s", s)
	}
}

func TestRefusedTrialCardsNeverFillTheBatch(t *testing.T) {
	svc, store, fake, radar, now := newTrialCardService(t)
	ctx := context.Background()
	cfg := config.DefaultUnlimitedPlanConfig()
	cfg.SalesEnabled, cfg.RevocationEnabled, cfg.TrialEnabled = true, true, true
	cfg.MaxActiveSubscribers = 2 * trialCardBatchSize
	store.SetUnlimitedPlanConfig(cfg)
	for i := range trialCardBatchSize {
		grantTestTrial(t, svc, fake, *now, fmt.Sprintf("old%d", i))
		if err := store.MarkUnlimitedTrialCardUnlistable(ctx, testTrialList, fmt.Sprintf("fp_old%d", i), *now); err != nil {
			t.Fatal(err)
		}
	}
	grantTestTrial(t, svc, fake, now.Add(time.Second), "new")
	runTrialCardPass(svc)
	if !radar.items["fp_new"] || radar.posts != 1 {
		t.Fatalf("items %v posts %d", radar.items, radar.posts)
	}
	// A refusal belongs to its list: a new list gets every card at once.
	if left, err := store.UnlistedUnlimitedTrialCards(ctx, "rsl_other", now.Add(-trialCardRefusedWait), 100); err != nil || len(left) != trialCardBatchSize+1 {
		t.Fatalf("new list: %d cards, %v", len(left), err)
	}
	// A conflict is not a refusal: the pass waits, no card is marked.
	grantTestTrial(t, svc, fake, now.Add(2*time.Second), "busy")
	radar.fail = http.StatusConflict
	runTrialCardPass(svc)
	radar.fail = 0
	*now = now.Add(trialCardRetryWait)
	runTrialCardPass(svc)
	if !radar.items["fp_busy"] {
		t.Fatal("a conflict must be retried after the pass wait")
	}
}

func blockedCharge(customer, fingerprint string) map[string]any {
	return map[string]any{
		"id": "ch_x", "customer": customer, "currency": "usd", "amount": billing.UnlimitedTrialFeeCents,
		"outcome":                map[string]any{"type": "blocked"},
		"payment_method_details": map[string]any{"card": map[string]any{"fingerprint": fingerprint}},
	}
}

func TestRefusedTrialCardIsReportedToItsAccount(t *testing.T) {
	svc, store, fake, _, now := newTrialCardService(t)
	ctx := context.Background()
	grantTestTrial(t, svc, fake, *now, "a")
	if _, err := store.BindStripeCustomer(ctx, "acct_b", "cus_b", *now); err != nil {
		t.Fatal(err)
	}
	refused := func(acct string, at time.Time) string {
		t.Helper()
		st, err := store.GetUnlimitedStatus(ctx, acct, at)
		if err != nil {
			t.Fatal(err)
		}
		return st.TrialCardRefusedUTC
	}
	with := func(k string, v any) map[string]any {
		c := blockedCharge("cus_b", "fp_a")
		c[k] = v
		return c
	}
	for i, c := range []map[string]any{
		with("amount", 97), with("amount", 900), with("amount", 2900), with("currency", "eur"),
		with("outcome", map[string]any{"type": "issuer_declined"}), with("outcome", nil),
		with("customer", "cus_unknown"), with("customer", nil), with("payment_method_details", nil),
		blockedCharge("cus_b", "fp_new"), blockedCharge("cus_acct_a", "fp_a"),
	} {
		if rec := postStripeEvent(t, svc, *now, fmt.Sprintf("evt_skip_%d", i), "charge.failed", c); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"ignored":true`) {
			t.Fatalf("case %d: %d %s", i, rec.Code, rec.Body)
		}
	}
	if got := refused("acct_b", *now); got != "" {
		t.Fatalf("unrelated failures reported as a used card: %q", got)
	}
	for range 2 { // a replay changes nothing
		if rec := postStripeEvent(t, svc, *now, "evt_blocked", "charge.failed", blockedCharge("cus_b", "fp_a")); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"ignored":false`) {
			t.Fatalf("blocked: %d %s", rec.Code, rec.Body)
		}
	}
	if got := refused("acct_b", *now); got != now.Format(time.RFC3339) {
		t.Fatalf("refused at %q", got)
	}
	if refused("acct_a", *now) != "" || refused("acct_b", now.Add(billing.UnlimitedTrialCardRefusalTTL)) != "" {
		t.Fatal("reported to the wrong account or for too long")
	}
	// Stripe keeps the refused payment's subscription incomplete until the
	// Checkout page ends: the reason is reported meanwhile and after it.
	sub := func(status string, start time.Time) {
		t.Helper()
		if err := store.UpsertUnlimitedSubscription(ctx, billing.UnlimitedSubscriptionWrite{
			AccountID: "acct_b", StripeSubscriptionID: "sub_refused", StripeCustomerID: "cus_b",
			Mode: billing.UnlimitedModeTrial, Status: status, Agents: 1,
			PeriodStartMs: start.UnixMilli(), PeriodEndMs: start.Add(24 * time.Hour).UnixMilli(),
		}, *now); err != nil {
			t.Fatal(err)
		}
	}
	sub("incomplete", now.Add(-7*time.Second))
	if st, err := store.GetUnlimitedStatus(ctx, "acct_b", *now); err != nil || st.SubscriptionStatus != "incomplete" || st.TrialEligible || st.TrialCardRefusedUTC != now.Format(time.RFC3339) {
		t.Fatalf("refused, page still open: %+v %v", st, err)
	}
	if got := refused("acct_b", now.Add(billing.UnlimitedTrialCardRefusalTTL)); got != "" {
		t.Fatalf("incomplete: reported for too long: %q", got)
	}
	sub("incomplete", now.Add(time.Second)) // a later try that was not refused
	if got := refused("acct_b", *now); got != "" {
		t.Fatalf("an earlier refusal explains a later payment: %q", got)
	}
	sub("canceled", now.Add(-7*time.Second))
	if got := refused("acct_b", *now); got != now.Format(time.RFC3339) {
		t.Fatalf("refused, page ended: %q", got)
	}
	// The buyer may still use another card; a granted trial clears the notice.
	if _, err := store.UnlimitedCheckoutPrecheck(ctx, "acct_b", "trial", 1, *now); err != nil {
		t.Fatal(err)
	}
	fake.addSub("sub_b", "acct_b", "trial", "trialing", 1, *now, now.Add(24*time.Hour))
	fake.addInvoice("in_b", "sub_b", "acct_b", "pi_b", "trial", "fp_b", billing.UnlimitedTrialFeeCents, 1, *now, now.Add(24*time.Hour))
	fake.subs["sub_b"]["customer"], fake.invoices["in_b"]["customer"] = "cus_b", "cus_b"
	if rec := postStripeEvent(t, svc, *now, "evt_b", "invoice.paid", map[string]any{"id": "in_b"}); rec.Code != 200 {
		t.Fatalf("grant b: %d %s", rec.Code, rec.Body)
	}
	if st, err := store.GetUnlimitedStatus(ctx, "acct_b", *now); err != nil || !st.TrialActive || st.TrialCardRefusedUTC != "" {
		t.Fatalf("after grant: %+v %v", st, err)
	}
}

func TestTrialCheckoutTextStatesOneTrialPerCard(t *testing.T) {
	const declined = "Cards already used for a trial will be declined."
	for _, c := range []struct {
		mode, list    string
		one, declines bool
	}{{"trial", testTrialList, true, true}, {"trial", "", true, false}, {"monthly", testTrialList, false, false}} {
		svc, _, fake, _, _ := newTrialCardService(t)
		svc.cfg.Stripe.UnlimitedTrialCardListID = c.list
		if _, err := svc.CreateUnlimitedCheckout(context.Background(), UnlimitedCheckoutRequest{AccountID: "acct_t", Mode: c.mode, Seats: 1, SuccessURL: "https://malibu.tech/s", CancelURL: "https://malibu.tech/c"}); err != nil {
			t.Fatal(err)
		}
		text := fake.forms["POST /v1/checkout/sessions"][0].Get("custom_text[submit][message]")
		if strings.Contains(text, "One trial per card.") != c.one || strings.Contains(text, declined) != c.declines {
			t.Fatalf("%+v: %q", c, text)
		}
	}
}
