package config

import (
	"strings"
	"testing"
)

func TestRoutedRetentionDefaultsAndValidation(t *testing.T) {
	cfg := validTestConfig()
	if got := cfg.Billing.RoutedRetention; got != DefaultRoutedRetentionConfig() || !got.Enabled || got.RetentionDays != 45 || got.HoldsEnabled || got.HoldsRetentionDays != 60 {
		t.Fatalf("defaults %+v", got)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("defaults must validate: %v", err)
	}
	for name, mutate := range map[string]func(*RoutedRetentionConfig){
		"retention_days":   func(r *RoutedRetentionConfig) { r.RetentionDays = 34 },
		"interval_seconds": func(r *RoutedRetentionConfig) { r.IntervalSeconds = 59 },
		"pass_budget_seconds + vacuum_budget_seconds": func(r *RoutedRetentionConfig) { r.IntervalSeconds = 200 },
		"pass_budget_seconds":                         func(r *RoutedRetentionConfig) { r.PassBudgetSeconds = 0 },
		"batch_size":                                  func(r *RoutedRetentionConfig) { r.BatchSize = 5001 },
		"batch_pause_ms":                              func(r *RoutedRetentionConfig) { r.BatchPauseMS = -1 },
		"vacuum_max_pages_per_pass":                   func(r *RoutedRetentionConfig) { r.VacuumMaxPagesPerPass = -1 },
		"vacuum_keep_free_pages":                      func(r *RoutedRetentionConfig) { r.VacuumKeepFreePages = -1 },
		"vacuum_budget_seconds":                       func(r *RoutedRetentionConfig) { r.VacuumBudgetSeconds = 601 },
		"holds_retention_days":                        func(r *RoutedRetentionConfig) { r.HoldsRetentionDays = 45 },
	} {
		cfg := validTestConfig()
		mutate(&cfg.Billing.RoutedRetention)
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "routed_retention."+name) {
			t.Fatalf("%s: err=%v", name, err)
		}
	}
	cfg = validTestConfig()
	cfg.Billing.RoutedRetention.IntervalSeconds = 60
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "half of interval_seconds") {
		t.Fatalf("budgets over half the interval: err=%v", err)
	}
	cfg = validTestConfig()
	cfg.Billing.RoutedRetention.HoldsRetentionDays = 3651
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "holds_retention_days must be in [46, 3650]") {
		t.Fatalf("holds window above the ceiling: err=%v", err)
	}
	// A hold must outlive its request's key row.
	cfg = validTestConfig()
	cfg.Billing.RoutedRetention.RetentionDays = 60
	if err := cfg.Validate(); err != nil {
		t.Fatalf("holds part off: a key window of 60 must validate: %v", err)
	}
	cfg.Billing.RoutedRetention.HoldsEnabled = true
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "holds_retention_days must be greater than retention_days") {
		t.Fatalf("holds window not above the key window: err=%v", err)
	}
	cfg.Billing.RoutedRetention.HoldsRetentionDays = 61
	if err := cfg.Validate(); err != nil {
		t.Fatalf("holds window above the key window must validate: %v", err)
	}
	cfg = validTestConfig()
	cfg.Billing.RoutedRetention.HoldsEnabled = false
	cfg.Billing.RoutedRetention.HoldsRetentionDays = 46
	if err := cfg.Validate(); err != nil {
		t.Fatalf("holds kill switch and the 46-day floor must validate: %v", err)
	}
	cfg = validTestConfig()
	cfg.Billing.RoutedRetention.Enabled = false
	cfg.Billing.RoutedRetention.VacuumMaxPagesPerPass = 0
	if err := cfg.Validate(); err != nil {
		t.Fatalf("kill switch and vacuum off must validate: %v", err)
	}
}
