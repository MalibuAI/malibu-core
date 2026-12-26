package notifications

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

func TestFormatPaymentAmountUSD(t *testing.T) {
	cases := []struct {
		credits int64
		want    string
	}{
		{9_000_000, "9"},
		{19_000_000, "19"},
		{19_500_000, "19.50"},
		{1_010_000, "1.01"},
		{1_234_500, "1.2345"},
		{0, "0"},
		{-5, "0"},
	}
	for _, tc := range cases {
		if got := FormatPaymentAmountUSD(tc.credits); got != tc.want {
			t.Fatalf("FormatPaymentAmountUSD(%d) = %q, want %q", tc.credits, got, tc.want)
		}
	}
}

func TestRenderPaymentEmailTemplatesAndBrandRules(t *testing.T) {
	banned := []string{
		"—", "&mdash;",
		"delve", "foster", "leverage", "utilize", "facilitate", "empower",
		"streamline", "robust", "cutting-edge", "game changer", "tapestry",
		"realm", "beacon", "paramount", "transformative", "supercharge", "harness",
		"Wholesale Pass",
	}
	at := "2026-12-26T03:15:00Z"

	tests := []struct {
		name        string
		ev          PaymentEvent
		wantTmpl    string
		wantSubject string
		wantHasUses bool
		wantContain []string
	}{
		{
			name: "manual card top-up",
			ev: PaymentEvent{
				EventID: "prepaid:stripe:tx:stripe:pi_1", Kind: "prepaid_topup",
				AccountID: "acct_1", Rail: "card", AmountCredits: 19_000_000,
				Reference: "pi_1<script>", OccurredAtUTC: at,
			},
			wantTmpl:    storage.EmailTemplatePaymentTopUpConfirmed,
			wantSubject: "Your $19 Malibu balance is ready",
			wantHasUses: true,
			wantContain: []string{"Prepaid balance top-up", "Card", "https://malibu.tech/console/images", "https://malibu.tech/console/videos", "https://malibu.tech/console/keys", "https://malibu.tech/console/chat", "https://malibu.tech/console/balance", "logo-mark-white.png", "#143A45", "#F76B57", "#4BBBD0"},
		},
		{
			name: "base usdc top-up",
			ev: PaymentEvent{
				EventID: "prepaid:0xa:tx:0x1", Kind: "prepaid_topup",
				AccountID: "acct_1", Rail: "base_usdc", AmountCredits: 9_000_000,
				Reference: "0xabc123", OccurredAtUTC: at,
			},
			wantTmpl:    storage.EmailTemplatePaymentTopUpConfirmed,
			wantSubject: "Your $9 Malibu balance is ready",
			wantHasUses: true,
			wantContain: []string{"USDC on Base"},
		},
		{
			name: "tron usdt top-up",
			ev: PaymentEvent{
				EventID: "prepaid:Ta:tx:tron_trc20:abc", Kind: "prepaid_topup",
				AccountID: "acct_1", Rail: "tron_usdt", AmountCredits: 15_000_000,
				Reference: "tron_ref", OccurredAtUTC: at,
			},
			wantTmpl:    storage.EmailTemplatePaymentTopUpConfirmed,
			wantSubject: "Your $15 Malibu balance is ready",
			wantHasUses: true,
			wantContain: []string{"USDT on Tron"},
		},
		{
			name: "x402 top-up",
			ev: PaymentEvent{
				EventID: "prepaid:0xb:nonce1", Kind: "prepaid_topup",
				AccountID: "acct_1", Rail: "x402", AmountCredits: 5_000_000,
				Reference: "x402_ref", OccurredAtUTC: at,
			},
			wantTmpl:    storage.EmailTemplatePaymentTopUpConfirmed,
			wantSubject: "Your $5 Malibu balance is ready",
			wantHasUses: true,
			wantContain: []string{"x402"},
		},
		{
			name: "auto-recharge compact",
			ev: PaymentEvent{
				EventID: "prepaid:stripe:tx:stripe:pi_ar", Kind: "auto_recharge",
				AccountID: "acct_1", Rail: "auto_recharge", AmountCredits: 25_000_000,
				Reference: "pi_ar", OccurredAtUTC: at,
			},
			wantTmpl:    storage.EmailTemplatePaymentAutoRechargeConfirmed,
			wantSubject: "Auto-recharge complete: $25 added to Malibu",
			wantHasUses: false,
			wantContain: []string{"Auto-recharge", "View Balance", "https://malibu.tech/console/balance"},
		},
		{
			name: "malibu plan",
			ev: PaymentEvent{
				EventID: "plan:42", Kind: "malibu_plan",
				AccountID: "acct_1", Rail: "plan_balance", AmountCredits: 49_000_000,
				Tier: "pro", EventType: "subscribe", Reference: "PLAN-42", OccurredAtUTC: at,
			},
			wantTmpl:    storage.EmailTemplatePaymentPlanConfirmed,
			wantSubject: "Your Malibu Pro Plan is active",
			wantHasUses: true,
			wantContain: []string{"Your Pro Plan is active.", "Malibu Pro Plan", "credited as non-expiring balance"},
		},
		{
			name: "unlimited monthly",
			ev: PaymentEvent{
				EventID: "unlimited:in_1", Kind: "unlimited_invoice",
				AccountID: "acct_1", Rail: "unlimited_card", AmountCredits: 29_000_000,
				Tier: "unlimited", EventType: "monthly", Reference: "in_1", OccurredAtUTC: at,
			},
			wantTmpl:    storage.EmailTemplatePaymentUnlimitedConfirmed,
			wantSubject: "Your Malibu Unlimited subscription is active",
			wantHasUses: false,
			wantContain: []string{"Malibu Unlimited (monthly)", "https://malibu.tech/unlimited/#setup", "https://malibu.tech/console/keys"},
		},
		{
			name: "unlimited seat",
			ev: PaymentEvent{
				EventID: "unlimited:in_seat", Kind: "unlimited_invoice",
				AccountID: "acct_1", Rail: "unlimited_card", AmountCredits: 14_500_000,
				Tier: "unlimited", EventType: "seat", Reference: "in_seat", OccurredAtUTC: at,
			},
			wantTmpl:    storage.EmailTemplatePaymentUnlimitedConfirmed,
			wantSubject: "Malibu Unlimited seat added",
			wantHasUses: false,
			wantContain: []string{"Malibu Unlimited (seat)", "$14.50", "additional seat is ready"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tmpl, subj, htmlBody, textBody, ok := RenderPaymentEmail(tc.ev)
			if !ok {
				t.Fatal("expected ok=true")
			}
			if tmpl != tc.wantTmpl || subj != tc.wantSubject {
				t.Fatalf("got tmpl=%q subj=%q, want %q %q", tmpl, subj, tc.wantTmpl, tc.wantSubject)
			}
			if strings.Contains(htmlBody, "<script>") {
				t.Fatalf("unescaped script tag in HTML: %s", htmlBody)
			}
			hasUses := strings.Contains(htmlBody, "Three good first uses")
			if hasUses != tc.wantHasUses {
				t.Fatalf("hasUses=%v, want %v", hasUses, tc.wantHasUses)
			}
			for _, want := range tc.wantContain {
				if !strings.Contains(htmlBody, want) {
					t.Fatalf("HTML missing %q", want)
				}
			}
			combined := strings.ToLower(subj + "\n" + htmlBody + "\n" + textBody)
			for _, b := range banned {
				if strings.Contains(combined, strings.ToLower(b)) {
					t.Fatalf("template %s contains banned string %q", tc.name, b)
				}
			}
		})
	}
}

