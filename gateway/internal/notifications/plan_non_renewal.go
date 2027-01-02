package notifications

import (
	"context"
	"errors"
	"fmt"
	"html"
	"strconv"
	"strings"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

const (
	planNonRenewalPoll        = 15 * time.Minute
	planNonRenewalEventPrefix = "nonrenewal:"
	planNonRenewalBillingURL  = "https://malibu.tech/console/balance/"
)

// planEndedMode marks a plan that Malibu ended at once. Any other notice is a
// plan that runs to PeriodEndUTC.
const planEndedMode = "now"

// planNonRenewalNonstop is the Reason of a Pass that ran nonstop again after
// the customer was warned.
const planNonRenewalNonstop = "nonstop_use"

// planLockedByOperator is the Source of a plan that the customer cannot buy
// again. After an "automatic" non-renewal they can.
const planLockedByOperator = "operator"

// PlanNonRenewalNotice is one plan that Malibu does not renew or has ended,
// from the coordinator's non-renewal-notices endpoint.
type PlanNonRenewalNotice struct {
	ID           int64  `json:"id"`
	AccountID    string `json:"account_id"`
	Tier         string `json:"tier"`
	Mode         string `json:"mode"`
	PeriodEndUTC string `json:"period_end_utc"`
	EndedAtUTC   string `json:"ended_at_utc"` // only when Malibu ended the plan at once
	LockedAtUTC  string `json:"locked_at_utc"`
	Banned       bool   `json:"subscriptions_banned"` // the account can start no plan
	Source       string `json:"source"`               // "" from an older coordinator
	Reason       string `json:"reason"`               // planNonRenewalNonstop, or "" for any other
}

// PlanNonRenewalFetcher loads a page of notices with ID > afterID.
type PlanNonRenewalFetcher func(ctx context.Context, afterID int64, limit int) ([]PlanNonRenewalNotice, error)

// NewPlanNonRenewalRunner tells each customer, soon after the decision and once,
// that Malibu does not renew their plan, before the period ends, or that Malibu
// ended it. The Terms promise this email, so it ignores the marketing opt-out
// like a receipt does. A notice stays listed until the period ends, or for some
// days after an ended plan, so a failed send is retried. Each notice is read
// again right before its email: a lifted ban or a released lock stops it.
func NewPlanNonRenewalRunner(cfg config.NotificationsConfig, store PaymentEmailStore, sender Sender, fetcher PlanNonRenewalFetcher, lookup PaymentRecipientLookup, paused PausedFunc) (*PaymentEmailRunner, error) {
	if fetcher == nil {
		return nil, errors.New("plan non-renewal runner: missing dependency")
	}
	page := map[string]PlanNonRenewalNotice{} // by event id, for the current page
	// The next pass starts after the notices that ended the last one, so that
	// they do not hold up the others. The pass after it starts at the first again.
	var resumeAfter int64
	fetch := func(ctx context.Context, _, limit int, _, afterEventID string) ([]PaymentEvent, error) {
		var afterID int64
		if afterEventID == "" {
			afterID, resumeAfter = resumeAfter, 0
		} else {
			id, _, _ := strings.Cut(strings.TrimPrefix(afterEventID, planNonRenewalEventPrefix), ":")
			var err error
			if afterID, err = strconv.ParseInt(id, 10, 64); err != nil {
				return nil, fmt.Errorf("plan non-renewal cursor: %w", err)
			}
		}
		notices, err := fetcher(ctx, afterID, limit)
		if err != nil {
			return nil, err
		}
		clear(page)
		events := make([]PaymentEvent, len(notices))
		for i, n := range notices {
			id := planNonRenewalEventPrefix + strconv.FormatInt(n.ID, 10)
			if n.Mode == planEndedMode {
				id += ":ended" // its own email, also after the one that named the end of the period
			}
			page[id] = n
			events[i] = PaymentEvent{EventID: id, Kind: "plan_non_renewal", AccountID: n.AccountID, Tier: n.Tier, OccurredAtUTC: n.LockedAtUTC}
		}
		return events, nil
	}
	r, err := NewPaymentEmailRunner(cfg, store, sender, fetch, lookup, paused)
	if err != nil {
		return nil, err
	}
	r.name, r.poll = "plan non-renewal", planNonRenewalPoll
	r.stoppedAt = func(ev PaymentEvent) { resumeAfter = page[ev.EventID].ID }
	r.confirm = func(ctx context.Context, ev PaymentEvent) (bool, error) {
		n := page[ev.EventID]
		// The first notice above ID-1 is this one, or it is no longer listed.
		cur, err := fetcher(ctx, n.ID-1, 1)
		return err == nil && len(cur) == 1 && cur[0] == n, err
	}
	r.render = func(ev PaymentEvent) (string, string, string, string, bool) {
		n := page[ev.EventID]
		ended := n.Mode == planEndedMode
		at := n.PeriodEndUTC
		if ended {
			at = n.EndedAtUTC
		}
		when, err := time.Parse(time.RFC3339, at)
		if err != nil || (!ended && !when.After(r.now())) {
			return "", "", "", "", false
		}
		if n.Reason == planNonRenewalNonstop && !ended && !n.Banned {
			subject, htmlBody, textBody := RenderPassNonstopNonRenewal(when)
			return storage.EmailTemplatePlanNonRenewal, subject, htmlBody, textBody, true
		}
		subject, htmlBody, textBody, ok := RenderPlanNonRenewal(ev.Tier, when, ended, n.Banned, n.Source == planLockedByOperator)
		return storage.EmailTemplatePlanNonRenewal, subject, htmlBody, textBody, ok
	}
	return r, nil
}

const planNonRenewalHTML = `<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width,initial-scale=1">
  <title>{{Subject}}</title>
</head>
<body style="margin:0;padding:0;background-color:#F3F6F8;font-family:'Hanken Grotesk',-apple-system,BlinkMacSystemFont,'Segoe UI',Roboto,Helvetica,Arial,sans-serif;">
  <table role="presentation" width="100%" cellspacing="0" cellpadding="0" border="0" style="background-color:#F3F6F8;">
    <tr>
      <td align="center" style="padding:32px 16px;">
        <table role="presentation" width="560" cellspacing="0" cellpadding="0" border="0" style="width:100%;max-width:560px;background-color:#143A45;border-radius:16px;">
          <tr>
            <td style="padding:32px;">
              <p style="margin:0 0 24px 0;font-size:20px;font-weight:700;color:#FAFBFF;">Malibu</p>
              <h1 style="margin:0 0 10px 0;font-size:26px;line-height:1.25;font-weight:700;color:#FAFBFF;">{{Headline}}</h1>
              <p style="margin:0 0 14px 0;font-size:15px;line-height:1.55;color:#B8D0D8;">{{Body}}</p>
              <p style="margin:0 0 24px 0;font-size:15px;line-height:1.55;color:#B8D0D8;">{{After}}</p>
              <table role="presentation" cellspacing="0" cellpadding="0" border="0">
                <tr>
                  <td style="background-color:#F76B57;border-radius:10px;">
                    <a href="{{BillingURL}}" target="_blank" style="display:inline-block;padding:13px 22px;font-size:14px;font-weight:700;color:#FAFBFF;text-decoration:none;">Open Billing &rarr;</a>
                  </td>
                </tr>
              </table>
            </td>
          </tr>
        </table>
        <p style="padding:18px 8px 0 8px;margin:0;font-size:12px;line-height:1.5;color:#64748B;">Malibu &middot; About your plan &middot; Reply to this email if you have a question.</p>
      </td>
    </tr>
  </table>
</body>
</html>
`

const planNonRenewalText = `{{Headline}}

{{Body}}

{{After}}

Open Billing: {{BillingURL}}

---
Malibu, about your plan. Reply to this email if you have a question.
`

// RenderPlanNonRenewal returns the subject, HTML and plain-text bodies of the
// notice for a plan (unlimited, pass or pass_plus) that ends at when, or that
// Malibu ended at when. Both say that the account can start no new subscription
// (banned), or else that it cannot buy this plan again (noRebuy). The second one
// is made only for one of the two; without a ban the coordinator lists only
// plans whose last payment did not go through.
func RenderPlanNonRenewal(tier string, when time.Time, ended, banned, noRebuy bool) (subject, htmlBody, textBody string, ok bool) {
	plan := map[string]string{"unlimited": "Unlimited Plan", "pass": "Malibu Pass", "pass_plus": "Malibu Pass Plus"}[tier]
	if plan == "" || (ended && !banned && !noRebuy) {
		return "", "", "", false
	}
	name, date := "Your Malibu "+strings.TrimPrefix(plan, "Malibu "), when.UTC().Format("January 2, 2006, 15:04 UTC")
	subject = name + " will not renew"
	headline := "Your " + plan + " ends on " + date + " and will not renew."
	body := "We have decided not to renew this plan. It keeps working until that date, and you will not be charged for it again. You do not need to do anything."
	after := "After that date you can still use Malibu with pay as you go."
	if banned {
		after = "New subscriptions are not available for your account. " + after
	} else if noRebuy {
		after = "You cannot buy this plan again. " + after
	}
	if ended {
		subject = name + " has ended"
		headline = "We ended your " + plan + " on " + date + "."
		body = "You will not be charged for it again, and new subscriptions are not available for your account."
		if !banned {
			headline = "Your " + plan + " ended on " + date + "."
			body = "We have decided not to renew this plan. Its last payment did not go through, so it ended right away. You will not be charged for it again, and you cannot buy this plan again."
		}
		after = "You can still use Malibu with pay as you go. To ask us to review this decision, reply to this email."
	}
	fill := func(tmpl string, esc func(string) string) string {
		return strings.NewReplacer(
			"{{Subject}}", esc(subject),
			"{{Headline}}", esc(headline),
			"{{Body}}", esc(body),
			"{{After}}", esc(after),
			"{{BillingURL}}", esc(planNonRenewalBillingURL),
		).Replace(tmpl)
	}
	return subject, fill(planNonRenewalHTML, html.EscapeString), fill(planNonRenewalText, func(s string) string { return s }), true
}
