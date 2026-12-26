package notifications

import (
	"fmt"
	"html"
	"strings"
	"time"

	"github.com/augstar/macprovider-gateway/internal/storage"
)

// FormatPaymentAmountUSD converts credit units (1 USD = 1_000_000) into a
// compact dollar string without trailing zeroes (e.g. "9", "19.50", "1.2345").
func FormatPaymentAmountUSD(credits int64) string {
	if credits <= 0 {
		return "0"
	}
	whole := credits / 1_000_000
	frac := credits % 1_000_000
	if frac == 0 {
		return fmt.Sprintf("%d", whole)
	}
	if frac%10_000 == 0 {
		return fmt.Sprintf("%d.%02d", whole, frac/10_000)
	}
	s := fmt.Sprintf("%d.%06d", whole, frac)
	return strings.TrimRight(s, "0")
}

func paymentMethodLabel(rail string) string {
	switch rail {
	case "card", "unlimited_card", "auto_recharge":
		return "Card"
	case "base_usdc":
		return "USDC on Base"
	case "tron_usdt":
		return "USDT on Tron"
	case "x402":
		return "x402"
	case "plan_balance":
		return "Malibu balance"
	default:
		return "Card"
	}
}

func planTierLabel(tier string) string {
	switch strings.ToLower(strings.TrimSpace(tier)) {
	case "starter":
		return "Starter"
	case "builder":
		return "Builder"
	case "pro":
		return "Pro"
	case "max":
		return "Max"
	default:
		return "Malibu"
	}
}

func formatUTCDate(raw string) string {
	ts, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(raw))
	if err != nil {
		return sanitizeHeaderText(raw)
	}
	return ts.UTC().Format("Jan 2, 2006 at 15:04 UTC")
}

func sanitizeHeaderText(s string) string {
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	return strings.TrimSpace(s)
}

func paymentEmailTemplateFor(ev PaymentEvent) (string, bool) {
	switch ev.Kind {
	case "prepaid_topup":
		return storage.EmailTemplatePaymentTopUpConfirmed, true
	case "auto_recharge":
		return storage.EmailTemplatePaymentAutoRechargeConfirmed, true
	case "malibu_plan":
		return storage.EmailTemplatePaymentPlanConfirmed, true
	case "unlimited_invoice":
		return storage.EmailTemplatePaymentUnlimitedConfirmed, true
	default:
		return "", false
	}
}

type paymentEmailSpec struct {
	subject     string
	preview     string
	headline    string
	subhead     string
	itemLabel   string
	amountLine  string
	methodLabel string
	dateUTC     string
	reference   string
	showUses    bool
	ctaLabel    string
	ctaURL      string
	stripHTML   string
	stripText   string
}

