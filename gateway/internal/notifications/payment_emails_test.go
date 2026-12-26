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
			wantContain: []string{"Malibu Unlimited (seat)", "$14.50"},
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
		func(context.Context, int, int) ([]PaymentEvent, error) { return events, nil },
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

	// Second run must not double-send.
	res2, err := runner.RunOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res2.Sent != 0 || res2.AlreadyClaimed != 1 {
		t.Fatalf("second run = %+v", res2)
	}

	// DryRun sends nothing and records no claims.
	dryCfg := cfg
	dryCfg.DryRun = true
	dryStore := &memPaymentEmailStore{rows: map[string]string{}}
	drySender := &paymentRecordingSender{}
	dryRunner, _ := NewPaymentEmailRunner(dryCfg, dryStore, drySender,
		func(context.Context, int, int) ([]PaymentEvent, error) { return events[:1], nil },
		func(context.Context, string) (PaymentRecipient, error) {
			return PaymentRecipient{Email: "buyer@example.com", Eligible: true}, nil
		},
		nil,
	)
	dryRes, err := dryRunner.RunOnce(context.Background())
	if err != nil || dryRes.DryRun != 1 || len(drySender.msgs) != 0 || len(dryStore.rows) != 0 {
		t.Fatalf("dry run = %+v msgs=%d rows=%d err=%v", dryRes, len(drySender.msgs), len(dryStore.rows), err)
	}

	// ErrProviderStop pauses until next UTC day.
	stopStore := &memPaymentEmailStore{rows: map[string]string{}}
	stopSender := &paymentRecordingSender{err: errors.New("boom")}
	stopSender.err = ErrProviderStop
	stopRunner, _ := NewPaymentEmailRunner(cfg, stopStore, stopSender,
		func(context.Context, int, int) ([]PaymentEvent, error) { return events[:1], nil },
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
}
