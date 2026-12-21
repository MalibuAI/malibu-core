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

	// Valid Google OAuth config passes.
	valid := Config{
		Prepaid: PrepaidConfig{
			Conversions: PrepaidConversionsConfig{
				GoogleCustomerID:     "123-456-7890",
				GoogleDeveloperToken: "dev",
				GoogleRefreshToken:   "ref",
				GoogleClientID:       "cid",
				GoogleClientSecret:   "csec",
				GooglePaidActionID:   "999",
				PollIntervalSeconds:  30,
				HTTPTimeoutSeconds:   10,
				LeaseTTLSeconds:      300,
				BatchSize:            10,
				MaxAttempts:          8,
			},
		},
	}
	if err := valid.validatePrepaidConversions(); err != nil {
		t.Fatalf("expected valid config to pass: %v", err)
	}
}
