package config

import (
	"testing"

	"gopkg.in/yaml.v3"
)

func TestFreeTierBoundsDefaultsAndValidation(t *testing.T) {
	cfg := Default()
	if cfg.Quotas.FreeAccountConcurrency != 2 {
		t.Fatalf("default quotas.free_account_concurrency=%d want 2", cfg.Quotas.FreeAccountConcurrency)
	}
	if cfg.Timeouts.FreeStreamMaxSeconds != 180 {
		t.Fatalf("default timeouts.free_stream_max_seconds=%d want 180", cfg.Timeouts.FreeStreamMaxSeconds)
	}

	cases := []struct {
		name    string
		mutate  func(*Config)
		wantErr bool
	}{
		{
			name:    "defaults valid",
			mutate:  func(*Config) {},
			wantErr: false,
		},
		{
			name: "zero disables both caps",
			mutate: func(c *Config) {
				c.Quotas.FreeAccountConcurrency = 0
				c.Timeouts.FreeStreamMaxSeconds = 0
			},
			wantErr: false,
		},
		{
			name: "custom positive values valid",
			mutate: func(c *Config) {
				c.Quotas.FreeAccountConcurrency = 3
				c.Timeouts.FreeStreamMaxSeconds = 240
			},
			wantErr: false,
		},
		{
			name: "negative free_account_concurrency rejected",
			mutate: func(c *Config) {
				c.Quotas.FreeAccountConcurrency = -1
			},
			wantErr: true,
		},
		{
			name: "negative free_stream_max_seconds rejected",
			mutate: func(c *Config) {
				c.Timeouts.FreeStreamMaxSeconds = -1
			},
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := validTestConfig()
			tc.mutate(&c)
			err := c.Validate()
			if tc.wantErr && err == nil {
				t.Fatalf("expected validation error, got nil")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("unexpected validation error: %v", err)
			}
		})
	}
}

func TestFreeTierBoundsYAMLPreservesDefaults(t *testing.T) {
	cfg := validTestConfig()
	if err := yaml.Unmarshal([]byte("quotas: {}\ntimeouts: {}\n"), &cfg); err != nil {
		t.Fatalf("yaml.Unmarshal: %v", err)
	}
	if cfg.Quotas.FreeAccountConcurrency != 2 {
		t.Fatalf("unmarshaled quotas.free_account_concurrency=%d want 2", cfg.Quotas.FreeAccountConcurrency)
	}
	if cfg.Timeouts.FreeStreamMaxSeconds != 180 {
		t.Fatalf("unmarshaled timeouts.free_stream_max_seconds=%d want 180", cfg.Timeouts.FreeStreamMaxSeconds)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}
