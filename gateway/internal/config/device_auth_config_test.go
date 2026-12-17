package config

import (
	"strings"
	"testing"
)

// SPEC-006-R040: features.device_auth is default-off and, when enabled,
// needs an https verification URI and positive limits.
func TestDeviceAuthConfigValidation(t *testing.T) {
	if Default().Features.DeviceAuth.Enabled {
		t.Fatal("features.device_auth must default off")
	}
	enabled := func() Config {
		cfg := validTestConfig()
		cfg.Features.DeviceAuth = Default().Features.DeviceAuth
		cfg.Features.DeviceAuth.Enabled = true
		return cfg
	}
	if err := enabled().Validate(); err != nil {
		t.Fatalf("enabled default device_auth config: %v", err)
	}
	for name, mutate := range map[string]func(*DeviceAuthConfig){
		"http uri":         func(d *DeviceAuthConfig) { d.VerificationURI = "http://malibu.tech/console/connect" },
		"relative uri":     func(d *DeviceAuthConfig) { d.VerificationURI = "/console/connect" },
		"query in uri":     func(d *DeviceAuthConfig) { d.VerificationURI = "https://malibu.tech/connect?x=1" },
		"fragment in uri":  func(d *DeviceAuthConfig) { d.VerificationURI = "https://malibu.tech/connect#x" },
		"userinfo":         func(d *DeviceAuthConfig) { d.VerificationURI = "https://u@malibu.tech/connect" },
		"zero max live":    func(d *DeviceAuthConfig) { d.MaxLive = 0 },
		"zero start rate":  func(d *DeviceAuthConfig) { d.StartPerIPPerMinute = 0 },
		"zero poll rate":   func(d *DeviceAuthConfig) { d.PollPerIPPerMinute = 0 },
		"zero decide rate": func(d *DeviceAuthConfig) { d.DecidePerAccountPerMinute = 0 },
		"zero subnet rate": func(d *DeviceAuthConfig) { d.StartPerSubnetPerMinute = 0 },
		"zero key cap":     func(d *DeviceAuthConfig) { d.MaxActiveKeysPerAccount = 0 },
		"zero subnet live": func(d *DeviceAuthConfig) { d.MaxLivePerSubnet = 0 },
	} {
		cfg := enabled()
		mutate(&cfg.Features.DeviceAuth)
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "device_auth") {
			t.Fatalf("%s: Validate() = %v, want device_auth error", name, err)
		}
	}
	// Disabled configs are not checked, so an empty block stays valid.
	cfg := validTestConfig()
	cfg.Features.DeviceAuth = DeviceAuthConfig{}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("disabled empty device_auth: %v", err)
	}
}
