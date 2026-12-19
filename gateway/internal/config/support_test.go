package config

import (
	"strings"
	"testing"
)

func TestSupportConfigValidation(t *testing.T) {
	t.Run("default valid", func(t *testing.T) {
		c := DefaultSupportConfig()
		if err := c.validate(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("rejects bad handler mode", func(t *testing.T) {
		c := DefaultSupportConfig()
		c.DefaultHandlerMode = "yolo"
		if err := c.validate(); err == nil {
			t.Fatal("expected error for invalid default_handler_mode")
		}
	})

	t.Run("rejects short agent token", func(t *testing.T) {
		c := DefaultSupportConfig()
		c.AgentToken = "short"
		if err := c.validate(); err == nil {
			t.Fatal("expected error for short agent_token")
		}
	})

	t.Run("rejects webhook url without secret", func(t *testing.T) {
		c := DefaultSupportConfig()
		c.WebhookURL = "https://example.com/support-webhook"
		if err := c.validate(); err == nil {
			t.Fatal("expected error when webhook_secret missing")
		}
	})

	t.Run("rejects non-https remote webhook url", func(t *testing.T) {
		c := DefaultSupportConfig()
		c.WebhookURL = "http://example.com/support-webhook"
		c.WebhookSecret = strings.Repeat("a", MinSupportWebhookSecretBytes)
		if err := c.validate(); err == nil {
			t.Fatal("expected error for plain http non-loopback webhook_url")
		}
	})

	t.Run("allows loopback http webhook for tests", func(t *testing.T) {
		c := DefaultSupportConfig()
		c.WebhookURL = "http://127.0.0.1:8787/support-webhook"
		c.WebhookSecret = strings.Repeat("a", MinSupportWebhookSecretBytes)
		if err := c.validate(); err != nil {
			t.Fatalf("unexpected error for loopback webhook_url: %v", err)
		}
	})

	t.Run("rejects localhost http and userinfo and fragment", func(t *testing.T) {
		for _, bad := range []string{
			"http://localhost:8787/support-webhook",
			"https://user:pass@example.com/support-webhook",
			"https://example.com/support-webhook#frag",
		} {
			c := DefaultSupportConfig()
			c.WebhookURL = bad
			c.WebhookSecret = strings.Repeat("a", MinSupportWebhookSecretBytes)
			if err := c.validate(); err == nil {
				t.Fatalf("expected error for %q", bad)
			}
		}
	})
}
