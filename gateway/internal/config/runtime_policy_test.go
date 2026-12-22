package config

import (
	"crypto/ed25519"
	"encoding/base64"
	"strings"
	"testing"
)

func testRuntimePolicyPubB64(seedByte byte) string {
	seed := make([]byte, ed25519.SeedSize)
	for i := range seed {
		seed[i] = seedByte
	}
	return base64.StdEncoding.EncodeToString(ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey))
}

func TestRuntimePolicyConfigValidate(t *testing.T) {
	def := Default()
	if def.RuntimePolicy.Enabled {
		t.Fatal("runtime_policy should default to disabled")
	}
	if def.RuntimePolicy.PollIntervalSeconds != DefaultRuntimePolicyPollSeconds {
		t.Fatalf("default poll_interval_s = %d, want %d", def.RuntimePolicy.PollIntervalSeconds, DefaultRuntimePolicyPollSeconds)
	}
	if err := def.RuntimePolicy.Validate(); err != nil {
		t.Fatalf("default RuntimePolicy failed validate: %v", err)
	}

	pub := testRuntimePolicyPubB64(5)
	enabled := RuntimePolicyConfig{
		Enabled:             true,
		PollIntervalSeconds: 15,
		SigningPublicKeys:   map[string]string{"ops-1": pub},
	}
	if err := enabled.Validate(); err != nil {
		t.Fatalf("enabled config failed validate: %v", err)
	}
	kr, err := enabled.Keyring()
	if err != nil || len(kr["ops-1"]) != ed25519.PublicKeySize {
		t.Fatalf("unexpected keyring: kr=%#v err=%v", kr, err)
	}

	cases := []struct {
		name    string
		cfg     RuntimePolicyConfig
		wantErr string
	}{
		{
			name:    "enabled missing keys",
			cfg:     RuntimePolicyConfig{Enabled: true, PollIntervalSeconds: 20},
			wantErr: "signing_public_keys must be non-empty",
		},
		{
			name:    "enabled poll too small",
			cfg:     RuntimePolicyConfig{Enabled: true, PollIntervalSeconds: 1, SigningPublicKeys: map[string]string{"ops-1": pub}},
			wantErr: "poll_interval_s",
		},
		{
			name:    "enabled poll too large",
			cfg:     RuntimePolicyConfig{Enabled: true, PollIntervalSeconds: 600, SigningPublicKeys: map[string]string{"ops-1": pub}},
			wantErr: "poll_interval_s",
		},
		{
			name:    "invalid key formatting even when disabled",
			cfg:     RuntimePolicyConfig{Enabled: false, SigningPublicKeys: map[string]string{"ops-1": "not-base64"}},
			wantErr: "canonical padded base64",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.cfg.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Validate() = %v, want %q", err, tc.wantErr)
			}
		})
	}
}
