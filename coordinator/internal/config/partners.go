package config

// PartnersConfig gates the resale partner program: the
// operator routes under /admin/partners and the attribution reconcile loop.
// Off by default; the tables exist either way and stay empty.
type PartnersConfig struct {
	Enabled bool `yaml:"enabled"`
	// PayableAfterDays is how long after a month ends its share becomes
	// payable, so refunds and card disputes land first (default 120).
	PayableAfterDays int `yaml:"payable_after_days"`
	// ReconcileIntervalSeconds is how often attributions are reconciled
	// (default 900).
	ReconcileIntervalSeconds int `yaml:"reconcile_interval_seconds"`
}

// PayableAfterDaysOrDefault returns PayableAfterDays, or 120 when unset.
func (c PartnersConfig) PayableAfterDaysOrDefault() int {
	if c.PayableAfterDays <= 0 {
		return 120
	}
	return c.PayableAfterDays
}

// ReconcileIntervalOrDefault returns ReconcileIntervalSeconds, or 900 when
// unset, never below 60.
func (c PartnersConfig) ReconcileIntervalOrDefault() int {
	switch {
	case c.ReconcileIntervalSeconds <= 0:
		return 900
	case c.ReconcileIntervalSeconds < 60:
		return 60
	}
	return c.ReconcileIntervalSeconds
}
