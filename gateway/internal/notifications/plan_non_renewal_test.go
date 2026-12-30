package notifications

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

func TestRenderPlanNonRenewal(t *testing.T) {
	end := time.Date(2027, 1, 28, 15, 4, 0, 0, time.UTC)
	for tier, want := range map[string][2]string{
		"unlimited": {"Your Malibu Unlimited Plan will not renew", "Your Unlimited Plan ends on January 28, 2027, 15:04 UTC and will not renew."},
		"pass":      {"Your Malibu Pass will not renew", "Your Malibu Pass ends on January 28, 2027, 15:04 UTC and will not renew."},
		"pass_plus": {"Your Malibu Pass Plus will not renew", "Your Malibu Pass Plus ends on January 28, 2027, 15:04 UTC and will not renew."},
	} {
		subject, h, txt, ok := RenderPlanNonRenewal(tier, end, false, false)
		if !ok || subject != want[0] {
			t.Fatalf("%s: %v %q", tier, ok, subject)
		}
		for _, body := range []string{h, txt} {
			if !strings.Contains(body, want[1]) || !strings.Contains(body, "you will not be charged for it again") || strings.Contains(body, "{{") || strings.Contains(strings.ToLower(body), "unsubscribe") {
				t.Fatalf("%s body:\n%s", tier, body)
			}
		}
	}
	if _, _, _, ok := RenderPlanNonRenewal("other", end, false, false); ok {
		t.Fatal("unknown plan rendered")
	}
}

// The approved wording, in full.
func TestPlanNonRenewalWording(t *testing.T) {
	at := time.Date(2027, 1, 28, 15, 4, 0, 0, time.UTC)
	const link = "\n\nOpen Billing: https://malibu.tech/console/balance/\n\n---\nMalibu, about your plan. Reply to this email if you have a question.\n"
	for tier, names := range map[string][2]string{
		"unlimited": {"Your Malibu Unlimited Plan", "Your Unlimited Plan"},
		"pass":      {"Your Malibu Pass", "Your Malibu Pass"},
		"pass_plus": {"Your Malibu Pass Plus", "Your Malibu Pass Plus"},
	} {
		notRenewed := names[1] + " ends on January 28, 2027, 15:04 UTC and will not renew.\n\nWe have decided not to renew this plan. It keeps working until that date, and you will not be charged for it again. You do not need to do anything.\n\n"
		const payg = "After that date you can still use Malibu with pay as you go."
		ended := "We ended y" + strings.TrimPrefix(names[1], "Y") + " on January 28, 2027, 15:04 UTC.\n\nYou will not be charged for it again, and new subscriptions are not available for your account.\n\nYou can still use Malibu with pay as you go. To ask us to review this decision, reply to this email."
		for name, tc := range map[string]struct {
			ended, banned bool
			subject, text string
		}{
			"no ban": {false, false, names[0] + " will not renew", notRenewed + payg},
			"ban":    {false, true, names[0] + " will not renew", notRenewed + "New subscriptions are not available for your account. " + payg},
			"ended":  {true, true, names[0] + " has ended", ended},
		} {
			subject, h, txt, ok := RenderPlanNonRenewal(tier, at, tc.ended, tc.banned)
			if !ok || subject != tc.subject || txt != tc.text+link {
				t.Fatalf("%s, %s: %q\n%s", tier, name, subject, txt)
			}
			for _, part := range strings.Split(tc.text, "\n\n") {
				if !strings.Contains(h, ">"+part+"<") {
					t.Fatalf("%s, %s: HTML lacks %q", tier, name, part)
				}
			}
		}
	}
}

func TestPlanNonRenewalRunner(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	cfg := config.DefaultNotificationsConfig()
	cfg.Enabled = true
	var notices []PlanNonRenewalNotice
	for i := int64(1); i <= 103; i++ {
		notices = append(notices, PlanNonRenewalNotice{ID: i, AccountID: "acct_ok", Tier: "pass", PeriodEndUTC: "2027-01-28T15:04:00Z", LockedAtUTC: "2026-12-30T11:00:00.5Z"})
	}
	notices[1].PeriodEndUTC = "2026-12-30T11:59:00Z" // over
	notices[2].PeriodEndUTC = "soon"
	notices[3].AccountID = "acct_no_email"
	notices[4].Mode, notices[4].PeriodEndUTC, notices[4].EndedAtUTC = planEndedMode, "", "2026-12-31T00:10:00.5Z" // after the lock
	notices[5].Banned = true
	var cursors []int64
	fetch := func(_ context.Context, afterID int64, limit int) ([]PlanNonRenewalNotice, error) {
		cursors = append(cursors, afterID)
		page := notices[afterID:]
		return page[:min(limit, len(page))], nil
	}
	lookup := func(_ context.Context, a string) (PaymentRecipient, error) {
		return PaymentRecipient{Email: "buyer@example.com", Eligible: a == "acct_ok"}, nil
	}
	st, snd := &memPaymentEmailStore{rows: map[string]string{}}, &paymentRecordingSender{err: ErrTransientSend}
	r, err := NewPlanNonRenewalRunner(cfg, st, snd, fetch, lookup, nil)
	if err != nil {
		t.Fatal(err)
	}
	r.SetClock(func() time.Time { return now }, func(context.Context, time.Duration) error { return nil })

	// A passing send failure keeps nothing claimed, so the next poll retries.
	if _, err := r.RunOnce(context.Background()); err != nil || len(st.rows) != 0 {
		t.Fatalf("transient: rows=%d err=%v", len(st.rows), err)
	}
	snd.err, snd.msgs, cursors = nil, nil, nil
	res, err := r.RunOnce(context.Background())
	if err != nil || res.Sent != 100 || res.SkippedIneligible != 3 || len(cursors) != 2 || cursors[1] != 100 {
		t.Fatalf("run %+v cursors=%v err=%v", res, cursors, err)
	}
	m := snd.msgs[0]
	if !m.Transactional || m.UnsubscribeURL != "" || m.Subject != "Your Malibu Pass will not renew" || m.IdempotencyKey != "payment:nonrenewal:1:plan_non_renewal" || !strings.Contains(m.Text, "January 28, 2027") {
		t.Fatalf("message %+v", m)
	}
	if got := snd.msgs[1]; got.Subject != "Your Malibu Pass has ended" || !strings.Contains(got.Text, "on December 31, 2026, 00:10 UTC.") {
		t.Fatalf("ended message %+v", got)
	}
	const noNewPlans = "New subscriptions are not available"
	if strings.Contains(m.Text, noNewPlans) || !strings.Contains(snd.msgs[2].Text, noNewPlans) {
		t.Fatalf("ban sentence:\n%s\n%s", m.Text, snd.msgs[2].Text)
	}
	if st.rows["nonrenewal:103|"+storage.EmailTemplatePlanNonRenewal] != storage.EmailStatusSent {
		t.Fatal("last notice of the second page not sent")
	}
	if res, err := r.RunOnce(context.Background()); err != nil || res.Sent != 0 || res.AlreadyClaimed != 100 {
		t.Fatalf("repeat %+v %v", res, err)
	}
}
