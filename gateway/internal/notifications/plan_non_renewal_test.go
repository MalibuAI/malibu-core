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

func TestRenderPlanNonRenewal(t *testing.T) {
	end := time.Date(2027, 1, 28, 15, 4, 0, 0, time.UTC)
	for tier, want := range map[string][2]string{
		"unlimited": {"Your Malibu Unlimited Plan will not renew", "Your Unlimited Plan ends on January 28, 2027, 15:04 UTC and will not renew."},
		"pass":      {"Your Malibu Pass will not renew", "Your Malibu Pass ends on January 28, 2027, 15:04 UTC and will not renew."},
		"pass_plus": {"Your Malibu Pass Plus will not renew", "Your Malibu Pass Plus ends on January 28, 2027, 15:04 UTC and will not renew."},
	} {
		subject, h, txt, ok := RenderPlanNonRenewal(tier, end, false, false, false)
		if !ok || subject != want[0] {
			t.Fatalf("%s: %v %q", tier, ok, subject)
		}
		for _, body := range []string{h, txt} {
			if !strings.Contains(body, want[1]) || !strings.Contains(body, "you will not be charged for it again") || strings.Contains(body, "{{") || strings.Contains(strings.ToLower(body), "unsubscribe") {
				t.Fatalf("%s body:\n%s", tier, body)
			}
		}
	}
	if _, _, _, ok := RenderPlanNonRenewal("other", end, false, false, false); ok {
		t.Fatal("unknown plan rendered")
	}
	if _, _, _, ok := RenderPlanNonRenewal("pass", end, true, false, false); ok {
		t.Fatal("an ended plan that can be bought again has no text")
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
		endedUnpaid := names[1] + " ended on January 28, 2027, 15:04 UTC.\n\nWe have decided not to renew this plan. Its last payment did not go through, so it ended right away. You will not be charged for it again, and you cannot buy this plan again.\n\nYou can still use Malibu with pay as you go. To ask us to review this decision, reply to this email."
		for name, tc := range map[string]struct {
			ended, banned, noRebuy bool
			subject, text          string
		}{
			"automatic or older coordinator": {false, false, false, names[0] + " will not renew", notRenewed + payg},
			"operator, no ban":               {false, false, true, names[0] + " will not renew", notRenewed + "You cannot buy this plan again. " + payg},
			"operator, ban":                  {false, true, true, names[0] + " will not renew", notRenewed + "New subscriptions are not available for your account. " + payg},
			"ban":                            {false, true, false, names[0] + " will not renew", notRenewed + "New subscriptions are not available for your account. " + payg},
			"ended, ban":                     {true, true, true, names[0] + " has ended", ended},
			"ended, no ban":                  {true, false, true, names[0] + " has ended", endedUnpaid},
		} {
			subject, h, txt, ok := RenderPlanNonRenewal(tier, at, tc.ended, tc.banned, tc.noRebuy)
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
	notices[4].Banned = true
	notices[5].Banned = true
	notices[6].Source = "operator"
	notices[7].Mode, notices[7].EndedAtUTC, notices[7].Source = planEndedMode, "2026-12-30T11:00:03Z", "operator"
	notices[8].Mode, notices[8].EndedAtUTC = planEndedMode, "2026-12-30T11:00:03Z" // older coordinator
	notices[9].Source = "automatic"
	var cursors []int64
	fetch := func(_ context.Context, afterID int64, limit int) ([]PlanNonRenewalNotice, error) {
		if limit > 1 { // not the check right before a send
			cursors = append(cursors, afterID)
		}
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
	// Notices that keep failing do not hold up the later ones: the next pass
	// goes on after them, and the one after it starts at the first again.
	for _, want := range []int64{6, 10, 0} {
		cursors = nil
		if want == 10 {
			snd.err = nil
		}
		if _, err := r.RunOnce(context.Background()); err != nil || cursors[0] != want {
			t.Fatalf("pass after failures: cursors=%v err=%v, want %d", cursors, err, want)
		}
	}
	st.rows = map[string]string{}
	snd.err, snd.msgs, cursors = nil, nil, nil
	res, err := r.RunOnce(context.Background())
	if err != nil || res.Sent != 99 || res.SkippedIneligible != 4 || len(cursors) != 2 || cursors[1] != 100 {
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
	const noRebuy = "You cannot buy this plan again. "
	for i, want := range map[int]bool{0: false, 2: false, 3: true, 5: false} {
		if strings.Contains(snd.msgs[i].Text, noRebuy) != want {
			t.Fatalf("message %d:\n%s", i, snd.msgs[i].Text)
		}
	}
	if got := snd.msgs[4]; got.Subject != "Your Malibu Pass has ended" || !strings.Contains(got.Text, "Its last payment did not go through") {
		t.Fatalf("unpaid message %+v", got)
	}
	if st.rows["nonrenewal:103|"+storage.EmailTemplatePlanNonRenewal] != storage.EmailStatusSent {
		t.Fatal("last notice of the second page not sent")
	}
	if res, err := r.RunOnce(context.Background()); err != nil || res.Sent != 0 || res.AlreadyClaimed != 99 {
		t.Fatalf("repeat %+v %v", res, err)
	}
}

// A notice that changes between the page and its send is not sent, and stays
// unclaimed for the next pass.
func TestPlanNonRenewalNoticeCheckedBeforeSend(t *testing.T) {
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	cfg := config.DefaultNotificationsConfig()
	cfg.Enabled = true
	ended := PlanNonRenewalNotice{ID: 7, AccountID: "acct_1", Tier: "pass", Mode: planEndedMode, EndedAtUTC: "2026-12-31T11:00:00Z", LockedAtUTC: "2026-12-31T11:00:00Z", Banned: true}
	lifted := ended
	lifted.Banned = false
	sourceChanged := ended
	sourceChanged.Source = "automatic"
	other := ended
	other.ID = 8
	for name, tc := range map[string]struct {
		now  []PlanNonRenewalNotice
		err  error
		sent int
	}{
		"unchanged":          {[]PlanNonRenewalNotice{ended}, nil, 1},
		"ban lifted":         {[]PlanNonRenewalNotice{lifted}, nil, 0},
		"source changed":     {[]PlanNonRenewalNotice{sourceChanged}, nil, 0},
		"gone":               {nil, nil, 0},
		"gone, others after": {[]PlanNonRenewalNotice{other}, nil, 0},
		"cannot be read":     {nil, errors.New("unavailable"), 0},
	} {
		t.Run(name, func(t *testing.T) {
			fetch := func(_ context.Context, afterID int64, limit int) ([]PlanNonRenewalNotice, error) {
				if limit > 1 {
					return []PlanNonRenewalNotice{ended}, nil
				}
				if afterID != 6 {
					t.Fatalf("read after %d", afterID)
				}
				return tc.now, tc.err
			}
			lookup := func(context.Context, string) (PaymentRecipient, error) {
				return PaymentRecipient{Email: "buyer@example.com", Eligible: true}, nil
			}
			st, snd := &memPaymentEmailStore{rows: map[string]string{}}, &paymentRecordingSender{}
			r, err := NewPlanNonRenewalRunner(cfg, st, snd, fetch, lookup, nil)
			if err != nil {
				t.Fatal(err)
			}
			r.SetClock(func() time.Time { return now }, func(context.Context, time.Duration) error { return nil })
			if _, err := r.RunOnce(context.Background()); err != nil || len(snd.msgs) != tc.sent || len(st.rows) != tc.sent {
				t.Fatalf("sent %d, claimed %d, err %v", len(snd.msgs), len(st.rows), err)
			}
		})
	}
}

// A plan that ends early after its first email gets the second one too.
func TestPlanNonRenewalThenEnded(t *testing.T) {
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	cfg := config.DefaultNotificationsConfig()
	cfg.Enabled = true
	n := PlanNonRenewalNotice{ID: 7, AccountID: "acct_1", Tier: "pass", Mode: "period_end", PeriodEndUTC: "2027-01-02T11:00:00Z", LockedAtUTC: "2026-12-30T11:00:00Z", Banned: true}
	fetch := func(_ context.Context, afterID int64, _ int) ([]PlanNonRenewalNotice, error) {
		if afterID >= n.ID {
			return nil, nil
		}
		return []PlanNonRenewalNotice{n}, nil
	}
	lookup := func(context.Context, string) (PaymentRecipient, error) {
		return PaymentRecipient{Email: "buyer@example.com", Eligible: true}, nil
	}
	snd := &paymentRecordingSender{}
	r, err := NewPlanNonRenewalRunner(cfg, &memPaymentEmailStore{rows: map[string]string{}}, snd, fetch, lookup, nil)
	if err != nil {
		t.Fatal(err)
	}
	r.SetClock(func() time.Time { return now }, func(context.Context, time.Duration) error { return nil })
	for pass, want := range []int{1, 1, 2, 2} {
		if pass == 2 {
			n.Mode, n.PeriodEndUTC, n.EndedAtUTC = planEndedMode, "", "2026-12-31T11:00:00Z"
		}
		if _, err := r.RunOnce(context.Background()); err != nil || len(snd.msgs) != want {
			t.Fatalf("pass %d: sent %d, want %d, err %v", pass, len(snd.msgs), want, err)
		}
	}
}

// A Pass that ran nonstop again gets its own text, and nobody gets both.
func TestPlanNonRenewalNonstopText(t *testing.T) {
	ctx, cfg := context.Background(), config.DefaultNotificationsConfig()
	cfg.Enabled = true
	base := PlanNonRenewalNotice{AccountID: "acct_ok", Tier: "pass", Mode: "period_end", PeriodEndUTC: "2027-02-03T04:05:00Z", LockedAtUTC: "2027-01-08T01:00:00Z", Source: "operator"}
	nonstop, banned := base, base
	nonstop.ID, nonstop.Reason = 1, "nonstop_use"
	banned.ID, banned.Reason, banned.Banned = 2, "nonstop_use", true
	base.ID = 3
	notices := []PlanNonRenewalNotice{nonstop, banned, base}
	fetch := func(_ context.Context, afterID int64, limit int) ([]PlanNonRenewalNotice, error) {
		page := notices[min(int(afterID), len(notices)):]
		return page[:min(limit, len(page))], nil
	}
	lookup := func(context.Context, string) (PaymentRecipient, error) {
		return PaymentRecipient{Email: "buyer@example.com", Eligible: true}, nil
	}
	st, snd := &memPaymentEmailStore{rows: map[string]string{}}, &paymentRecordingSender{}
	r, err := NewPlanNonRenewalRunner(cfg, st, snd, fetch, lookup, nil)
	if err != nil {
		t.Fatal(err)
	}
	r.SetClock(func() time.Time { return time.Date(2027, 1, 8, 2, 0, 0, 0, time.UTC) }, func(context.Context, time.Duration) error { return nil })
	if res, err := r.RunOnce(ctx); err != nil || res.Sent != 3 {
		t.Fatalf("run %+v %v", res, err)
	}
	for i, want := range []bool{true, false, false} {
		if got := strings.Contains(snd.msgs[i].Text, "It happened again"); got != want {
			t.Errorf("message %d: nonstop text %v, want %v", i, got, want)
		}
	}
}
