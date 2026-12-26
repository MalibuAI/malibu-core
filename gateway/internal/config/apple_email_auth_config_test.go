package config

import (
	"strings"
	"testing"
)

func TestAppleAuthConfigValidation(t *testing.T) {
	cfg := validTestConfig()
	cfg.Auth.KeyHashSecret = "test-secret"
	cfg.Auth.AppleAuthEnabled = true
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "allowed_audiences") {
		t.Fatalf("expected allowed_audiences error, got %v", err)
	}

	cfg.Auth.Apple.AllowedAudiences = []string{"tech.malibu.ios"}
	cfg.Auth.Apple.JWKSURL = "http://appleid.apple.com/auth/keys"
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "https") {
		t.Fatalf("expected https error for jwks_url, got %v", err)
	}

	cfg.Auth.Apple.JWKSURL = "https://appleid.apple.com/auth/keys"
	cfg.Auth.Apple.Issuer = "https://evil.example"
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "issuer") {
		t.Fatalf("expected issuer error, got %v", err)
	}

	cfg.Auth.Apple.Issuer = "https://appleid.apple.com"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("valid apple config rejected: %v", err)
	}

	cfg.Auth.Apple.JWKSURL = "https://evil.example/auth/keys"
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "appleid.apple.com") {
		t.Fatalf("expected jwks_url host pin error, got %v", err)
	}
	cfg.Auth.Apple.JWKSURL = "https://appleid.apple.com/auth/keys"

	cfg.Auth.EmailOTPAuthEnabled = true
	cfg.Notifications.Enabled = false
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "notifications") {
		t.Fatalf("expected notifications required error for email OTP, got %v", err)
	}
	cfg.Notifications.Enabled = true
	cfg.Notifications.APIKey = "re_test"
	cfg.Notifications.From = "Malibu <hello@mail.malibu.tech>"
	cfg.Notifications.UnsubscribeHMACSecret = "0123456789abcdef0123456789abcdef"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("valid email OTP config rejected: %v", err)
	}
}

func TestReturnToAllowlistCustomNativeScheme(t *testing.T) {
	cfg := validTestConfig()
	cfg.Auth.KeyHashSecret = "test-secret"
	cfg.Auth.OAuth.ReturnToAllowlist = []string{
		"https://malibu.tech/console/auth/callback.html",
		"malibu-signin://auth/callback",
	}
	cfg.CORS.AllowedOrigins = []string{"https://malibu.tech"}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("expected custom native scheme without CORS entry to pass, got %v", err)
	}

	for _, bad := range []string{
		"javascript://example.com/%0aalert(1)",
		"data://text/html,hi",
		"file:///etc/passwd",
		"vbscript://host/path",
		"blob://origin/id",
		"about://blank",
		"malibu-signin://auth/callback?x=1",
		"malibu-signin://auth/callback#frag",
		"malibu-signin://user@auth/callback",
		"malibu-signin://auth/../escape",
		"malibu-signin://auth/%2e%2e/escape",
	} {
		cfg.Auth.OAuth.ReturnToAllowlist = []string{bad}
		if err := cfg.Validate(); err == nil {
			t.Fatalf("expected %q to be rejected", bad)
		}
	}

	// HTTP(S) return_to entries still require a matching CORS origin.
	cfg.Auth.OAuth.ReturnToAllowlist = []string{"https://other.example/callback"}
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "cors.allowed_origins") {
		t.Fatalf("expected missing CORS origin error, got %v", err)
	}
}
