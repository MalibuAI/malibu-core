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

// UnlimitedRenewURL opens the Unlimited card in Console, where the buyer pays
// for the next period.
const UnlimitedRenewURL = "https://malibu.tech/console/balance/?plan=unlimited&payment=wallet"

const unlimitedRenewalPoll = time.Hour

// UnlimitedEndingPeriod is one paid Unlimited period from the coordinator's
// ending-periods endpoint.
type UnlimitedEndingPeriod struct {
	ID           int64  `json:"id"`
	AccountID    string `json:"account_id"`
	PeriodEndUTC string `json:"period_end_utc"`
	Seats        int    `json:"seats"`
	PriceCredits int64  `json:"price_credits"`
}

// UnlimitedEndingFetcher loads a page of ending periods with ID > afterID.
type UnlimitedEndingFetcher func(ctx context.Context, afterID int64, limit int) ([]UnlimitedEndingPeriod, error)

// NewUnlimitedRenewalReminderRunner reminds buyers whose Unlimited period ends
// within days and does not renew by itself, once per period.
func NewUnlimitedRenewalReminderRunner(
	cfg config.NotificationsConfig,
	store UnlimitedNudgeStore,
	sender Sender,
	signer *TokenSigner,
	fetcher UnlimitedEndingFetcher,
	lookup TrialRecipientLookup,
	paused PausedFunc,
) (*UnlimitedNudgeRunner, error) {
	if fetcher == nil {
		return nil, errors.New("unlimited renewal reminder: missing dependency")
	}
	return newUnlimitedMailRunner(unlimitedMail{
		name:     "unlimited-renewal-reminder",
		template: storage.EmailTemplateUnlimitedRenewalReminder,
		poll:     unlimitedRenewalPoll,
		resend:   true,
		fetch: func(ctx context.Context, afterID int64) ([]unlimitedMailTarget, error) {
			periods, err := fetcher(ctx, afterID, unlimitedNudgeFetchLimit)
			out := make([]unlimitedMailTarget, len(periods))
			for i, p := range periods {
				out[i] = unlimitedMailTarget{ID: p.ID, AccountID: p.AccountID}
				end, pErr := time.Parse(time.RFC3339, p.PeriodEndUTC)
				if pErr != nil || p.PriceCredits <= 0 {
					continue // no DayUTC: skipped
				}
				out[i].DayUTC = end.UTC().Format("2006-01-02")
				out[i].Ref = "period-" + strconv.FormatInt(p.ID, 10)
				out[i].render = func(unsub string) (string, string, string) {
					return RenderUnlimitedRenewalReminder(end, p.PriceCredits, unsub)
				}
			}
			return out, err
		},
	}, cfg, store, sender, signer, lookup, paused)
}

// UnlimitedRenewalReminderSubject is the subject of the renewal reminder.
const UnlimitedRenewalReminderSubject = "Your Malibu Unlimited Plan ends soon"

const unlimitedRenewalReminderHTML = `<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width,initial-scale=1">
  <title>Your Malibu Unlimited Plan ends soon</title>
</head>
<body style="margin:0;padding:0;background-color:#F3F6F8;font-family:'Hanken Grotesk',-apple-system,BlinkMacSystemFont,'Segoe UI',Roboto,Helvetica,Arial,sans-serif;">
  <table role="presentation" width="100%" cellspacing="0" cellpadding="0" border="0" style="background-color:#F3F6F8;">
    <tr>
      <td align="center" style="padding:32px 16px;">
        <table role="presentation" width="560" cellspacing="0" cellpadding="0" border="0" style="width:100%;max-width:560px;background-color:#143A45;border-radius:16px;">
          <tr>
            <td style="padding:32px;">
              <p style="margin:0 0 24px 0;font-size:20px;font-weight:700;color:#FAFBFF;">Malibu</p>
              <h1 style="margin:0 0 10px 0;font-size:26px;line-height:1.25;font-weight:700;color:#FAFBFF;">Your Unlimited Plan ends on {{End}}.</h1>
              <p style="margin:0 0 24px 0;font-size:15px;line-height:1.55;color:#B8D0D8;">It does not renew automatically. Pay {{Price}} once to add 30 more days. The new period starts when the current one ends, so you lose no time by renewing early.</p>
              <table role="presentation" cellspacing="0" cellpadding="0" border="0">
                <tr>
                  <td style="background-color:#F76B57;border-radius:10px;">
                    <a href="{{RenewURL}}" target="_blank" style="display:inline-block;padding:13px 22px;font-size:14px;font-weight:700;color:#FAFBFF;text-decoration:none;">Renew for 30 days &rarr;</a>
                  </td>
                </tr>
              </table>
              <p style="margin:24px 0 0 0;font-size:12px;line-height:1.6;color:#8FB3BE;">Pay with Alipay, WeChat Pay or your Malibu balance.</p>
            </td>
          </tr>
        </table>
        <p style="padding:18px 8px 0 8px;margin:0;font-size:12px;line-height:1.5;color:#64748B;">
          Malibu &middot; <a href="{{UnsubscribeURL}}" target="_blank" style="color:#143A45;text-decoration:underline;">Unsubscribe in one click</a>
        </p>
      </td>
    </tr>
  </table>
</body>
</html>
`

const unlimitedRenewalReminderText = `Your Unlimited Plan ends on {{End}}.

It does not renew automatically. Pay {{Price}} once to add 30 more days. The new period starts when the current one ends, so you lose no time by renewing early.

Renew for 30 days: {{RenewURL}}

Pay with Alipay, WeChat Pay or your Malibu balance.

---
Malibu
Unsubscribe in one click: {{UnsubscribeURL}}
`

// RenderUnlimitedRenewalReminder returns the subject, HTML and plain-text
// bodies of the reminder for a period that ends at end.
func RenderUnlimitedRenewalReminder(end time.Time, priceCredits int64, unsubscribeURL string) (subject, htmlBody, textBody string) {
	price := fmt.Sprintf("$%.2f", float64(priceCredits)/1_000_000)
	fill := func(body string, esc func(string) string) string {
		return strings.NewReplacer(
			"{{End}}", esc(end.UTC().Format("January 2, 2006, 15:04 UTC")),
			"{{Price}}", esc(strings.TrimSuffix(price, ".00")),
			"{{RenewURL}}", esc(UnlimitedRenewURL),
			unsubscribePlaceholder, esc(unsubscribeURL),
		).Replace(body)
	}
	return UnlimitedRenewalReminderSubject, fill(unlimitedRenewalReminderHTML, html.EscapeString),
		fill(unlimitedRenewalReminderText, func(s string) string { return s })
}
