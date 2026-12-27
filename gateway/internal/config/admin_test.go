package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func adminTestKey(fill string) string { return strings.Repeat(fill, MinAdminKeyBytes) }

func adminTestConfig() Config {
	cfg := validTestConfig()
	cfg.Admin.OperatorKey = adminTestKey("a")
	cfg.Admin.ReplicationKey = adminTestKey("b")
	cfg.Admin.ReadKey = adminTestKey("c")
	return cfg
}

func TestAdminConfigDefaultsAcceptLegacyKey(t *testing.T) {
	cfg := validTestConfig()
	if !cfg.Admin.LegacyOperatorKeyAccepted() {
		t.Fatal("unset accept_legacy_operator_key must mean accepted")
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("config without scoped keys must stay valid while the legacy key is accepted: %v", err)
	}
	off, on := false, true
	cfg.Admin.AcceptLegacyOperatorKey = &on
	if !cfg.Admin.LegacyOperatorKeyAccepted() {
		t.Fatal("explicit true must mean accepted")
	}
	cfg.Admin.AcceptLegacyOperatorKey = &off
	if cfg.Admin.LegacyOperatorKeyAccepted() {
		t.Fatal("explicit false must mean not accepted")
	}
}

func TestAdminConfigValidation(t *testing.T) {
	if err := adminTestConfig().Validate(); err != nil {
		t.Fatalf("three distinct 32-byte keys must validate: %v", err)
	}

	type mutation func(*Config)
	short := strings.Repeat("s", MinAdminKeyBytes-1)
	cases := []struct {
		name   string
		mutate mutation
		want   string
	}{
		{"short operator key", func(c *Config) { c.Admin.OperatorKey = short }, "admin.operator_key must be at least 32 bytes"},
		{"short replication key", func(c *Config) { c.Admin.ReplicationKey = short }, "admin.replication_key must be at least 32 bytes"},
		{"short read key", func(c *Config) { c.Admin.ReadKey = short }, "admin.read_key must be at least 32 bytes"},
		{"padded short key", func(c *Config) { c.Admin.ReadKey = "  " + short + "  " }, "admin.read_key must be at least 32 bytes"},
		{"unresolved env reference", func(c *Config) { c.Admin.OperatorKey = "env:ADMIN_TEST_UNRESOLVED_KEY_PADDED_TO_32_BYTES" }, "admin.operator_key contains unresolved env: reference"},
		{"replication equals operator", func(c *Config) { c.Admin.ReplicationKey = c.Admin.OperatorKey }, "admin.replication_key must differ from admin.operator_key"},
		{"read equals operator", func(c *Config) { c.Admin.ReadKey = c.Admin.OperatorKey }, "admin.read_key must differ from admin.operator_key"},
		{"read equals replication", func(c *Config) { c.Admin.ReadKey = c.Admin.ReplicationKey }, "admin.read_key must differ from admin.replication_key"},
		{"read equals replication after trim", func(c *Config) { c.Admin.ReadKey = " " + c.Admin.ReplicationKey + " " }, "admin.read_key must differ from admin.replication_key"},
		{"operator equals coordinator key", func(c *Config) {
			c.Coordinator.OperatorKey = adminTestKey("k")
			c.Admin.OperatorKey = c.Coordinator.OperatorKey
		}, "admin.operator_key must differ from coordinator.operator_key"},
		{"replication equals coordinator key", func(c *Config) {
			c.Coordinator.OperatorKey = adminTestKey("k")
			c.Admin.ReplicationKey = c.Coordinator.OperatorKey
		}, "admin.replication_key must differ from coordinator.operator_key"},
		{"read equals coordinator key", func(c *Config) {
			c.Coordinator.OperatorKey = adminTestKey("k")
			c.Admin.ReadKey = c.Coordinator.OperatorKey
		}, "admin.read_key must differ from coordinator.operator_key"},
		{"operator equals service token", func(c *Config) {
			c.Coordinator.ServiceToken = adminTestKey("t")
			c.Admin.OperatorKey = c.Coordinator.ServiceToken
		}, "admin.operator_key must differ from coordinator.service_token"},
		{"read equals support agent token", func(c *Config) {
			c.Support.AgentToken = adminTestKey("g")
			c.Admin.ReadKey = c.Support.AgentToken
		}, "admin.read_key must differ from support.agent_token"},
		{"operator equals support approver token", func(c *Config) {
			c.Support.ApproverToken = adminTestKey("p")
			c.Admin.OperatorKey = c.Support.ApproverToken
		}, "admin.operator_key must differ from support.approver_token"},
		{"operator equals support grant token", func(c *Config) {
			c.Support.GrantToken = adminTestKey("z")
			c.Admin.OperatorKey = c.Support.GrantToken
		}, "admin.operator_key must differ from support.grant_token"},
		{"legacy off without operator key", func(c *Config) {
			off := false
			c.Admin.AcceptLegacyOperatorKey = &off
			c.Admin.OperatorKey = ""
		}, "admin.operator_key must be set when admin.accept_legacy_operator_key is false"},
		{"legacy off without replication key", func(c *Config) {
			off := false
			c.Admin.AcceptLegacyOperatorKey = &off
			c.Admin.ReplicationKey = "   "
		}, "admin.replication_key must be set when admin.accept_legacy_operator_key is false"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := adminTestConfig()
			tc.mutate(&cfg)
			err := cfg.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Validate error = %v, want it to contain %q", err, tc.want)
			}
		})
	}

	t.Run("legacy off with operator and replication keys only", func(t *testing.T) {
		cfg := adminTestConfig()
		off := false
		cfg.Admin.AcceptLegacyOperatorKey = &off
		cfg.Admin.ReadKey = ""
		if err := cfg.Validate(); err != nil {
			t.Fatalf("the read key is optional: %v", err)
		}
	})
}

