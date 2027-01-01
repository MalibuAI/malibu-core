package config

import "fmt"

// FinalityRetentionConfig is billing.finality_retention (SPEC-022 R-15.12):
// the nightly stage, after the ledger rollup, that exports old rows of
// settlement_evidence_archived_finality to a verified archive and then
// deletes the exported rows. Archive directory, free-space floor, off-host
// verification command, batch size and batch pause are billing.retention's.
// SIGHUP-reloadable.
type FinalityRetentionConfig struct {
	// Enabled arms the stage. Default false. The first deletion records
	// billing compat contract 23, after which older builds refuse to start,
	// so an operator turns it on (SIGHUP is enough) once a rollback past
	// this release is no longer wanted. Turning it off stops a run at its
	// next transaction.
	Enabled bool `yaml:"enabled"`
	// RetentionDays is how long a frozen finality row stays after its
	// request's evidence was archived. Default 90, in [35, 3650], and never
	// below FinalityRetentionFloorDays.
	RetentionDays int `yaml:"retention_days"`
	// GatewayHoldHorizonHours is a floor input the operator keeps at least
	// the gateway's quotas.reservation_max_age_hours plus
	// quotas.stale_settlement_hold_grace_hours (24 + 24 by default). A live
	// gateway re-asks for a held reservation's finality at least daily, so
	// the real bound is the request_log floor plus a working reconciler; a
	// hold that outlives the window is answered not found (operator review,
	// no debit). Default 48, in [1, 8760].
	GatewayHoldHorizonHours int `yaml:"gateway_hold_horizon_hours"`
	// MaxRowsPerArchive bounds the rows one archive file holds. Default
	// 100000, in [1, 1000000].
	MaxRowsPerArchive int `yaml:"max_rows_per_archive"`
	// RunBudgetMinutes bounds one run, wall clock, checked between archives
	// and between delete transactions. Default 60, in [1, 720].
	RunBudgetMinutes int `yaml:"run_budget_minutes"`
}

// DefaultFinalityRetentionConfig is off, 90 days.
func DefaultFinalityRetentionConfig() FinalityRetentionConfig {
	return FinalityRetentionConfig{
		Enabled:                 false,
		RetentionDays:           90,
		GatewayHoldHorizonHours: 48,
		MaxRowsPerArchive:       100000,
		RunBudgetMinutes:        60,
	}
}

// MinFinalityRetentionDays is the code floor of
// billing.finality_retention.retention_days.
const MinFinalityRetentionDays = 35

// FinalityRetentionRequestLogMarginDays is kept between the request_log
// retention and the finality window: a week plus a day of lookup skew.
const FinalityRetentionRequestLogMarginDays = 8

// FinalityRetentionFloorDays is the shortest finality window allowed: at
// least MinFinalityRetentionDays, at least the request_log retention plus
// FinalityRetentionRequestLogMarginDays (a bound finality lookup reaches a
// frozen row only through request_log), and at least the gateway hold
// horizon rounded up to whole days.
func FinalityRetentionFloorDays(requestLogRetentionDays, gatewayHoldHorizonHours int) int {
	floor := MinFinalityRetentionDays
	if d := requestLogRetentionDays + FinalityRetentionRequestLogMarginDays; d > floor {
		floor = d
	}
	if d := (gatewayHoldHorizonHours + 23) / 24; d > floor {
		floor = d
	}
	return floor
}

func (c Config) validateFinalityRetention() error {
	r := c.Billing.FinalityRetention
	if !r.Enabled {
		// Off: an existing configuration keeps loading.
		return nil
	}
	if r.RetentionDays < MinFinalityRetentionDays || r.RetentionDays > 3650 {
		return fmt.Errorf("billing.finality_retention.retention_days must be in [%d, 3650]", MinFinalityRetentionDays)
	}
	if r.GatewayHoldHorizonHours < 1 || r.GatewayHoldHorizonHours > 8760 {
		return fmt.Errorf("billing.finality_retention.gateway_hold_horizon_hours must be in [1, 8760]")
	}
	if floor := FinalityRetentionFloorDays(c.Storage.RequestLogRetentionDays, r.GatewayHoldHorizonHours); r.RetentionDays < floor {
		return fmt.Errorf("billing.finality_retention.retention_days must be >= %d (max of %d, storage.request_log_retention_days + %d, gateway_hold_horizon_hours in days)",
			floor, MinFinalityRetentionDays, FinalityRetentionRequestLogMarginDays)
	}
	if r.MaxRowsPerArchive < 1 || r.MaxRowsPerArchive > 1000000 {
		return fmt.Errorf("billing.finality_retention.max_rows_per_archive must be in [1, 1000000]")
	}
	if r.RunBudgetMinutes < 1 || r.RunBudgetMinutes > 720 {
		return fmt.Errorf("billing.finality_retention.run_budget_minutes must be in [1, 720]")
	}
	return nil
}
