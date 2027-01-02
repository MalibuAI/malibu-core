package notifications

import (
	"context"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

const (
	passNonstopPoll        = 15 * time.Minute
	passNonstopEventPrefix = "passnonstop:"
)

// PassNonstopNotice is one Pass that was slowed because of nonstop use, from
// the coordinator's pass-nonstop-notices endpoint.
type PassNonstopNotice struct {
	ID           int64  `json:"id"`
	AccountID    string `json:"account_id"`
	Tier         string `json:"tier"`
	SlowedAtUTC  string `json:"slowed_at_utc"`
	PaygFallback bool   `json:"payg_fallback"` // requests above the slower limit use credits
	// The coordinator's limits, which the wording must match.
	ConsecutiveDays int `json:"consecutive_days"`
	ReleaseDays     int `json:"release_days"`
}

// PassNonstopWarnings links the email to the coordinator, which stops the
// renewal of a Pass only after its customer was warned.
type PassNonstopWarnings struct {
	// Sent reports whether the email log has this email as sent.
	Sent func(ctx context.Context, eventID, template string) (bool, error)
	// Report tells the coordinator so. The notice is then no longer listed.
	Report func(ctx context.Context, id int64) error
}

// PassNonstopFetcher loads a page of notices with ID > afterID.
type PassNonstopFetcher func(ctx context.Context, afterID int64, limit int) ([]PassNonstopNotice, error)

// NewPassNonstopRunner tells each customer once, soon after it happened, that
// their Pass was slowed and why. It is about the service they pay for, so it
// ignores the marketing opt-out like a receipt does. Each notice is read again
// right before its email: a Pass that is no longer slowed gets none.
func NewPassNonstopRunner(cfg config.NotificationsConfig, store PaymentEmailStore, sender Sender, fetcher PassNonstopFetcher, warnings PassNonstopWarnings, lookup PaymentRecipientLookup, paused PausedFunc) (*PaymentEmailRunner, error) {
	if fetcher == nil || warnings.Sent == nil || warnings.Report == nil {
		return nil, errors.New("pass nonstop runner: missing dependency")
	}
	page := map[string]PassNonstopNotice{} // by event id, for the current page
	fetch := func(ctx context.Context, _, limit int, _, afterEventID string) ([]PaymentEvent, error) {
		var afterID int64
		if afterEventID != "" {
			var err error
			if afterID, err = strconv.ParseInt(strings.TrimPrefix(afterEventID, passNonstopEventPrefix), 10, 64); err != nil {
				return nil, fmt.Errorf("pass nonstop cursor: %w", err)
			}
		}
		notices, err := fetcher(ctx, afterID, limit)
		if err != nil {
			return nil, err
		}
		for _, n := range notices {
			if n.ConsecutiveDays != passNonstopWordingDays || n.ReleaseDays != passNonstopWordingRelease {
				return nil, fmt.Errorf("pass nonstop: not sent, the email names %d and %d days but the coordinator uses consecutive_days %d and release_days %d",
					passNonstopWordingDays, passNonstopWordingRelease, n.ConsecutiveDays, n.ReleaseDays)
			}
		}
		clear(page)
		events := make([]PaymentEvent, len(notices))
		for i, n := range notices {
			id := passNonstopEventPrefix + strconv.FormatInt(n.ID, 10)
			page[id] = n
			// Sent in an earlier pass: report it, and again until that succeeds.
			sent, err := warnings.Sent(ctx, id, storage.EmailTemplatePassNonstop)
			if err == nil && sent {
				err = warnings.Report(ctx, n.ID)
			}
			if err != nil {
				slog.Warn("pass nonstop warning not reported; retrying", "event_id", id, "error", err)
			}
			events[i] = PaymentEvent{EventID: id, Kind: storage.EmailTemplatePassNonstop, AccountID: n.AccountID, Tier: n.Tier, OccurredAtUTC: n.SlowedAtUTC}
		}
		return events, nil
	}
	r, err := NewPaymentEmailRunner(cfg, store, sender, fetch, lookup, paused)
	if err != nil {
		return nil, err
	}
	r.name, r.poll = "pass nonstop", passNonstopPoll
	r.confirm = func(ctx context.Context, ev PaymentEvent) (bool, error) {
		n := page[ev.EventID]
		// The first notice above ID-1 is this one, or it is no longer listed.
		cur, err := fetcher(ctx, n.ID-1, 1)
		return err == nil && len(cur) == 1 && cur[0] == n, err
	}
	r.render = func(ev PaymentEvent) (string, string, string, string, bool) {
		subject, htmlBody, textBody := RenderPassNonstop(page[ev.EventID].PaygFallback)
		return storage.EmailTemplatePassNonstop, subject, htmlBody, textBody, true
	}
	return r, nil
}

const passNonstopSubject = "We slowed your Malibu Pass because of nonstop use"

// The email's "two days" and "three days" are consecutive_days and release_days
// of the coordinator's pass_plan.abuse_pacing.nonstop. With other limits nothing
// is sent until the wording and these numbers match them.
const (
	passNonstopWordingDays    = 2
	passNonstopWordingRelease = 3
)

// passNonstopBody is the approved wording; ** marks bold text.
const passNonstopBody = `Hi,

Your Malibu Pass ran almost nonstop for the last two days. That looks like automated use, not one person coding with their agent, and it **appears to go against our Terms**: https://malibu.tech/terms/#pass

**This is not a normal speed limit on your plan.** We slowed your Pass only because of this usage. It now handles one request at a time and has a lower hourly limit. It returns to normal after three days of regular use.

{{Payg}}**If this happens again, we may not renew your Pass.**

For heavy all-day coding with your own agents, Malibu Unlimited is the right plan: https://malibu.tech/unlimited/
For bots, apps and other automation, use pay-as-you-go: https://malibu.tech/plans/

Did we get this wrong? Reply and tell us how you use your Pass.

The Malibu team
`

const passNonRenewalSubject = "Your Malibu Pass will not renew"

const passNonRenewalBody = `Hi,

We told you that a Pass is not for automated, nonstop use. It happened again, so we have decided not to renew your Pass.

It keeps working at the slower speed until **{{Date}}**, and you will not be charged for it again.

You can still use Unlimited for your own coding agents, or pay-as-you-go for bots, apps and other automation.

If you think this is a mistake, reply to this email and we'll review it.

The Malibu team
`

// RenderPassNonstopNonRenewal returns the subject, HTML and plain-text bodies of
// the email about a Pass that is not renewed because of repeated nonstop use.
func RenderPassNonstopNonRenewal(end time.Time) (subject, htmlBody, textBody string) {
	htmlBody, textBody = renderPassLetter(passNonRenewalSubject, strings.Replace(passNonRenewalBody, "{{Date}}", end.UTC().Format("January 2, 2006, 15:04 UTC"), 1))
	return passNonRenewalSubject, htmlBody, textBody
}

const passNonstopPayg = "Pay-as-you-go is on for your account, so requests above the slower limit use your credits. You can turn it off in the Console.\n\n"

const passNonstopHTML = `<!doctype html>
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
{{Body}}            </td>
          </tr>
        </table>
      </td>
    </tr>
  </table>
</body>
</html>
`

var (
	passNonstopBold = regexp.MustCompile(`\*\*(.+?)\*\*`)
	passNonstopLink = regexp.MustCompile(`https://[^\s<]+`)
)

// RenderPassNonstop returns the subject, HTML and plain-text bodies of the
// slowdown email. payg adds that requests above the slower limit use credits.
func RenderPassNonstop(payg bool) (subject, htmlBody, textBody string) {
	extra := ""
	if payg {
		extra = passNonstopPayg
	}
	htmlBody, textBody = renderPassLetter(passNonstopSubject, strings.Replace(passNonstopBody, "{{Payg}}", extra, 1))
	return passNonstopSubject, htmlBody, textBody
}

// renderPassLetter turns text with ** for bold and blank lines between
// paragraphs into the HTML and plain-text bodies of an email.
func renderPassLetter(subject, marked string) (htmlBody, textBody string) {
	var b strings.Builder
	for _, p := range strings.Split(strings.TrimSpace(marked), "\n\n") {
		p = html.EscapeString(p)
		p = passNonstopBold.ReplaceAllString(p, `<strong style="color:#FAFBFF;">$1</strong>`)
		p = passNonstopLink.ReplaceAllString(p, `<a href="$0" target="_blank" style="color:#F76B57;">$0</a>`)
		b.WriteString(`              <p style="margin:0 0 14px 0;font-size:15px;line-height:1.55;color:#B8D0D8;">` + strings.ReplaceAll(p, "\n", "<br>") + "</p>\n")
	}
	htmlBody = strings.NewReplacer("{{Subject}}", html.EscapeString(subject), "{{Body}}", b.String()).Replace(passNonstopHTML)
	return htmlBody, passNonstopBold.ReplaceAllString(marked, "$1")
}
