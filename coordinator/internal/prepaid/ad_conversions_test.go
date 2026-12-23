package prepaid

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/conversions"
	"github.com/rs/zerolog"
)

type fakeAdConvStore struct {
	Store
	attr            billing.AdCheckoutAttribution
	found           bool
	firstPostTrial  bool
	firstCheckErr   error
	firstCheckCalls int
	enqueued        []billing.AdConversionEvent
	canceled        []string
	enqueueErr      error
}

func (f *fakeAdConvStore) SaveAdCheckoutAttribution(_ context.Context, rec billing.AdCheckoutAttribution, _ time.Time) error {
	f.attr = rec
	f.found = true
	return nil
}

func (f *fakeAdConvStore) BindAdAttributionSubscription(_ context.Context, _, _, subID string, _ time.Time) error {
	f.attr.StripeSubscriptionID = subID
	return nil
}

func (f *fakeAdConvStore) LookupAdAttributionForConversion(_ context.Context, _, _ string, _ time.Time) (billing.AdCheckoutAttribution, bool, error) {
	return f.attr, f.found, nil
}

func (f *fakeAdConvStore) IsFirstPaidPostTrialInvoice(_ context.Context, _, _ string) (bool, error) {
	f.firstCheckCalls++
	if f.firstCheckErr != nil {
		return false, f.firstCheckErr
	}
	return f.firstPostTrial, nil
}

func (f *fakeAdConvStore) EnqueueAdConversionEvents(_ context.Context, events []billing.AdConversionEvent, _ time.Time) (int, error) {
	if f.enqueueErr != nil {
		return 0, f.enqueueErr
	}
	f.enqueued = append(f.enqueued, events...)
	return len(events), nil
}

func (f *fakeAdConvStore) CancelAdConversionsBySubscription(_ context.Context, subID, _ string, _ time.Time) (int64, error) {
	f.canceled = append(f.canceled, subID)
	return 1, nil
}

