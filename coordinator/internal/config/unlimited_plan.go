package config

import "fmt"

// UnlimitedPlanConfig governs the flat-rate Unlimited Plan. Token
// counts and weights are plain integers; weights are parts per million of an
// output token.
type UnlimitedPlanConfig struct {
	// SalesEnabled gates new subscriptions and renewals. Turning it off never
	// shortens a period that is already paid for.
	SalesEnabled bool `yaml:"sales_enabled"`
	// Model is the routed model ID covered by the Unlimited Plan (default:
	// deepseek/deepseek-v4.1-flash). Operators may switch it via config
	// alongside matching fair-use weights.
	Model string `yaml:"model"`
	// MaxActiveSubscribers caps accounts holding a current or future paid
	// period. Renewals of existing subscribers are not counted against it.
	MaxActiveSubscribers int `yaml:"max_active_subscribers"`
	// FairUseUnitsPerPeriod is an optional per-period ceiling in output-token
	// equivalents, per agent. Past it, covered requests are billed at normal
	// rates until the next period; 0 disables the per-period ceiling.
	FairUseUnitsPerPeriod int64 `yaml:"fair_use_units_per_period"`
	// FairUseUnitsPerDay is the full-speed allowance per agent over a rolling
	// 24 hours, in output-token equivalents. Past it the account enters the
	// paced slow lane (when enabled). 0 disables the daily allowance.
	FairUseUnitsPerDay int64 `yaml:"fair_use_units_per_day"`
	// SlowLaneStartUnitsPerHour is the slow-lane pace per agent right after
	// the daily allowance is used up. Each SlowLaneDecayStepUnits of rolling
	// 24h usage past the allowance halves the pace, down to
	// SlowLaneFloorUnitsPerHour. 0 disables the slow lane: past the daily
	// allowance, covered requests are billed at normal rates (pre-rebuild
	// behaviour).
	SlowLaneStartUnitsPerHour int64 `yaml:"slow_lane_start_units_per_hour"`
	// SlowLaneFloorUnitsPerHour is the lowest slow-lane pace per agent.
	SlowLaneFloorUnitsPerHour int64 `yaml:"slow_lane_floor_units_per_hour"`
	// SlowLaneDecayStepUnits is the rolling 24h usage past the allowance, per
	// agent, after which the slow-lane pace halves again.
	SlowLaneDecayStepUnits int64 `yaml:"slow_lane_decay_step_units"`
	// SlowLaneBurstUnits is the slow-lane token bucket size per agent. The
	// bucket refills at the current slow-lane pace, each slow-lane close
	// takes its paced units out of it, and its debt carries over (no
	// forgiveness), so sustained slow-lane use never exceeds the pace. 0
	// keeps the legacy pacing clock (one request at a time, debt capped at
	// 1 h per close).
	SlowLaneBurstUnits int64 `yaml:"slow_lane_burst_units"`
	// SlowLaneInflightPerSeat is how many covered requests per agent may be
	// open at once in the slow lane. Values above 1 need the token bucket
	// (slow_lane_burst_units > 0): each open request reserves a provisional
	// charge against the bucket at admit.
	SlowLaneInflightPerSeat int `yaml:"slow_lane_inflight_per_seat"`
	// SlowLaneProvisionalMinUnits and SlowLaneProvisionalMaxUnits clamp the
	// provisional charge one open request reserves against the bucket (a
	// moving average of the account's recent request sizes).
	SlowLaneProvisionalMinUnits int64 `yaml:"slow_lane_provisional_min_units"`
	SlowLaneProvisionalMaxUnits int64 `yaml:"slow_lane_provisional_max_units"`
	// SlowLaneMaxReportedWaitS caps the Retry-After a paced refusal reports.
	// It never caps the debt itself.
	SlowLaneMaxReportedWaitS int64 `yaml:"slow_lane_max_reported_wait_s"`
	// SlowLaneCloseDebitCapS turns on deferred-debt spreading in the token
	// bucket (needs slow_lane_burst_units > 0; 0 = off, the default). One
	// slow-lane close then takes out of the balance only what leaves it no
	// lower than this many seconds of refill below zero; the rest of its
	// paced units become deferred debt, repaid by giving the balance only
	// half the refill until it is paid. One cold, very large request then
	// waits about this long instead of its whole size at the pace, while
	// sustained throughput stays at the pace (nothing is forgiven). Keep it
	// at or under the gateway's slow-lane hold
	// (router_backend.unlimited_pace_max_wait_s, default 210 s).
	SlowLaneCloseDebitCapS int64 `yaml:"slow_lane_close_debit_cap_s"`
	// SlowLaneDeferredMaxUnits is the deferred debt per agent past which
	// the slow lane admits nothing until enough of it is repaid (0 = the
	// default, 400000). It bounds how far a sustained stream of very large
	// requests can run ahead of the pace.
	SlowLaneDeferredMaxUnits int64 `yaml:"slow_lane_deferred_max_units"`
	// Debt taper (SPEC-005 I.13a). It applies only with deferred-debt
	// spreading on (slow_lane_close_debit_cap_s > 0) and is on by default
	// there (33% / 66% bands, 2 streams per agent in the mid band, the cap
	// ramping to 165 s); slow_lane_taper_mid_pct = 0 turns it off. As
	// deferred debt rises toward slow_lane_deferred_max_units the slow lane
	// slows down in steps instead of running at full concurrency into the
	// ceiling:
	//   - at slow_lane_taper_mid_pct of the ceiling at most
	//     slow_lane_taper_mid_inflight_per_seat (0 = 2) requests per agent
	//     are open (never more than slow_lane_inflight_per_seat);
	//   - at slow_lane_taper_high_pct at most one per agent;
	//   - an admit needs room under the ceiling for its own provisional
	//     charge too, so no single admit can push the debt far past it.
	// SlowLaneCloseDebitCapMaxS raises the close debit cap linearly from
	// slow_lane_close_debit_cap_s at the mid band to this value at the
	// ceiling, so waits grow with the debt (no ramp when it is not above
	// slow_lane_close_debit_cap_s, 0 included). Keep it under the gateway's
	// slow-lane hold (default 210 s).
	SlowLaneTaperMidPct             int   `yaml:"slow_lane_taper_mid_pct"`
	SlowLaneTaperHighPct            int   `yaml:"slow_lane_taper_high_pct"`
	SlowLaneTaperMidInflightPerSeat int   `yaml:"slow_lane_taper_mid_inflight_per_seat"`
	SlowLaneCloseDebitCapMaxS       int64 `yaml:"slow_lane_close_debit_cap_max_s"`
	// SlowLaneDebtWarningPct is the deferred debt, in percent of the
	// ceiling, from which the status API and the gateway report an early
	// warning (0 = off; default 65). Read-only signal: it changes no admit.
	SlowLaneDebtWarningPct int `yaml:"slow_lane_debt_warning_pct"`
	// FairUseInputWeightPPM weights uncached prompt tokens.
	FairUseInputWeightPPM int64 `yaml:"fair_use_input_weight_ppm"`
	// FairUseCachedWeightPPM weights cached prompt tokens.
	FairUseCachedWeightPPM int64 `yaml:"fair_use_cached_weight_ppm"`
	// RevocationEnabled turns on plan_fee_revocations writes: the operator
	// revoke route and the Stripe refund/dispute auto-revoke. It stays off
	// until every Coordinator colour sharing the database reads that table,
	// because an older binary would ignore a revocation.
	RevocationEnabled bool `yaml:"revocation_enabled"`
	// TrialEnabled gates the $1 24-hour card trial. Default false.
	TrialEnabled bool `yaml:"trial_enabled"`
	// AnnualEnabled gates the annual card price. Default false.
	AnnualEnabled bool `yaml:"annual_enabled"`
	// WalletEnabled gates the one-time Alipay and WeChat Pay payment for a
	// 30-day period, its Console buttons (through the catalog) and the renewal
	// reminder. Turn it on once every Coordinator and gateway runs a version
	// that knows it. A payment already made still buys its period when it is
	// off. Default false.
	WalletEnabled bool `yaml:"wallet_enabled"`
}

