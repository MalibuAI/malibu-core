package billing

import (
	"context"
	"testing"
	"time"
)

func TestAdConversionStoreAttributionAndOutboxLifecycle(t *testing.T) {
	ctx := context.Background()
	store := openTestBillingStore(t)
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)

	hash := NormalizeAndHashEmail("  Alice@Example.com ")
	if hash == "" || len(hash) != 64 {
		t.Fatalf("unexpected email hash %q", hash)
	}
	if NormalizeAndHashEmail("   ") != "" {
		t.Fatal("blank email must hash to empty string")
	}

	if err := store.SaveAdCheckoutAttribution(ctx, AdCheckoutAttribution{
		CheckoutSessionID: "cs_test_1",
		AccountID:         "acct_1",
		UTMSource:         "google<script>",
		GCLID:             "gclid_abc",
		MarketingConsent:  true,
		EmailSHA256:       hash,
		LandingPath:       "/unlimited/?utm_source=google",
		ClickedAtMs:       now.Add(-5 * time.Minute).UnixMilli(),
		UserAgent:         "Mozilla/5.0",
	}, now); err != nil {
		t.Fatalf("SaveAdCheckoutAttribution: %v", err)
	}

	// Bind subscription via account fallback (empty session ID).
	if err := store.BindAdAttributionSubscription(ctx, "acct_1", "", "sub_1", now.Add(time.Minute)); err != nil {
		t.Fatalf("BindAdAttributionSubscription: %v", err)
	}

	got, found, err := store.LookupAdAttributionForConversion(ctx, "sub_1", "acct_1", now.Add(2*time.Minute))
	if err != nil || !found {
		t.Fatalf("LookupAdAttributionForConversion found=%v err=%v", found, err)
	}
	if got.UTMSource != "googlescript" || got.GCLID != "gclid_abc" || !got.MarketingConsent || got.EmailSHA256 != hash {
		t.Fatalf("unexpected sanitized attribution: %+v", got)
	}

	// Outbox idempotency via event_key.
	evs := []AdConversionEvent{
		{
			EventKey:             "meta:cs_test_1",
			Provider:             "meta",
			EventName:            "unlimited_trial_started",
			EventID:              "cs_test_1",
			AccountID:            "acct_1",
			StripeSubscriptionID: "sub_1",
			CheckoutSessionID:    "cs_test_1",
			AmountCents:          100,
			Currency:             "USD",
			EventTimeSec:         now.Unix(),
			PayloadJSON:          `{"event_id":"cs_test_1"}`,
		},
		{
			EventKey:             "meta:cs_test_1",
			Provider:             "meta",
			EventName:            "unlimited_trial_started",
			EventID:              "cs_test_1",
			AccountID:            "acct_1",
			StripeSubscriptionID: "sub_1",
			CheckoutSessionID:    "cs_test_1",
			AmountCents:          100,
			Currency:             "USD",
			EventTimeSec:         now.Unix(),
			PayloadJSON:          `{"event_id":"cs_test_1"}`,
		},
	}
	n, err := store.EnqueueAdConversionEvents(ctx, evs, now)
	if err != nil || n != 1 {
		t.Fatalf("EnqueueAdConversionEvents n=%d err=%v want 1", n, err)
	}

	claimed, err := store.ClaimDueAdConversionOutbox(ctx, now, 2*time.Minute, 10)
	if err != nil || len(claimed) != 1 || claimed[0].Attempts != 1 {
		t.Fatalf("ClaimDueAdConversionOutbox len=%d attempts=%v err=%v", len(claimed), claimed, err)
	}

	// Second claim inside lease returns nothing.
	again, err := store.ClaimDueAdConversionOutbox(ctx, now.Add(time.Minute), 2*time.Minute, 10)
	if err != nil || len(again) != 0 {
		t.Fatalf("expected leased row skipped, got len=%d err=%v", len(again), err)
	}

	// Transient failure schedules retry; reaching maxAttempts marks dead.
	if err := store.MarkAdConversionRetryOrDead(ctx, claimed[0].ID, "timeout", false, now.Add(3*time.Minute), 2, now); err != nil {
		t.Fatalf("MarkAdConversionRetryOrDead retry: %v", err)
	}
	claimed2, err := store.ClaimDueAdConversionOutbox(ctx, now.Add(4*time.Minute), 2*time.Minute, 10)
	if err != nil || len(claimed2) != 1 || claimed2[0].Attempts != 2 {
		t.Fatalf("expected retry claim attempts=2, got %+v err=%v", claimed2, err)
	}
	if err := store.MarkAdConversionRetryOrDead(ctx, claimed2[0].ID, "502", false, now.Add(5*time.Minute), 2, now); err != nil {
		t.Fatalf("MarkAdConversionRetryOrDead dead: %v", err)
	}
	var status string
	if err := store.db.QueryRow(`SELECT status FROM ad_conversion_outbox WHERE id = ?`, claimed[0].ID).Scan(&status); err != nil || status != AdConversionStatusDead {
		t.Fatalf("status=%q err=%v want dead", status, err)
	}

	// Account-fallback lookup expires after 90 days.
	_, foundOld, err := store.LookupAdAttributionForConversion(ctx, "", "acct_1", now.Add(91*24*time.Hour))
	if err != nil || foundOld {
		t.Fatalf("expected expired fallback attribution, found=%v err=%v", foundOld, err)
	}
}
