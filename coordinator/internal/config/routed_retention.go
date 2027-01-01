package config

import "fmt"

// RoutedRetentionConfig is billing.routed_retention: the paced background job
// that deletes prepaid_request_keys rows (per-request key-budget attribution)
// nothing reads any more and closed, charged routed_holds rows, and then
// returns free pages to the filesystem with bounded incremental vacuum steps
// (Epic #355). The money record (routed charges, supplier attributions, hold
// seller records, payments, deposits, overdrafts) is never deleted.
// SIGHUP-reloadable.
type RoutedRetentionConfig struct {
	// Enabled arms the job. Default true; false is the kill switch (the next
	// tick does nothing).
	Enabled bool `yaml:"enabled"`
	// RetentionDays is how long a row stays after its request was admitted
	// (and after any later fleet re-admission of the same id); it never goes
	// while a hold of the request is open. Default
	// 45, in [35, 3650]: past the longest window that reads these rows (the
	// activity API, capped at 30 days) and a monthly key budget period.
	RetentionDays int `yaml:"retention_days"`
	// IntervalSeconds is the pause between passes. Default 900, in
	// [60, 86400].
	IntervalSeconds int `yaml:"interval_seconds"`
	// PassBudgetSeconds bounds one pass's deletion, wall clock. Default 60,
	// in [1, 600].
	PassBudgetSeconds int `yaml:"pass_budget_seconds"`
	// BatchSize is the most rows one delete transaction scans. The pacer
	// takes fewer to keep each transaction near 50 ms. Default 500, in
	// [1, 5000].
	BatchSize int `yaml:"batch_size"`
	// BatchPauseMS is the pause after a transaction a live write waited for,
	// and the longest pause after any other. Default 200, in [0, 60000].
	BatchPauseMS int `yaml:"batch_pause_ms"`
	// VacuumMaxPagesPerPass bounds the pages one pass releases with
	// incremental_vacuum (0 turns the vacuum step off). Default 2048 (8 MiB
	// of 4 KiB pages). Whatever the value, one incremental_vacuum
	// transaction releases at most 256 pages; a pass runs as many as it
	// needs.
	VacuumMaxPagesPerPass int `yaml:"vacuum_max_pages_per_pass"`
	// VacuumKeepFreePages leaves this many free pages in the file for the
	// next inserts (request_log churn reuses them), so the job only returns a
	// real backlog. Default 25600 (100 MiB of 4 KiB pages).
	VacuumKeepFreePages int `yaml:"vacuum_keep_free_pages"`
	// VacuumBudgetSeconds bounds one pass's vacuum step. Default 60, in
	// [1, 600].
	VacuumBudgetSeconds int `yaml:"vacuum_budget_seconds"`
	// HoldsEnabled arms the routed_holds part of the job (SPEC-005 §2.1d).
	// Default false: the first deleted hold records billing compat contract
	// 21, after which older builds refuse to start, so an operator turns it
	// on (SIGHUP is enough) once a rollback past this release is no longer
	// wanted. Enabled false stops both parts.
	HoldsEnabled bool `yaml:"holds_enabled"`
	// HoldsRetentionDays is how long a closed routed hold stays after it was
	// admitted and after it closed. Only a hold whose charge exists and
	// whose request has no prepaid_request_keys row goes. Default 60, in
	// [46, 3650], and above RetentionDays while HoldsEnabled is true, so a
	// hold always outlives its request's key row.
	HoldsRetentionDays int `yaml:"holds_retention_days"`
}

// DefaultRoutedRetentionConfig is on, 45 days, a pass every 15 minutes.
func DefaultRoutedRetentionConfig() RoutedRetentionConfig {
	return RoutedRetentionConfig{
		Enabled:               true,
		RetentionDays:         45,
		IntervalSeconds:       900,
		PassBudgetSeconds:     60,
		BatchSize:             500,
		BatchPauseMS:          200,
		VacuumMaxPagesPerPass: 2048,
		VacuumKeepFreePages:   25600,
		VacuumBudgetSeconds:   60,
		HoldsEnabled:          false,
		HoldsRetentionDays:    60,
	}
}

// MinRoutedRetentionDays is the floor of billing.routed_retention.retention_days.
const MinRoutedRetentionDays = 35

// MinRoutedHoldsRetentionDays is the floor of
// billing.routed_retention.holds_retention_days: above the default 45-day
// prepaid_request_keys retention, and above every activity window that joins
// routed_holds (activityapi.MaxWindow 30 days plus a day of cursor age,
// explorer.activity_max_window_days at most 31; a test in activityapi pins
// it).
const MinRoutedHoldsRetentionDays = 46

func (c Config) validateRoutedRetention() error {
	r := c.Billing.RoutedRetention
	if r.RetentionDays < MinRoutedRetentionDays || r.RetentionDays > 3650 {
		return fmt.Errorf("billing.routed_retention.retention_days must be in [%d, 3650]", MinRoutedRetentionDays)
	}
	if r.HoldsRetentionDays < MinRoutedHoldsRetentionDays || r.HoldsRetentionDays > 3650 {
		return fmt.Errorf("billing.routed_retention.holds_retention_days must be in [%d, 3650]", MinRoutedHoldsRetentionDays)
	}
	if r.HoldsEnabled && r.HoldsRetentionDays <= r.RetentionDays {
		return fmt.Errorf("billing.routed_retention.holds_retention_days must be greater than retention_days")
	}
	if r.IntervalSeconds < 60 || r.IntervalSeconds > 86400 {
		return fmt.Errorf("billing.routed_retention.interval_seconds must be in [60, 86400]")
	}
	if r.PassBudgetSeconds < 1 || r.PassBudgetSeconds > 600 {
		return fmt.Errorf("billing.routed_retention.pass_budget_seconds must be in [1, 600]")
	}
	if r.BatchSize < 1 || r.BatchSize > 5000 {
		return fmt.Errorf("billing.routed_retention.batch_size must be in [1, 5000]")
	}
	if r.BatchPauseMS < 0 || r.BatchPauseMS > 60000 {
		return fmt.Errorf("billing.routed_retention.batch_pause_ms must be in [0, 60000]")
	}
	if r.VacuumMaxPagesPerPass < 0 || r.VacuumMaxPagesPerPass > 1<<20 {
		return fmt.Errorf("billing.routed_retention.vacuum_max_pages_per_pass must be in [0, 1048576]")
	}
	if r.VacuumKeepFreePages < 0 {
		return fmt.Errorf("billing.routed_retention.vacuum_keep_free_pages must be >= 0")
	}
	if r.VacuumBudgetSeconds < 1 || r.VacuumBudgetSeconds > 600 {
		return fmt.Errorf("billing.routed_retention.vacuum_budget_seconds must be in [1, 600]")
	}
	// A pass holds the lock it shares with the nightly evidence retention for
	// up to both budgets; keep it to at most half of each interval.
	if 2*(r.PassBudgetSeconds+r.VacuumBudgetSeconds) > r.IntervalSeconds {
		return fmt.Errorf("billing.routed_retention.pass_budget_seconds + vacuum_budget_seconds must be at most half of interval_seconds")
	}
	return nil
}
