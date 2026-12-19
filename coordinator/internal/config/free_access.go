package config

import (
	"fmt"
	"strings"
)

// FreeAccessConfig governs the free routed model perk (free_access.*): a
// model id served at no charge to accounts holding an active paid
// subscription (a Malibu Plans tier or the Unlimited Plan), with a daily
// request limit per account and a global daily cap.
//
// It is reloaded on SIGHUP, so enabled: false followed by SIGHUP turns the
// perk off without a restart: every free admit is then refused and the
// gateway answers 429 pointing at the paid model.
type FreeAccessConfig struct {
	// Enabled admits free requests. Default false.
	Enabled bool `yaml:"enabled"`
	// Model is the exact public model id of the free perk, as the gateway
	// sends it on admit (default: deepseek-v4.1-flash-1214-free).
	Model string `yaml:"model"`
	// PerAccountDailyRequests is each account's free request limit per UTC
	// day. A request that ends with no tokens served does not count.
	PerAccountDailyRequests int64 `yaml:"per_account_daily_requests"`
	// GlobalDailyRequests caps free requests across all accounts per UTC day.
	GlobalDailyRequests int64 `yaml:"global_daily_requests"`
}

// Free access defaults: off, 200 requests per account and 90,000 in total per
// UTC day.
const (
	DefaultFreeAccessModel           = "deepseek-v4.1-flash-1214-free"
	DefaultFreeAccessPerAccountDaily = 200
	DefaultFreeAccessGlobalDaily     = 90_000
	maxFreeAccessDailyRequests       = 10_000_000
)

// DefaultFreeAccessConfig returns the default (disabled) free access config.
func DefaultFreeAccessConfig() FreeAccessConfig {
	return FreeAccessConfig{
		Enabled:                 false,
		Model:                   DefaultFreeAccessModel,
		PerAccountDailyRequests: DefaultFreeAccessPerAccountDaily,
		GlobalDailyRequests:     DefaultFreeAccessGlobalDaily,
	}
}

func (c Config) validateFreeAccess() error {
	f := c.FreeAccess
	model := strings.TrimSpace(f.Model)
	if f.Enabled && model == "" {
		return fmt.Errorf("free_access.model is required when free_access.enabled is true")
	}
	if len(model) > 128 {
		return fmt.Errorf("free_access.model must be at most 128 characters")
	}
	for i := 0; i < len(model); i++ {
		ch := model[i]
		if !((ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == '-' || ch == '.' || ch == '_') {
			return fmt.Errorf("free_access.model must be a lowercase public model id; invalid character %q", ch)
		}
	}
	if f.Enabled && !strings.HasSuffix(model, "-free") {
		return fmt.Errorf("free_access.model must end in -free")
	}
	if f.PerAccountDailyRequests < 0 || f.PerAccountDailyRequests > maxFreeAccessDailyRequests {
		return fmt.Errorf("free_access.per_account_daily_requests must be in [0, %d]", maxFreeAccessDailyRequests)
	}
	if f.GlobalDailyRequests < 0 || f.GlobalDailyRequests > maxFreeAccessDailyRequests {
		return fmt.Errorf("free_access.global_daily_requests must be in [0, %d]", maxFreeAccessDailyRequests)
	}
	if f.Enabled && (f.PerAccountDailyRequests == 0 || f.GlobalDailyRequests == 0) {
		return fmt.Errorf("free_access daily limits must be positive when free_access.enabled is true")
	}
	return nil
}
