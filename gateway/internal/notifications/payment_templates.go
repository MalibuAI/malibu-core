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
	w, f := credits/1_000_000, credits%1_000_000
	if f == 0 {
		return fmt.Sprintf("%d", w)
	}
	if f%10_000 == 0 {
		return fmt.Sprintf("%d.%02d", w, f/10_000)
	}
	return strings.TrimRight(fmt.Sprintf("%d.%06d", w, f), "0")
}

func paymentMethodLabel(rail string) string {
	switch rail {
	case "base_usdc":
		return "USDC on Base"
	case "tron_usdt":
		return "USDT on Tron"
	case "x402":
		return "x402"
	case "plan_balance":
		return "Malibu balance"
	case "wallet":
		return "Alipay or WeChat Pay"
	case "gift":
		return "No charge"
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
	if ts, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(raw)); err == nil {
		return ts.UTC().Format("Jan 2, 2006 at 15:04 UTC")
	}
	return sanitizeHeaderText(raw)
}

func sanitizeHeaderText(s string) string {
	return strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(s, "\r", " "), "\n", " "))
}

// giftOfferText says how to get the second gift, or "" when there is none.
func giftOfferText(o *GiftOffer) string {
	if o == nil || o.MaxCredits <= 0 {
		return ""
	}
	until := ""
	if ts, err := time.Parse(time.RFC3339, o.ExpiresAtUTC); err == nil {
		until = " by " + ts.UTC().Format("January 2, 2006")
	}
	upTo := FormatPaymentAmountUSD(o.MaxCredits)
	pct := func(bps int64) string { return strings.TrimSuffix(fmt.Sprintf("%.1f", float64(bps)/100), ".0") + "%" }
	switch {
	case o.Kind == "unlimited":
		return fmt.Sprintf("You can get $%s more: pay for your first full month of Malibu Unlimited%s.", upTo, until)
	case o.CryptoBps > 0 && o.CardBps > 0:
		return fmt.Sprintf("You can get up to $%s more: make your first top-up%s and we add %s if you pay with crypto, or %s by card.", upTo, until, pct(o.CryptoBps), pct(o.CardBps))
	case o.CryptoBps > 0:
		return fmt.Sprintf("You can get up to $%s more: top up with crypto%s and we add %s.", upTo, until, pct(o.CryptoBps))
	default:
		return fmt.Sprintf("You can get up to $%s more with your first top-up%s.", upTo, until)
	}
}

type paymentEmailSpec struct {
	subject, preview, headline, subhead, item, amount, method, dateUTC, ref, ctaLabel, ctaURL, stripHTML, stripText, footer string
	showUses                                                                                                                bool
}

const (
	balanceStripHTML = `<p style="margin:0;font-size:13px;color:#143A45">Check your balance anytime in <a href="https://malibu.tech/console/balance" style="color:#F76B57;font-weight:700;text-decoration:none">Console &rarr; Balance</a>.</p>`
	balanceStripText = "Check your balance anytime in Console -> Balance: https://malibu.tech/console/balance"
	usesBlockHTML    = `<p style="margin:0 0 10px;font-size:12px;font-weight:700;text-transform:uppercase;color:#8FB3BE">Three good first uses</p><table width="100%" cellspacing="0" cellpadding="0" style="background:#0C262E;border:1px solid #225362;border-radius:10px;margin-bottom:24px">` +
		`<tr><td style="padding:12px 16px;border-bottom:1px solid #1C4450"><a href="https://malibu.tech/console/images" style="font-size:14px;color:#FAFBFF;text-decoration:none"><span style="font-family:monospace;color:#4BBBD0;margin-right:10px">01</span>Generate a set of images in one style &rarr;</a></td></tr>` +
		`<tr><td style="padding:12px 16px;border-bottom:1px solid #1C4450"><a href="https://malibu.tech/console/videos" style="font-size:14px;color:#FAFBFF;text-decoration:none"><span style="font-family:monospace;color:#4BBBD0;margin-right:10px">02</span>Turn your best image into a short video &rarr;</a></td></tr>` +
		`<tr><td style="padding:12px 16px"><a href="https://malibu.tech/console/keys" style="font-size:14px;color:#FAFBFF;text-decoration:none"><span style="font-family:monospace;color:#4BBBD0;margin-right:10px">03</span>Call any model from the API with the same balance &rarr;</a></td></tr></table>`
	usesBlockText = "\nThree good first uses\n01 Generate a set of images in one style: https://malibu.tech/console/images\n02 Turn your best image into a short video: https://malibu.tech/console/videos\n03 Call any model from the API with the same balance: https://malibu.tech/console/keys\n"
)

