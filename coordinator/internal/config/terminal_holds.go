package config

import "fmt"

// TerminalHoldArchiveConfig is billing.retention.terminal_holds (SPEC-022
// R-15.2 as amended in v0.4.29, and R-15.13): what evidence retention does
// with requests held for a reason that no longer clears once they are older
// than after_days. SIGHUP-reloadable; both parts are off by default.
type TerminalHoldArchiveConfig struct {
	// PayableEnabled lets the normal evidence retention archive a request
	// whose credits are all settled into a live payout but which is held
	// only because a verdict is quarantined, a credit's account scope has no
	// route snapshot, or its settlement finality never closed, once every
	// credit and verdict is older than AfterDays. Its credits keep their
	// tombstones, so they stay payable exactly as before.
	PayableEnabled bool `yaml:"payable_enabled"`
	// UnpayableEnabled arms the never-payable archive: evidence of requests
	// whose credits can never be paid (an unresolved or finally voided
	// quarantine, or an enforce credit whose verdicts all closed without a
	// payable outcome), older than AfterDays, is archived and then deleted.
	// Each such credit gets a marker that refuses a later force-credit. The
	// first deletion records billing compat contract 24.
	UnpayableEnabled bool `yaml:"unpayable_enabled"`
	// AfterDays is the age past which a terminal hold is archived. Default
	// 90, in [60, 3650], and never below TerminalHoldFloorDays.
	AfterDays int `yaml:"after_days"`
}

// DefaultTerminalHoldArchiveConfig is off, 90 days.
func DefaultTerminalHoldArchiveConfig() TerminalHoldArchiveConfig {
	return TerminalHoldArchiveConfig{AfterDays: 90}
}

// MinTerminalHoldAfterDays is the code floor of
// billing.retention.terminal_holds.after_days.
const MinTerminalHoldAfterDays = 60

// TerminalHoldRequestLogMarginDays is kept between the request_log
// retention and the terminal-hold age.
const TerminalHoldRequestLogMarginDays = 7

// TerminalHoldFloorDays is the shortest after_days allowed: at least
// MinTerminalHoldAfterDays, the verdict-close grace plus the reconcile
// horizon (the nightly and startup windows, the recovery grace and one
// day), the force-credit correction window, and the request_log retention
// plus TerminalHoldRequestLogMarginDays, each rounded up to whole days.
func TerminalHoldFloorDays(c Config) int {
	ceilDays := func(hours int) int { return (hours + 23) / 24 }
	floor := MinTerminalHoldAfterDays
	horizonHours := c.Settlement.NightlyReconcileWindowDays * 24
	if c.Settlement.StartupReconcileWindowHours > horizonHours {
		horizonHours = c.Settlement.StartupReconcileWindowHours
	}
	horizonHours += (c.Settlement.RecoveryGraceSeconds+3599)/3600 + 24
	if d := ceilDays(c.Billing.Retention.VerdictCloseGraceHours + horizonHours); d > floor {
		floor = d
	}
	forceHold := c.Billing.ForceCreditSettlementHoldSeconds
	if forceHold <= 0 {
		forceHold = 24 * 3600
	}
	if d := (forceHold + 86399) / 86400; d > floor {
		floor = d
	}
	if d := c.Storage.RequestLogRetentionDays + TerminalHoldRequestLogMarginDays; d > floor {
		floor = d
	}
	return floor
}

func (c Config) validateTerminalHoldArchive() error {
	r := c.Billing.Retention.TerminalHolds
	if !r.PayableEnabled && !r.UnpayableEnabled {
		// Off: an existing configuration keeps loading.
		return nil
	}
	if r.AfterDays < MinTerminalHoldAfterDays || r.AfterDays > 3650 {
		return fmt.Errorf("billing.retention.terminal_holds.after_days must be in [%d, 3650]", MinTerminalHoldAfterDays)
	}
	if floor := TerminalHoldFloorDays(c); r.AfterDays < floor {
		return fmt.Errorf("billing.retention.terminal_holds.after_days must be >= %d (max of %d, verdict_close_grace_hours plus the reconcile horizon, force_credit_settlement_hold_seconds, storage.request_log_retention_days + %d)",
			floor, MinTerminalHoldAfterDays, TerminalHoldRequestLogMarginDays)
	}
	return nil
}
