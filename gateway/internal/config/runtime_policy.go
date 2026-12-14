package config

import (
	"crypto/ed25519"
	"fmt"
)

const (
	DefaultRuntimePolicyPollSeconds = 20
	MinRuntimePolicyPollSeconds     = 5
	MaxRuntimePolicyPollSeconds     = 300
)

// RuntimePolicyConfig configures signed dynamic gateway runtime policy
// polling from the coordinator (/internal/gateway-policy, #186).
type RuntimePolicyConfig struct {
	Enabled             bool              `yaml:"enabled"`
	PollIntervalSeconds int               `yaml:"poll_interval_s"`
	SigningPublicKeys   map[string]string `yaml:"signing_public_keys"`
}

// Validate enforces RuntimePolicyConfig invariants. When Enabled is true, a
// bounded poll interval and valid Ed25519 keyring are required.
func (c RuntimePolicyConfig) Validate() error {
	if _, err := c.Keyring(); err != nil {
		return err
	}
	if !c.Enabled {
		if c.PollIntervalSeconds != 0 && (c.PollIntervalSeconds < MinRuntimePolicyPollSeconds || c.PollIntervalSeconds > MaxRuntimePolicyPollSeconds) {
			return fmt.Errorf("runtime_policy.poll_interval_s must be in %d..%d when set", MinRuntimePolicyPollSeconds, MaxRuntimePolicyPollSeconds)
		}
		return nil
	}
	if c.PollIntervalSeconds < MinRuntimePolicyPollSeconds || c.PollIntervalSeconds > MaxRuntimePolicyPollSeconds {
		return fmt.Errorf("runtime_policy.poll_interval_s must be in %d..%d when runtime_policy.enabled is true", MinRuntimePolicyPollSeconds, MaxRuntimePolicyPollSeconds)
	}
	if len(c.SigningPublicKeys) == 0 {
		return fmt.Errorf("runtime_policy.signing_public_keys must be non-empty when runtime_policy.enabled is true")
	}
	return nil
}

// Keyring decodes the configured Ed25519 signing public keys keyed by key_id.
func (c RuntimePolicyConfig) Keyring() (map[string]ed25519.PublicKey, error) {
	if len(c.SigningPublicKeys) == 0 {
		return nil, nil
	}
	return DecodeEd25519PublicKeyring("runtime_policy.signing_public_keys", c.SigningPublicKeys)
}
