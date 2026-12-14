package config

import (
	"crypto/ed25519"
	"encoding/base64"
	"strings"
	"testing"
)

func testGatewayPolicyPubBase64(seedByte byte) string {
	seed := make([]byte, ed25519.SeedSize)
	for i := range seed {
		seed[i] = seedByte
	}
	pub := ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey)
	return base64.StdEncoding.EncodeToString(pub)
}

func TestGatewayPolicyConfigValidate(t *testing.T) {
	if err := (GatewayPolicyConfig{}).Validate(); err != nil {
		t.Fatalf("empty config should validate: %v", err)
	}

	pub := testGatewayPolicyPubBase64(7)
	valid := GatewayPolicyConfig{
		Path:              "/etc/malibu/gateway-policy.json",
		SignaturePath:     "/etc/malibu/gateway-policy.json.sig",
		SigningPublicKeys: map[string]string{"ops-1": pub},
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid config failed: %v", err)
	}
	kr, err := valid.Keyring()
	if err != nil {
		t.Fatalf("keyring failed: %v", err)
	}
	if len(kr) != 1 || len(kr["ops-1"]) != ed25519.PublicKeySize {
		t.Fatalf("unexpected keyring: %#v", kr)
	}

	cases := []struct {
		name    string
		cfg     GatewayPolicyConfig
		wantErr string
	}{
		{
			name:    "sig path without policy path",
			cfg:     GatewayPolicyConfig{SignaturePath: "/tmp/p.sig"},
			wantErr: "gateway_policy.signature_path requires gateway_policy.path",
		},
		{
			name:    "policy path without sig path",
			cfg:     GatewayPolicyConfig{Path: "/tmp/p.json", SigningPublicKeys: map[string]string{"k": pub}},
			wantErr: "gateway_policy.path requires gateway_policy.signature_path",
		},
		{
			name:    "policy path without signing keys",
			cfg:     GatewayPolicyConfig{Path: "/tmp/p.json", SignaturePath: "/tmp/p.sig"},
			wantErr: "gateway_policy.path requires non-empty gateway_policy.signing_public_keys",
		},
		{
			name:    "whitespace key id",
			cfg:     GatewayPolicyConfig{Path: "/tmp/p.json", SignaturePath: "/tmp/p.sig", SigningPublicKeys: map[string]string{" k ": pub}},
			wantErr: "invalid key ID",
		},
		{
			name:    "unpadded base64 key",
			cfg:     GatewayPolicyConfig{Path: "/tmp/p.json", SignaturePath: "/tmp/p.sig", SigningPublicKeys: map[string]string{"k": strings.TrimRight(pub, "=")}},
			wantErr: "canonical padded base64",
		},
		{
			name:    "wrong key length",
			cfg:     GatewayPolicyConfig{Path: "/tmp/p.json", SignaturePath: "/tmp/p.sig", SigningPublicKeys: map[string]string{"k": base64.StdEncoding.EncodeToString([]byte("short"))}},
			wantErr: "32 bytes",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.cfg.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Validate() = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}
