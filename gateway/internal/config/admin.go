package config

import (
	"fmt"
	"strings"
)

// AdminConfig holds the gateway's inbound operator credentials, one per
// scope. They are separate from coordinator.operator_key, which is the
// credential the gateway presents to the coordinator.
type AdminConfig struct {
	// OperatorKey authorizes the general /admin/* routes and the operator
	// branches of buyer routes. Normally env:GATEWAY_ADMIN_KEY.
	OperatorKey string `yaml:"operator_key"`
	// ReplicationKey authorizes replication control only: fence, unfence,
	// demote-reset and standby promote, and the replication status read.
	// Normally env:GATEWAY_REPLICATION_KEY.
	ReplicationKey string `yaml:"replication_key"`
	// ReadKey authorizes GET on the status and metrics routes only.
	// Normally env:GATEWAY_ADMIN_READ_KEY.
	ReadKey string `yaml:"read_key"`
	// AcceptLegacyOperatorKey keeps coordinator.operator_key accepted on
	// every operator route while callers move to the scoped keys. Unset
	// means true. Set it to false once every caller uses a scoped key;
	// operator_key and replication_key are then required.
	AcceptLegacyOperatorKey *bool `yaml:"accept_legacy_operator_key,omitempty"`
}

// MinAdminKeyBytes is the shortest accepted scoped operator key.
const MinAdminKeyBytes = 32

// LegacyOperatorKeyAccepted reports whether coordinator.operator_key is still
// accepted on inbound operator routes.
func (a AdminConfig) LegacyOperatorKeyAccepted() bool {
	return a.AcceptLegacyOperatorKey == nil || *a.AcceptLegacyOperatorKey
}

func (a *AdminConfig) fields() []struct {
	name string
	dst  *string
} {
	return []struct {
		name string
		dst  *string
	}{
		{"admin.operator_key", &a.OperatorKey},
		{"admin.replication_key", &a.ReplicationKey},
		{"admin.read_key", &a.ReadKey},
	}
}

func (a *AdminConfig) resolveEnv() error {
	for _, f := range a.fields() {
		if *f.dst == "" {
			continue
		}
		v, err := resolveEnvValue(f.name, *f.dst)
		if err != nil {
			return err
		}
		*f.dst = strings.TrimSpace(v)
	}
	return nil
}

// validateAdmin checks the scoped operator keys: each one that is set holds
// at least MinAdminKeyBytes bytes, and no two operator-facing credentials
// share a value.
func (c Config) validateAdmin() error {
	a := c.Admin
	scoped := a.fields()
	for _, f := range scoped {
		v := strings.TrimSpace(*f.dst)
		if strings.HasPrefix(v, "env:") {
			return fmt.Errorf("%s contains unresolved env: reference", f.name)
		}
		if v != "" && len(v) < MinAdminKeyBytes {
			return fmt.Errorf("%s must be at least %d bytes", f.name, MinAdminKeyBytes)
		}
	}
	others := []namedSecret{
		{name: "coordinator.operator_key", value: strings.TrimSpace(c.Coordinator.OperatorKey)},
		{name: "coordinator.service_token", value: strings.TrimSpace(c.Coordinator.ServiceToken)},
		{name: "coordinator.payout_token", value: strings.TrimSpace(c.Coordinator.PayoutToken)},
		{name: "support.agent_token", value: strings.TrimSpace(c.Support.AgentToken)},
		{name: "support.approver_token", value: strings.TrimSpace(c.Support.ApproverToken)},
		{name: "support.grant_token", value: strings.TrimSpace(c.Support.GrantToken)},
	}
	for i, f := range scoped {
		v := strings.TrimSpace(*f.dst)
		if v == "" {
			continue
		}
		for _, g := range scoped[i+1:] {
			if v == strings.TrimSpace(*g.dst) {
				return fmt.Errorf("%s must differ from %s", g.name, f.name)
			}
		}
		for _, o := range others {
			if v == o.value {
				return fmt.Errorf("%s must differ from %s", f.name, o.name)
			}
		}
	}
	if !a.LegacyOperatorKeyAccepted() {
		if strings.TrimSpace(a.OperatorKey) == "" {
			return fmt.Errorf("admin.operator_key must be set when admin.accept_legacy_operator_key is false")
		}
		if strings.TrimSpace(a.ReplicationKey) == "" {
			return fmt.Errorf("admin.replication_key must be set when admin.accept_legacy_operator_key is false")
		}
	}
	return nil
}
