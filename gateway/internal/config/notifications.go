package config

import (
	"fmt"
	"net/mail"
	"strings"
)

// NotificationsConfig configures the daily quota-refill email
// (malibu-core#208). It is off by default; nothing is sent and the
// scheduler does not start until enabled is true.
type NotificationsConfig struct {
	Enabled  bool   `yaml:"enabled"`
	Provider string `yaml:"provider"`
	// APIKey is the Resend API key, normally env:RESEND_API_KEY.
	APIKey  string `yaml:"api_key"`
	APIURL  string `yaml:"api_url"`
	From    string `yaml:"from"`
	ReplyTo string `yaml:"reply_to"`
	// UnsubscribeHMACSecret signs the one-click unsubscribe tokens, normally
	// env:MALIBU_EMAIL_UNSUBSCRIBE_SECRET. When it is set the unsubscribe
	// endpoint is served even with enabled false, so links in mail already
	// sent keep working after the sender is turned off.
	UnsubscribeHMACSecret   string `yaml:"unsubscribe_hmac_secret"`
	PublicAPIBaseURL        string `yaml:"public_api_base_url"`
	SendHourUTC             int    `yaml:"send_hour_utc"`
	SendMinuteUTC           int    `yaml:"send_minute_utc"`
	MinTokensUsedYesterday  int64  `yaml:"min_tokens_used_yesterday"`
	MaxConsecutiveUnengaged int    `yaml:"max_consecutive_unengaged"`
	RateLimitPerSec         int    `yaml:"rate_limit_per_sec"`
	// MaxSendsPerRun caps the send attempts in one UTC day (counted from
	// email_notification_log, so restarts and retry runs share the cap).
	// Once reached the day's run stops and the remaining candidates stay
	// unclaimed. 0 means no cap.
	MaxSendsPerRun int `yaml:"max_sends_per_run"`
	// DryRun renders each email and logs one line per would-be send
	// (account id only), but never calls the provider and takes no daily
	// send lock, so a later live run the same day still sends.
	DryRun bool `yaml:"dry_run"`
	// UnlimitedTrialNudgeDisabled turns off the 2-hour zero-usage Unlimited
	// Plan trial setup email. Ships enabled whenever notifications.enabled is true.
	UnlimitedTrialNudgeDisabled      bool `yaml:"unlimited_trial_nudge_disabled"`
	UnlimitedTrialNudgeMinAgeMinutes int  `yaml:"unlimited_trial_nudge_min_age_minutes"`
	UnlimitedTrialNudgeMaxAgeMinutes int  `yaml:"unlimited_trial_nudge_max_age_minutes"`
	UnlimitedTrialNudgePollMinutes   int  `yaml:"unlimited_trial_nudge_poll_minutes"`
	// UnlimitedRenewalReminderDisabled turns off the reminder before the end of
	// an Unlimited period that does not renew by itself. Ships enabled whenever
	// notifications.enabled is true.
	UnlimitedRenewalReminderDisabled bool `yaml:"unlimited_renewal_reminder_disabled"`
	// UnlimitedLongWaitTipDisabled turns off the email that tells a subscriber
	// with a long slow-lane wait about PAYG overflow. Ships enabled whenever
	// notifications.enabled is true.
	UnlimitedLongWaitTipDisabled bool `yaml:"unlimited_long_wait_tip_disabled"`
	// PlanNonRenewalDisabled turns off the email that tells a customer before
	// the renewal date that Malibu does not renew their plan. Ships enabled
	// whenever notifications.enabled is true.
	PlanNonRenewalDisabled bool `yaml:"plan_non_renewal_disabled"`
	// PassNonstopDisabled turns off the email that tells a customer that their
	// Pass was slowed because of nonstop use. Ships enabled whenever
	// notifications.enabled is true; the coordinator lists nobody until its rule
	// is on.
	PassNonstopDisabled bool `yaml:"pass_nonstop_disabled"`
	// PassWaitlistDisabled turns off the emails to people on the Pass waitlist:
	// their number or how to get one, a friend who joined, and a seat to buy.
	// Ships enabled whenever notifications.enabled is true; the coordinator lists
	// nobody until its line is on.
	PassWaitlistDisabled bool `yaml:"pass_waitlist_disabled"`
	// PaymentEmailsDisabled turns off transactional payment confirmation emails.
	// Ships enabled whenever notifications.enabled is true.
	PaymentEmailsDisabled      bool `yaml:"payment_emails_disabled"`
	PaymentEmailsPollMinutes   int  `yaml:"payment_emails_poll_minutes"`
	PaymentEmailsMaxAgeMinutes int  `yaml:"payment_emails_max_age_minutes"`
}

