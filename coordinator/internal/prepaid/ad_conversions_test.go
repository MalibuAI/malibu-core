package prepaid

import (
	"context"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/conversions"
	"github.com/rs/zerolog"
)

type fakeAdConvStore struct {
	Store
	attr     billing.AdCheckoutAttribution
	found    bool
	enqueued []billing.AdConversionEvent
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

func (f *fakeAdConvStore) EnqueueAdConversionEvents(_ context.Context, events []billing.AdConversionEvent, _ time.Time) (int, error) {
	f.enqueued = append(f.enqueued, events...)
	return len(events), nil
}

func TestEnqueueUnlimitedPaidConversionsConsentAndDedupe(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	convCfg := conversions.Config{
		MetaPixelID:          "px1",
		MetaAccessToken:      "mtok",
		RedditPixelID:        "rdt1",
		RedditAccessToken:    "rtok",
		GoogleCustomerID:     "1234567890",
		GoogleDeveloperToken: "gdev",
		GoogleAccessToken:    "gtok",
		GoogleTrialActionID:  "111",
		GooglePaidActionID:   "222",
	}

	// 1. No consent -> zero events enqueued.
	noConsentStore := &fakeAdConvStore{
		found: true,
		attr: billing.AdCheckoutAttribution{
			CheckoutSessionID: "cs_1",
			AccountID:         "acct_1",
			GCLID:             "g1",
			MarketingConsent:  false,
		},
	}
	svcNo := &Service{
		cfg:   Config{Conversions: convCfg, Logger: zerolog.Nop()},
		store: noConsentStore,
		now:   func() time.Time { return now },
	}
	svcNo.enqueueUnlimitedPaidConversions(
		context.Background(),
		stripeInvoice{ID: "in_1", Currency: "usd", AmountPaid: 100, BillingReason: "subscription_create"},
		stripeSubscription{ID: "sub_1", Metadata: map[string]string{"mode": "trial"}},
		"acct_1",
		now,
	)
	if len(noConsentStore.enqueued) != 0 {
		t.Fatalf("expected 0 events without consent, got %d", len(noConsentStore.enqueued))
	}

	// 2. Initial trial with consent + GCLID -> all 3 providers keyed by checkout_session_id.
	consentStore := &fakeAdConvStore{
		found: true,
		attr: billing.AdCheckoutAttribution{
			CheckoutSessionID: "cs_trial_1",
			AccountID:         "acct_1",
			GCLID:             "gclid_1",
			RdtCID:            "rdt_1",
			MarketingConsent:  true,
		},
	}
	svc := &Service{
		cfg:   Config{Conversions: convCfg, Logger: zerolog.Nop()},
		store: consentStore,
		now:   func() time.Time { return now },
	}
	svc.enqueueUnlimitedPaidConversions(
		context.Background(),
		stripeInvoice{ID: "in_trial_1", Currency: "usd", AmountPaid: 100, BillingReason: "subscription_create"},
		stripeSubscription{ID: "sub_1", Metadata: map[string]string{"mode": "trial"}},
		"acct_1",
		now,
	)
	if len(consentStore.enqueued) != 3 {
		t.Fatalf("expected 3 events (meta, reddit, google), got %d", len(consentStore.enqueued))
	}
	for _, ev := range consentStore.enqueued {
		if ev.EventID != "cs_trial_1" || ev.EventName != conversions.EventTrialStarted {
			t.Fatalf("unexpected initial trial event: %+v", ev)
		}
	}

	// 3. Day-2 renewal without GCLID -> meta + reddit only, keyed by invoice_id.
	consentStore.enqueued = nil
	consentStore.attr.GCLID = ""
	svc.enqueueUnlimitedPaidConversions(
		context.Background(),
		stripeInvoice{ID: "in_day2_29", Currency: "usd", AmountPaid: 2900, BillingReason: "subscription_cycle"},
		stripeSubscription{ID: "sub_1", Metadata: map[string]string{"mode": "trial"}},
		"acct_1",
		now.Add(24*time.Hour),
	)
	if len(consentStore.enqueued) != 2 {
		t.Fatalf("expected 2 events (meta, reddit) without google click id, got %d", len(consentStore.enqueued))
	}
	for _, ev := range consentStore.enqueued {
		if ev.EventID != "in_day2_29" || ev.EventName != conversions.EventPaid {
			t.Fatalf("unexpected renewal event: %+v", ev)
		}
	}
}
