package config

import (
	"fmt"
	"net/url"
	"strings"
)

// SupportConfig configures first-party support chat and ticket webhooks.
// Webhooks stay off until webhook_url is configured.
type SupportConfig struct {
	// WebhookURL receives signed metadata-only events when tickets are
	// created or updated. Normally set directly or via env:MALIBU_SUPPORT_WEBHOOK_URL.
	WebhookURL string `yaml:"webhook_url"`
	// WebhookSecret signs outgoing webhook payloads with HMAC-SHA256.
	// Required whenever webhook_url is set. Normally env:MALIBU_SUPPORT_WEBHOOK_SECRET.
	WebhookSecret string `yaml:"webhook_secret"`
	// AgentToken is a narrowly scoped bearer that authorizes only the
	// /admin/tickets* routes as sender_role="agent" (it cannot impersonate
	// operators or clear human_only locks). Normally env:MALIBU_SUPPORT_AGENT_TOKEN.
	AgentToken string `yaml:"agent_token"`
	// ApproverToken is a ticket-scoped bearer for human support actions on
	// /admin/tickets* only (approve/discard drafts, direct replies, close,
	// clear human_only). It cannot reopen closed tickets or access any other
	// /admin/* route. Normally env:MALIBU_SUPPORT_APPROVER_TOKEN.
	ApproverToken string `yaml:"approver_token"`
	// GrantToken is a narrowly scoped bearer that authorizes only
	// /admin/support/grants/{credit,unlimited,lookup} (credit/unlimited capped
	// server-side by the Coordinator). Normally env:MALIBU_SUPPORT_GRANT_TOKEN.
	GrantToken string `yaml:"grant_token"`
	// DefaultHandlerMode controls initial routing for new tickets:
	// "agent_copilot" (default), "agent_auto", or "human_only".
	DefaultHandlerMode string `yaml:"default_handler_mode"`
	// ConsoleBaseURL is used in reply notification emails to link back to
	// the user's ticket thread.
	ConsoleBaseURL string `yaml:"console_base_url"`
	// MaxOpenVisitorTickets caps active anonymous (unclaimed) web chat
	// tickets across all visitors. New visitor chats get 429 at the cap;
	// signed-in Console tickets are unaffected.
	MaxOpenVisitorTickets int `yaml:"max_open_visitor_tickets"`
	// VisitorMessagesPerDay is a global rolling-24h ceiling on anonymous
	// visitor messages (new chats and replies together).
	VisitorMessagesPerDay int `yaml:"visitor_messages_per_day"`
	// VisitorRetentionDays deletes unclaimed visitor threads (closed or
	// idle) that have not been updated for this many days.
	VisitorRetentionDays int `yaml:"visitor_retention_days"`
}

const (
	// MinSupportWebhookSecretBytes is the shortest accepted support webhook HMAC secret.
	MinSupportWebhookSecretBytes = 32
	// MinSupportAgentTokenBytes is the shortest accepted support agent bearer token.
	MinSupportAgentTokenBytes = 32
	// MinSupportApproverTokenBytes is the shortest accepted support approver bearer token.
	MinSupportApproverTokenBytes = 32
	// MinSupportGrantTokenBytes is the shortest accepted support grant bearer token.
	MinSupportGrantTokenBytes = 32

	DefaultSupportMaxOpenVisitorTickets = 500
	DefaultSupportVisitorMessagesPerDay = 5000
	DefaultSupportVisitorRetentionDays  = 30
	maxSupportVisitorRetentionDays      = 365
	maxSupportVisitorLimit              = 1_000_000
)

func DefaultSupportConfig() SupportConfig {
	return SupportConfig{
		DefaultHandlerMode:    "agent_copilot",
		ConsoleBaseURL:        "https://malibu.tech/console/tickets",
		MaxOpenVisitorTickets: DefaultSupportMaxOpenVisitorTickets,
		VisitorMessagesPerDay: DefaultSupportVisitorMessagesPerDay,
		VisitorRetentionDays:  DefaultSupportVisitorRetentionDays,
	}
}

func (s *SupportConfig) resolveEnv() error {
	if s.AgentToken != "" {
		v, err := resolveEnvValue("support.agent_token", s.AgentToken)
		if err != nil {
			return err
		}
		s.AgentToken = strings.TrimSpace(v)
	}
	if s.ApproverToken != "" {
		v, err := resolveEnvValue("support.approver_token", s.ApproverToken)
		if err != nil {
			return err
		}
		s.ApproverToken = strings.TrimSpace(v)
	}
	if s.GrantToken != "" {
		v, err := resolveEnvValue("support.grant_token", s.GrantToken)
		if err != nil {
			return err
		}
		s.GrantToken = strings.TrimSpace(v)
	}
	if s.WebhookURL != "" {
		v, err := resolveEnvValue("support.webhook_url", s.WebhookURL)
		if err != nil {
			return err
		}
		s.WebhookURL = strings.TrimSpace(v)
	}
	if s.WebhookURL == "" {
		// Discard unused webhook secrets while webhooks are disabled so no
		// unvalidated secret stays in memory.
		s.WebhookSecret = ""
		return nil
	}
	if s.WebhookSecret != "" {
		v, err := resolveEnvValue("support.webhook_secret", s.WebhookSecret)
		if err != nil {
			return err
		}
		s.WebhookSecret = strings.TrimSpace(v)
	}
	return nil
}

