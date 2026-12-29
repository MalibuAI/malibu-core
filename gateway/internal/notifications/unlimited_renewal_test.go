package notifications

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/storage"
)

func TestRenderUnlimitedRenewalReminder(t *testing.T) {
	end := time.Date(2027, 1, 28, 9, 30, 0, 0, time.UTC)
	subject, htmlBody, text := RenderUnlimitedRenewalReminder(end, 58_000_000, "https://api.malibu.tech/u?token=a&b")
	if subject == "" {
		t.Fatal("no subject")
	}
	for _, body := range []string{htmlBody, text} {
		for _, want := range []string{"January 28, 2027, 09:30 UTC", "$58 once", UnlimitedRenewURL, "Alipay, WeChat Pay"} {
			if !strings.Contains(strings.ReplaceAll(body, "&amp;", "&"), want) {
				t.Errorf("missing %q", want)
			}
		}
		if strings.Contains(body, "{{") {
			t.Error("unfilled placeholder")
		}
	}
	if !strings.Contains(htmlBody, "token=a&amp;b") || !strings.Contains(text, "token=a&b") {
		t.Error("unsubscribe link escaping")
	}
}

func TestUnlimitedRenewalReminderSendsOncePerPeriod(t *testing.T) {
	now := time.Date(2027, 1, 26, 1, 0, 0, 0, time.UTC)
	signer, err := NewTokenSigner(strings.Repeat("s", 32))
	if err != nil {
		t.Fatal(err)
	}
	periods := []UnlimitedEndingPeriod{
		{ID: 7, AccountID: "acct_1", PeriodEndUTC: "2027-01-28T09:30:00Z", Seats: 1, PriceCredits: 29_000_000},
		{ID: 8, AccountID: "acct_bad", PeriodEndUTC: "soon", PriceCredits: 29_000_000},
	}
	store, sender := newFakeNudgeStore(), &fakeNudgeSender{}
	runner, err := NewUnlimitedRenewalReminderRunner(testNudgeConfig(false), store, sender, signer,
		func(context.Context, int64, int) ([]UnlimitedEndingPeriod, error) { return periods, nil },
		func(_ context.Context, acct string) (TrialRecipient, error) {
			return TrialRecipient{Email: acct + "@example.com", Eligible: true}, nil
		}, nil)
	if err != nil {
		t.Fatal(err)
	}
	runner.SetClock(func() time.Time { return now }, func(context.Context, time.Duration) error { return nil })
	// A provider outage or a shutdown does not lose the reminder.
	for _, outage := range []error{ErrTransientSend, context.Canceled} {
		sender.err = outage
		if res, err := runner.RunOnce(context.Background()); err != nil || res.Failed != 1 {
			t.Fatalf("%v: %+v err=%v", outage, res, err)
		}
	}
	sender.err = nil
	if res, err := runner.RunOnce(context.Background()); err != nil || res.Sent != 1 || res.SkippedIneligible != 1 {
		t.Fatalf("first pass %+v err=%v", res, err)
	}
	now = now.Add(26 * time.Hour)
	if res, err := runner.RunOnce(context.Background()); err != nil || res.Sent != 0 || res.AlreadyClaimed != 1 {
		t.Fatalf("next day %+v err=%v", res, err)
	}
	if len(sender.sent) != 1 || sender.sent[0].IdempotencyKey != "unlimited-renewal-reminder:acct_1:period-7" || !strings.Contains(sender.sent[0].Text, "$29 once") {
		t.Fatalf("sent %+v", sender.sent)
	}
	if !strings.Contains(store.results[0], "|"+storage.EmailTemplateUnlimitedRenewalReminder+"|2027-01-28|sent|") {
		t.Fatalf("results %v", store.results)
	}
}