// WalletOpen reports whether periods are offered for a wallet payment. It needs
// revocation too: a refund could not end the period otherwise.
func (c UnlimitedPlanConfig) WalletOpen() bool { return c.WalletEnabled && c.RevocationEnabled }

// DefaultUnlimitedPlanConfig returns the default Unlimited Plan configuration
// (all fields are configurable via unlimited_plan.*). Sales start disabled so
// deploying the coordinator before the gateway and relay gates never exposes
// unthrottled or uncapped Unlimited Plan subscriptions.
// DefaultSlowLaneDeferredMaxUnits is slow_lane_deferred_max_units when unset:
// one hour at a 400k units/hour pace, per agent.
const DefaultSlowLaneDeferredMaxUnits int64 = 400_000

// MaxSlowLaneInflightPerSeat is the largest slow_lane_inflight_per_seat: the
// Unlimited streams per seat (billing.UnlimitedSlotsPerSeat, mirrored by the
// gateway), so slow-lane concurrency never exceeds full-speed concurrency.
// The coordinator enforces it across all gateway replicas. A billing test
// keeps it equal to billing.UnlimitedSlotsPerSeat (config cannot import
// billing).
const MaxSlowLaneInflightPerSeat = 5

// Debt taper and early-warning defaults (SPEC-005 I.13a).
const (
	DefaultSlowLaneTaperMidPct             = 33
	DefaultSlowLaneTaperHighPct            = 66
	DefaultSlowLaneCloseDebitCapMaxS int64 = 165
	DefaultSlowLaneDebtWarningPct          = 65
)