// RenderPaymentEmail returns the template name, subject, HTML body, and plain
// text body for a confirmed payment event. All dynamic fields are HTML-escaped
// in the HTML output and stripped of CR/LF in headers.
func RenderPaymentEmail(ev PaymentEvent) (template, subject, htmlBody, textBody string, ok bool) {
	if ev.AmountCredits <= 0 {
		return "", "", "", "", false
	}
	template, ok = paymentEmailTemplateFor(ev)
	if !ok {
		return "", "", "", "", false
	}
	amount := FormatPaymentAmountUSD(ev.AmountCredits)
	dateUTC := formatUTCDate(ev.OccurredAtUTC)
	ref := sanitizeHeaderText(ev.Reference)
	if ref == "" {
		ref = sanitizeHeaderText(ev.EventID)
	}

	var spec paymentEmailSpec
	spec.dateUTC = dateUTC
	spec.reference = ref
	spec.methodLabel = paymentMethodLabel(ev.Rail)

	switch template {
	case storage.EmailTemplatePaymentTopUpConfirmed:
		spec.subject = fmt.Sprintf("Your $%s Malibu balance is ready", amount)
		spec.preview = fmt.Sprintf("$%s was added to your Malibu balance. Here is your summary and three ways to use it.", amount)
		spec.headline = fmt.Sprintf("Your $%s balance is ready.", amount)
		spec.subhead = "Here is your order summary and three ways to put it to work."
		spec.itemLabel = "Prepaid balance top-up"
		spec.amountLine = "$" + amount
		spec.showUses = true
		spec.ctaLabel = "Open Malibu"
		spec.ctaURL = "https://malibu.tech/console/chat"
		spec.stripHTML = `<p style="margin:0 0 6px 0;font-size:13px;line-height:1.5;color:#143A45;">Check your balance anytime in <a href="https://malibu.tech/console/balance" target="_blank" style="color:#F76B57;font-weight:700;text-decoration:none;">Console &rarr; Balance</a>.</p>`
		spec.stripText = "Check your balance anytime in Console -> Balance: https://malibu.tech/console/balance"

	case storage.EmailTemplatePaymentAutoRechargeConfirmed:
		spec.subject = fmt.Sprintf("Auto-recharge complete: $%s added to Malibu", amount)
		spec.preview = fmt.Sprintf("Auto-recharge added $%s to your Malibu balance.", amount)
		spec.headline = fmt.Sprintf("$%s added to your balance.", amount)
		spec.subhead = "Your auto-recharge rule ran and your balance is updated."
		spec.itemLabel = "Auto-recharge"
		spec.amountLine = "$" + amount
		spec.methodLabel = "Card"
		spec.showUses = false
		spec.ctaLabel = "View Balance"
		spec.ctaURL = "https://malibu.tech/console/balance"
		spec.stripHTML = `<p style="margin:0;font-size:13px;line-height:1.5;color:#143A45;">Manage your auto-recharge limit or pause it anytime in <a href="https://malibu.tech/console/balance" target="_blank" style="color:#F76B57;font-weight:700;text-decoration:none;">Console &rarr; Balance</a>.</p>`
		spec.stripText = "Manage your auto-recharge limit or pause it anytime in Console -> Balance: https://malibu.tech/console/balance"

	case storage.EmailTemplatePaymentPlanConfirmed:
		tier := planTierLabel(ev.Tier)
		spec.subject = fmt.Sprintf("Your Malibu %s Plan is active", tier)
		spec.preview = fmt.Sprintf("Your %s Plan is active with $%s credited as non-expiring balance.", tier, amount)
		spec.headline = fmt.Sprintf("Your %s Plan is active.", tier)
		spec.subhead = "Here is your order summary and three ways to put your credits to work."
		spec.itemLabel = fmt.Sprintf("Malibu %s Plan", tier)
		spec.amountLine = fmt.Sprintf("$%s credited as non-expiring balance", amount)
		spec.showUses = true
		spec.ctaLabel = "Open Malibu"
		spec.ctaURL = "https://malibu.tech/console/chat"
		spec.stripHTML = `<p style="margin:0;font-size:13px;line-height:1.5;color:#143A45;">Check your plan and balance anytime in <a href="https://malibu.tech/console/balance" target="_blank" style="color:#F76B57;font-weight:700;text-decoration:none;">Console &rarr; Balance</a>.</p>`
		spec.stripText = "Check your plan and balance anytime in Console -> Balance: https://malibu.tech/console/balance"

	case storage.EmailTemplatePaymentUnlimitedConfirmed:
		kind := strings.ToLower(strings.TrimSpace(ev.EventType))
		switch kind {
		case "monthly":
			spec.subject = "Your Malibu Unlimited subscription is active"
			spec.headline = "Your Malibu Unlimited subscription is active."
			spec.itemLabel = "Malibu Unlimited (monthly)"
		case "annual":
			spec.subject = "Your Malibu Unlimited subscription is active"
			spec.headline = "Your Malibu Unlimited subscription is active."
			spec.itemLabel = "Malibu Unlimited (annual)"
		case "seat":
			spec.subject = "Malibu Unlimited seat added"
			spec.headline = "Your Malibu Unlimited seat is ready."
			spec.itemLabel = "Malibu Unlimited (seat)"
		default:
			spec.subject = "Malibu Unlimited payment confirmed"
			spec.headline = "Your Malibu Unlimited payment is confirmed."
			spec.itemLabel = "Malibu Unlimited"
		}
		spec.preview = fmt.Sprintf("Payment of $%s confirmed for %s.", amount, spec.itemLabel)
		if kind == "seat" {
			spec.subhead = "Your additional seat is ready on your Malibu Unlimited plan."
		} else {
			spec.subhead = "Pick your coding agent and copy the setup prompt to connect with your API key."
		}
		spec.amountLine = "$" + amount
		spec.methodLabel = "Card"
		spec.showUses = false
		spec.ctaLabel = "Copy your agent setup prompt"
		spec.ctaURL = "https://malibu.tech/unlimited/#setup"
		spec.stripHTML = `<p style="margin:0;font-size:13px;line-height:1.5;color:#143A45;"><strong>Need an API key first?</strong> Create or copy one in <a href="https://malibu.tech/console/keys" target="_blank" style="color:#F76B57;font-weight:700;text-decoration:none;">Console &rarr; API Keys</a>.</p>`
		spec.stripText = "Need an API key first? Create or copy one in Console -> API Keys: https://malibu.tech/console/keys"
	}

	subject = sanitizeHeaderText(spec.subject)
	htmlBody = renderPaymentHTML(spec)
	textBody = renderPaymentText(spec)
	return template, subject, htmlBody, textBody, true
}

