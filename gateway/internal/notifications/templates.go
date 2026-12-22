package notifications

import (
	"html"
	"strings"
)

// Quota-refill email copy and markup, verbatim from malibu-core#208 (Malibu
// brand tokens: Ocean Night #143A45, Ice White #FAFBFF, Sunset Coral
// #F76B57, Ocean Breeze #4BBBD0; official logo-mark-white.png). The only
// variable is the unsubscribe URL.

const (
	QuotaRefillSubject     = "Your 1M free tokens are back"
	QuotaRefillPreviewText = "Your daily free quota on GLM 5.3 Flash Uncensored refilled at 00:00 UTC. Pick up where you left off."

	unsubscribePlaceholder = "{{UnsubscribeURL}}"
)

const quotaRefillHTML = `<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width,initial-scale=1">
  <title>Your 1M free tokens are back</title>
</head>
<body style="margin:0;padding:0;background-color:#F3F6F8;font-family:'Hanken Grotesk',-apple-system,BlinkMacSystemFont,'Segoe UI',Roboto,Helvetica,Arial,sans-serif;-webkit-font-smoothing:antialiased;">
  <div style="display:none;max-height:0;overflow:hidden;opacity:0;">
    Your daily free quota on GLM 5.3 Flash Uncensored refilled at 00:00 UTC. Pick up where you left off.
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
                Your 1M free tokens are back.
              </h1>
              <p style="margin:0 0 24px 0;font-size:15px;line-height:1.55;color:#B8D0D8;">
                Your daily free quota on GLM 5.3 Flash Uncensored refilled at 00:00 UTC. Pick up where you left off.
              </p>

              <!-- Primary CTA -->
              <table role="presentation" cellspacing="0" cellpadding="0" border="0" style="margin-bottom:24px;">
                <tr>
                  <td style="background-color:#F76B57;border-radius:10px;">
                    <a href="https://malibu.tech/console/chat" target="_blank" style="display:inline-block;padding:13px 22px;font-size:14px;font-weight:700;color:#FAFBFF;text-decoration:none;">
                      Open Malibu Console &rarr;
                    </a>
                  </td>
                </tr>
              </table>

              <!-- API endpoint + model slug pill -->
              <table role="presentation" width="100%" cellspacing="0" cellpadding="0" border="0" style="background-color:#0C262E;border:1px solid #225362;border-radius:10px;margin-bottom:20px;">
                <tr>
                  <td style="padding:14px 16px;font-family:ui-monospace,SFMono-Regular,Menlo,Monaco,Consolas,monospace;font-size:13px;line-height:1.5;color:#FAFBFF;">
                    <span style="color:#4BBBD0;">BASE_URL</span> https://api.malibu.tech/v1<br>
                    <span style="color:#4BBBD0;">MODEL&nbsp;&nbsp;&nbsp;</span> glm-5.3-flash-uncensored
                  </td>
                </tr>
              </table>

              <!-- Compact models line -->
              <p style="margin:0;font-size:12px;line-height:1.6;color:#8FB3BE;">
                <strong style="color:#FAFBFF;font-weight:600;">Models on your key:</strong>
                GLM 5.3 Flash Uncensored (1M/day free) &middot; DeepSeek V4.1 Flash 1214 Uncensored (Fast) &middot; GLM 5.3 Uncensored &middot; Claude Opus 5.5 &middot; GPT-6.2 Astra &middot; Gemini 4 Neon
              </p>
            </td>
          </tr>

          <!-- Paid plan strip -->
          <tr>
            <td style="background-color:#FAFBFF;padding:20px 32px;border-top:1px solid #E2E8F0;">
              <p style="margin:0 0 8px 0;font-size:13px;line-height:1.5;color:#143A45;">
                <strong>Hit the 1M cap yesterday?</strong> Add $9 for a Starter Plan and remove daily limits. 100% of your deposit stays as non-expiring credits across all Malibu models.
              </p>
              <a href="https://malibu.tech/plans" target="_blank" style="font-size:13px;font-weight:700;color:#F76B57;text-decoration:none;">
                See Malibu Plans &rarr;
              </a>
            </td>
          </tr>
        </table>

        <!-- Footer -->
        <table role="presentation" width="560" cellspacing="0" cellpadding="0" border="0" style="width:100%;max-width:560px;">
          <tr>
            <td style="padding:18px 8px 0 8px;text-align:center;font-size:12px;line-height:1.5;color:#64748B;">
              Malibu &middot; Zero-data-retention AI router &middot;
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

const quotaRefillText = `Your 1M free tokens are back.

Your daily free quota on GLM 5.3 Flash Uncensored refilled at 00:00 UTC. Pick up where you left off.

Open Malibu Console: https://malibu.tech/console/chat
Base URL: https://api.malibu.tech/v1
Model: glm-5.3-flash-uncensored

Models on your key:
GLM 5.3 Flash Uncensored (1M/day free), DeepSeek V4.1 Flash 1214 Uncensored (Fast), GLM 5.3 Uncensored, Claude Opus 5.5, GPT-6.2 Astra, Gemini 4 Neon

Hit the 1M cap yesterday? Add $9 for a Starter Plan and remove daily limits. 100% of your deposit stays as non-expiring credits across all Malibu models: https://malibu.tech/plans