// Defaults for the Unlimited Plan trial setup nudge email.
const (
	DefaultUnlimitedTrialNudgeMinAgeMinutes = 120
	DefaultUnlimitedTrialNudgeMaxAgeMinutes = 1080
	DefaultUnlimitedTrialNudgePollMinutes   = 15
)

// Defaults for transactional payment confirmation emails.
const (
	DefaultPaymentEmailsPollMinutes   = 2
	DefaultPaymentEmailsMaxAgeMinutes = 60
)

func (n NotificationsConfig) PaymentEmailsPollOrDefault() int {
	if n.PaymentEmailsPollMinutes == 0 {
		return DefaultPaymentEmailsPollMinutes
	}
	return n.PaymentEmailsPollMinutes
}

func (n NotificationsConfig) PaymentEmailsMaxAgeOrDefault() int {
	if n.PaymentEmailsMaxAgeMinutes == 0 {
		return DefaultPaymentEmailsMaxAgeMinutes
	}
	return n.PaymentEmailsMaxAgeMinutes
}

// UnlimitedTrialNudgeMinAgeOrDefault returns the configured minimum age in
// minutes, or DefaultUnlimitedTrialNudgeMinAgeMinutes when unset (0).
func (n NotificationsConfig) UnlimitedTrialNudgeMinAgeOrDefault() int {
	if n.UnlimitedTrialNudgeMinAgeMinutes == 0 {
		return DefaultUnlimitedTrialNudgeMinAgeMinutes
	}
	return n.UnlimitedTrialNudgeMinAgeMinutes
}

// UnlimitedTrialNudgeMaxAgeOrDefault returns the configured maximum age in
// minutes, or DefaultUnlimitedTrialNudgeMaxAgeMinutes when unset (0).
func (n NotificationsConfig) UnlimitedTrialNudgeMaxAgeOrDefault() int {
	if n.UnlimitedTrialNudgeMaxAgeMinutes == 0 {
		return DefaultUnlimitedTrialNudgeMaxAgeMinutes
	}
	return n.UnlimitedTrialNudgeMaxAgeMinutes
}

// UnlimitedTrialNudgePollOrDefault returns the configured poll interval in
// minutes, or DefaultUnlimitedTrialNudgePollMinutes when unset (0).
func (n NotificationsConfig) UnlimitedTrialNudgePollOrDefault() int {
	if n.UnlimitedTrialNudgePollMinutes == 0 {
		return DefaultUnlimitedTrialNudgePollMinutes
	}
	return n.UnlimitedTrialNudgePollMinutes
}

// MinUnsubscribeSecretBytes is the shortest accepted unsubscribe HMAC secret.
const MinUnsubscribeSecretBytes = 32

func DefaultNotificationsConfig() NotificationsConfig {
	return NotificationsConfig{
		Enabled:                          false,
		Provider:                         "resend",
		APIURL:                           "https://api.resend.com/emails",
		From:                             "Malibu <hello@mail.malibu.tech>",
		ReplyTo:                          "hello@malibu.tech",
		PublicAPIBaseURL:                 "https://api.malibu.tech",
		SendHourUTC:                      0,
		SendMinuteUTC:                    5,
		MinTokensUsedYesterday:           500_000,
		MaxConsecutiveUnengaged:          3,
		RateLimitPerSec:                  2,
		UnlimitedTrialNudgeMinAgeMinutes: DefaultUnlimitedTrialNudgeMinAgeMinutes,
		UnlimitedTrialNudgeMaxAgeMinutes: DefaultUnlimitedTrialNudgeMaxAgeMinutes,
		UnlimitedTrialNudgePollMinutes:   DefaultUnlimitedTrialNudgePollMinutes,
		PaymentEmailsPollMinutes:         DefaultPaymentEmailsPollMinutes,
		PaymentEmailsMaxAgeMinutes:       DefaultPaymentEmailsMaxAgeMinutes,
	}
}

// resolveEnv expands env: sentinels. With the sender enabled a missing
// variable fails the load (the house fail-closed rule). With it disabled the
// API key is ignored and a missing secret leaves the unsubscribe endpoint
// off, so a config that names the variables boots before they are set.
func (n *NotificationsConfig) resolveEnv() error {
	if !n.Enabled {
		n.APIKey = ""
		if strings.HasPrefix(n.UnsubscribeHMACSecret, "env:") {
			v, err := resolveEnvValue("notifications.unsubscribe_hmac_secret", n.UnsubscribeHMACSecret)
			if err != nil {
				v = ""
			}
			n.UnsubscribeHMACSecret = v
		}
		return nil
	}
	for _, f := range []struct {
		field string
		dst   *string
	}{
		{"notifications.api_key", &n.APIKey},
		{"notifications.unsubscribe_hmac_secret", &n.UnsubscribeHMACSecret},
	} {
		v, err := resolveEnvValue(f.field, *f.dst)
		if err != nil {
			return err
		}
		*f.dst = v
	}
	return nil
}