func renderPaymentHTML(spec paymentEmailSpec) string {
	var usesHTML string
	if spec.showUses {
		usesHTML = `
              <p style="margin:0 0 10px 0;font-size:12px;font-weight:700;letter-spacing:0.06em;text-transform:uppercase;color:#8FB3BE;">
                Three good first uses
              </p>
              <table role="presentation" width="100%" cellspacing="0" cellpadding="0" border="0" style="background-color:#0C262E;border:1px solid #225362;border-radius:10px;margin-bottom:24px;">
                <tr>
                  <td style="padding:12px 16px;border-bottom:1px solid #1C4450;">
                    <a href="https://malibu.tech/console/images" target="_blank" style="font-size:14px;line-height:1.45;color:#FAFBFF;text-decoration:none;display:block;">
                      <span style="font-family:ui-monospace,SFMono-Regular,Menlo,Monaco,Consolas,monospace;color:#4BBBD0;margin-right:10px;">01</span>Generate a set of images in one style &rarr;
                    </a>
                  </td>
                </tr>
                <tr>
                  <td style="padding:12px 16px;border-bottom:1px solid #1C4450;">
                    <a href="https://malibu.tech/console/videos" target="_blank" style="font-size:14px;line-height:1.45;color:#FAFBFF;text-decoration:none;display:block;">
                      <span style="font-family:ui-monospace,SFMono-Regular,Menlo,Monaco,Consolas,monospace;color:#4BBBD0;margin-right:10px;">02</span>Turn your best image into a short video &rarr;
                    </a>
                  </td>
                </tr>
                <tr>
                  <td style="padding:12px 16px;">
                    <a href="https://malibu.tech/console/keys" target="_blank" style="font-size:14px;line-height:1.45;color:#FAFBFF;text-decoration:none;display:block;">
                      <span style="font-family:ui-monospace,SFMono-Regular,Menlo,Monaco,Consolas,monospace;color:#4BBBD0;margin-right:10px;">03</span>Call any model from the API with the same balance &rarr;
                    </a>
                  </td>
                </tr>
              </table>`
	}

	var b strings.Builder
	b.WriteString(`<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width,initial-scale=1">
  <title>`)
	b.WriteString(html.EscapeString(spec.subject))
	b.WriteString(`</title>
</head>
<body style="margin:0;padding:0;background-color:#F3F6F8;font-family:'Hanken Grotesk',-apple-system,BlinkMacSystemFont,'Segoe UI',Roboto,Helvetica,Arial,sans-serif;-webkit-font-smoothing:antialiased;">
  <div style="display:none;max-height:0;overflow:hidden;opacity:0;">
    `)
	b.WriteString(html.EscapeString(spec.preview))
	b.WriteString(`
  </div>
  <table role="presentation" width="100%" cellspacing="0" cellpadding="0" border="0" style="background-color:#F3F6F8;">
    <tr>
      <td align="center" style="padding:32px 16px;">
        <table role="presentation" width="560" cellspacing="0" cellpadding="0" border="0" style="width:100%;max-width:560px;background-color:#143A45;border-radius:16px;overflow:hidden;">
          <tr>
            <td style="padding:32px 32px 24px 32px;">
              <!-- Official Malibu logo mark + wordmark + coral square period -->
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
                `)
	b.WriteString(html.EscapeString(spec.headline))
	b.WriteString(`
              </h1>
              <p style="margin:0 0 22px 0;font-size:15px;line-height:1.55;color:#B8D0D8;">
                `)
	b.WriteString(html.EscapeString(spec.subhead))
	b.WriteString(`
              </p>

              <!-- Order summary card -->
              <table role="presentation" width="100%" cellspacing="0" cellpadding="0" border="0" style="background-color:#0C262E;border:1px solid #225362;border-radius:10px;margin-bottom:24px;">
                <tr>
                  <td style="padding:16px 18px;">
                    <table role="presentation" width="100%" cellspacing="0" cellpadding="0" border="0" style="font-size:13px;line-height:1.55;">
                      <tr>
                        <td style="color:#8FB3BE;padding:2px 0;">Item</td>
                        <td align="right" style="color:#FAFBFF;font-weight:600;padding:2px 0;">`)
	b.WriteString(html.EscapeString(spec.itemLabel))
	b.WriteString(`</td>
                      </tr>
                      <tr>
                        <td style="color:#8FB3BE;padding:2px 0;">Amount</td>
                        <td align="right" style="color:#FAFBFF;font-weight:600;padding:2px 0;">`)
	b.WriteString(html.EscapeString(spec.amountLine))
	b.WriteString(`</td>
                      </tr>
                      <tr>
                        <td style="color:#8FB3BE;padding:2px 0;">Payment method</td>
                        <td align="right" style="color:#FAFBFF;padding:2px 0;">`)
	b.WriteString(html.EscapeString(spec.methodLabel))
	b.WriteString(`</td>
                      </tr>
                      <tr>
                        <td style="color:#8FB3BE;padding:2px 0;">Date</td>
                        <td align="right" style="color:#FAFBFF;padding:2px 0;">`)
	b.WriteString(html.EscapeString(spec.dateUTC))
	b.WriteString(`</td>
                      </tr>
                      <tr>
                        <td style="color:#8FB3BE;padding:2px 0;">Reference</td>
                        <td align="right" style="font-family:ui-monospace,SFMono-Regular,Menlo,Monaco,Consolas,monospace;font-size:12px;color:#4BBBD0;padding:2px 0;">`)
	b.WriteString(html.EscapeString(spec.reference))
	b.WriteString(`</td>
                      </tr>
                    </table>
                  </td>
                </tr>
              </table>`)
	b.WriteString(usesHTML)
	b.WriteString(`

              <!-- Primary CTA -->
              <table role="presentation" cellspacing="0" cellpadding="0" border="0">
                <tr>
                  <td style="background-color:#F76B57;border-radius:10px;">
                    <a href="`)
	b.WriteString(html.EscapeString(spec.ctaURL))
	b.WriteString(`" target="_blank" style="display:inline-block;padding:13px 22px;font-size:14px;font-weight:700;color:#FAFBFF;text-decoration:none;">
                      `)
	b.WriteString(html.EscapeString(spec.ctaLabel))
	b.WriteString(` &rarr;
                    </a>
                  </td>
                </tr>
              </table>
            </td>
          </tr>

          <!-- Footer note strip -->
          <tr>
            <td style="background-color:#FAFBFF;padding:18px 32px;border-top:1px solid #E2E8F0;">
              `)
	b.WriteString(spec.stripHTML)
	b.WriteString(`
            </td>
          </tr>
        </table>

        <!-- Footer -->
        <table role="presentation" width="560" cellspacing="0" cellpadding="0" border="0" style="width:100%;max-width:560px;">
          <tr>
            <td style="padding:18px 8px 0 8px;text-align:center;font-size:12px;line-height:1.5;color:#64748B;">
              Malibu &middot; Payment confirmation &middot; Reply to this email if you need help.
            </td>
          </tr>
        </table>
      </td>
    </tr>
  </table>
</body>
</html>
`)
	return b.String()
}

