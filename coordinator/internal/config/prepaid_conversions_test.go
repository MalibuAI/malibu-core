package config

import "testing"

func TestValidatePrepaidConversions(t *testing.T) {
	// Empty config passes (disabled by default).
	var empty Config
	if err := empty.validatePrepaidConversions(); err != nil {
		t.Fatalf("empty config should pass: %v", err)
	}

	// Rejects plaintext http endpoint.
	badURL := Config{
		Prepaid: PrepaidConfig{
			Conversions: PrepaidConversionsConfig{
				MetaAPIBaseURL:  "http://graph.facebook.com/v21.0",
				MetaPixelID:     "px1",
				MetaAccessToken: "tok",
			},
		},
	}
	if err := badURL.validatePrepaidConversions(); err == nil {
		t.Fatal("expected http base url rejected")
	}

	// Rejects loopback/private IP endpoint.
	badIP := Config{
		Prepaid: PrepaidConfig{
			Conversions: PrepaidConversionsConfig{
				RedditAPIBaseURL:  "https://169.254.169.254/latest",
				RedditPixelID:     "r1",
				RedditAccessToken: "tok",
			},
		},
	}
	if err := badIP.validatePrepaidConversions(); err == nil {
		t.Fatal("expected link-local IP rejected")
	}

	// Rejects path-traversal pixel id.
	badID := Config{
		Prepaid: PrepaidConfig{
			Conversions: PrepaidConversionsConfig{
				MetaPixelID:     "..",
				MetaAccessToken: "tok",
			},
		},
	}
	if err := badID.validatePrepaidConversions(); err == nil {
		t.Fatal("expected traversal pixel id rejected")
	}

	// Rejects partial Meta config.
	partialMeta := Config{
		Prepaid: PrepaidConfig{
			Conversions: PrepaidConversionsConfig{
				MetaPixelID: "px1",
			},
		},
	}
	if err := partialMeta.validatePrepaidConversions(); err == nil {
		t.Fatal("expected partial Meta config rejected")
	}

	// Valid Google Data Manager API OAuth config passes WITHOUT google_developer_token
	// and with only google_paid_after_trial_action_id.
	valid := Config{
		Prepaid: PrepaidConfig{
			Conversions: PrepaidConversionsConfig{
				GoogleCustomerID:             "123-456-7890",
				GoogleLoginCustomerID:        "987-654-3210",
				GoogleQuotaProject:           "example-quota-project",
				GoogleValidateOnly:           true,
				GoogleRefreshToken:           "ref",
				GoogleClientID:               "cid",
				GoogleClientSecret:           "csec",
				GooglePaidAfterTrialActionID: "9999999999",
				PollIntervalSeconds:          30,
				HTTPTimeoutSeconds:           10,
				LeaseTTLSeconds:              300,
				BatchSize:                    10,
				MaxAttempts:                  8,
			},
		},
	}
	if err := valid.validatePrepaidConversions(); err != nil {
		t.Fatalf("expected valid Data Manager config to pass: %v", err)
	}

	// Deprecated google_developer_token alone does not trigger Google validation error.
	depOnly := Config{
		Prepaid: PrepaidConfig{
			Conversions: PrepaidConversionsConfig{
				GoogleDeveloperToken: "old-dev-token",
			},
		},
	}
	if err := depOnly.validatePrepaidConversions(); err != nil {
		t.Fatalf("deprecated google_developer_token alone should be ignored: %v", err)
	}

	// Rejects invalid/hyphen-only Google customer IDs, quota project, and non-numeric action IDs.
	for _, tc := range []struct {
		name string
		edit func(*PrepaidConversionsConfig)
	}{
		{"hyphen-only customer id", func(c *PrepaidConversionsConfig) { c.GoogleCustomerID = "---" }},
		{"alpha customer id", func(c *PrepaidConversionsConfig) { c.GoogleCustomerID = "123-abc-7890" }},
		{"legacy googleads endpoint", func(c *PrepaidConversionsConfig) { c.GoogleAPIBaseURL = "https://googleads.googleapis.com/v18" }},
		{"legacy googleads subdomain", func(c *PrepaidConversionsConfig) { c.GoogleAPIBaseURL = "https://eu.googleads.googleapis.com/v18" }},
		{"bad login customer id", func(c *PrepaidConversionsConfig) { c.GoogleLoginCustomerID = "../bad" }},
		{"hyphen-only login customer id", func(c *PrepaidConversionsConfig) { c.GoogleLoginCustomerID = "---" }},
		{"bad quota project", func(c *PrepaidConversionsConfig) { c.GoogleQuotaProject = "bad project" }},
		{"bad paid after trial action id", func(c *PrepaidConversionsConfig) { c.GooglePaidAfterTrialActionID = ".." }},
		{"non-numeric paid after trial action id", func(c *PrepaidConversionsConfig) { c.GooglePaidAfterTrialActionID = "abc123" }},
		{"missing all action ids", func(c *PrepaidConversionsConfig) { c.GooglePaidAfterTrialActionID = "" }},
	} {
		cfg := valid
		tc.edit(&cfg.Prepaid.Conversions)
		if err := cfg.validatePrepaidConversions(); err == nil {
			t.Fatalf("%s: expected validation error", tc.name)
		}
	}

	// env: resolution works for the new Google fields.
	t.Setenv("TEST_G_LOGIN_CID", "111-222-3333")
	t.Setenv("TEST_G_QUOTA_PROJ", "proj-1")
	t.Setenv("TEST_G_PAT_ACTION", "9999999999")
	envCfg := valid
	envCfg.Prepaid.Conversions.GoogleLoginCustomerID = "env:TEST_G_LOGIN_CID"
	envCfg.Prepaid.Conversions.GoogleQuotaProject = "env:TEST_G_QUOTA_PROJ"
	envCfg.Prepaid.Conversions.GooglePaidAfterTrialActionID = "env:TEST_G_PAT_ACTION"
	if err := envCfg.resolveEnv(); err != nil {
		t.Fatalf("resolveEnv failed: %v", err)
	}
	if envCfg.Prepaid.Conversions.GoogleLoginCustomerID != "111-222-3333" ||
		envCfg.Prepaid.Conversions.GoogleQuotaProject != "proj-1" ||
		envCfg.Prepaid.Conversions.GooglePaidAfterTrialActionID != "9999999999" {
		t.Fatalf("unexpected resolved env values: %+v", envCfg.Prepaid.Conversions)
	}
}