// UnsubscribeEnabled reports whether the unsubscribe endpoint can verify
// tokens.
func (n NotificationsConfig) UnsubscribeEnabled() bool {
	return len(n.UnsubscribeHMACSecret) >= MinUnsubscribeSecretBytes && !strings.HasPrefix(n.UnsubscribeHMACSecret, "env:")
}

func (n NotificationsConfig) validate() error {
	if n.UnsubscribeHMACSecret != "" && !strings.HasPrefix(n.UnsubscribeHMACSecret, "env:") && len(n.UnsubscribeHMACSecret) < MinUnsubscribeSecretBytes {
		return fmt.Errorf("notifications.unsubscribe_hmac_secret must be at least %d bytes", MinUnsubscribeSecretBytes)
	}
	if !n.Enabled {
		return nil
	}
	if n.Provider != "resend" {
		return fmt.Errorf("notifications.provider must be \"resend\"")
	}
	if !n.DryRun && strings.TrimSpace(n.APIKey) == "" {
		return fmt.Errorf("notifications.api_key must be set when notifications are enabled")
	}
	if !n.UnsubscribeEnabled() {
		return fmt.Errorf("notifications.unsubscribe_hmac_secret must be set (at least %d bytes) when notifications are enabled", MinUnsubscribeSecretBytes)
	}
	if err := requireHTTPSURL("notifications.api_url", n.APIURL); err != nil {
		return err
	}
	if err := requireHTTPSURL("notifications.public_api_base_url", n.PublicAPIBaseURL); err != nil {
		return err
	}
	if _, err := mail.ParseAddress(n.From); err != nil {
		return fmt.Errorf("notifications.from must be a valid address")
	}
	if n.ReplyTo != "" {
		if _, err := mail.ParseAddress(n.ReplyTo); err != nil {
			return fmt.Errorf("notifications.reply_to must be a valid address")
		}
	}
	if n.SendHourUTC < 0 || n.SendHourUTC > 23 {
		return fmt.Errorf("notifications.send_hour_utc must be 0-23")
	}
	if n.SendMinuteUTC < 0 || n.SendMinuteUTC > 59 {
		return fmt.Errorf("notifications.send_minute_utc must be 0-59")
	}
	if n.MinTokensUsedYesterday <= 0 {
		return fmt.Errorf("notifications.min_tokens_used_yesterday must be positive")
	}
	if n.MaxConsecutiveUnengaged <= 0 {
		return fmt.Errorf("notifications.max_consecutive_unengaged must be positive")
	}
	if n.RateLimitPerSec <= 0 || n.RateLimitPerSec > 100 {
		return fmt.Errorf("notifications.rate_limit_per_sec must be 1-100")
	}
	if n.MaxSendsPerRun < 0 {
		return fmt.Errorf("notifications.max_sends_per_run must be 0 (no cap) or positive")
	}
	if !n.UnlimitedTrialNudgeDisabled {
		minAge := n.UnlimitedTrialNudgeMinAgeOrDefault()
		maxAge := n.UnlimitedTrialNudgeMaxAgeOrDefault()
		poll := n.UnlimitedTrialNudgePollOrDefault()
		if minAge < 5 || minAge >= 2880 {
			return fmt.Errorf("notifications.unlimited_trial_nudge_min_age_minutes must be 5-2879")
		}
		if maxAge <= minAge || maxAge > 2880 {
			return fmt.Errorf("notifications.unlimited_trial_nudge_max_age_minutes must exceed min_age and be at most 2880")
		}
		if poll < 1 || poll > 120 {
			return fmt.Errorf("notifications.unlimited_trial_nudge_poll_minutes must be 1-120")
		}
	}
	if !n.PaymentEmailsDisabled {
		poll := n.PaymentEmailsPollOrDefault()
		maxAge := n.PaymentEmailsMaxAgeOrDefault()
		if poll < 1 || poll > 60 {
			return fmt.Errorf("notifications.payment_emails_poll_minutes must be 1-60")
		}
		if maxAge < 5 || maxAge > 1200 {
			return fmt.Errorf("notifications.payment_emails_max_age_minutes must be 5-1200")
		}
	}
	return nil
}

func requireHTTPSURL(field, raw string) error {
	if err := requireURL(field, raw); err != nil {
		return err
	}
	if !strings.HasPrefix(strings.ToLower(raw), "https://") {
		return fmt.Errorf("%s must be an https URL", field)
	}
	return nil
}