---
Malibu - Zero-data-retention AI router
Unsubscribe in one click: {{UnsubscribeURL}}
`

// RenderQuotaRefill returns the subject, HTML and plain-text bodies with
// unsubscribeURL filled in (HTML-escaped in the HTML body).
func RenderQuotaRefill(unsubscribeURL string) (subject, htmlBody, textBody string) {
	htmlBody = strings.ReplaceAll(quotaRefillHTML, unsubscribePlaceholder, html.EscapeString(unsubscribeURL))
	textBody = strings.ReplaceAll(quotaRefillText, unsubscribePlaceholder, unsubscribeURL)
	return QuotaRefillSubject, htmlBody, textBody
}

const (
	UnlimitedTrialNudgeSubject     = "Connect your coding agent to Malibu Unlimited"
	UnlimitedTrialNudgePreviewText = "You started a 24-hour Malibu Unlimited trial, and we have not seen a request on your key yet."
)

const unlimitedTrialNudgeHTML = `<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width,initial-scale=1">
  <title>Connect your coding agent to Malibu Unlimited</title>
</head>
<body style="margin:0;padding:0;background-color:#F3F6F8;font-family:'Hanken Grotesk',-apple-system,BlinkMacSystemFont,'Segoe UI',Roboto,Helvetica,Arial,sans-serif;-webkit-font-smoothing:antialiased;">
  <div style="display:none;max-height:0;overflow:hidden;opacity:0;">
    You started a 24-hour Malibu Unlimited trial, and we have not seen a request on your key yet.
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
                Your Unlimited trial is active.
              </h1>
              <p style="margin:0 0 24px 0;font-size:15px;line-height:1.55;color:#B8D0D8;">
                You started a 24-hour Malibu Unlimited trial, and we have not seen a request on your key yet. Pick your coding agent and copy the setup prompt to run DeepSeek V4.1 Flash 1214 in under a minute.
              </p>

              <!-- Primary CTA -->
              <table role="presentation" cellspacing="0" cellpadding="0" border="0" style="margin-bottom:24px;">
                <tr>
                  <td style="background-color:#F76B57;border-radius:10px;">
                    <a href="https://malibu.tech/unlimited/#setup" target="_blank" style="display:inline-block;padding:13px 22px;font-size:14px;font-weight:700;color:#FAFBFF;text-decoration:none;">
                      Copy your agent setup prompt &rarr;
                    </a>
                  </td>
                </tr>
              </table>

              <!-- API endpoint + model slug pill -->
              <table role="presentation" width="100%" cellspacing="0" cellpadding="0" border="0" style="background-color:#0C262E;border:1px solid #225362;border-radius:10px;margin-bottom:20px;">
                <tr>
                  <td style="padding:14px 16px;font-family:ui-monospace,SFMono-Regular,Menlo,Monaco,Consolas,monospace;font-size:13px;line-height:1.6;color:#FAFBFF;">
                    <span style="color:#4BBBD0;">ANTHROPIC_BASE_URL</span> https://api.malibu.tech<br>
                    <span style="color:#4BBBD0;">OPENAI_BASE_URL&nbsp;&nbsp;&nbsp;</span> https://api.malibu.tech/v1<br>
                    <span style="color:#4BBBD0;">MODEL&nbsp;&nbsp;&nbsp;&nbsp;&nbsp;&nbsp;&nbsp;&nbsp;&nbsp;&nbsp;&nbsp;&nbsp;&nbsp;</span> deepseek-v4.1-flash-1214
                  </td>
                </tr>
              </table>

              <!-- Supported agents line -->
              <p style="margin:0;font-size:12px;line-height:1.6;color:#8FB3BE;">
                Works with Claude Code, OpenCode, Codex CLI, Cline, Roo Code, Pi, and Hermes.
              </p>
            </td>
          </tr>

          <!-- Console API keys strip -->
          <tr>
            <td style="background-color:#FAFBFF;padding:20px 32px;border-top:1px solid #E2E8F0;">
              <p style="margin:0 0 8px 0;font-size:13px;line-height:1.5;color:#143A45;">
                <strong>Need an API key first?</strong> Create or copy one in Malibu Console.
              </p>
              <a href="https://malibu.tech/console/keys" target="_blank" style="font-size:13px;font-weight:700;color:#F76B57;text-decoration:none;">
                Open API Keys &rarr;
              </a>
            </td>
          </tr>
        </table>

        <!-- Footer -->
        <table role="presentation" width="560" cellspacing="0" cellpadding="0" border="0" style="width:100%;max-width:560px;">
          <tr>
            <td style="padding:18px 8px 0 8px;text-align:center;font-size:12px;line-height:1.5;color:#64748B;">
              Malibu &middot; Zero-data-retention AI router &middot;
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

const unlimitedTrialNudgeText = `Your Unlimited trial is active.

You started a 24-hour Malibu Unlimited trial, and we have not seen a request on your key yet. Pick your coding agent and copy the setup prompt to run DeepSeek V4.1 Flash 1214 in under a minute.

Copy your agent setup prompt: https://malibu.tech/unlimited/#setup

ANTHROPIC_BASE_URL https://api.malibu.tech
OPENAI_BASE_URL https://api.malibu.tech/v1
MODEL deepseek-v4.1-flash-1214

Works with Claude Code, OpenCode, Codex CLI, Cline, Roo Code, Pi, and Hermes.

Need an API key first? Create or copy one in Malibu Console: https://malibu.tech/console/keys

---
Malibu - Zero-data-retention AI router
Unsubscribe in one click: {{UnsubscribeURL}}
`

// RenderUnlimitedTrialNudge returns the subject, HTML and plain-text bodies
// for the 2-hour zero-usage Unlimited trial setup nudge email with
// unsubscribeURL filled in (HTML-escaped in the HTML body).
func RenderUnlimitedTrialNudge(unsubscribeURL string) (subject, htmlBody, textBody string) {
	htmlBody = strings.ReplaceAll(unlimitedTrialNudgeHTML, unsubscribePlaceholder, html.EscapeString(unsubscribeURL))
	textBody = strings.ReplaceAll(unlimitedTrialNudgeText, unsubscribePlaceholder, unsubscribeURL)
	return UnlimitedTrialNudgeSubject, htmlBody, textBody
}
