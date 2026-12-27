package config

import (
	"strings"
	"testing"
)

// SPEC-006-R046: features.app_attest_guest is default-off and, when enabled,
// needs App IDs, unfunded_accounts, the gated model and positive limits.
func TestAppAttestGuestConfigValidation(t *testing.T) {
	d := Default().Features.AppAttestGuest
	if d.Enabled || d.UnfundedAccounts || d.AllowDevelopment {
		t.Fatal("features.app_attest_guest must default off")
	}
	if d.PerDeviceDailyMessages != 10 || d.GlobalDailyMessages != 2000 {
		t.Fatalf("defaults = %d/%d, want 10/2000", d.PerDeviceDailyMessages, d.GlobalDailyMessages)
	}
	enabled := func() Config {
		cfg := validTestConfig()
		cfg.Features.AppAttestGuest = AppAttestGuestDefaults()
		cfg.Features.AppAttestGuest.Enabled = true
		cfg.Features.AppAttestGuest.UnfundedAccounts = true
		cfg.Features.AppAttestGuest.AppIDs = "ABCDE12345.tech.malibu.ios, VWXYZ67890.tech.malibu.ios.internal"
		return cfg
	}
	if err := enabled().Validate(); err != nil {
		t.Fatalf("enabled config: %v", err)
	}
	if got := enabled().Features.AppAttestGuest.AppIDList(); len(got) != 2 {
		t.Fatalf("AppIDList = %v", got)
	}
	for name, mutate := range map[string]func(*AppAttestGuestConfig){
		"no app ids":          func(a *AppAttestGuestConfig) { a.AppIDs = "" },
		"bad app id":          func(a *AppAttestGuestConfig) { a.AppIDs = "tech.malibu.ios" },
		"lowercase team":      func(a *AppAttestGuestConfig) { a.AppIDs = "abcde12345.tech.malibu.ios" },
		"unfunded off":        func(a *AppAttestGuestConfig) { a.UnfundedAccounts = false },
		"ungated model":       func(a *AppAttestGuestConfig) { a.Model = "glm-5-free" },
		"zero device limit":   func(a *AppAttestGuestConfig) { a.PerDeviceDailyMessages = 0 },
		"zero global":         func(a *AppAttestGuestConfig) { a.GlobalDailyMessages = 0 },
		"share over 100":      func(a *AppAttestGuestConfig) { a.NewDeviceSharePercent = 101 },
		"ttl over a week":     func(a *AppAttestGuestConfig) { a.GuestKeyTTLMinutes = 10081 },
		"zero in flight":      func(a *AppAttestGuestConfig) { a.FreeMaxInFlight = 0 },
		"zero output tokens":  func(a *AppAttestGuestConfig) { a.FreeMaxOutputTokens = 0 },
		"negative give-backs": func(a *AppAttestGuestConfig) { a.MaxGiveBacksPerDevice = -1 },
	} {
		cfg := enabled()
		mutate(&cfg.Features.AppAttestGuest)
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "app_attest_guest") {
			t.Fatalf("%s: Validate() = %v, want app_attest_guest error", name, err)
		}
	}
	// Off, the block is not checked.
	cfg := validTestConfig()
	cfg.Features.AppAttestGuest.AppIDs = "garbage"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("disabled block validated: %v", err)
	}
}