func TestEnqueueUnlimitedPaidConversionsConsentAndDedupe(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	convCfg := conversions.Config{
		MetaPixelID:         "px1",
		MetaAccessToken:     "mtok",
		RedditPixelID:       "rdt1",
		RedditAccessToken:   "rtok",
		GoogleCustomerID:    "1234567890",
		GoogleAccessToken:   "gtok",
		GoogleTrialActionID: "111",
		GooglePaidActionID:  "222",
	}

	// 1. No consent -> zero events enqueued.
	noConsentStore := &fakeAdConvStore{
		found: true,
		attr: billing.AdCheckoutAttribution{
			CheckoutSessionID:    "cs_1",
			AccountID:            "acct_1",
			StripeSubscriptionID: "sub_1",
			GCLID:                "g1",
			MarketingConsent:     false,
		},
	}
	svcNo := &Service{
		cfg:   Config{Conversions: convCfg, Logger: zerolog.Nop()},
		store: noConsentStore,
		now:   func() time.Time { return now },
	}
	if err := svcNo.enqueueUnlimitedPaidConversions(
		context.Background(),
		stripeInvoice{ID: "in_1", Currency: "usd", AmountPaid: 100, BillingReason: "subscription_create"},
		stripeSubscription{ID: "sub_1", Metadata: map[string]string{"mode": "trial"}},
		"acct_1",
		now,
	); err != nil {
		t.Fatal(err)
	}
	if len(noConsentStore.enqueued) != 0 {
		t.Fatalf("expected 0 events without consent, got %d", len(noConsentStore.enqueued))
	}

	// 2. Initial trial with consent + bound subscription + GCLID -> all 3 keyed by checkout_session_id.
	consentStore := &fakeAdConvStore{
		found: true,
		attr: billing.AdCheckoutAttribution{
			CheckoutSessionID:    "cs_trial_1",
			AccountID:            "acct_1",
			StripeSubscriptionID: "sub_1",
			GCLID:                "gclid_1",
			RdtCID:               "rdt_1",
			ClientIP:             "1.1.1.1",
			MarketingConsent:     true,
		},
	}
	svc := &Service{
		cfg:   Config{Conversions: convCfg, Logger: zerolog.Nop()},
		store: consentStore,
		now:   func() time.Time { return now },
	}
	paidAt := now.Add(-10 * time.Minute).Unix()
	inv := stripeInvoice{ID: "in_trial_1", Currency: "usd", AmountPaid: 100, BillingReason: "subscription_create"}
	inv.StatusTransitions.PaidAt = paidAt
	if err := svc.enqueueUnlimitedPaidConversions(
		context.Background(),
		inv,
		stripeSubscription{ID: "sub_1", Metadata: map[string]string{"mode": "trial"}},
		"acct_1",
		now,
	); err != nil {
		t.Fatal(err)
	}
	if len(consentStore.enqueued) != 3 {
		t.Fatalf("expected 3 events (meta, reddit, google), got %d", len(consentStore.enqueued))
	}
	for _, ev := range consentStore.enqueued {
		if ev.EventID != "cs_trial_1" || ev.EventName != conversions.EventTrialStarted || ev.EventTimeSec != paidAt {
			t.Fatalf("unexpected initial trial event: %+v", ev)
		}
		if ev.Provider == conversions.ProviderMeta && !strings.Contains(ev.PayloadJSON, `"client_ip_address":"1.1.1.1"`) {
			t.Fatalf("expected checkout client_ip_address in meta payload: %s", ev.PayloadJSON)
		}
	}

	// 3. Billing reason allowlist skips subscription_update, manual, and empty reasons.
	for _, skipReason := range []string{"subscription_update", "manual", ""} {
		consentStore.enqueued = nil
		if err := svc.enqueueUnlimitedPaidConversions(
			context.Background(),
			stripeInvoice{ID: "in_skip_" + skipReason, Currency: "usd", AmountPaid: 1500, BillingReason: skipReason},
			stripeSubscription{ID: "sub_1", Metadata: map[string]string{"mode": "monthly"}},
			"acct_1",
			now,
		); err != nil {
			t.Fatal(err)
		}
		if len(consentStore.enqueued) != 0 {
			t.Fatalf("expected billing_reason=%q skipped, got %d", skipReason, len(consentStore.enqueued))
		}
	}

	// 4. Day-2 renewal without GCLID -> meta + reddit only, keyed by invoice_id.
	consentStore.attr.GCLID = ""
	if err := svc.enqueueUnlimitedPaidConversions(
		context.Background(),
		stripeInvoice{ID: "in_day2_29", Currency: "usd", AmountPaid: 2900, BillingReason: "subscription_cycle"},
		stripeSubscription{ID: "sub_1", Metadata: map[string]string{"mode": "trial"}},
		"acct_1",
		now.Add(24*time.Hour),
	); err != nil {
		t.Fatal(err)
	}
	if len(consentStore.enqueued) != 2 {
		t.Fatalf("expected 2 events (meta, reddit) without google click id, got %d", len(consentStore.enqueued))
	}
	for _, ev := range consentStore.enqueued {
		if ev.EventID != "in_day2_29" || ev.EventName != conversions.EventPaid {
			t.Fatalf("unexpected renewal event: %+v", ev)
		}
	}

	// 5. Unbound session enqueues zero events (deferred to checkout.session.completed).
	consentStore.enqueued = nil
	consentStore.attr.StripeSubscriptionID = ""
	if err := svc.enqueueUnlimitedPaidConversions(
		context.Background(),
		stripeInvoice{ID: "in_unbound_1", Currency: "usd", AmountPaid: 100, BillingReason: "subscription_create"},
		stripeSubscription{ID: "sub_1", Metadata: map[string]string{"mode": "trial"}},
		"acct_1",
		now,
	); err != nil {
		t.Fatal(err)
	}
	if len(consentStore.enqueued) != 0 {
		t.Fatalf("expected 0 events when row unbound, got %+v", consentStore.enqueued)
	}
}

type fakeBoundGrantStore struct {
	UnlimitedCardStore
	grant billing.UnlimitedInvoiceGrant
}

func (f *fakeBoundGrantStore) GetUnlimitedInvoiceGrant(_ context.Context, _ string) (billing.UnlimitedInvoiceGrant, error) {
	return f.grant, nil
}

