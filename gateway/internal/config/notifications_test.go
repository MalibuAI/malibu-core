package config

import (
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestNotificationsDefaults(t *testing.T) {
	cfg := Default()
	n := cfg.Notifications
	if n.Enabled || n.DryRun {
		t.Fatal("notifications must default to disabled, not dry run")
	}
	if n.Provider != "resend" || n.APIURL != "https://api.resend.com/emails" || n.From != "Malibu <hello@mail.malibu.tech>" ||
		n.ReplyTo != "hello@malibu.tech" || n.PublicAPIBaseURL != "https://api.malibu.tech" ||
		n.SendHourUTC != 0 || n.SendMinuteUTC != 5 || n.MinTokensUsedYesterday != 500_000 ||
		n.MaxConsecutiveUnengaged != 3 || n.RateLimitPerSec != 2 || n.MaxSendsPerRun != 0 ||
		n.UnlimitedTrialNudgeDisabled ||
		n.UnlimitedTrialNudgeMinAgeMinutes != DefaultUnlimitedTrialNudgeMinAgeMinutes ||
		n.UnlimitedTrialNudgeMaxAgeMinutes != DefaultUnlimitedTrialNudgeMaxAgeMinutes ||
		n.UnlimitedTrialNudgePollMinutes != DefaultUnlimitedTrialNudgePollMinutes {
		t.Fatalf("defaults = %+v", n)
	}
	if cfg.Auth.OAuth.GitHub.EmailsURL != "https://api.github.com/user/emails" {
		t.Fatalf("emails_url default = %q", cfg.Auth.OAuth.GitHub.EmailsURL)
	}
	if n.UnsubscribeEnabled() {
		t.Fatal("unsubscribe must be off without a secret")
	}
}

func enabledNotifications() NotificationsConfig {
	n := DefaultNotificationsConfig()
	n.Enabled = true
	n.APIKey = "re_test"
	n.UnsubscribeHMACSecret = strings.Repeat("s", 32)
	return n
}

func TestNotificationsValidate(t *testing.T) {
	if err := enabledNotifications().validate(); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	if err := DefaultNotificationsConfig().validate(); err != nil {
		t.Fatalf("disabled default rejected: %v", err)
	}
	cases := map[string]func(*NotificationsConfig){
		"missing api key":  func(n *NotificationsConfig) { n.APIKey = "" },
		"missing secret":   func(n *NotificationsConfig) { n.UnsubscribeHMACSecret = "" },
		"short secret":     func(n *NotificationsConfig) { n.UnsubscribeHMACSecret = "short" },
		"bad provider":     func(n *NotificationsConfig) { n.Provider = "smtp" },
		"http api url":     func(n *NotificationsConfig) { n.APIURL = "http://api.resend.com/emails" },
		"http public base": func(n *NotificationsConfig) { n.PublicAPIBaseURL = "http://api.malibu.tech" },
		"bad from":         func(n *NotificationsConfig) { n.From = "not an address" },
		"bad reply to":     func(n *NotificationsConfig) { n.ReplyTo = "nope" },
		"hour":             func(n *NotificationsConfig) { n.SendHourUTC = 24 },
		"minute":           func(n *NotificationsConfig) { n.SendMinuteUTC = -1 },
		"min tokens":       func(n *NotificationsConfig) { n.MinTokensUsedYesterday = 0 },
		"max unengaged":    func(n *NotificationsConfig) { n.MaxConsecutiveUnengaged = 0 },
		"rate":             func(n *NotificationsConfig) { n.RateLimitPerSec = 0 },
		"rate too high":    func(n *NotificationsConfig) { n.RateLimitPerSec = 1000 },
		"negative cap":     func(n *NotificationsConfig) { n.MaxSendsPerRun = -1 },
		"nudge min low":    func(n *NotificationsConfig) { n.UnlimitedTrialNudgeMinAgeMinutes = 4 },
		"nudge min neg":    func(n *NotificationsConfig) { n.UnlimitedTrialNudgeMinAgeMinutes = -5 },
		"nudge max<=min":   func(n *NotificationsConfig) { n.UnlimitedTrialNudgeMaxAgeMinutes = 120 },
		"nudge max high":   func(n *NotificationsConfig) { n.UnlimitedTrialNudgeMaxAgeMinutes = 2881 },
		"nudge poll neg":   func(n *NotificationsConfig) { n.UnlimitedTrialNudgePollMinutes = -1 },
		"nudge poll high":  func(n *NotificationsConfig) { n.UnlimitedTrialNudgePollMinutes = 121 },
	}
	for name, mutate := range cases {
		n := enabledNotifications()
		mutate(&n)
		if err := n.validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// Zero-valued nudge settings default cleanly when omitted in struct literals.
	nZero := enabledNotifications()
	nZero.UnlimitedTrialNudgeMinAgeMinutes = 0
	nZero.UnlimitedTrialNudgeMaxAgeMinutes = 0
	nZero.UnlimitedTrialNudgePollMinutes = 0
	if err := nZero.validate(); err != nil {
		t.Fatalf("zero-valued nudge settings rejected: %v", err)
	}
	// Dry run needs no API key.
	n := enabledNotifications()
	n.APIKey = ""
	n.DryRun = true
	if err := n.validate(); err != nil {
		t.Fatalf("dry run without api key rejected: %v", err)
	}
	// A short literal secret is refused even when disabled.
	d := DefaultNotificationsConfig()
	d.UnsubscribeHMACSecret = "short"
	if err := d.validate(); err == nil {
		t.Fatal("short secret accepted while disabled")
	}
}

func notificationsYAML(t *testing.T, block string) string {
	t.Helper()
	original, err := yaml.Marshal(validTestConfig())
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := yaml.Unmarshal(original, &doc); err != nil {
		t.Fatal(err)
	}
	var n map[string]any
	if err := yaml.Unmarshal([]byte(block), &n); err != nil {
		t.Fatal(err)
	}
	doc["notifications"] = n
	out, err := yaml.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

func TestNotificationsEnvResolution(t *testing.T) {
	block := "enabled: %s\napi_key: env:MP_TEST_RESEND_KEY\nunsubscribe_hmac_secret: env:MP_TEST_UNSUB_SECRET\n"

	// Disabled with the variables unset: boots, sender and endpoint off.
	cfg, err := Load(writeTempConfig(t, notificationsYAML(t, strings.Replace(block, "%s", "false", 1))))
	if err != nil {
		t.Fatalf("disabled config with unset env must load: %v", err)
	}
	if cfg.Notifications.APIKey != "" || cfg.Notifications.UnsubscribeEnabled() {
		t.Fatalf("disabled notifications = %+v", cfg.Notifications)
	}

	// Disabled with the secret set: unsubscribe stays served.
	t.Setenv("MP_TEST_UNSUB_SECRET", strings.Repeat("k", 40))
	cfg, err = Load(writeTempConfig(t, notificationsYAML(t, strings.Replace(block, "%s", "false", 1))))
	if err != nil || !cfg.Notifications.UnsubscribeEnabled() || cfg.Notifications.APIKey != "" {
		t.Fatalf("disabled+secret cfg=%+v err=%v", cfg.Notifications, err)
	}

	// Enabled with the API key unset: fail closed.
	if _, err := Load(writeTempConfig(t, notificationsYAML(t, strings.Replace(block, "%s", "true", 1)))); err == nil {
		t.Fatal("enabled config with unset RESEND key must fail")
	}

	// Enabled with both set.
	t.Setenv("MP_TEST_RESEND_KEY", "re_live_x")
	cfg, err = Load(writeTempConfig(t, notificationsYAML(t, strings.Replace(block, "%s", "true", 1))))
	if err != nil || cfg.Notifications.APIKey != "re_live_x" || !cfg.Notifications.Enabled {
		t.Fatalf("enabled cfg=%+v err=%v", cfg.Notifications, err)
	}
}