func renderPaymentText(spec paymentEmailSpec) string {
	var b strings.Builder
	b.WriteString(spec.headline)
	b.WriteString("\n\n")
	b.WriteString(spec.subhead)
	b.WriteString("\n\n")
	b.WriteString("Order summary\n")
	b.WriteString("Item: ")
	b.WriteString(spec.itemLabel)
	b.WriteString("\nAmount: ")
	b.WriteString(spec.amountLine)
	b.WriteString("\nPayment method: ")
	b.WriteString(spec.methodLabel)
	b.WriteString("\nDate: ")
	b.WriteString(spec.dateUTC)
	b.WriteString("\nReference: ")
	b.WriteString(spec.reference)
	b.WriteString("\n")
	if spec.showUses {
		b.WriteString("\nThree good first uses\n")
		b.WriteString("01 Generate a set of images in one style: https://malibu.tech/console/images\n")
		b.WriteString("02 Turn your best image into a short video: https://malibu.tech/console/videos\n")
		b.WriteString("03 Call any model from the API with the same balance: https://malibu.tech/console/keys\n")
	}
	b.WriteString("\n")
	b.WriteString(spec.ctaLabel)
	b.WriteString(": ")
	b.WriteString(spec.ctaURL)
	b.WriteString("\n\n")
	b.WriteString(spec.stripText)
	b.WriteString("\n\nMalibu payment confirmation. Reply to this email if you need help.\n")
	return b.String()
}