// RenderPaymentEmail returns template name, subject, HTML body, and plain text
// body for a confirmed payment event. All dynamic fields are HTML-escaped.
func RenderPaymentEmail(ev PaymentEvent) (template, subject, htmlBody, textBody string, ok bool) {
	if ev.AmountCredits <= 0 {
		return "", "", "", "", false
	}
	amount, dateUTC := FormatPaymentAmountUSD(ev.AmountCredits), formatUTCDate(ev.OccurredAtUTC)
	ref := sanitizeHeaderText(ev.Reference)
	if ref == "" {
		ref = sanitizeHeaderText(ev.EventID)
	}
	sp := paymentEmailSpec{dateUTC: dateUTC, ref: ref, method: paymentMethodLabel(ev.Rail), amount: "$" + amount, stripHTML: balanceStripHTML, stripText: balanceStripText, footer: "payment confirmation"}

	switch ev.Kind {
	case "prepaid_topup":
		template = storage.EmailTemplatePaymentTopUpConfirmed
		sp.subject = fmt.Sprintf("Your $%s Malibu balance is ready", amount)
		sp.preview = fmt.Sprintf("$%s was added to your Malibu balance. Here is your summary and three ways to use it.", amount)
		sp.headline = fmt.Sprintf("Your $%s balance is ready.", amount)
		sp.subhead = "Here is your order summary and three ways to put it to work."
		sp.item, sp.showUses, sp.ctaLabel, sp.ctaURL = "Prepaid balance top-up", true, "Open Malibu", "https://malibu.tech/console/chat"
	case "auto_recharge":
		template = storage.EmailTemplatePaymentAutoRechargeConfirmed
		sp.subject = fmt.Sprintf("Auto-recharge complete: $%s added to Malibu", amount)
		sp.preview = fmt.Sprintf("Auto-recharge added $%s to your Malibu balance.", amount)
		sp.headline = fmt.Sprintf("$%s added to your balance.", amount)
		sp.subhead = "Your auto-recharge rule ran and your balance is updated."
		sp.item, sp.method, sp.ctaLabel, sp.ctaURL = "Auto-recharge", "Card", "View Balance", "https://malibu.tech/console/balance"
		sp.stripHTML = `<p style="margin:0;font-size:13px;color:#143A45">Manage auto-recharge in <a href="https://malibu.tech/console/balance" style="color:#F76B57;font-weight:700;text-decoration:none">Console &rarr; Balance</a>.</p>`
		sp.stripText = "Manage auto-recharge in Console -> Balance: https://malibu.tech/console/balance"
	case "malibu_plan":
		template = storage.EmailTemplatePaymentPlanConfirmed
		tier := planTierLabel(ev.Tier)
		sp.subject = fmt.Sprintf("Your Malibu %s Plan is active", tier)
		sp.preview = fmt.Sprintf("Your %s Plan is active with $%s credited as non-expiring balance.", tier, amount)
		sp.headline = fmt.Sprintf("Your %s Plan is active.", tier)
		sp.subhead = "Here is your order summary and three ways to put your credits to work."
		sp.item, sp.amount = fmt.Sprintf("Malibu %s Plan", tier), fmt.Sprintf("$%s credited as non-expiring balance", amount)
		sp.showUses, sp.ctaLabel, sp.ctaURL = true, "Open Malibu", "https://malibu.tech/console/chat"
	case "unlimited_invoice":
		template = storage.EmailTemplatePaymentUnlimitedConfirmed
		kind := strings.ToLower(strings.TrimSpace(ev.EventType))
		switch kind {
		case "monthly", "annual":
			sp.subject, sp.headline, sp.item = "Your Malibu Unlimited subscription is active", "Your Malibu Unlimited subscription is active.", fmt.Sprintf("Malibu Unlimited (%s)", kind)
			sp.subhead = "Pick your coding agent and copy the setup prompt to connect with your API key."
		case "seat":
			sp.subject, sp.headline, sp.item = "Malibu Unlimited seat added", "Your Malibu Unlimited seat is ready.", "Malibu Unlimited (seat)"
			sp.subhead = "Your additional seat is ready on your Malibu Unlimited plan."
		case "period":
			sp.subject, sp.headline, sp.item = "Your 30 days of Malibu Unlimited are paid", "Your 30 days of Malibu Unlimited are paid.", "Malibu Unlimited (30 days, no automatic renewal)"
			sp.subhead = "This was one payment. The plan does not renew by itself, and you can add another 30 days in Console during its last 7 days."
		default:
			sp.subject, sp.headline, sp.item = "Malibu Unlimited payment confirmed", "Your Malibu Unlimited payment is confirmed.", "Malibu Unlimited"
			sp.subhead = "Pick your coding agent and copy the setup prompt to connect with your API key."
		}
		sp.preview = fmt.Sprintf("Payment of $%s confirmed for %s.", amount, sp.item)
		sp.ctaLabel, sp.ctaURL = "Copy your agent setup prompt", "https://malibu.tech/unlimited/#setup"
		sp.stripHTML = `<p style="margin:0;font-size:13px;color:#143A45"><strong>Need an API key first?</strong> Open <a href="https://malibu.tech/console/keys" style="color:#F76B57;font-weight:700;text-decoration:none">Console &rarr; API Keys</a>.</p>`
		sp.stripText = "Need an API key first? Open Console -> API Keys: https://malibu.tech/console/keys"
	case "buyer_gift":
		template = storage.EmailTemplateBuyerGift
		sp.subject = fmt.Sprintf("You got $%s in Malibu credit", amount)
		sp.preview = fmt.Sprintf("$%s in credit was added to your account because you joined through a friend's link.", amount)
		sp.headline = fmt.Sprintf("$%s in credit is yours.", amount)
		sp.subhead = "You joined through a friend's link, so we added this gift to your account. Malibu uses it before your paid balance."
		sp.item, sp.footer, sp.ctaLabel, sp.ctaURL = "Welcome gift", "welcome gift", "Open Malibu", "https://malibu.tech/console/chat"
		if more := giftOfferText(ev.GiftOffer); more != "" {
			sp.subhead += " " + more
			sp.ctaLabel, sp.ctaURL = "Add balance", "https://malibu.tech/console/balance"
			if ev.GiftOffer.Kind == "unlimited" {
				sp.ctaLabel, sp.ctaURL = "See Unlimited", "https://malibu.tech/unlimited/"
			}
		}
	default:
		return "", "", "", "", false
	}

	subject = sanitizeHeaderText(sp.subject)
	esc := html.EscapeString
	uses := ""
	if sp.showUses {
		uses = usesBlockHTML
	}
	row := func(k, v, style string) string {
		return fmt.Sprintf(`<tr><td style="color:#8FB3BE;padding:2px 0">%s</td><td align="right" style="%s">%s</td></tr>`, k, style, esc(v))
	}
	htmlBody = fmt.Sprintf(`<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>%s</title></head><body style="margin:0;padding:0;background:#F3F6F8;font-family:'Hanken Grotesk',sans-serif"><div style="display:none;max-height:0;overflow:hidden;opacity:0">%s</div><table role="presentation" width="100%%" cellspacing="0" cellpadding="0" style="background:#F3F6F8"><tr><td align="center" style="padding:32px 16px"><table role="presentation" width="560" cellspacing="0" cellpadding="0" style="width:100%%;max-width:560px;background:#143A45;border-radius:16px;overflow:hidden"><tr><td style="padding:32px 32px 24px"><table role="presentation" cellspacing="0" cellpadding="0" style="margin-bottom:24px"><tr><td style="padding-right:10px"><img src="https://malibu.tech/logo-mark-white.png" width="26" height="26" alt="Malibu" style="display:block;border:0"></td><td style="font-size:20px;font-weight:700;color:#FAFBFF">Malibu<span style="display:inline-block;width:5px;height:5px;background:#F76B57;margin-left:2px"></span></td></tr></table><h1 style="margin:0 0 10px;font-size:28px;line-height:1.2;font-weight:700;color:#FAFBFF">%s</h1><p style="margin:0 0 22px;font-size:15px;line-height:1.55;color:#B8D0D8">%s</p><table role="presentation" width="100%%" cellspacing="0" cellpadding="0" style="background:#0C262E;border:1px solid #225362;border-radius:10px;margin-bottom:24px"><tr><td style="padding:16px 18px"><table role="presentation" width="100%%" cellspacing="0" cellpadding="0" style="font-size:13px;line-height:1.55">%s%s%s%s%s</table></td></tr></table>%s<table role="presentation" cellspacing="0" cellpadding="0"><tr><td style="background:#F76B57;border-radius:10px"><a href="%s" style="display:inline-block;padding:13px 22px;font-size:14px;font-weight:700;color:#FAFBFF;text-decoration:none">%s &rarr;</a></td></tr></table></td></tr><tr><td style="background:#FAFBFF;padding:18px 32px;border-top:1px solid #E2E8F0">%s</td></tr></table><p style="padding:18px 8px 0;text-align:center;font-size:12px;color:#64748B">Malibu &middot; %s &middot; Reply to this email if you need help.</p></td></tr></table></body></html>`,
		esc(sp.subject), esc(sp.preview), esc(sp.headline), esc(sp.subhead),
		row("Item", sp.item, "color:#FAFBFF;font-weight:600;padding:2px 0;"),
		row("Amount", sp.amount, "color:#FAFBFF;font-weight:600;padding:2px 0;"),
		row("Payment method", sp.method, "color:#FAFBFF;padding:2px 0;"),
		row("Date", sp.dateUTC, "color:#FAFBFF;padding:2px 0;"),
		row("Reference", sp.ref, "font-family:ui-monospace,SFMono-Regular,Menlo,Monaco,Consolas,monospace;font-size:12px;color:#4BBBD0;padding:2px 0;"),
		uses, esc(sp.ctaURL), esc(sp.ctaLabel), sp.stripHTML, esc(strings.ToUpper(sp.footer[:1])+sp.footer[1:]))

	usesTxt := ""
	if sp.showUses {
		usesTxt = usesBlockText
	}
	textBody = fmt.Sprintf("%s\n\n%s\n\nOrder summary\nItem: %s\nAmount: %s\nPayment method: %s\nDate: %s\nReference: %s\n%s\n%s: %s\n\n%s\n\nMalibu %s. Reply to this email if you need help.\n",
		sp.headline, sp.subhead, sp.item, sp.amount, sp.method, sp.dateUTC, sp.ref, usesTxt, sp.ctaLabel, sp.ctaURL, sp.stripText, sp.footer)
	return template, subject, htmlBody, textBody, true
}
