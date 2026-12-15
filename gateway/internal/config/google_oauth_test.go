package config

import (
	"strings"
	"testing"
)

func TestGoogleOAuthDefaultsAndValidation(t *testing.T) {
	def := Default()
	if def.Auth.GoogleOAuthEnabled {
		t.Fatal("GoogleOAuthEnabled must default to false")
	}
	if def.Quotas.GoogleSignupAccountsPerIPPerDay != 20 ||
		def.Quotas.GoogleSignupAccountsPerSubnetPerDay != 40 ||
		def.Quotas.GoogleSignupGlobalPerDay != 2000 {
		t.Fatalf("unexpected Google signup quota defaults: %+v", def.Quotas)
	}
	if def.Auth.OAuth.Google.AuthorizeURL == "" || def.Auth.OAuth.Google.TokenURL == "" || def.Auth.OAuth.Google.UserInfoURL == "" {
		t.Fatal("Google OAuth default endpoints must be populated")
	}

	// Enabled without credentials fails validation.
	missingCreds := validTestConfig()
	missingCreds.Auth.GoogleOAuthEnabled = true
	if err := missingCreds.Validate(); err == nil || !strings.Contains(err.Error(), "auth.oauth.google.client_id") {
		t.Fatalf("expected missing credentials error, got %v", err)
	}

	// Enabled without /auth/google/callback in callback_allowlist fails validation.
	missingCB := validTestConfig()
	missingCB.Auth.GoogleOAuthEnabled = true
	missingCB.Auth.OAuth.Google.ClientID = "google-client-id"
	missingCB.Auth.OAuth.Google.ClientSecret = "google-client-secret"
	if err := missingCB.Validate(); err == nil || !strings.Contains(err.Error(), "/auth/google/callback") {
		t.Fatalf("expected missing callback_allowlist error, got %v", err)
	}

	// Reusing google client_secret as wallet_fingerprint_secret fails validation.
	reusedSecret := validTestConfig()
	reusedSecret.Auth.GoogleOAuthEnabled = true
	reusedSecret.Auth.OAuth.Google.ClientID = "google-client-id"
	reusedSecret.Auth.OAuth.Google.ClientSecret = "shared-wallet-secret"
	reusedSecret.Auth.WalletSessions.WalletFingerprintSecret = "shared-wallet-secret"
	reusedSecret.Auth.OAuth.CallbackAllowlist = append(reusedSecret.Auth.OAuth.CallbackAllowlist, "https://api.malibu.tech/auth/google/callback")
	if err := rejectWalletSessionSecretReuse(reusedSecret); err == nil || !strings.Contains(err.Error(), "auth.oauth.google.client_secret") {
		t.Fatalf("expected secret reuse error mentioning auth.oauth.google.client_secret, got %v", err)
	}

	// Valid Google OAuth config passes.
	valid := validTestConfig()
	valid.Auth.GoogleOAuthEnabled = true
	valid.Auth.OAuth.Google.ClientID = "google-client-id"
	valid.Auth.OAuth.Google.ClientSecret = "google-client-secret"
	valid.Auth.OAuth.CallbackAllowlist = append(valid.Auth.OAuth.CallbackAllowlist, "https://api.malibu.tech/auth/google/callback")
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid Google OAuth config failed: %v", err)
	}

	// Whitespace-only Google credentials fail validation.
	ws := valid
	ws.Auth.OAuth.Google.ClientID = "   "
	if err := ws.Validate(); err == nil {
		t.Fatal("whitespace-only Google ClientID must fail validation")
	}

	// Non-HTTPS Google OAuth endpoint fails validation.
	insecure := valid
	insecure.Auth.OAuth.Google.TokenURL = "http://oauth2.googleapis.com/token"
	if err := insecure.Validate(); err == nil || !strings.Contains(err.Error(), "https") {
		t.Fatalf("expected https error for token_url, got %v", err)
	}
}

func TestGoogleOAuthResolveEnvSkipsUnsetWhenDisabled(t *testing.T) {
	t.Setenv("GOOGLE_OAUTH_CLIENT_ID", "")
	t.Setenv("GOOGLE_OAUTH_CLIENT_SECRET", "")

	disabled := validTestConfig()
	disabled.Auth.GoogleOAuthEnabled = false
	disabled.Auth.OAuth.Google.ClientID = "env:GOOGLE_OAUTH_CLIENT_ID"
	disabled.Auth.OAuth.Google.ClientSecret = "env:GOOGLE_OAUTH_CLIENT_SECRET"
	if err := disabled.resolveEnv(); err != nil {
		t.Fatalf("resolveEnv with google_oauth_enabled=false must not fail on unset google env placeholders: %v", err)
	}

	enabled := validTestConfig()
	enabled.Auth.GoogleOAuthEnabled = true
	enabled.Auth.OAuth.Google.ClientID = "env:GOOGLE_OAUTH_CLIENT_ID"
	enabled.Auth.OAuth.Google.ClientSecret = "env:GOOGLE_OAUTH_CLIENT_SECRET"
	if err := enabled.resolveEnv(); err == nil {
		t.Fatal("resolveEnv with google_oauth_enabled=true must fail closed when env var is unset")
	}
}
