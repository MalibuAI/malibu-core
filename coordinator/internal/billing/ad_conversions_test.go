package billing

import (
	"context"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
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

	// Sanitizer preserves ';' in UA, strips query from landing_path, keeps UTF-8 valid.
	longUTF8 := strings.Repeat("a", 255) + "é" + "b"
	san := sanitizeAdString(longUTF8, 256)
	if !utf8.ValidString(san) || len(san) > 256 {
		t.Fatalf("sanitizeAdString produced invalid/oversized UTF-8: valid=%v len=%d", utf8.ValidString(san), len(san))
	}

	if err := store.SaveAdCheckoutAttribution(ctx, AdCheckoutAttribution{
		CheckoutSessionID: "cs_tab_a",
		AccountID:         "acct_1",
		UTMSource:         "google<script>",
		GCLID:             "gclid_abc",
		MarketingConsent:  true,
		ConsentExplicit:   true,
		EmailSHA256:       hash,
		LandingPath:       "/unlimited/?utm_source=google&secret=drop",
		ClickedAtMs:       now.Add(2 * time.Hour).UnixMilli(), // clamped to now+5m
		UserAgent:         "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7)",
	}, now); err != nil {
		t.Fatalf("SaveAdCheckoutAttribution tab A: %v", err)
	}

	// Second abandoned tab (explicitly denied consent) must not store tracking IDs.
	if err := store.SaveAdCheckoutAttribution(ctx, AdCheckoutAttribution{
		CheckoutSessionID: "cs_tab_b",
		AccountID:         "acct_1",
		GCLID:             "should_be_dropped",
		EmailSHA256:       hash,
		MarketingConsent:  false,
		ConsentExplicit:   true,
	}, now.Add(30*time.Second)); err != nil {
		t.Fatalf("SaveAdCheckoutAttribution tab B: %v", err)
	}

	// Retry of tab A omitting attribution (ConsentExplicit=false) must NOT clobber consent=1.
	if err := store.SaveAdCheckoutAttribution(ctx, AdCheckoutAttribution{
		CheckoutSessionID: "cs_tab_a",
		AccountID:         "acct_1",
		MarketingConsent:  false,
		ConsentExplicit:   false,
	}, now.Add(40*time.Second)); err != nil {
		t.Fatalf("SaveAdCheckoutAttribution retry A: %v", err)
	}

	// Bind subscription explicitly to cs_tab_a despite cs_tab_b being newer.
	if err := store.BindAdAttributionSubscription(ctx, "acct_1", "cs_tab_a", "sub_1", now.Add(time.Minute)); err != nil {
		t.Fatalf("BindAdAttributionSubscription: %v", err)
	}
	// Replayed webhook trying to bind sub_1 to cs_tab_b must be ignored.
	if err := store.BindAdAttributionSubscription(ctx, "acct_1", "cs_tab_b", "sub_1", now.Add(2*time.Minute)); err != nil {
		t.Fatalf("BindAdAttributionSubscription replay: %v", err)
	}

	got, found, err := store.LookupAdAttributionForConversion(ctx, "sub_1", "acct_1", now.Add(2*time.Minute))
	if err != nil || !found {
		t.Fatalf("LookupAdAttributionForConversion found=%v err=%v", found, err)
	}
	if got.CheckoutSessionID != "cs_tab_a" || !got.MarketingConsent || got.GCLID != "gclid_abc" {
		t.Fatalf("unexpected attribution: %+v", got)
	}
	if got.LandingPath != "/unlimited/" {
		t.Fatalf("landing_path query not stripped: %q", got.LandingPath)
	}
	if !strings.Contains(got.UserAgent, ";") {
		t.Fatalf("expected ';' preserved in UserAgent, got %q", got.UserAgent)
	}
	if got.ClickedAtMs > now.Add(5*time.Minute).UnixMilli() {
		t.Fatalf("clicked_at_ms not clamped: %d", got.ClickedAtMs)
	}

	// Explicit consent withdrawal clears tracking IDs and hashed email.
	if err := store.SaveAdCheckoutAttribution(ctx, AdCheckoutAttribution{
		CheckoutSessionID: "cs_tab_a",
		AccountID:         "acct_1",
		MarketingConsent:  false,
		ConsentExplicit:   true,
	}, now.Add(3*time.Minute)); err != nil {
		t.Fatalf("SaveAdCheckoutAttribution withdraw: %v", err)
	}
	afterWithdraw, _, err := store.LookupAdAttributionForConversion(ctx, "sub_1", "acct_1", now.Add(3*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if afterWithdraw.MarketingConsent || afterWithdraw.GCLID != "" || afterWithdraw.EmailSHA256 != "" || afterWithdraw.UserAgent != "" {
		t.Fatalf("expected tracking fields cleared after withdrawal: %+v", afterWithdraw)
	}

	// Fallback lookup must NEVER steal a bound subscription's row.
	_, foundForSub2, err := store.LookupAdAttributionForConversion(ctx, "sub_2", "acct_1", now.Add(4*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if !foundForSub2 {
		t.Fatalf("expected unbound cs_tab_b row as fallback, got found=false")
	}
	// Once cs_tab_b is bound to sub_2, sub_3 must see nothing.
	if err := store.BindAdAttributionSubscription(ctx, "acct_1", "cs_tab_b", "sub_2", now.Add(4*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, foundForSub3, err := store.LookupAdAttributionForConversion(ctx, "sub_3", "acct_1", now.Add(5*time.Minute)); err != nil || foundForSub3 {
		t.Fatalf("expected no fallback across bound subscriptions, found=%v err=%v", foundForSub3, err)
	}

	// Outbox idempotency, provider filtering, lease fencing, release, and refund cancel.
	evs := []AdConversionEvent{
		{
			EventKey:             "meta:cs_tab_a",
			Provider:             "meta",
			EventName:            "unlimited_trial_started",
			EventID:              "cs_tab_a",
			AccountID:            "acct_1",
			StripeSubscriptionID: "sub_1",
			StripeInvoiceID:      "in_1",
			CheckoutSessionID:    "cs_tab_a",
			AmountCents:          100,
			Currency:             "USD",
			EventTimeSec:         now.Unix(),
			PayloadJSON:          `{"event_id":"cs_tab_a"}`,
		},
		{
			EventKey:             "meta:cs_tab_a",
			Provider:             "meta",
			EventName:            "unlimited_trial_started",
			EventID:              "cs_tab_a",
			AccountID:            "acct_1",
			StripeSubscriptionID: "sub_1",
			StripeInvoiceID:      "in_1",
			CheckoutSessionID:    "cs_tab_a",
			AmountCents:          100,
			Currency:             "USD",
			EventTimeSec:         now.Unix(),
			PayloadJSON:          `{"event_id":"cs_tab_a"}`,
		},
	}
	n, err := store.EnqueueAdConversionEvents(ctx, evs, now)
	if err != nil || n != 1 {
		t.Fatalf("EnqueueAdConversionEvents n=%d err=%v want 1", n, err)
	}

	// Claiming only reddit returns nothing.
	none, _, err := store.ClaimDueAdConversionOutbox(ctx, now, 2*time.Minute, 10, 2, []string{"reddit"})
	if err != nil || len(none) != 0 {
		t.Fatalf("expected 0 rows for reddit-only filter, got %d err=%v", len(none), err)
	}

	claimed, tok1, err := store.ClaimDueAdConversionOutbox(ctx, now, 2*time.Minute, 10, 2, []string{"meta"})
	if err != nil || len(claimed) != 1 || claimed[0].Attempts != 1 || tok1 == "" {
		t.Fatalf("ClaimDueAdConversionOutbox len=%d tok=%q err=%v", len(claimed), tok1, err)
	}

	// Stale lease token cannot mark sent.
	if err := store.MarkAdConversionSent(ctx, claimed[0].ID, "wrong_token", now); err != nil {
		t.Fatal(err)
	}
	var status string
	if err := store.db.QueryRow(`SELECT status FROM ad_conversion_outbox WHERE id = ?`, claimed[0].ID).Scan(&status); err != nil || status != AdConversionStatusPending {
		t.Fatalf("wrong lease token mutated status=%q err=%v", status, err)
	}

	// Clean-shutdown release restores attempts to 0.
	if err := store.ReleaseAdConversionClaim(ctx, claimed[0].ID, tok1, now); err != nil {
		t.Fatal(err)
	}
	claimed2, tok2, err := store.ClaimDueAdConversionOutbox(ctx, now, 2*time.Minute, 10, 2, []string{"meta"})
	if err != nil || len(claimed2) != 1 || claimed2[0].Attempts != 1 {
		t.Fatalf("expected released row re-claimed at attempts=1, got %+v err=%v", claimed2, err)
	}

	// Refund cancels unsent rows.
	cancelled, err := store.CancelAdConversionsBySubscription(ctx, "sub_1", "revoked_before_send", now)
	if err != nil || cancelled != 1 {
		t.Fatalf("CancelAdConversionsBySubscription cancelled=%d err=%v", cancelled, err)
	}
	if err := store.MarkAdConversionRetryOrDead(ctx, claimed2[0].ID, tok2, "late", false, now.Add(time.Minute), 2, now); err != nil {
		t.Fatal(err)
	}
	if err := store.db.QueryRow(`SELECT status FROM ad_conversion_outbox WHERE id = ?`, claimed[0].ID).Scan(&status); err != nil || status != AdConversionStatusDead {
		t.Fatalf("expected dead after cancel, got %q err=%v", status, err)
	}
}