func TestEnqueueBoundLatestInvoiceConversionsSkipsCanceledAndReversed(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	convCfg := conversions.Config{
		MetaPixelID:     "px1",
		MetaAccessToken: "mtok",
	}
	var stripeHits int
	var invoiceBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		stripeHits++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(invoiceBody))
	}))
	defer srv.Close()

	store := &fakeAdConvStore{
		found: true,
		attr: billing.AdCheckoutAttribution{
			CheckoutSessionID:    "cs_1",
			AccountID:            "acct_1",
			StripeSubscriptionID: "sub_1",
			MarketingConsent:     true,
		},
	}
	svc := &Service{
		cfg:          Config{Conversions: convCfg, Logger: zerolog.Nop()},
		store:        store,
		stripeClient: newStripeAPIClient(srv.URL, "sk_test"),
		now:          func() time.Time { return now },
	}
	st := stripeSubscription{
		ID:            "sub_1",
		Status:        "active",
		LatestInvoice: json.RawMessage(`"in_1"`),
		Metadata:      map[string]string{"mode": "trial"},
	}

	// 1. Canceled grant status skips backfill without even calling Stripe.
	res := svc.enqueueBoundLatestInvoiceConversions(context.Background(), &fakeBoundGrantStore{
		grant: billing.UnlimitedInvoiceGrant{Found: true, Granted: true, Status: "canceled"},
	}, "evt_1", st, "acct_1")
	if res.status != 0 || stripeHits != 0 || len(store.enqueued) != 0 {
		t.Fatalf("expected canceled grant skipped, res=%+v stripeHits=%d enqueued=%d", res, stripeHits, len(store.enqueued))
	}

	// 2. Canceled Stripe subscription status skips backfill without calling Stripe.
	stCanceled := st
	stCanceled.Status = "canceled"
	res = svc.enqueueBoundLatestInvoiceConversions(context.Background(), &fakeBoundGrantStore{
		grant: billing.UnlimitedInvoiceGrant{Found: true, Granted: true, Status: "active"},
	}, "evt_2", stCanceled, "acct_1")
	if res.status != 0 || stripeHits != 0 || len(store.enqueued) != 0 {
		t.Fatalf("expected canceled subscription skipped, res=%+v stripeHits=%d enqueued=%d", res, stripeHits, len(store.enqueued))
	}

	// 3. Refunded charge on a still-paid Stripe invoice skips backfill.
	invoiceBody = `{"id":"in_1","paid":true,"status":"paid","amount_paid":100,"currency":"usd","billing_reason":"subscription_create","charge":{"refunded":true,"amount_refunded":100,"disputed":false}}`
	res = svc.enqueueBoundLatestInvoiceConversions(context.Background(), &fakeBoundGrantStore{
		grant: billing.UnlimitedInvoiceGrant{Found: true, Granted: true, Status: "active"},
	}, "evt_3", st, "acct_1")
	if res.status != 0 || stripeHits != 1 || len(store.enqueued) != 0 {
		t.Fatalf("expected refunded invoice skipped, res=%+v stripeHits=%d enqueued=%d", res, stripeHits, len(store.enqueued))
	}

	// 4. Disputed charge skips backfill.
	invoiceBody = `{"id":"in_1","paid":true,"status":"paid","amount_paid":100,"currency":"usd","billing_reason":"subscription_create","charge":{"refunded":false,"amount_refunded":0,"disputed":true}}`
	res = svc.enqueueBoundLatestInvoiceConversions(context.Background(), &fakeBoundGrantStore{
		grant: billing.UnlimitedInvoiceGrant{Found: true, Granted: true, Status: "active"},
	}, "evt_4", st, "acct_1")
	if res.status != 0 || stripeHits != 2 || len(store.enqueued) != 0 {
		t.Fatalf("expected disputed invoice skipped, res=%+v stripeHits=%d enqueued=%d", res, stripeHits, len(store.enqueued))
	}
}

type fakeReplayInvoiceStore struct {
	fakeAdConvStore
	StripeStore
	UnlimitedCardStore
	mintCalls int
	grant     billing.UnlimitedInvoiceGrant
}

func (f *fakeReplayInvoiceStore) MintUnlimitedSubscriptionInvoice(_ context.Context, _ billing.UnlimitedInvoiceInput, _ time.Time) (billing.UnlimitedStatus, error) {
	f.mintCalls++
	f.grant = billing.UnlimitedInvoiceGrant{Found: true, Granted: true, Status: "active"}
	return billing.UnlimitedStatus{}, nil
}

func (f *fakeReplayInvoiceStore) GetUnlimitedInvoiceGrant(_ context.Context, _ string) (billing.UnlimitedInvoiceGrant, error) {
	return f.grant, nil
}

