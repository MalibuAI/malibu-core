package notifications

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

// The approved wording, in full.
func TestPassNonstopWording(t *testing.T) {
	const before = `Hi,

Your Malibu Pass ran almost nonstop for the last two days. That looks like automated use, not one person coding with their agent, and it appears to go against our Terms: https://malibu.tech/terms/#pass

This is not a normal speed limit on your plan. We slowed your Pass only because of this usage. It now handles one request at a time and has a lower hourly limit. It returns to normal after three days of regular use.

`
	const payg = `Pay-as-you-go is on for your account, so requests above the slower limit use your credits. You can turn it off in the Console.

`
	const after = `If this happens again, we may not renew your Pass.

For heavy all-day coding with your own agents, Malibu Unlimited is the right plan: https://malibu.tech/unlimited/
For bots, apps and other automation, use pay-as-you-go: https://malibu.tech/plans/

Did we get this wrong? Reply and tell us how you use your Pass.

The Malibu team
`
	for on, want := range map[bool]string{false: before + after, true: before + payg + after} {
		subject, h, txt := RenderPassNonstop(on)
		if subject != "We slowed your Malibu Pass because of nonstop use" || txt != want {
			t.Fatalf("payg=%v: %q\n%s", on, subject, txt)
		}
		for _, part := range []string{
			`<title>` + subject + `</title>`, `>appears to go against our Terms</strong>: <a href="https://malibu.tech/terms/#pass"`,
			`>This is not a normal speed limit on your plan.</strong> We slowed`, `>If this happens again, we may not renew your Pass.</strong></p>`,
			`<a href="https://malibu.tech/unlimited/"`, `</a><br>For bots, apps`, `<a href="https://malibu.tech/plans/"`, `>The Malibu team</p>`,
		} {
			if !strings.Contains(h, part) {
				t.Fatalf("payg=%v: HTML lacks %q\n%s", on, part, h)
			}
		}
		if strings.Contains(h, "Pay-as-you-go is on") != on || strings.Contains(h, "**") || strings.Contains(h, "{{") {
			t.Fatalf("payg=%v: HTML\n%s", on, h)
		}
	}
}

func TestPassNonstopRunner(t *testing.T) {
	ctx, cfg := context.Background(), config.DefaultNotificationsConfig()
	cfg.Enabled = true
	notices := []PassNonstopNotice{
		{ID: 1, AccountID: "acct_ok", Tier: "pass", SlowedAtUTC: "2026-11-03T01:00:00Z"},
		{ID: 2, AccountID: "acct_no_email", Tier: "pass", SlowedAtUTC: "2026-11-03T01:00:00Z"},
		{ID: 3, AccountID: "acct_ok", Tier: "pass_plus", SlowedAtUTC: "2026-11-03T01:00:00Z", PaygFallback: true},
		{ID: 4, AccountID: "acct_ok", Tier: "pass", SlowedAtUTC: "2026-11-03T01:00:00Z"},
	}
	for i := range notices {
		notices[i].ConsecutiveDays, notices[i].ReleaseDays = 2, 3
	}
	fetch := func(_ context.Context, afterID int64, limit int) ([]PassNonstopNotice, error) {
		if limit == 1 && afterID == 3 { // released between the page and the send
			return nil, nil
		}
		page := notices[afterID:]
		return page[:min(limit, len(page))], nil
	}
	lookup := func(_ context.Context, a string) (PaymentRecipient, error) {
		return PaymentRecipient{Email: "buyer@example.com", Eligible: a == "acct_ok"}, nil
	}
	st, snd := &memPaymentEmailStore{rows: map[string]string{}}, &paymentRecordingSender{}
	var reported []int64
	warnings := PassNonstopWarnings{
		Sent: func(_ context.Context, id, tmpl string) (bool, error) {
			return st.rows[id+"|"+tmpl] == storage.EmailStatusSent, nil
		},
		Report: func(_ context.Context, id int64) error { reported = append(reported, id); return nil },
	}
	r, err := NewPassNonstopRunner(cfg, st, snd, fetch, warnings, lookup, nil)
	if err != nil {
		t.Fatal(err)
	}
	r.SetClock(func() time.Time { return time.Date(2026, 11, 3, 2, 0, 0, 0, time.UTC) }, func(context.Context, time.Duration) error { return nil })
	res, err := r.RunOnce(ctx)
	if err != nil || res.Sent != 2 || res.SkippedIneligible != 1 || res.NoLongerEligible != 1 || len(snd.msgs) != 2 {
		t.Fatalf("run %+v %v", res, err)
	}
	if m := snd.msgs[0]; !m.Transactional || m.IdempotencyKey != "payment:passnonstop:1:pass_nonstop_slowdown" || strings.Contains(m.Text, "Pay-as-you-go is on") {
		t.Fatalf("message %+v", m)
	}
	if !strings.Contains(snd.msgs[1].Text, "Pay-as-you-go is on") {
		t.Fatalf("message %+v", snd.msgs[1])
	}
	if st.rows["passnonstop:1|"+storage.EmailTemplatePassNonstop] != storage.EmailStatusSent {
		t.Fatalf("log %v", st.rows)
	}
	if len(reported) != 0 {
		t.Fatalf("reported before the send: %v", reported)
	}
	if res, err := r.RunOnce(ctx); err != nil || res.Sent != 0 || res.AlreadyClaimed != 2 {
		t.Fatalf("repeat %+v %v", res, err)
	}
	// Only emails that went out count as a warning, not the one without an address.
	if !slices.Equal(reported, []int64{1, 3}) {
		t.Fatalf("reported %v", reported)
	}

	// The email names two and three days, so other limits send nothing.
	notices[0].ReleaseDays, st.rows = 4, map[string]string{}
	if res, err := r.RunOnce(ctx); err == nil || res.Sent != 0 || len(snd.msgs) != 2 {
		t.Fatalf("other limits %+v %v", res, err)
	}
}

func TestPassNonstopNonRenewalWording(t *testing.T) {
	end := time.Date(2027, 2, 3, 4, 5, 0, 0, time.UTC)
	subject, h, txt := RenderPassNonstopNonRenewal(end)
	if subject != "Your Malibu Pass will not renew" {
		t.Fatal(subject)
	}
	for _, want := range []string{"February 3, 2027, 04:05 UTC", "It happened again", "at the slower speed", "You can still use Unlimited", "reply to this email"} {
		if !strings.Contains(txt, want) || !strings.Contains(strings.ReplaceAll(h, "&#39;", "'"), want) {
			t.Errorf("missing %q", want)
		}
	}
	if strings.Contains(txt+h, "{{") || strings.Contains(txt, "**") {
		t.Fatal("unfilled template")
	}
}
