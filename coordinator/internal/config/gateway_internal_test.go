package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const testPayoutToken = "9f3c2a7b41e8d0c65a1f7e2b93d4c8a06e5b1f2d7c3a9e40"

func TestGatewayPayoutTokenValidation(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(*Config)
		wantErr string
	}{
		{"unset is valid", func(c *Config) {}, ""},
		{"strong token is valid", func(c *Config) { c.Auth.GatewayPayoutToken = testPayoutToken }, ""},
		{"rollout flag with token is valid", func(c *Config) {
			c.Auth.GatewayPayoutToken = testPayoutToken
			c.Auth.GatewayPayoutRollout = true
		}, ""},
		{"rollout flag without token", func(c *Config) { c.Auth.GatewayPayoutRollout = true }, "requires auth.gateway_payout_token"},
		{"whitespace only", func(c *Config) { c.Auth.GatewayPayoutToken = "   " }, "only whitespace"},
		{"too short", func(c *Config) { c.Auth.GatewayPayoutToken = "short-payout-token" }, "too_short"},
		{"low entropy", func(c *Config) { c.Auth.GatewayPayoutToken = strings.Repeat("ab", 20) }, "low_entropy"},
		{"placeholder", func(c *Config) { c.Auth.GatewayPayoutToken = "changeme" }, "placeholder_denied"},
		{"equal to service token", func(c *Config) {
			c.Auth.GatewayServiceToken = testPayoutToken
			c.Auth.GatewayPayoutToken = testPayoutToken + " "
		}, "must differ from auth.gateway_service_token"},
		{"equal to operator key", func(c *Config) {
			c.Auth.OperatorKey = testPayoutToken
			c.Auth.GatewayPayoutToken = testPayoutToken
		}, "must differ from auth.operator_key"},
		{"equal to named operator key", func(c *Config) {
			c.Auth.OperatorKeys = map[string]string{"alice": testPayoutToken}
			c.Auth.GatewayPayoutToken = testPayoutToken
		}, "must differ from auth.operator_keys.alice"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := validTestConfig()
			tc.mutate(&cfg)
			err := cfg.Validate()
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("Validate: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Validate error = %v, want %q", err, tc.wantErr)
			}
			if strings.Contains(err.Error(), testPayoutToken) {
				t.Fatalf("error leaks the token: %v", err)
			}
		})
	}
}

func TestGatewayPayoutRouteTokens(t *testing.T) {
	check := func(name string, cfg Config, wantTokens []string, wantRollout string) {
		t.Helper()
		tokens, rollout := cfg.GatewayPayoutRouteTokens()
		if !reflect.DeepEqual(tokens, wantTokens) || rollout != wantRollout {
			t.Fatalf("%s: tokens %v rollout %q, want %v %q", name, tokens, rollout, wantTokens, wantRollout)
		}
	}
	cfg := validTestConfig()
	check("unset", cfg, []string{"gateway-service-token"}, "")
	cfg.Auth.GatewayPayoutToken = " " + testPayoutToken + " "
	check("set", cfg, []string{testPayoutToken}, "")
	cfg.Auth.GatewayPayoutRollout = true
	check("rollout", cfg, []string{testPayoutToken}, "gateway-service-token")
	check("no tokens", Config{}, nil, "")
}

func TestGatewayPayoutTokenFromEnv(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "coordinator.yaml")
	body := "auth:\n  operator_key: 0123456789abcdefABCDEFghijklmnop\n  gateway_service_token: gateway-service-token\n  gateway_payout_token: env:TEST_COORD_PAYOUT_TOKEN\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEST_COORD_PAYOUT_TOKEN", "")
	if _, err := Load(path); err == nil || !strings.Contains(err.Error(), "auth.gateway_payout_token references env:TEST_COORD_PAYOUT_TOKEN") {
		t.Fatalf("empty env: %v", err)
	}
	t.Setenv("TEST_COORD_PAYOUT_TOKEN", testPayoutToken)
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Auth.GatewayPayoutToken != testPayoutToken {
		t.Fatal("payout token not resolved from env")
	}
}

func TestListenInternalValidation(t *testing.T) {
	cfg := validTestConfig()
	if cfg.Listen.InternalPort != 0 || !cfg.Listen.InternalRoutesOnPublicPorts || cfg.Listen.InternalBindAddress != "127.0.0.1" {
		t.Fatalf("defaults: %+v", cfg.Listen)
	}
	cases := []struct {
		name    string
		mutate  func(*ListenConfig)
		wantErr string
	}{
		{"internal port set", func(l *ListenConfig) { l.InternalPort = 8445 }, ""},
		{"internal only", func(l *ListenConfig) { l.InternalPort = 8445; l.InternalRoutesOnPublicPorts = false }, ""},
		{"off without port", func(l *ListenConfig) { l.InternalRoutesOnPublicPorts = false }, "requires listen.internal_port"},
		{"negative", func(l *ListenConfig) { l.InternalPort = -1 }, "between 0 and 65535"},
		{"too large", func(l *ListenConfig) { l.InternalPort = 70000 }, "between 0 and 65535"},
		{"same as provider", func(l *ListenConfig) { l.InternalPort = l.ProviderPort }, "must differ"},
		{"same as buyer", func(l *ListenConfig) { l.InternalPort = l.BuyerPort }, "must differ"},
		{"public bind", func(l *ListenConfig) { l.InternalPort = 8445; l.InternalBindAddress = "0.0.0.0" }, "loopback"},
		{"empty bind", func(l *ListenConfig) { l.InternalPort = 8445; l.InternalBindAddress = "" }, "loopback"},
		{"localhost name", func(l *ListenConfig) { l.InternalPort = 8445; l.InternalBindAddress = "localhost" }, "loopback IP"},
		{"ipv6 loopback", func(l *ListenConfig) { l.InternalPort = 8445; l.InternalBindAddress = "::1" }, ""},
		{"padded loopback", func(l *ListenConfig) { l.InternalPort = 8445; l.InternalBindAddress = " 127.0.0.1 " }, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := validTestConfig()
			tc.mutate(&cfg.Listen)
			err := cfg.Validate()
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("Validate: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Validate error = %v, want %q", err, tc.wantErr)
			}
		})
	}
}
