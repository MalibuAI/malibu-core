package config

import (
	"crypto/ed25519"
	"fmt"
	"strings"
)

// GatewayPolicyConfig configures the signed dynamic gateway runtime policy
// document served to the gateway via GET /internal/gateway-policy (#186).
type GatewayPolicyConfig struct {
	Path              string            `yaml:"path"`
	SignaturePath     string            `yaml:"signature_path"`
	SigningPublicKeys map[string]string `yaml:"signing_public_keys"`
}

// Validate checks GatewayPolicyConfig invariants. An empty config is disabled.
func (c GatewayPolicyConfig) Validate() error {
	path := strings.TrimSpace(c.Path)
	sigPath := strings.TrimSpace(c.SignaturePath)
	if path == "" && sigPath == "" && len(c.SigningPublicKeys) == 0 {
		return nil
	}
	if sigPath != "" && path == "" {
		return fmt.Errorf("gateway_policy.signature_path requires gateway_policy.path")
	}
	if path != "" && sigPath == "" {
		return fmt.Errorf("gateway_policy.path requires gateway_policy.signature_path")
	}
	if path != "" && len(c.SigningPublicKeys) == 0 {
		return fmt.Errorf("gateway_policy.path requires non-empty gateway_policy.signing_public_keys")
	}
	if _, err := c.Keyring(); err != nil {
		return err
	}
	return nil
}

// Keyring decodes and returns the configured Ed25519 signing public keys keyed
// by key_id using canonical padded standard base64 decoding.
func (c GatewayPolicyConfig) Keyring() (map[string]ed25519.PublicKey, error) {
	if len(c.SigningPublicKeys) == 0 {
		return nil, nil
	}
	return decodeEd25519PublicKeyring("gateway_policy.signing_public_keys", c.SigningPublicKeys)
}