func DefaultUnlimitedPlanConfig() UnlimitedPlanConfig {
	return UnlimitedPlanConfig{
		SalesEnabled:              false,
		Model:                     "deepseek/deepseek-v4.1-flash",
		MaxActiveSubscribers:      50,
		FairUseUnitsPerPeriod:     100_000_000,
		FairUseUnitsPerDay:        15_000_000,
		SlowLaneStartUnitsPerHour: 0,
		SlowLaneFloorUnitsPerHour: 18_000,
		SlowLaneDecayStepUnits:    500_000,
		// Token bucket off by default: today's pacing clock until the
		// operator sets slow_lane_burst_units.
		SlowLaneBurstUnits:          0,
		SlowLaneInflightPerSeat:     1,
		SlowLaneProvisionalMinUnits: 4_000,
		SlowLaneProvisionalMaxUnits: 150_000,
		SlowLaneMaxReportedWaitS:    3_600,
		// Deferred-debt spreading off by default.
		SlowLaneCloseDebitCapS:   0,
		SlowLaneDeferredMaxUnits: DefaultSlowLaneDeferredMaxUnits,
		// Debt taper on wherever deferral is on; the warning is a read-only
		// signal.
		SlowLaneTaperMidPct:             DefaultSlowLaneTaperMidPct,
		SlowLaneTaperHighPct:            DefaultSlowLaneTaperHighPct,
		SlowLaneTaperMidInflightPerSeat: 2,
		SlowLaneCloseDebitCapMaxS:       DefaultSlowLaneCloseDebitCapMaxS,
		SlowLaneDebtWarningPct:          DefaultSlowLaneDebtWarningPct,
		FairUseInputWeightPPM:           250_000,
		FairUseCachedWeightPPM:          25_000,
	}
}