type memPaymentEmailStore struct {
	rows map[string]string
}

func (m *memPaymentEmailStore) ClaimPaymentEmail(_ context.Context, eventID, template, _, _ string, _ time.Time) (bool, error) {
	k := eventID + "|" + template
	if _, exists := m.rows[k]; exists {
		return false, nil
	}
	m.rows[k] = storage.EmailStatusFailed
	return true, nil
}
func (m *memPaymentEmailStore) FinishPaymentEmail(_ context.Context, eventID, template, status, _ string, _ time.Time) error {
	m.rows[eventID+"|"+template] = status
	return nil
}
func (m *memPaymentEmailStore) ReleasePaymentEmailClaim(_ context.Context, eventID, template string) error {
	delete(m.rows, eventID+"|"+template)
	return nil
}

type paymentRecordingSender struct {
	msgs []Message
	err  error
}

func (r *paymentRecordingSender) Send(_ context.Context, msg Message) (string, error) {
	r.msgs = append(r.msgs, msg)
	if r.err != nil {
		return "", r.err
	}
	return "resend_id_1", nil
}

func TestPaymentEmailRunnerLifecycle(t *testing.T) {
	now := time.Date(2026, 12, 26, 4, 0, 0, 0, time.UTC)
	events := []PaymentEvent{
		{EventID: "prepaid:stripe:tx:stripe:pi_1", Kind: "prepaid_topup", AccountID: "acct_ok", Rail: "card", AmountCredits: 19_000_000, Reference: "pi_1", OccurredAtUTC: now.Add(-5 * time.Minute).Format(time.RFC3339)},
		{EventID: "prepaid:stripe:tx:stripe:pi_2", Kind: "prepaid_topup", AccountID: "acct_blocked", Rail: "card", AmountCredits: 19_000_000, Reference: "pi_2", OccurredAtUTC: now.Add(-4 * time.Minute).Format(time.RFC3339)},
	}
	store := &memPaymentEmailStore{rows: map[string]string{}}
	sender := &paymentRecordingSender{}
	cfg := config.DefaultNotificationsConfig()
	cfg.Enabled = true
	runner, err := NewPaymentEmailRunner(cfg, store, sender,
		func(context.Context, int, int, string, string) ([]PaymentEvent, error) { return events, nil },
		func(_ context.Context, acct string) (PaymentRecipient, error) {
			if acct == "acct_ok" {
				return PaymentRecipient{Email: "buyer@example.com", Eligible: true}, nil
			}
			return PaymentRecipient{Eligible: false}, nil
		},
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	lookupCalls := 0
	runner.SetClaimReader(func(_ context.Context, eventID, template string) (bool, error) {
		_, exists := store.rows[eventID+"|"+template]
		return exists, nil
	})
	runner.lookup = func(_ context.Context, acct string) (PaymentRecipient, error) {
		lookupCalls++
		if acct == "acct_ok" {
			return PaymentRecipient{Email: "buyer@example.com", Eligible: true}, nil
		}
		return PaymentRecipient{Eligible: false}, nil
	}
	runner.SetClock(func() time.Time { return now }, func(context.Context, time.Duration) error { return nil })

	res, err := runner.RunOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Sent != 1 || res.SkippedIneligible != 1 {
		t.Fatalf("first run = %+v", res)
	}
	if len(sender.msgs) != 1 || !sender.msgs[0].Transactional || sender.msgs[0].UnsubscribeURL != "" {
		t.Fatalf("sent msg = %+v", sender.msgs)
	}
	if want := "payment:prepaid:stripe:tx:stripe:pi_1:payment_topup_confirmed"; sender.msgs[0].IdempotencyKey != want {
		t.Fatalf("idempotency key = %q, want %q", sender.msgs[0].IdempotencyKey, want)
	}

	// Second run must not double-send and skips recipient lookup for already-claimed event.
	callsBefore := lookupCalls
	res2, err := runner.RunOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res2.Sent != 0 || res2.AlreadyClaimed != 1 {
		t.Fatalf("second run = %+v", res2)
	}
	if lookupCalls != callsBefore+1 {
		t.Fatalf("expected only ineligible event to be looked up, delta=%d", lookupCalls-callsBefore)
	}

	// Long Idempotency-Key is hashed cleanly within Resend's 256-char limit.
	longKey := paymentIdempotencyKey("prepaid:x402:"+strings.Repeat("x", 300), storage.EmailTemplatePaymentTopUpConfirmed)
	if len(longKey) > 256 || !strings.HasPrefix(longKey, "payment:sha256:") {
		t.Fatalf("long idempotency key invalid: len=%d key=%s", len(longKey), longKey)
	}

	// DryRun sends nothing and records no claims.
	dryCfg := cfg
	dryCfg.DryRun = true
	dryStore := &memPaymentEmailStore{rows: map[string]string{}}
	drySender := &paymentRecordingSender{}
	dryRunner, _ := NewPaymentEmailRunner(dryCfg, dryStore, drySender,
		func(context.Context, int, int, string, string) ([]PaymentEvent, error) { return events[:1], nil },
		func(context.Context, string) (PaymentRecipient, error) {
			return PaymentRecipient{Email: "buyer@example.com", Eligible: true}, nil
		},
		nil,
	)
	dryRes, err := dryRunner.RunOnce(context.Background())
	if err != nil || dryRes.DryRun != 1 || len(drySender.msgs) != 0 || len(dryStore.rows) != 0 {
		t.Fatalf("dry run = %+v msgs=%d rows=%d err=%v", dryRes, len(drySender.msgs), len(dryStore.rows), err)
	}

	// ErrProviderStop pauses until next UTC day AND releases the un-sent claim.
	stopStore := &memPaymentEmailStore{rows: map[string]string{}}
	stopSender := &paymentRecordingSender{err: ErrProviderStop}
	stopRunner, _ := NewPaymentEmailRunner(cfg, stopStore, stopSender,
		func(context.Context, int, int, string, string) ([]PaymentEvent, error) { return events[:1], nil },
		func(context.Context, string) (PaymentRecipient, error) {
			return PaymentRecipient{Email: "buyer@example.com", Eligible: true}, nil
		},
		nil,
	)
	stopRunner.SetClock(func() time.Time { return now }, func(context.Context, time.Duration) error { return nil })
	stopRunner.tick(context.Background())
	if stopRunner.stoppedUntil.IsZero() || !stopRunner.stoppedUntil.After(now) {
		t.Fatalf("expected stoppedUntil after now, got %v", stopRunner.stoppedUntil)
	}
	if len(stopStore.rows) != 0 {
		t.Fatalf("expected ErrProviderStop to release claim, got rows=%v", stopStore.rows)
	}

	// ErrTransientSend releases claim without aborting pass, and retry succeeds.
	transStore := &memPaymentEmailStore{rows: map[string]string{}}
	transSender := &paymentRecordingSender{err: ErrTransientSend}
	transRunner, _ := NewPaymentEmailRunner(cfg, transStore, transSender,
		func(context.Context, int, int, string, string) ([]PaymentEvent, error) { return events[:1], nil },
		func(context.Context, string) (PaymentRecipient, error) {
			return PaymentRecipient{Email: "buyer@example.com", Eligible: true}, nil
		},
		nil,
	)
	transRunner.SetClock(func() time.Time { return now }, func(context.Context, time.Duration) error { return nil })
	transRes1, err := transRunner.RunOnce(context.Background())
	if err != nil || transRes1.Failed != 1 || len(transStore.rows) != 0 {
		t.Fatalf("transient fail should release claim and continue: res=%+v rows=%v err=%v", transRes1, transStore.rows, err)
	}
	transSender.err = nil
	transRes2, err := transRunner.RunOnce(context.Background())
	if err != nil || transRes2.Sent != 1 {
		t.Fatalf("retry after transient fail should send: res=%+v err=%v", transRes2, err)
	}

	// Pagination drains past 100 events without starvation.
	var allEvents []PaymentEvent
	for i := 0; i < 105; i++ {
		allEvents = append(allEvents, PaymentEvent{
			EventID:       "plan:" + string(rune('a'+(i%26))) + ":" + time.Duration(i).String(),
			Kind:          "malibu_plan",
			AccountID:     "acct_page",
			Rail:          "plan_balance",
			AmountCredits: 9_000_000,
			Tier:          "starter",
			EventType:     "subscribe",
			Reference:     "PLAN-X",
			OccurredAtUTC: now.Add(-50*time.Minute + time.Duration(i)*time.Second).Format(time.RFC3339Nano),
		})
	}
	pageStore := &memPaymentEmailStore{rows: map[string]string{}}
	pageSender := &paymentRecordingSender{}
	fetches := 0
	pageRunner, _ := NewPaymentEmailRunner(cfg, pageStore, pageSender,
		func(_ context.Context, _, limit int, afterTS, afterID string) ([]PaymentEvent, error) {
			fetches++
			if afterTS == "" {
				return allEvents[:limit], nil
			}
			return allEvents[limit:], nil
		},
		func(context.Context, string) (PaymentRecipient, error) {
			return PaymentRecipient{Email: "buyer@example.com", Eligible: true}, nil
		},
		nil,
	)
	pageRunner.SetClock(func() time.Time { return now }, func(context.Context, time.Duration) error { return nil })
	pageRes, err := pageRunner.RunOnce(context.Background())
	if err != nil || fetches != 2 || pageRes.Sent != 105 {
		t.Fatalf("pagination = %+v fetches=%d err=%v", pageRes, fetches, err)
	}

	// Primary lookup skips newly blocked account and releases on transient error.
	primStore := &memPaymentEmailStore{rows: map[string]string{}}
	primSender := &paymentRecordingSender{}
	primRunner, _ := NewPaymentEmailRunner(cfg, primStore, primSender,
		func(context.Context, int, int, string, string) ([]PaymentEvent, error) { return events[:1], nil },
		func(context.Context, string) (PaymentRecipient, error) {
			return PaymentRecipient{Email: "buyer@example.com", Eligible: true}, nil
		},
		nil,
	)
	primRunner.SetPrimaryLookup(func(context.Context, string) (PaymentRecipient, error) {
		return PaymentRecipient{}, errors.New("db busy")
	})
	if _, err := primRunner.RunOnce(context.Background()); err == nil || len(primStore.rows) != 0 {
		t.Fatalf("primary error should return err and release claim: err=%v rows=%v", err, primStore.rows)
	}
	primRunner.SetPrimaryLookup(func(context.Context, string) (PaymentRecipient, error) {
		return PaymentRecipient{Eligible: false}, nil
	})
	primRes, err := primRunner.RunOnce(context.Background())
	if err != nil || primRes.NoLongerEligible != 1 || len(primSender.msgs) != 0 {
		t.Fatalf("primary ineligible: res=%+v msgs=%d err=%v", primRes, len(primSender.msgs), err)
	}
}