func TestAdminConfigRejectsWalletSecretReuse(t *testing.T) {
	cfg := validWalletSessionTestConfig()
	cfg.Admin.ReplicationKey = cfg.Auth.WalletSessions.WalletFingerprintSecret
	err := cfg.Validate()
	if err == nil || !strings.Contains(err.Error(), "admin.replication_key") {
		t.Fatalf("Validate error = %v, want a reuse error naming admin.replication_key", err)
	}
}

func TestLoadResolvesAdminKeysFromEnv(t *testing.T) {
	base, err := yaml.Marshal(validTestConfig())
	if err != nil {
		t.Fatal(err)
	}
	write := func(t *testing.T, extra string) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "gateway.yaml")
		body := strings.Replace(string(base), "\nadmin:", "\nadmin_unused:", 1) + extra
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	block := "admin:\n" +
		"  operator_key: env:ADMIN_TEST_OPERATOR_KEY\n" +
		"  replication_key: env:ADMIN_TEST_REPLICATION_KEY\n" +
		"  read_key: env:ADMIN_TEST_READ_KEY\n"

	t.Run("resolved and trimmed", func(t *testing.T) {
		t.Setenv("ADMIN_TEST_OPERATOR_KEY", adminTestKey("a")+"\n")
		t.Setenv("ADMIN_TEST_REPLICATION_KEY", adminTestKey("b"))
		t.Setenv("ADMIN_TEST_READ_KEY", adminTestKey("c"))
		cfg, err := Load(write(t, block+"  accept_legacy_operator_key: false\n"))
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.Admin.OperatorKey != adminTestKey("a") || cfg.Admin.ReplicationKey != adminTestKey("b") || cfg.Admin.ReadKey != adminTestKey("c") {
			t.Fatal("admin keys were not resolved from the environment")
		}
		if cfg.Admin.LegacyOperatorKeyAccepted() {
			t.Fatal("accept_legacy_operator_key: false was not read")
		}
	})

	t.Run("unset variable fails closed", func(t *testing.T) {
		t.Setenv("ADMIN_TEST_OPERATOR_KEY", adminTestKey("a"))
		t.Setenv("ADMIN_TEST_REPLICATION_KEY", "")
		t.Setenv("ADMIN_TEST_READ_KEY", adminTestKey("c"))
		_, err := Load(write(t, block))
		if err == nil || !strings.Contains(err.Error(), "admin.replication_key references env:ADMIN_TEST_REPLICATION_KEY") {
			t.Fatalf("Load error = %v, want the unset admin.replication_key reference", err)
		}
	})

	t.Run("short value fails closed", func(t *testing.T) {
		t.Setenv("ADMIN_TEST_OPERATOR_KEY", adminTestKey("a"))
		t.Setenv("ADMIN_TEST_REPLICATION_KEY", adminTestKey("b"))
		t.Setenv("ADMIN_TEST_READ_KEY", "short")
		_, err := Load(write(t, block))
		if err == nil || !strings.Contains(err.Error(), "admin.read_key must be at least 32 bytes") {
			t.Fatalf("Load error = %v, want the admin.read_key length error", err)
		}
	})

	t.Run("equal values fail closed", func(t *testing.T) {
		t.Setenv("ADMIN_TEST_OPERATOR_KEY", adminTestKey("a"))
		t.Setenv("ADMIN_TEST_REPLICATION_KEY", adminTestKey("a"))
		t.Setenv("ADMIN_TEST_READ_KEY", adminTestKey("c"))
		_, err := Load(write(t, block))
		if err == nil || !strings.Contains(err.Error(), "admin.replication_key must differ from admin.operator_key") {
			t.Fatalf("Load error = %v, want the distinctness error", err)
		}
	})
}