func (c Config) validateUnlimitedPlan() error {
	u := c.UnlimitedPlan
	if u.Model != "" {
		if len(u.Model) > 128 {
			return fmt.Errorf("unlimited_plan.model must be at most 128 characters")
		}
		for i := 0; i < len(u.Model); i++ {
			ch := u.Model[i]
			valid := (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') ||
				(ch >= '0' && ch <= '9') || ch == '/' || ch == '-' || ch == '_' || ch == '.' || ch == ':'
			if !valid {
				return fmt.Errorf("unlimited_plan.model contains invalid character %q", ch)
			}
		}
	}
	if u.MaxActiveSubscribers < 0 || u.MaxActiveSubscribers > 1_000_000 {
		return fmt.Errorf("unlimited_plan.max_active_subscribers must be in [0, 1000000]")
	}
	if u.FairUseUnitsPerPeriod < 0 || u.FairUseUnitsPerPeriod > 1_000_000_000_000 {
		return fmt.Errorf("unlimited_plan.fair_use_units_per_period must be in [0, 1000000000000]")
	}
	if u.FairUseUnitsPerDay < 0 || u.FairUseUnitsPerDay > 1_000_000_000_000 {
		return fmt.Errorf("unlimited_plan.fair_use_units_per_day must be in [0, 1000000000000]")
	}
	for name, v := range map[string]int64{
		"slow_lane_start_units_per_hour": u.SlowLaneStartUnitsPerHour,
		"slow_lane_floor_units_per_hour": u.SlowLaneFloorUnitsPerHour,
		"slow_lane_decay_step_units":     u.SlowLaneDecayStepUnits,
	} {
		if v < 0 || v > 1_000_000_000_000 {
			return fmt.Errorf("unlimited_plan.%s must be in [0, 1000000000000]", name)
		}
	}
	if u.SlowLaneStartUnitsPerHour > 0 {
		if u.SlowLaneFloorUnitsPerHour <= 0 || u.SlowLaneFloorUnitsPerHour > u.SlowLaneStartUnitsPerHour {
			return fmt.Errorf("unlimited_plan.slow_lane_floor_units_per_hour must be in [1, slow_lane_start_units_per_hour]")
		}
		if u.SlowLaneDecayStepUnits <= 0 {
			return fmt.Errorf("unlimited_plan.slow_lane_decay_step_units must be > 0 when the slow lane is on")
		}
	}
	if u.SlowLaneBurstUnits < 0 || u.SlowLaneBurstUnits > 1_000_000_000_000 {
		return fmt.Errorf("unlimited_plan.slow_lane_burst_units must be in [0, 1000000000000]")
	}
	if u.SlowLaneInflightPerSeat < 1 || u.SlowLaneInflightPerSeat > MaxSlowLaneInflightPerSeat {
		return fmt.Errorf("unlimited_plan.slow_lane_inflight_per_seat must be in [1, %d]", MaxSlowLaneInflightPerSeat)
	}
	if u.SlowLaneInflightPerSeat > 1 && u.SlowLaneBurstUnits == 0 {
		return fmt.Errorf("unlimited_plan.slow_lane_inflight_per_seat above 1 needs slow_lane_burst_units > 0")
	}
	if u.SlowLaneProvisionalMinUnits < 1 || u.SlowLaneProvisionalMaxUnits > 1_000_000_000_000 ||
		u.SlowLaneProvisionalMinUnits > u.SlowLaneProvisionalMaxUnits {
		return fmt.Errorf("unlimited_plan.slow_lane_provisional_min_units must be in [1, slow_lane_provisional_max_units] and slow_lane_provisional_max_units at most 1000000000000")
	}
	if u.SlowLaneMaxReportedWaitS < 1 || u.SlowLaneMaxReportedWaitS > 3_600 {
		return fmt.Errorf("unlimited_plan.slow_lane_max_reported_wait_s must be in [1, 3600]")
	}
	// Above the gateway's largest slow-lane hold (240 s) the wait it leaves
	// would always reach the client as a 429.
	if u.SlowLaneCloseDebitCapS < 0 || u.SlowLaneCloseDebitCapS > 240 {
		return fmt.Errorf("unlimited_plan.slow_lane_close_debit_cap_s must be in [0, 240]")
	}
	if u.SlowLaneCloseDebitCapS > 0 && u.SlowLaneBurstUnits == 0 {
		return fmt.Errorf("unlimited_plan.slow_lane_close_debit_cap_s above 0 needs slow_lane_burst_units > 0")
	}
	if u.SlowLaneDeferredMaxUnits < 0 || u.SlowLaneDeferredMaxUnits > 1_000_000_000_000 {
		return fmt.Errorf("unlimited_plan.slow_lane_deferred_max_units must be in [0, 1000000000000]")
	}
	if u.SlowLaneTaperMidPct < 0 || u.SlowLaneTaperMidPct > 99 {
		return fmt.Errorf("unlimited_plan.slow_lane_taper_mid_pct must be in [0, 99]")
	}
	if u.SlowLaneTaperMidPct > 0 && (u.SlowLaneTaperHighPct <= u.SlowLaneTaperMidPct || u.SlowLaneTaperHighPct > 100) {
		return fmt.Errorf("unlimited_plan.slow_lane_taper_high_pct must be in [slow_lane_taper_mid_pct + 1, 100]")
	}
	if u.SlowLaneTaperHighPct < 0 || u.SlowLaneTaperHighPct > 100 {
		return fmt.Errorf("unlimited_plan.slow_lane_taper_high_pct must be in [0, 100]")
	}
	if u.SlowLaneTaperMidInflightPerSeat < 0 || u.SlowLaneTaperMidInflightPerSeat > MaxSlowLaneInflightPerSeat {
		return fmt.Errorf("unlimited_plan.slow_lane_taper_mid_inflight_per_seat must be in [0, %d] (0 = 2)", MaxSlowLaneInflightPerSeat)
	}
	// Same 240 s bound as slow_lane_close_debit_cap_s: above the gateway's
	// largest hold the wait would always reach the client.
	if u.SlowLaneCloseDebitCapMaxS < 0 || u.SlowLaneCloseDebitCapMaxS > 240 {
		return fmt.Errorf("unlimited_plan.slow_lane_close_debit_cap_max_s must be in [0, 240]")
	}
	// The ramp must stay shallow: while debt is repaid the cap may shrink
	// by at most half of what the balance refills in the same time, or
	// every read would move balance back into debt (nothing is forgiven,
	// but waits would stop matching what was reported). Slope per seat at
	// the start pace: (cap_max - cap) s x start/2 per hour, over
	// (100 - mid)% of the ceiling.
	if u.SlowLaneCloseDebitCapS > 0 && u.SlowLaneTaperMidPct > 0 && u.SlowLaneCloseDebitCapMaxS > u.SlowLaneCloseDebitCapS && u.SlowLaneStartUnitsPerHour > 0 {
		dmax := u.SlowLaneDeferredMaxUnits
		if dmax <= 0 {
			dmax = DefaultSlowLaneDeferredMaxUnits
		}
		rampUnits := float64(u.SlowLaneCloseDebitCapMaxS-u.SlowLaneCloseDebitCapS) * float64(u.SlowLaneStartUnitsPerHour) / 2 / 3600
		span := float64(dmax) * float64(100-u.SlowLaneTaperMidPct) / 100
		if rampUnits >= span/2 {
			return fmt.Errorf("unlimited_plan.slow_lane_close_debit_cap_max_s ramp too steep for slow_lane_deferred_max_units: lower the ramp or raise the ceiling")
		}
	}
	if u.SlowLaneDebtWarningPct < 0 || u.SlowLaneDebtWarningPct > 100 {
		return fmt.Errorf("unlimited_plan.slow_lane_debt_warning_pct must be in [0, 100]")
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