func (s SupportConfig) validate() error {
	switch s.DefaultHandlerMode {
	case "", "agent_copilot", "agent_auto", "human_only":
	default:
		return fmt.Errorf("support.default_handler_mode must be agent_copilot, agent_auto, or human_only")
	}
	if s.MaxOpenVisitorTickets < 1 || s.MaxOpenVisitorTickets > maxSupportVisitorLimit {
		return fmt.Errorf("support.max_open_visitor_tickets must be between 1 and %d", maxSupportVisitorLimit)
	}
	if s.VisitorMessagesPerDay < 1 || s.VisitorMessagesPerDay > maxSupportVisitorLimit {
		return fmt.Errorf("support.visitor_messages_per_day must be between 1 and %d", maxSupportVisitorLimit)
	}
	if s.VisitorRetentionDays < 1 || s.VisitorRetentionDays > maxSupportVisitorRetentionDays {
		return fmt.Errorf("support.visitor_retention_days must be between 1 and %d", maxSupportVisitorRetentionDays)
	}
	if strings.HasPrefix(s.AgentToken, "env:") {
		return fmt.Errorf("support.agent_token contains unresolved env: reference")
	}
	if s.AgentToken != "" && len(strings.TrimSpace(s.AgentToken)) < MinSupportAgentTokenBytes {
		return fmt.Errorf("support.agent_token must be at least %d bytes", MinSupportAgentTokenBytes)
	}
	if strings.HasPrefix(s.ApproverToken, "env:") {
		return fmt.Errorf("support.approver_token contains unresolved env: reference")
	}
	if s.ApproverToken != "" && len(strings.TrimSpace(s.ApproverToken)) < MinSupportApproverTokenBytes {
		return fmt.Errorf("support.approver_token must be at least %d bytes", MinSupportApproverTokenBytes)
	}
	if s.ApproverToken != "" && s.AgentToken != "" &&
		strings.TrimSpace(s.ApproverToken) == strings.TrimSpace(s.AgentToken) {
		return fmt.Errorf("support.approver_token must differ from support.agent_token")
	}
	if strings.HasPrefix(s.GrantToken, "env:") {
		return fmt.Errorf("support.grant_token contains unresolved env: reference")
	}
	if s.GrantToken != "" && len(strings.TrimSpace(s.GrantToken)) < MinSupportGrantTokenBytes {
		return fmt.Errorf("support.grant_token must be at least %d bytes", MinSupportGrantTokenBytes)
	}
	if s.GrantToken != "" && s.AgentToken != "" &&
		strings.TrimSpace(s.GrantToken) == strings.TrimSpace(s.AgentToken) {
		return fmt.Errorf("support.grant_token must differ from support.agent_token")
	}
	if s.GrantToken != "" && s.ApproverToken != "" &&
		strings.TrimSpace(s.GrantToken) == strings.TrimSpace(s.ApproverToken) {
		return fmt.Errorf("support.grant_token must differ from support.approver_token")
	}
	if s.GrantToken != "" && s.WebhookSecret != "" &&
		strings.TrimSpace(s.GrantToken) == strings.TrimSpace(s.WebhookSecret) {
		return fmt.Errorf("support.grant_token must differ from support.webhook_secret")
	}
	if s.ConsoleBaseURL != "" {
		cu, err := url.Parse(s.ConsoleBaseURL)
		if err != nil || cu.Scheme != "https" || cu.Host == "" || cu.User != nil || cu.Fragment != "" || cu.RawQuery != "" {
			return fmt.Errorf("support.console_base_url must be an https URL without userinfo, query, or fragment")
		}
	}
	if strings.TrimSpace(s.WebhookURL) == "" {
		return nil
	}
	if strings.HasPrefix(s.WebhookURL, "env:") {
		return fmt.Errorf("support.webhook_url contains unresolved env: reference")
	}
	parsed, err := url.Parse(s.WebhookURL)
	if err != nil || parsed.Host == "" {
		return fmt.Errorf("support.webhook_url must be a valid URL")
	}
	if parsed.User != nil || parsed.Fragment != "" {
		return fmt.Errorf("support.webhook_url must not contain userinfo or fragments")
	}
	host := strings.ToLower(parsed.Hostname())
	if parsed.Scheme != "https" && !(parsed.Scheme == "http" && (host == "127.0.0.1" || host == "::1")) {
		return fmt.Errorf("support.webhook_url must use https (http allowed only for 127.0.0.1 or ::1)")
	}
	if strings.HasPrefix(s.WebhookSecret, "env:") {
		return fmt.Errorf("support.webhook_secret contains unresolved env: reference")
	}
	if len(strings.TrimSpace(s.WebhookSecret)) < MinSupportWebhookSecretBytes {
		return fmt.Errorf("support.webhook_secret must be at least %d bytes when support.webhook_url is set", MinSupportWebhookSecretBytes)
	}
	return nil
}
