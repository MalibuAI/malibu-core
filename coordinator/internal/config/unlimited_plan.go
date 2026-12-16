package config

import "fmt"

// UnlimitedPlanConfig governs the flat-rate Unlimited Plan. Token
// counts and weights are plain integers; weights are parts per million of an
// output token.
type UnlimitedPlanConfig struct {
	// SalesEnabled gates new subscriptions and renewals. Turning it off never
	// shortens a period that is already paid for.
	SalesEnabled bool `yaml:"sales_enabled"`
	// MaxActiveSubscribers caps accounts holding a current or future paid
	// period. Renewals of existing subscribers are not counted against it.
	MaxActiveSubscribers int `yaml:"max_active_subscribers"`
	// FairUseUnitsPerPeriod is the per-period fair-use allowance in
	// output-token equivalents. Past it, covered requests are billed at
	// normal rates until the next period.
	FairUseUnitsPerPeriod int64 `yaml:"fair_use_units_per_period"`
	// FairUseUnitsPerDay caps rolling 24-hour usage in output-token equivalents
	// so subscribers cannot burn their full period budget at once; 0 disables
	// the daily pace cap.
	FairUseUnitsPerDay int64 `yaml:"fair_use_units_per_day"`
	// FairUseInputWeightPPM weights uncached prompt tokens.
	FairUseInputWeightPPM int64 `yaml:"fair_use_input_weight_ppm"`
	// FairUseCachedWeightPPM weights cached prompt tokens.
	FairUseCachedWeightPPM int64 `yaml:"fair_use_cached_weight_ppm"`
	// RevocationEnabled turns on plan_fee_revocations writes: the operator
	// revoke route and the Stripe refund/dispute auto-revoke. It stays off
	// until every Coordinator colour sharing the database reads that table,
	// because an older binary would ignore a revocation.
	RevocationEnabled bool `yaml:"revocation_enabled"`
}

// DefaultUnlimitedPlanConfig returns the V1 beta defaults. Sales start
// disabled so deploying the coordinator before the gateway and relay gates
// never exposes unthrottled or uncapped Unlimited Plan subscriptions.
func DefaultUnlimitedPlanConfig() UnlimitedPlanConfig {
	return UnlimitedPlanConfig{
		SalesEnabled:           false,
		MaxActiveSubscribers:   50,
		FairUseUnitsPerPeriod:  100_000_000,
		FairUseUnitsPerDay:     15_000_000,
		FairUseInputWeightPPM:  250_000,
		FairUseCachedWeightPPM: 25_000,
	}
}

func (c Config) validateUnlimitedPlan() error {
	u := c.UnlimitedPlan
	if u.MaxActiveSubscribers < 0 || u.MaxActiveSubscribers > 1_000_000 {
		return fmt.Errorf("unlimited_plan.max_active_subscribers must be in [0, 1000000]")
	}
	if u.FairUseUnitsPerPeriod <= 0 || u.FairUseUnitsPerPeriod > 1_000_000_000_000 {
		return fmt.Errorf("unlimited_plan.fair_use_units_per_period must be in [1, 1000000000000]")
	}
	if u.FairUseUnitsPerDay < 0 || u.FairUseUnitsPerDay > 1_000_000_000_000 {
		return fmt.Errorf("unlimited_plan.fair_use_units_per_day must be in [0, 1000000000000]")
	}
	for name, w := range map[string]int64{
		"fair_use_input_weight_ppm":  u.FairUseInputWeightPPM,
		"fair_use_cached_weight_ppm": u.FairUseCachedWeightPPM,
	} {
		if w < 0 || w > 1_000_000 {
			return fmt.Errorf("unlimited_plan.%s must be in [0, 1000000]", name)
		}
	}
	return nil
}
