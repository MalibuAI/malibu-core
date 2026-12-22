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

	// LookupAdAttributionForConversion must NEVER fall back to unbound rows or
	// steal another subscription's row.
	if _, foundForSub2, err := store.LookupAdAttributionForConversion(ctx, "sub_2", "acct_1", now.Add(4*time.Minute)); err != nil || foundForSub2 {
		t.Fatalf("expected no fallback to unbound cs_tab_b row, found=%v err=%v", foundForSub2, err)
	}
	// Empty checkoutSessionID must not bind an unbound row.
	if err := store.BindAdAttributionSubscription(ctx, "acct_1", "", "sub_2", now.Add(4*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, foundForSub2, err := store.LookupAdAttributionForConversion(ctx, "sub_2", "acct_1", now.Add(4*time.Minute)); err != nil || foundForSub2 {
		t.Fatalf("expected empty checkoutSessionID not to bind, found=%v err=%v", foundForSub2, err)
	}
	// Once cs_tab_b is bound explicitly to sub_2, sub_3 still sees nothing.
	if err := store.BindAdAttributionSubscription(ctx, "acct_1", "cs_tab_b", "sub_2", now.Add(4*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, foundForSub3, err := store.LookupAdAttributionForConversion(ctx, "sub_3", "acct_1", now.Add(5*time.Minute)); err != nil || foundForSub3 {
		t.Fatalf("expected no fallback across bound subscriptions, found=%v err=%v", foundForSub3, err)
	}

	// Outbox idempotency (both event_key and provider+stripe_invoice_id),
	// provider filtering, lease fencing, release, and refund cancel.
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
			EventKey:             "meta:in_1",
			Provider:             "meta",
			EventName:            "unlimited_trial_started",
			EventID:              "in_1",
			AccountID:            "acct_1",
			StripeSubscriptionID: "sub_1",
			StripeInvoiceID:      "in_1",
			CheckoutSessionID:    "cs_tab_a",
			AmountCents:          100,
			Currency:             "USD",
			EventTimeSec:         now.Unix(),
			PayloadJSON:          `{"event_id":"in_1"}`,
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
	if err != nil || len(claimed) != 1 || claimed[0].Attempts != 0 || tok1 == "" {
		t.Fatalf("ClaimDueAdConversionOutbox len=%d attempts=%v tok=%q err=%v", len(claimed), claimed, tok1, err)
	}

	// Stale lease token cannot mark sent.
	if err := store.MarkAdConversionSent(ctx, claimed[0].ID, "wrong_token", now); err != nil {
		t.Fatal(err)
	}
	var status string
	if err := store.db.QueryRow(`SELECT status FROM ad_conversion_outbox WHERE id = ?`, claimed[0].ID).Scan(&status); err != nil || status != AdConversionStatusPending {
		t.Fatalf("wrong lease token mutated status=%q err=%v", status, err)
	}

	// Crash recovery (lease expires with no release/mark) must NOT burn attempts.
	claimedAfterCrash, tokCrash, err := store.ClaimDueAdConversionOutbox(ctx, now.Add(3*time.Minute), 2*time.Minute, 10, 2, []string{"meta"})
	if err != nil || len(claimedAfterCrash) != 1 || claimedAfterCrash[0].Attempts != 0 || tokCrash == tok1 {
		t.Fatalf("expected crash-expired row re-claimed at attempts=0 with fresh token, got %+v tok1=%q tokCrash=%q err=%v", claimedAfterCrash, tok1, tokCrash, err)
	}

	// Clean-shutdown release restores immediate availability at attempts=0.
	if err := store.ReleaseAdConversionClaim(ctx, claimedAfterCrash[0].ID, tokCrash, now.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	claimed2, tok2, err := store.ClaimDueAdConversionOutbox(ctx, now.Add(3*time.Minute), 2*time.Minute, 10, 2, []string{"meta"})
	if err != nil || len(claimed2) != 1 || claimed2[0].Attempts != 0 || tok2 == tokCrash {
		t.Fatalf("expected released row re-claimed at attempts=0 with fresh token, got %+v tokCrash=%q tok2=%q err=%v", claimed2, tokCrash, tok2, err)
	}
	// Earlier lease token cannot mark the re-claimed row sent or failed.
	if err := store.MarkAdConversionSent(ctx, claimed2[0].ID, tok1, now.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkAdConversionRetryOrDead(ctx, claimed2[0].ID, tok1, "stale_fail", true, now.Add(3*time.Minute), 2, now.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := store.db.QueryRow(`SELECT status FROM ad_conversion_outbox WHERE id = ?`, claimed2[0].ID).Scan(&status); err != nil || status != AdConversionStatusPending {
		t.Fatalf("stale token tok1 mutated re-claimed row status=%q err=%v", status, err)
	}

	// One retryable failure increments attempts from 0 -> 1 while keeping status='failed'.
	if err := store.MarkAdConversionRetryOrDead(ctx, claimed2[0].ID, tok2, "transient_err", false, now.Add(4*time.Minute), 2, now.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	var attempts int
	if err := store.db.QueryRow(`SELECT status, attempts FROM ad_conversion_outbox WHERE id = ?`, claimed2[0].ID).Scan(&status, &attempts); err != nil || status != AdConversionStatusFailed || attempts != 1 {
		t.Fatalf("expected failed at attempts=1, status=%q attempts=%d err=%v", status, attempts, err)
	}
	// Re-claim after backoff still shows attempts=1.
	claimed3, tok3, err := store.ClaimDueAdConversionOutbox(ctx, now.Add(4*time.Minute), 2*time.Minute, 10, 2, []string{"meta"})
	if err != nil || len(claimed3) != 1 || claimed3[0].Attempts != 1 || tok3 == tok2 {
		t.Fatalf("expected re-claim at attempts=1, got %+v err=%v", claimed3, err)
	}

	// Refund cancels unsent rows.
	cancelled, err := store.CancelAdConversionsBySubscription(ctx, "sub_1", "revoked_before_send", now.Add(4*time.Minute))
	if err != nil || cancelled != 1 {
		t.Fatalf("CancelAdConversionsBySubscription cancelled=%d err=%v", cancelled, err)
	}
	if err := store.MarkAdConversionRetryOrDead(ctx, claimed3[0].ID, tok3, "late", false, now.Add(5*time.Minute), 2, now.Add(4*time.Minute)); err != nil {
		t.Fatal(err)
	}
	var payloadJSON string
	if err := store.db.QueryRow(`SELECT status, payload_json FROM ad_conversion_outbox WHERE id = ?`, claimed[0].ID).Scan(&status, &payloadJSON); err != nil || status != AdConversionStatusDead || payloadJSON != "{}" {
		t.Fatalf("expected dead with scrubbed payload after cancel, status=%q payload=%q err=%v", status, payloadJSON, err)
	}
	// sanitizeAdString intentionally drops U+FFFD replacement runes along with invalid UTF-8.
	if got := sanitizeAdString("ok\uFFFD!", 64); got != "ok!" {
		t.Fatalf("sanitizeAdString U+FFFD = %q, want %q", got, "ok!")
	}
}

func TestAdCheckoutAttributionClientIP(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

	// Consented IPv4-mapped public IP is persisted canonicalized.
	if err := store.SaveAdCheckoutAttribution(ctx, AdCheckoutAttribution{
		CheckoutSessionID: "cs_ip_ok",
		AccountID:         "acct_ip",
		MarketingConsent:  true,
		ConsentExplicit:   true,
		ClientIP:          "::ffff:1.1.1.1",
	}, now); err != nil {
		t.Fatal(err)
	}
	if err := store.BindAdAttributionSubscription(ctx, "acct_ip", "cs_ip_ok", "sub_ip_ok", now); err != nil {
		t.Fatal(err)
	}
	got, found, err := store.LookupAdAttributionForConversion(ctx, "sub_ip_ok", "acct_ip", now)
	if err != nil || !found || got.ClientIP != "1.1.1.1" {
		t.Fatalf("expected canonical 1.1.1.1, got found=%v ip=%q err=%v", found, got.ClientIP, err)
	}

	// Non-public, zoned, and invalid IPs are stripped on sanitize.
	for _, bad := range []string{"127.0.0.1", "10.0.0.5", "169.254.169.254", "fe80::1%eth0", "not-an-ip"} {
		s := SanitizeAdAttribution(AdCheckoutAttribution{MarketingConsent: true, ClientIP: bad})
		if s.ClientIP != "" {
			t.Fatalf("expected bad IP %q stripped, got %q", bad, s.ClientIP)
		}
	}

	// Consented IPv6 is canonicalized and persisted.
	v6 := SanitizeAdAttribution(AdCheckoutAttribution{MarketingConsent: true, ClientIP: "2606:4700:4700:0000::1111"})
	if v6.ClientIP != "2606:4700:4700::1111" {
		t.Fatalf("expected canonical IPv6, got %q", v6.ClientIP)
	}

	// Unconsented save strips client_ip.
	noConsent := SanitizeAdAttribution(AdCheckoutAttribution{MarketingConsent: false, ClientIP: "1.1.1.1"})
	if noConsent.ClientIP != "" {
		t.Fatalf("expected client_ip cleared without consent, got %q", noConsent.ClientIP)
	}

	// Explicit consent withdrawal wipes persisted client_ip.
	if err := store.SaveAdCheckoutAttribution(ctx, AdCheckoutAttribution{
		CheckoutSessionID: "cs_ip_ok",
		AccountID:         "acct_ip",
		MarketingConsent:  false,
		ConsentExplicit:   true,
	}, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	gotAfter, found, err := store.LookupAdAttributionForConversion(ctx, "sub_ip_ok", "acct_ip", now)
	if err != nil || !found || gotAfter.ClientIP != "" || gotAfter.MarketingConsent {
		t.Fatalf("expected client_ip wiped on withdrawal, got found=%v consent=%v ip=%q err=%v", found, gotAfter.MarketingConsent, gotAfter.ClientIP, err)
	}
}

func TestIsFirstPaidPostTrialInvoice(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

	insertCharge := func(accountID string, periodStartMs, periodEndMs int64, idemKey string) int64 {
		t.Helper()
		res, err := store.db.ExecContext(ctx, `
INSERT INTO plan_fee_charges (
    account_id, tier, event_type, model, price_credits, agents, funding,
    period_start_ms, period_end_ms, idempotency_key, created_at_utc
) VALUES (?, 'unlimited', 'renew', 'deepseek/deepseek-v4.1-flash-1214', 290000000, 1, 'stripe_subscription', ?, ?, ?, ?)`,
			accountID, periodStartMs, periodEndMs, idemKey, now.Format(unlimTSFmt),
		)
		if err != nil {
			t.Fatalf("insert charge %s: %v", idemKey, err)
		}
		id, err := res.LastInsertId()
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	insertInv := func(invID, subID, accountID string, chargeID, amountCents int64, kind string) {
		t.Helper()
		_, err := store.db.ExecContext(ctx, `
INSERT INTO unlimited_subscription_invoices (
    stripe_invoice_id, stripe_subscription_id, account_id, stripe_customer_id,
    charge_id, payment_intent_id, amount_cents, invoice_kind, created_at_utc
) VALUES (?, ?, ?, 'cus_1AbCdEf', ?, ?, ?, ?, ?)`,
			invID, subID, accountID, chargeID, "pi_"+invID, amountCents, kind, now.Format(unlimTSFmt),
		)
		if err != nil {
			t.Fatalf("insert invoice %s: %v", invID, err)
		}
	}
	revokeCharge := func(chargeID int64, accountID string) {
		t.Helper()
		_, err := store.db.ExecContext(ctx, `
INSERT INTO plan_fee_revocations (
    charge_id, account_id, reason, restore_credits, actor, idempotency_key, created_at_utc
) VALUES (?, ?, 'stripe_refund', 0, 'stripe_webhook', ?, ?)`,
			chargeID, accountID, "rev_"+invIDForCharge(chargeID), now.Format(unlimTSFmt),
		)
		if err != nil {
			t.Fatalf("revoke charge %d: %v", chargeID, err)
		}
	}

	const subReal = "sub_1AbCdEfGhIjKlMnO"
	const invDay2 = "in_1Day2AbCdEfGhIjK"
	const invMonth2 = "in_1Mon2AbCdEfGhIjK"

	// Empty or malformed IDs return false cleanly.
	for _, pair := range [][2]string{
		{"", invDay2},
		{subReal, ""},
		{"sub_bad!", invDay2},
		{subReal, "in_bad!"},
	} {
		if ok, err := store.IsFirstPaidPostTrialInvoice(ctx, pair[0], pair[1]); err != nil || ok {
			t.Fatalf("expected invalid pair %v false, got %v %v", pair, ok, err)
		}
	}

	// Ungranted row (charge_id=0), trial row, seat row, legacy :seat: row, and legacy trial row are ignored.
	cTrial := insertCharge("acct_pat", now.UnixMilli(), now.Add(24*time.Hour).UnixMilli(), "stripe:in_trial")
	cSeat := insertCharge("acct_pat", now.UnixMilli(), now.Add(30*24*time.Hour).UnixMilli(), "stripe:in_seat:seat:0")
	cLegacySeat := insertCharge("acct_pat", now.UnixMilli(), now.Add(30*24*time.Hour).UnixMilli(), "stripe:in_legseat:seat:0")
	cLegacyTrial := insertCharge("acct_pat", now.UnixMilli(), now.Add(24*time.Hour).UnixMilli(), "stripe:in_legtrial")
	insertInv("in_1TrialAbCdEfGhI", subReal, "acct_pat", cTrial, UnlimitedTrialFeeCents, "trial")
	insertInv("in_1RejectAbCdEfGh", subReal, "acct_pat", 0, UnlimitedMonthlyCentsPerSeat, "monthly")
	insertInv("in_1SeatAbCdEfGhIj", subReal, "acct_pat", cSeat, UnlimitedMonthlyCentsPerSeat, "seat")
	insertInv("in_1LegSeatAbCdEfG", subReal, "acct_pat", cLegacySeat, UnlimitedMonthlyCentsPerSeat, "")
	insertInv("in_1LegTrialAbCdEf", subReal, "acct_pat", cLegacyTrial, UnlimitedTrialFeeCents, "")

	for _, id := range []string{"in_1TrialAbCdEfGhI", "in_1RejectAbCdEfGh", "in_1SeatAbCdEfGhIj", "in_1LegSeatAbCdEfG", "in_1LegTrialAbCdEf"} {
		if ok, err := store.IsFirstPaidPostTrialInvoice(ctx, subReal, id); err != nil || ok {
			t.Fatalf("invoice %s must not match, got %v %v", id, ok, err)
		}
	}

	// Out-of-order charge_id vs period_start_ms: earlier period_start_ms wins even with higher charge_id.
	cMonth2 := insertCharge("acct_pat", now.Add(31*24*time.Hour).UnixMilli(), now.Add(61*24*time.Hour).UnixMilli(), "stripe:"+invMonth2)
	cDay2 := insertCharge("acct_pat", now.Add(24*time.Hour).UnixMilli(), now.Add(31*24*time.Hour).UnixMilli(), "stripe:"+invDay2)
	insertInv(invMonth2, subReal, "acct_pat", cMonth2, UnlimitedMonthlyCentsPerSeat, "monthly")
	insertInv(invDay2, subReal, "acct_pat", cDay2, UnlimitedMonthlyCentsPerSeat, "monthly")
	if ok, err := store.IsFirstPaidPostTrialInvoice(ctx, subReal, invDay2); err != nil || !ok {
		t.Fatalf("earlier period_start_ms invoice %s must match despite higher charge_id, got %v %v", invDay2, ok, err)
	}
	if ok, err := store.IsFirstPaidPostTrialInvoice(ctx, subReal, invMonth2); err != nil || ok {
		t.Fatalf("later period_start_ms invoice %s must not match, got %v %v", invMonth2, ok, err)
	}

	// Revoked first charge fails closed and MUST NOT promote Month-2+ as first post-trial invoice.
	revokeCharge(cDay2, "acct_pat")
	if ok, err := store.IsFirstPaidPostTrialInvoice(ctx, subReal, invDay2); err != nil || ok {
		t.Fatalf("revoked invoice %s must not match, got %v %v", invDay2, ok, err)
	}
	if ok, err := store.IsFirstPaidPostTrialInvoice(ctx, subReal, invMonth2); err != nil || ok {
		t.Fatalf("month-2 invoice %s must NOT be promoted after %s is revoked, got %v %v", invMonth2, invDay2, ok, err)
	}

	// Legacy empty invoice_kind with amount > trial fee qualifies on another subscription.
	const subLegacy = "sub_1LegAbCdEfGhIjKl"
	const invLegacy = "in_1LegPaidAbCdEfG"
	cLeg := insertCharge("acct_leg", now.UnixMilli(), now.Add(30*24*time.Hour).UnixMilli(), "stripe:"+invLegacy)
	insertInv(invLegacy, subLegacy, "acct_leg", cLeg, UnlimitedMonthlyCentsPerSeat, "")
	if ok, err := store.IsFirstPaidPostTrialInvoice(ctx, subLegacy, invLegacy); err != nil || !ok {
		t.Fatalf("legacy paid invoice must match, got %v %v", ok, err)
	}
}

func TestEnqueueAdConversionEventsSkipsCanceledAndRevoked(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

	// 1. Canceled subscription is atomically skipped.
	if _, err := store.db.ExecContext(ctx, `
INSERT INTO unlimited_subscriptions (
    account_id, stripe_subscription_id, stripe_customer_id, mode, status, agents,
    cancel_at_period_end, current_period_end_ms, created_at_utc, updated_at_utc
) VALUES ('acct_can', 'sub_1CanceledAbCdE', 'cus_1Can', 'trial', 'canceled', 1, 0, ?, ?, ?)`,
		now.Add(24*time.Hour).UnixMilli(), now.Format(unlimTSFmt), now.Format(unlimTSFmt),
	); err != nil {
		t.Fatal(err)
	}
	n, err := store.EnqueueAdConversionEvents(ctx, []AdConversionEvent{{
		EventKey: "google:paid_after_trial:sub_1CanceledAbCdE", Provider: "google",
		EventName: "unlimited_paid", EventID: "in_1CanInv", AccountID: "acct_can",
		StripeSubscriptionID: "sub_1CanceledAbCdE", StripeInvoiceID: "in_1CanInv",
		AmountCents: 2900, Currency: "USD", EventTimeSec: now.Unix(), PayloadJSON: `{}`,
	}}, now)
	if err != nil || n != 0 {
		t.Fatalf("expected canceled sub skipped atomically, got n=%d err=%v", n, err)
	}

	// 2. Active subscription whose invoice charge is revoked is atomically skipped.
	res, err := store.db.ExecContext(ctx, `
INSERT INTO plan_fee_charges (
    account_id, tier, event_type, model, price_credits, agents, funding,
    period_start_ms, period_end_ms, idempotency_key, created_at_utc
) VALUES ('acct_rev', 'unlimited', 'renew', 'deepseek/deepseek-v4.1-flash-1214', 290000000, 1, 'stripe_subscription', ?, ?, 'stripe:in_1RevInv', ?)`,
		now.UnixMilli(), now.Add(30*24*time.Hour).UnixMilli(), now.Format(unlimTSFmt),
	)
	if err != nil {
		t.Fatal(err)
	}
	chargeID, _ := res.LastInsertId()
	if _, err := store.db.ExecContext(ctx, `
INSERT INTO unlimited_subscription_invoices (
    stripe_invoice_id, stripe_subscription_id, account_id, stripe_customer_id,
    charge_id, payment_intent_id, amount_cents, invoice_kind, created_at_utc
) VALUES ('in_1RevInv', 'sub_1ActiveRevAbCd', 'acct_rev', 'cus_1Rev', ?, 'pi_1Rev', 2900, 'monthly', ?)`,
		chargeID, now.Format(unlimTSFmt),
	); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `
INSERT INTO plan_fee_revocations (
    charge_id, account_id, reason, restore_credits, actor, idempotency_key, created_at_utc
) VALUES (?, 'acct_rev', 'stripe_refund', 0, 'stripe_webhook', 'rev_1', ?)`,
		chargeID, now.Format(unlimTSFmt),
	); err != nil {
		t.Fatal(err)
	}
	n, err = store.EnqueueAdConversionEvents(ctx, []AdConversionEvent{{
		EventKey: "google:paid_after_trial:sub_1ActiveRevAbCd", Provider: "google",
		EventName: "unlimited_paid", EventID: "in_1RevInv", AccountID: "acct_rev",
		StripeSubscriptionID: "sub_1ActiveRevAbCd", StripeInvoiceID: "in_1RevInv",
		AmountCents: 2900, Currency: "USD", EventTimeSec: now.Unix(), PayloadJSON: `{}`,
	}}, now)
	if err != nil || n != 0 {
		t.Fatalf("expected revoked invoice skipped atomically, got n=%d err=%v", n, err)
	}

	// 3. Active unrevoked subscription & invoice inserts cleanly (n == 1).
	n, err = store.EnqueueAdConversionEvents(ctx, []AdConversionEvent{{
		EventKey: "google:paid_after_trial:sub_1ActiveOkAbCdE", Provider: "google",
		EventName: "unlimited_paid", EventID: "in_1OkInv", AccountID: "acct_ok",
		StripeSubscriptionID: "sub_1ActiveOkAbCdE", StripeInvoiceID: "in_1OkInv",
		AmountCents: 2900, Currency: "USD", EventTimeSec: now.Unix(), PayloadJSON: `{}`,
	}}, now)
	if err != nil || n != 1 {
		t.Fatalf("expected active unrevoked invoice inserted, got n=%d err=%v", n, err)
	}
}

func invIDForCharge(chargeID int64) string {
	return time.Unix(chargeID, 0).UTC().Format("20060102150405")
}
