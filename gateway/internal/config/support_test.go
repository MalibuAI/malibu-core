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

	t.Run("approver token validation and distinctness", func(t *testing.T) {
		c := DefaultSupportConfig()
		c.ApproverToken = "short"
		if err := c.validate(); err == nil {
			t.Fatal("expected error for short approver_token")
		}

		c2 := DefaultSupportConfig()
		c2.ApproverToken = "env:TEST_UNRESOLVED_APPROVER_TOKEN"
		if err := c2.validate(); err == nil {
			t.Fatal("expected error for unresolved approver_token env ref")
		}

		c3 := DefaultSupportConfig()
		c3.ApproverToken = strings.Repeat(" ", MinSupportApproverTokenBytes)
		if err := c3.validate(); err == nil {
			t.Fatal("expected error for whitespace-only approver_token")
		}

		t.Setenv("TEST_SHORT_APPROVER_TOKEN", "too-short")
		c4 := DefaultSupportConfig()
		c4.ApproverToken = "env:TEST_SHORT_APPROVER_TOKEN"
		if err := c4.resolveEnv(); err != nil {
			t.Fatalf("resolveEnv approver_token: %v", err)
		}
		if err := c4.validate(); err == nil {
			t.Fatal("expected error for short resolved approver_token")
		}

		tok := strings.Repeat("a", MinSupportApproverTokenBytes)
		t.Setenv("TEST_VALID_APPROVER_TOKEN", "  "+tok+"  ")
		c5 := DefaultSupportConfig()
		c5.ApproverToken = "env:TEST_VALID_APPROVER_TOKEN"
		if err := c5.resolveEnv(); err != nil {
			t.Fatalf("resolveEnv valid approver_token: %v", err)
		}
		if c5.ApproverToken != tok {
			t.Fatalf("expected trimmed approver_token, got %q", c5.ApproverToken)
		}
		if err := c5.validate(); err != nil {
			t.Fatalf("unexpected error for valid approver_token: %v", err)
		}

		// Equal to agent_token (including whitespace-equivalent) must fail.
		c6 := DefaultSupportConfig()
		c6.AgentToken = tok
		c6.ApproverToken = " " + tok + " "
		if err := c6.validate(); err == nil {
			t.Fatal("expected error when approver_token equals agent_token")
		}

		// Distinct from agent_token succeeds.
		c7 := DefaultSupportConfig()
		c7.AgentToken = tok
		c7.ApproverToken = strings.Repeat("b", MinSupportApproverTokenBytes)
		if err := c7.validate(); err != nil {
			t.Fatalf("unexpected error for distinct tokens: %v", err)
		}

		// Full Config.Validate rejects approver_token == coordinator.operator_key.
		full := validTestConfig()
		full.Coordinator.OperatorKey = tok
		full.Support.ApproverToken = " " + tok + " "
		if err := full.Validate(); err == nil {
			t.Fatal("expected Config.Validate error when approver_token equals coordinator.operator_key")
		}
		full.Support.ApproverToken = strings.Repeat("b", MinSupportApproverTokenBytes)
		if err := full.Validate(); err != nil {
			t.Fatalf("unexpected Config.Validate error for distinct approver_token: %v", err)
		}
	})

	t.Run("grant token validation and distinctness", func(t *testing.T) {
		c := DefaultSupportConfig()
		c.GrantToken = "short"
		if err := c.validate(); err == nil {
			t.Fatal("expected error for short grant_token")
		}
		tok := strings.Repeat("g", MinSupportGrantTokenBytes)
		c.AgentToken = tok
		c.GrantToken = " " + tok + " "
		if err := c.validate(); err == nil {
			t.Fatal("expected error when grant_token equals agent_token")
		}
		c.AgentToken = strings.Repeat("a", MinSupportAgentTokenBytes)
		c.ApproverToken = tok
		c.GrantToken = tok
		if err := c.validate(); err == nil {
			t.Fatal("expected error when grant_token equals approver_token")
		}
		c.ApproverToken = strings.Repeat("p", MinSupportApproverTokenBytes)
		c.WebhookSecret = tok
		if err := c.validate(); err == nil {
			t.Fatal("expected error when grant_token equals webhook_secret")
		}
		c.WebhookSecret = strings.Repeat("w", MinSupportWebhookSecretBytes)
		if err := c.validate(); err != nil {
			t.Fatalf("unexpected error for distinct grant_token: %v", err)
		}

		full := validTestConfig()
		full.Coordinator.OperatorKey = tok
		full.Support.GrantToken = tok
		if err := full.Validate(); err == nil {
			t.Fatal("expected error when grant_token equals coordinator.operator_key")
		}
		full.Coordinator.OperatorKey = strings.Repeat("k", MinSupportGrantTokenBytes)
		full.Coordinator.ServiceToken = tok
		if err := full.Validate(); err == nil {
			t.Fatal("expected error when grant_token equals coordinator.service_token")
		}
		full.Coordinator.ServiceToken = strings.Repeat("s", MinSupportGrantTokenBytes)
		if err := full.Validate(); err != nil {
			t.Fatalf("unexpected Config.Validate error for distinct grant_token: %v", err)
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

	t.Run("rejects unresolved env references and short resolved env secrets", func(t *testing.T) {
		c := DefaultSupportConfig()
		c.AgentToken = "env:TEST_UNRESOLVED_SUPPORT_TOKEN"
		if err := c.validate(); err == nil {
			t.Fatal("expected error for unresolved agent_token env ref")
		}

		t.Setenv("TEST_SHORT_SUPPORT_SECRET", "too-short")
		c2 := DefaultSupportConfig()
		c2.WebhookURL = "https://example.com/support-webhook"
		c2.WebhookSecret = "env:TEST_SHORT_SUPPORT_SECRET"
		if err := c2.resolveEnv(); err != nil {
			t.Fatalf("resolveEnv: %v", err)
		}
		if err := c2.validate(); err == nil {
			t.Fatal("expected error for short resolved webhook_secret")
		}

		c3 := DefaultSupportConfig()
		c3.AgentToken = "env:TEST_SHORT_SUPPORT_SECRET"
		if err := c3.resolveEnv(); err != nil {
			t.Fatalf("resolveEnv agent_token: %v", err)
		}
		if err := c3.validate(); err == nil {
			t.Fatal("expected error for short resolved agent_token")
		}

		c4 := DefaultSupportConfig()
		c4.AgentToken = strings.Repeat(" ", MinSupportAgentTokenBytes)
		if err := c4.validate(); err == nil {
			t.Fatal("expected error for whitespace-only agent_token")
		}

		for _, badConsole := range []string{
			"https://user:pass@malibu.tech/console/tickets",
			"https://malibu.tech/console/tickets?x=1",
			"https://malibu.tech/console/tickets#frag",
		} {
			c5 := DefaultSupportConfig()
			c5.ConsoleBaseURL = badConsole
			if err := c5.validate(); err == nil {
				t.Fatalf("expected error for console_base_url %q", badConsole)
			}
		}
	})
}

func TestSupportVisitorLimitDefaultsAndBounds(t *testing.T) {
	c := DefaultSupportConfig()
	if c.MaxOpenVisitorTickets != DefaultSupportMaxOpenVisitorTickets || c.VisitorMessagesPerDay != DefaultSupportVisitorMessagesPerDay || c.VisitorRetentionDays != DefaultSupportVisitorRetentionDays {
		t.Fatalf("defaults=%+v", c)
	}
	for name, mut := range map[string]func(*SupportConfig){
		"zero open cap":      func(c *SupportConfig) { c.MaxOpenVisitorTickets = 0 },
		"negative daily":     func(c *SupportConfig) { c.VisitorMessagesPerDay = -1 },
		"zero retention":     func(c *SupportConfig) { c.VisitorRetentionDays = 0 },
		"too long retention": func(c *SupportConfig) { c.VisitorRetentionDays = 366 },
	} {
		c := DefaultSupportConfig()
		mut(&c)
		if err := c.validate(); err == nil {
			t.Fatalf("%s: expected validation error", name)
		}
	}
}