func (f *fakeReplayInvoiceStore) GetUnlimitedSubscriptionByID(_ context.Context, _ string) (billing.UnlimitedCardSubscription, bool, error) {
	return billing.UnlimitedCardSubscription{StripeSubscriptionID: "sub_r", AccountID: "acct_r", Status: "active"}, true, nil
}

func (f *fakeReplayInvoiceStore) UpsertUnlimitedSubscription(_ context.Context, _ billing.UnlimitedSubscriptionWrite, _ time.Time) error {
	return nil
}

func (f *fakeReplayInvoiceStore) SetUnlimitedSubscriptionStatus(_ context.Context, _, _ string, _ bool, _, _, _ int64, _ int, _ time.Time) error {
	return nil
}

func (f *fakeReplayInvoiceStore) SetUnlimitedSubscriptionStatusAt(_ context.Context, _, _ string, _ bool, _, _, _ int64, _ int, _, _ int64, _ time.Time) error {
	return nil
}

func (f *fakeReplayInvoiceStore) BackfillUnlimitedSubscriptionAttribution(_ context.Context, _, _, _ string, _ time.Time) error {
	return nil
}

func (f *fakeReplayInvoiceStore) AccountCardsBlocked(context.Context, string) (bool, error) {
	return false, nil
}

func TestHandleUnlimitedInvoicePaidRetriesConversionEnqueueOnReplay(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	pStart := now.Unix()
	pEnd := now.Add(24 * time.Hour).Unix()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/invoices/in_replay":
			_, _ = w.Write([]byte(`{"id":"in_replay","subscription":"sub_r","customer":"cus_r","payment_intent":"pi_r","paid":true,"status":"paid","amount_paid":100,"currency":"usd","billing_reason":"subscription_create","lines":{"has_more":false,"data":[{"quantity":1,"price":{"recurring":{"interval":"month"}},"period":{"start":` + jsonNumber(pStart) + `,"end":` + jsonNumber(pEnd) + `}}]}}`))
		case "/v1/subscriptions/sub_r":
			_, _ = w.Write([]byte(`{"id":"sub_r","customer":"cus_r","status":"trialing","trial_end":` + jsonNumber(pEnd) + `,"current_period_start":` + jsonNumber(pStart) + `,"current_period_end":` + jsonNumber(pEnd) + `,"metadata":{"account_id":"acct_r","malibu_product":"unlimited","mode":"trial"},"items":{"data":[{"quantity":1,"price":{"id":"price_1","recurring":{"interval":"month"}}}]}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	store := &fakeReplayInvoiceStore{
		fakeAdConvStore: fakeAdConvStore{
			found: true,
			attr: billing.AdCheckoutAttribution{
				CheckoutSessionID:    "cs_replay",
				AccountID:            "acct_r",
				StripeSubscriptionID: "sub_r",
				MarketingConsent:     true,
				ClientIP:             "1.1.1.1",
			},
			enqueueErr: errors.New("sqlite busy"),
		},
	}
	svc := &Service{
		cfg: Config{
			Stripe:      StripeConfig{WebhookSecret: "whsec_test"},
			Conversions: conversions.Config{MetaPixelID: "px1", MetaAccessToken: "mtok"},
			Logger:      zerolog.Nop(),
		},
		store:        store,
		stripeClient: newStripeAPIClient(srv.URL, "sk_test"),
		now:          func() time.Time { return now },
	}

	// First delivery: grant succeeds, outbox enqueue fails -> returns 503 for Stripe retry.
	res1 := svc.handleUnlimitedInvoicePaid(context.Background(), "evt_1", "in_replay")
	if !res1.handled || res1.status != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 retryable failure on enqueue error, got %+v", res1)
	}
	if !store.grant.Granted || len(store.enqueued) != 0 {
		t.Fatalf("expected grant committed and 0 enqueued on failed attempt, grant=%+v enqueued=%d", store.grant, len(store.enqueued))
	}

	// Replay after transient failure clears: returns 200 and enqueues conversion once.
	store.enqueueErr = nil
	res2 := svc.handleUnlimitedInvoicePaid(context.Background(), "evt_1", "in_replay")
	if !res2.handled || res2.status != 0 {
		t.Fatalf("expected success on replay, got %+v", res2)
	}
	if len(store.enqueued) != 1 || store.enqueued[0].EventID != "cs_replay" {
		t.Fatalf("expected 1 conversion enqueued on replay, got %+v", store.enqueued)
	}
	if !strings.Contains(store.enqueued[0].PayloadJSON, `"client_ip_address":"1.1.1.1"`) {
		t.Fatalf("expected client_ip_address preserved on replay, payload=%s", store.enqueued[0].PayloadJSON)
	}
}

func TestEnqueueGooglePaidAfterTrialOnly(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	trialEnd := now.Add(24 * time.Hour).Unix()
	store := &fakeAdConvStore{
		found: true,
		attr: billing.AdCheckoutAttribution{
			CheckoutSessionID:    "cs_gt",
			AccountID:            "acct_gt",
			StripeSubscriptionID: "sub_gt",
			GCLID:                "gclid_gt",
			MarketingConsent:     true,
		},
	}
	svc := &Service{
		cfg: Config{
			Conversions: conversions.Config{
				GoogleCustomerID:             "123-456-7890",
				GoogleAccessToken:            "gtok",
				GooglePaidAfterTrialActionID: "9999999999",
			},
			Logger: zerolog.Nop(),
		},
		store: store,
		now:   func() time.Time { return now },
	}

	// 1. $1 trial start is skipped (browser sends it).
	if err := svc.enqueueUnlimitedPaidConversions(
		context.Background(),
		stripeInvoice{ID: "in_t", Currency: "usd", AmountPaid: 100, BillingReason: "subscription_create"},
		stripeSubscription{ID: "sub_gt", TrialEnd: trialEnd, Metadata: map[string]string{"mode": "trial"}},
		"acct_gt",
		now,
	); err != nil {
		t.Fatal(err)
	}
	if len(store.enqueued) != 0 || store.firstCheckCalls != 0 {
		t.Fatalf("expected trial start skipped without DB check, got enqueued=%+v calls=%d", store.enqueued, store.firstCheckCalls)
	}

	// 2. Direct monthly/annual subscription_create is skipped (browser sends it).
	for _, mode := range []string{"monthly", "annual"} {
		if err := svc.enqueueUnlimitedPaidConversions(
			context.Background(),
			stripeInvoice{ID: "in_dir_" + mode, Currency: "usd", AmountPaid: 2900, BillingReason: "subscription_create"},
			stripeSubscription{ID: "sub_gt", Metadata: map[string]string{"mode": mode}},
			"acct_gt",
			now,
		); err != nil {
			t.Fatal(err)
		}
	}
	if len(store.enqueued) != 0 || store.firstCheckCalls != 0 {
		t.Fatalf("expected direct create skipped without DB check, got enqueued=%+v calls=%d", store.enqueued, store.firstCheckCalls)
	}

	// 3. Out-of-order Month-2 invoice far from TrialEnd is skipped BEFORE calling IsFirstPaidPostTrialInvoice.
	makeCycleInv := func(id string, start int64) stripeInvoice {
		var inv stripeInvoice
		inv.ID = id
		inv.Currency = "usd"
		inv.AmountPaid = 2900
		inv.BillingReason = "subscription_cycle"
		var line stripeInvoiceLine
		line.Quantity = 1
		line.Period.Start = start
		line.Period.End = start + 30*24*3600
		line.Price = &struct {
			ID        string `json:"id"`
			Recurring *struct {
				Interval string `json:"interval"`
			} `json:"recurring"`
		}{
			ID: "price_month",
			Recurring: &struct {
				Interval string `json:"interval"`
			}{Interval: "month"},
		}
		inv.Lines.Data = []stripeInvoiceLine{line}
		return inv
	}
	store.firstPostTrial = true
	m2Inv := makeCycleInv("in_ooo_m2", trialEnd+30*24*3600)
	if err := svc.enqueueUnlimitedPaidConversions(
		context.Background(),
		m2Inv,
		stripeSubscription{ID: "sub_gt", TrialEnd: trialEnd, Metadata: map[string]string{"mode": "trial"}},
		"acct_gt",
		now.Add(31*24*time.Hour),
	); err != nil {
		t.Fatal(err)
	}
	if len(store.enqueued) != 0 || store.firstCheckCalls != 0 {
		t.Fatalf("expected out-of-order month-2 skipped before DB check, got enqueued=%+v calls=%d", store.enqueued, store.firstCheckCalls)
	}

	// 3b. Missing TrialEnd fails closed BEFORE calling IsFirstPaidPostTrialInvoice.
	if err := svc.enqueueUnlimitedPaidConversions(
		context.Background(),
		makeCycleInv("in_no_trial_end", trialEnd),
		stripeSubscription{ID: "sub_gt", TrialEnd: 0, Metadata: map[string]string{"mode": "trial"}},
		"acct_gt",
		now.Add(24*time.Hour),
	); err != nil {
		t.Fatal(err)
	}
	if len(store.enqueued) != 0 || store.firstCheckCalls != 0 {
		t.Fatalf("expected missing TrialEnd skipped before DB check, got enqueued=%+v calls=%d", store.enqueued, store.firstCheckCalls)
	}

	// 3c. Invoice dated >1h before TrialEnd fails closed BEFORE calling IsFirstPaidPostTrialInvoice.
	if err := svc.enqueueUnlimitedPaidConversions(
		context.Background(),
		makeCycleInv("in_early_skew", trialEnd-7200),
		stripeSubscription{ID: "sub_gt", TrialEnd: trialEnd, Metadata: map[string]string{"mode": "trial"}},
		"acct_gt",
		now.Add(22*time.Hour),
	); err != nil {
		t.Fatal(err)
	}
	if len(store.enqueued) != 0 || store.firstCheckCalls != 0 {
		t.Fatalf("expected early-skew invoice skipped before DB check, got enqueued=%+v calls=%d", store.enqueued, store.firstCheckCalls)
	}

	// 4. First $29 post-trial renewal enqueues with invoice ID as transactionId and per-sub EventKey.
	day2Inv := makeCycleInv("in_day2_29", trialEnd)
	if err := svc.enqueueUnlimitedPaidConversions(
		context.Background(),
		day2Inv,
		stripeSubscription{ID: "sub_gt", TrialEnd: trialEnd, Metadata: map[string]string{"mode": "trial"}},
		"acct_gt",
		now.Add(24*time.Hour),
	); err != nil {
		t.Fatal(err)
	}
	if len(store.enqueued) != 1 || store.firstCheckCalls != 1 {
		t.Fatalf("expected 1 post-trial google event and 1 DB check, got enqueued=%+v calls=%d", store.enqueued, store.firstCheckCalls)
	}
	ev := store.enqueued[0]
	if ev.EventKey != "google:paid_after_trial:sub_gt" || ev.EventID != "in_day2_29" {
		t.Fatalf("unexpected post-trial event keys: %+v", ev)
	}
	if !strings.Contains(ev.PayloadJSON, `"productDestinationId":"9999999999"`) ||
		!strings.Contains(ev.PayloadJSON, `"transactionId":"in_day2_29"`) ||
		!strings.Contains(ev.PayloadJSON, `"conversionValue":29`) {
		t.Fatalf("unexpected Data Manager payload: %s", ev.PayloadJSON)
	}

	// 5. Month-2+ post-trial renewal is skipped even when GooglePaidActionID is also configured.
	svc.cfg.Conversions.GooglePaidActionID = "8888888888"
	store.enqueued = nil
	store.firstPostTrial = false
	if err := svc.enqueueUnlimitedPaidConversions(
		context.Background(),
		day2Inv,
		stripeSubscription{ID: "sub_gt", TrialEnd: trialEnd, Metadata: map[string]string{"mode": "trial"}},
		"acct_gt",
		now.Add(31*24*time.Hour),
	); err != nil {
		t.Fatal(err)
	}
	if len(store.enqueued) != 0 || store.firstCheckCalls != 2 {
		t.Fatalf("expected month-2+ renewal skipped without falling through to GooglePaidActionID, got enqueued=%+v calls=%d", store.enqueued, store.firstCheckCalls)
	}

	// 6. DB error from IsFirstPaidPostTrialInvoice propagates for Stripe 503 replay.
	store.firstCheckErr = errors.New("sqlite busy")
	if err := svc.enqueueUnlimitedPaidConversions(
		context.Background(),
		day2Inv,
		stripeSubscription{ID: "sub_gt", TrialEnd: trialEnd, Metadata: map[string]string{"mode": "trial"}},
		"acct_gt",
		now.Add(24*time.Hour),
	); err == nil {
		t.Fatal("expected IsFirstPaidPostTrialInvoice error to propagate")
	}
}

func TestHandleUnlimitedInvoicePaidPostTrialEndToEndAndCanceledGuard(t *testing.T) {
	ctx := context.Background()
	svc, store, fake, nowPtr := newUnlimitedTestService(t)
	now := *nowPtr
	svc.cfg.Conversions = conversions.Config{
		GoogleCustomerID:             "123-456-7890",
		GoogleAccessToken:            "gtok",
		GooglePaidAfterTrialActionID: "9999999999",
	}

	// Bind consented attribution to sub_e2e_1.
	if err := store.SaveAdCheckoutAttribution(ctx, billing.AdCheckoutAttribution{
		CheckoutSessionID: "cs_e2e_1",
		AccountID:         "acct_e2e",
		GCLID:             "gclid_e2e",
		MarketingConsent:  true,
		ConsentExplicit:   true,
	}, now); err != nil {
		t.Fatal(err)
	}
	if err := store.BindAdAttributionSubscription(ctx, "acct_e2e", "cs_e2e_1", "sub_e2e_1", now); err != nil {
		t.Fatal(err)
	}

	trialStart := now.Unix()
	trialEnd := now.Add(24 * time.Hour).Unix()
	m1End := now.Add(31 * 24 * time.Hour).Unix()
	m2End := now.Add(61 * 24 * time.Hour).Unix()

	fake.subs["sub_e2e_1"] = map[string]any{
		"id": "sub_e2e_1", "status": "active", "customer": "cus_e2e",
		"trial_end": trialEnd, "current_period_start": trialEnd, "current_period_end": m1End,
		"metadata": map[string]any{"account_id": "acct_e2e", "malibu_product": stripeUnlimitedProduct, "mode": "trial"},
		"items":    map[string]any{"data": []any{map[string]any{"quantity": 1, "price": map[string]any{"id": "price_month", "recurring": map[string]any{"interval": "month"}}}}},
	}

	// Trial invoice grants without enqueueing Google conversion.
	fake.invoices["in_e2e_trial"] = map[string]any{
		"id": "in_e2e_trial", "subscription": "sub_e2e_1", "customer": "cus_e2e",
		"payment_intent": "pi_e2e_trial", "paid": true, "status": "paid",
		"amount_paid": 100, "currency": "usd", "billing_reason": "subscription_create",
		"charge": map[string]any{"payment_method_details": map[string]any{"card": map[string]any{"fingerprint": "fp_e2e"}}},
		"lines":  map[string]any{"has_more": false, "data": []any{map[string]any{"quantity": 1, "price": map[string]any{"recurring": map[string]any{"interval": "month"}}, "period": map[string]any{"start": trialStart, "end": trialEnd}}}},
	}
	res := svc.handleUnlimitedInvoicePaid(ctx, "evt_e2e_t", "in_e2e_trial")
	if !res.handled || res.status != 0 {
		t.Fatalf("trial invoice failed: %+v", res)
	}

	// Day-2 first $29 renewal commits grant, sees itself via writer pool, and enqueues once.
	fake.invoices["in_e2e_d2"] = map[string]any{
		"id": "in_e2e_d2", "subscription": "sub_e2e_1", "customer": "cus_e2e",
		"payment_intent": "pi_e2e_d2", "paid": true, "status": "paid",
		"amount_paid": 2900, "currency": "usd", "billing_reason": "subscription_cycle",
		"lines": map[string]any{"has_more": false, "data": []any{map[string]any{"quantity": 1, "price": map[string]any{"recurring": map[string]any{"interval": "month"}}, "period": map[string]any{"start": trialEnd, "end": m1End}}}},
	}
	res = svc.handleUnlimitedInvoicePaid(ctx, "evt_e2e_d2", "in_e2e_d2")
	if !res.handled || res.status != 0 {
		t.Fatalf("day-2 invoice failed: %+v", res)
	}
	rows, _, err := store.ClaimDueAdConversionOutbox(ctx, now.Add(25*time.Hour), time.Minute, 10, 8, []string{"google"})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].EventKey != "google:paid_after_trial:sub_e2e_1" || rows[0].StripeInvoiceID != "in_e2e_d2" {
		t.Fatalf("expected 1 post-trial outbox row for in_e2e_d2, got %+v", rows)
	}

	// Month-2 $29 renewal does not enqueue another Google row.
	fake.invoices["in_e2e_m2"] = map[string]any{
		"id": "in_e2e_m2", "subscription": "sub_e2e_1", "customer": "cus_e2e",
		"payment_intent": "pi_e2e_m2", "paid": true, "status": "paid",
		"amount_paid": 2900, "currency": "usd", "billing_reason": "subscription_cycle",
		"lines": map[string]any{"has_more": false, "data": []any{map[string]any{"quantity": 1, "price": map[string]any{"recurring": map[string]any{"interval": "month"}}, "period": map[string]any{"start": m1End, "end": m2End}}}},
	}
	res = svc.handleUnlimitedInvoicePaid(ctx, "evt_e2e_m2", "in_e2e_m2")
	if !res.handled || res.status != 0 {
		t.Fatalf("month-2 invoice failed: %+v", res)
	}
	rows2, _, err := store.ClaimDueAdConversionOutbox(ctx, now.Add(35*24*time.Hour), time.Minute, 10, 8, []string{"google"})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows2) != 1 || rows2[0].StripeInvoiceID != "in_e2e_d2" {
		t.Fatalf("expected only day-2 row after month-2 renewal, got %+v", rows2)
	}

	// Ledger-canceled subscription: enforceUnlimitedCancel updates st.Status="canceled",
	// skips conversion enqueue, and does NOT trigger a refund for an already-granted invoice.
	fake.subs["sub_e2e_can"] = map[string]any{
		"id": "sub_e2e_can", "status": "active", "customer": "cus_e2e_can",
		"trial_end": trialEnd, "current_period_start": trialEnd, "current_period_end": m1End,
		"metadata": map[string]any{"account_id": "acct_e2e_can", "malibu_product": stripeUnlimitedProduct, "mode": "trial"},
		"items":    map[string]any{"data": []any{map[string]any{"quantity": 1, "price": map[string]any{"id": "price_month", "recurring": map[string]any{"interval": "month"}}}}},
	}
	fake.invoices["in_e2e_can"] = map[string]any{
		"id": "in_e2e_can", "subscription": "sub_e2e_can", "customer": "cus_e2e_can",
		"payment_intent": "pi_e2e_can", "paid": true, "status": "paid",
		"amount_paid": 2900, "currency": "usd", "billing_reason": "subscription_cycle",
		"lines": map[string]any{"has_more": false, "data": []any{map[string]any{"quantity": 1, "price": map[string]any{"recurring": map[string]any{"interval": "month"}}, "period": map[string]any{"start": trialEnd, "end": m1End}}}},
	}
	if err := store.SaveAdCheckoutAttribution(ctx, billing.AdCheckoutAttribution{
		CheckoutSessionID: "cs_e2e_can", AccountID: "acct_e2e_can",
		GCLID: "gclid_can", MarketingConsent: true, ConsentExplicit: true,
	}, now); err != nil {
		t.Fatal(err)
	}
	if err := store.BindAdAttributionSubscription(ctx, "acct_e2e_can", "cs_e2e_can", "sub_e2e_can", now); err != nil {
		t.Fatal(err)
	}
	stCancel := stripeSubscription{ID: "sub_e2e_can", Status: "active"}
	if err := store.UpsertUnlimitedSubscription(ctx, billing.UnlimitedSubscriptionWrite{
		AccountID: "acct_e2e_can", StripeSubscriptionID: "sub_e2e_can", StripeCustomerID: "cus_e2e_can",
		Mode: "trial", Status: "canceled", Agents: 1, PeriodEndMs: m1End * 1000,
	}, now); err != nil {
		t.Fatal(err)
	}
	if err := svc.enforceUnlimitedCancel(ctx, store, "sub_e2e_can", &stCancel); err != nil {
		t.Fatal(err)
	}
	if stCancel.Status != "canceled" {
		t.Fatalf("expected enforceUnlimitedCancel to set st.Status=canceled, got %q", stCancel.Status)
	}
	if len(fake.refunds) != 0 {
		t.Fatalf("expected zero refunds, got %+v", fake.refunds)
	}
}

func jsonNumber(v int64) string {
	b, _ := json.Marshal(v)
	return string(b)
}
