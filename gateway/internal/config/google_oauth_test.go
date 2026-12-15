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
}
