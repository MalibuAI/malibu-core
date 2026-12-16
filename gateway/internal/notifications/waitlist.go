package notifications

import (
	"html"
	"strings"
)

// WaitlistUnsubscribePath is the one-click unsubscribe endpoint for
// waitlist mail.
const WaitlistUnsubscribePath = "/v1/waitlist/unsubscribe"

// Unlimited pilot waitlist confirmation, sent once to each new signup. Same
// brand tokens as the quota-refill email; the only variable is the
// unsubscribe URL.
const (
	WaitlistUnlimitedSubject = "You're on the Malibu Unlimited pilot list"
)

const waitlistUnlimitedHTML = `<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width,initial-scale=1">
  <title>You're on the Malibu Unlimited pilot list</title>
</head>
<body style="margin:0;padding:0;background-color:#F3F6F8;font-family:'Hanken Grotesk',-apple-system,BlinkMacSystemFont,'Segoe UI',Roboto,Helvetica,Arial,sans-serif;-webkit-font-smoothing:antialiased;">
  <div style="display:none;max-height:0;overflow:hidden;opacity:0;">
    Seats go in signup order. We'll email you when the pilot opens.
  </div>
  <table role="presentation" width="100%" cellspacing="0" cellpadding="0" border="0" style="background-color:#F3F6F8;">
    <tr>
      <td align="center" style="padding:32px 16px;">
        <table role="presentation" width="560" cellspacing="0" cellpadding="0" border="0" style="width:100%;max-width:560px;background-color:#143A45;border-radius:16px;overflow:hidden;">
          <tr>
            <td style="padding:32px 32px 28px 32px;">
              <table role="presentation" cellspacing="0" cellpadding="0" border="0" style="margin-bottom:24px;">
                <tr>
                  <td valign="middle" style="padding-right:10px;">
                    <img src="https://malibu.tech/logo-mark-white.png" width="26" height="26" alt="Malibu" style="display:block;border:0;width:26px;height:26px;">
                  </td>
                  <td valign="middle" style="font-size:20px;font-weight:700;letter-spacing:-0.02em;color:#FAFBFF;line-height:1;">
                    Malibu<span style="display:inline-block;width:5px;height:5px;background-color:#F76B57;margin-left:2px;vertical-align:baseline;"></span>
                  </td>
                </tr>
              </table>

              <h1 style="margin:0 0 10px 0;font-size:28px;line-height:1.2;font-weight:700;color:#FAFBFF;letter-spacing:-0.02em;">
                You're on the list.
              </h1>
              <p style="margin:0 0 20px 0;font-size:15px;line-height:1.55;color:#B8D0D8;">
                Thanks for claiming a seat in the Malibu Unlimited pilot. Seats go in signup order: the first 50 people get the first invitations to subscribe. The pilot is $29 a month, flat. We'll email you when the pilot opens, with the full plan terms.
              </p>

              <table role="presentation" width="100%" cellspacing="0" cellpadding="0" border="0" style="background-color:#0C262E;border:1px solid #225362;border-radius:10px;margin-bottom:20px;">
                <tr>
                  <td style="padding:16px 18px;font-size:14px;line-height:1.7;color:#FAFBFF;">
                    <span style="color:#4BBBD0;font-weight:700;">&rarr;</span> DeepSeek V4.1 Flash 1214<br>
                    <span style="color:#4BBBD0;font-weight:700;">&rarr;</span> No token cap, never billed extra<br>
                    <span style="color:#4BBBD0;font-weight:700;">&rarr;</span> Your agent runs 24/7
                  </td>
                </tr>
              </table>

              <p style="margin:0;font-size:12px;line-height:1.6;color:#8FB3BE;">
                How it stays unlimited: full speed up to a daily allowance, then a slower lane until 00:00 UTC. Never cut off.
              </p>
            </td>
          </tr>
          <tr>
            <td style="background-color:#FAFBFF;padding:20px 32px;border-top:1px solid #E2E8F0;">
              <p style="margin:0 0 8px 0;font-size:13px;line-height:1.5;color:#143A45;">
                <strong>Want to start now?</strong> One Malibu API key works with Claude, GPT, Gemini, DeepSeek and more.
              </p>
              <a href="https://malibu.tech/console" target="_blank" style="font-size:13px;font-weight:700;color:#F76B57;text-decoration:none;">
                Open Malibu Console &rarr;
              </a>
            </td>
          </tr>
        </table>

        <table role="presentation" width="560" cellspacing="0" cellpadding="0" border="0" style="width:100%;max-width:560px;">
          <tr>
            <td style="padding:18px 8px 0 8px;text-align:center;font-size:12px;line-height:1.5;color:#64748B;">
              You're getting this because you joined the waitlist at malibu.tech/pilot. &middot;
              <a href="{{UnsubscribeURL}}" target="_blank" style="color:#143A45;text-decoration:underline;">Unsubscribe in one click</a>
            </td>
          </tr>
        </table>
      </td>
    </tr>
  </table>
</body>
</html>
`

const waitlistUnlimitedText = `You're on the list.

Thanks for claiming a seat in the Malibu Unlimited pilot. Seats go in signup order: the first 50 people get the first invitations to subscribe. The pilot is $29 a month, flat. We'll email you when the pilot opens, with the full plan terms.

- DeepSeek V4.1 Flash 1214
- No token cap, never billed extra
- Your agent runs 24/7

How it stays unlimited: full speed up to a daily allowance, then a slower lane until 00:00 UTC. Never cut off.

Want to start now? One Malibu API key works with Claude, GPT, Gemini, DeepSeek and more: https://malibu.tech/console

---
You're getting this because you joined the waitlist at malibu.tech/pilot.
Unsubscribe in one click: {{UnsubscribeURL}}
`

// RenderWaitlistUnlimited returns the subject, HTML and plain-text bodies of
// the Unlimited pilot waitlist confirmation with unsubscribeURL filled in.
func RenderWaitlistUnlimited(unsubscribeURL string) (subject, htmlBody, textBody string) {
	htmlBody = strings.ReplaceAll(waitlistUnlimitedHTML, unsubscribePlaceholder, html.EscapeString(unsubscribeURL))
	textBody = strings.ReplaceAll(waitlistUnlimitedText, unsubscribePlaceholder, unsubscribeURL)
	return WaitlistUnlimitedSubject, htmlBody, textBody
}
