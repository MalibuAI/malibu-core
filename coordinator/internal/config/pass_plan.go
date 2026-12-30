package config

import (
	"fmt"
	"strings"
)

const (
	// PassTierStandard is the standard Malibu Pass tier ID.
	PassTierStandard = "pass"
	// PassTierPlus is the Malibu Pass Plus tier ID.
	PassTierPlus = "pass_plus"
)

// PassPlanConfig governs the tiered Malibu Pass subscriptions (pass and
// pass_plus). All limits, Radar list IDs, blocked BINs, and reputation
// thresholds are config-driven with sales disabled by default.
type PassPlanConfig struct {
	SalesEnabled      bool                  `yaml:"sales_enabled"`
	WaitlistEnabled   bool                  `yaml:"waitlist_enabled"`
	Model             string                `yaml:"model"`
	RevocationEnabled bool                  `yaml:"revocation_enabled"`
	Tiers             PassTiersConfig       `yaml:"tiers"`
	ReputationGate    PassReputationGateCfg `yaml:"reputation_gate"`
	Radar             PassRadarConfig       `yaml:"radar"`
	AbusePacing       PassAbusePacingConfig `yaml:"abuse_pacing"`
}

// PassAbusePacingConfig governs silent progressive slow-lane pacing and
// best-effort cancel-at-period-end (non_renew) on deep tier transitions.
// Disabled by default and SIGHUP-reloadable.
type PassAbusePacingConfig struct {
	Enabled                 bool  `yaml:"enabled"`
	SoftPaceUnitsPerHour    int64 `yaml:"soft_pace_units_per_hour"`
	DeepPaceUnitsPerHour    int64 `yaml:"deep_pace_units_per_hour"`
	SoftScoreThreshold      int   `yaml:"soft_score_threshold"`
	DeepScoreThreshold      int   `yaml:"deep_score_threshold"`
	SharedSubnetMaxPoints   int   `yaml:"shared_subnet_max_points"`
	TelemetryRetentionHours int   `yaml:"telemetry_retention_hours"`
	ScorerIntervalSeconds   int   `yaml:"scorer_interval_seconds"`
	AutoNonRenewOnDeep      bool  `yaml:"auto_non_renew_on_deep"`
}

// PassTiersConfig holds per-tier limits for Malibu Pass.
type PassTiersConfig struct {
	Pass     PassTierConfig `yaml:"pass"`
	PassPlus PassTierConfig `yaml:"pass_plus"`
}

// PassTierConfig configures one Malibu Pass tier.
type PassTierConfig struct {
	MaxActiveSubscribers   int    `yaml:"max_active_subscribers"`
	PriceCents             int64  `yaml:"price_cents"`
	StripePriceID          string `yaml:"stripe_price_id"`
	UnitsPerPeriod         int64  `yaml:"units_per_period"`
	Day1UnitsCap           int64  `yaml:"day1_units_cap"`
	Rolling1hUnitsCap      int64  `yaml:"rolling_1h_units_cap"`
	Rolling24hUnitsCap     int64  `yaml:"rolling_24h_units_cap"`
	Rolling7dUnitsCap      int64  `yaml:"rolling_7d_units_cap"`
	MaxConcurrentSlots     int    `yaml:"max_concurrent_slots"`
	RPMLimit               int    `yaml:"rpm_limit"`
	FairUseInputWeightPPM  int64  `yaml:"fair_use_input_weight_ppm"`
	FairUseCachedWeightPPM int64  `yaml:"fair_use_cached_weight_ppm"`
}

// PassReputationGateCfg sets the eligibility gate for new Pass checkouts.
type PassReputationGateCfg struct {
	MinGitHubAgeDays      int   `yaml:"min_github_age_days"`
	MinSettledPAYGCredits int64 `yaml:"min_settled_payg_credits"`
	MinAccountAgeDays     int   `yaml:"min_account_age_days"`
	InviteCodesEnabled    bool  `yaml:"invite_codes_enabled"`
}

// PassRadarConfig configures Stripe Radar list syncing, checkout payment
// method configuration, and card-funding guards. When
// PaymentMethodConfigurationID is set (pmc_...), Pass Checkout verifies the
// configuration via GET /v1/payment_method_configurations/{id} (cached;
// restricted Stripe keys require payment_method_configurations read access)
// before creating a session, passes payment_method_configuration, and omits
// payment_method_types[0] so Stripe Link can be offered when enabled. The PMC
// must be active with card enabled and should disable non-card payment methods
// and non-Link wallets (such as Apple Pay, Google Pay, and non-card Link
// funding sources). When DisableWallets is true, non-Link digital wallets are
// rejected at webhook mint time while card-backed Stripe Link is allowed
// because it preserves the underlying card fingerprint. BlockedBINs is
// intentionally empty by default and populated via deployment config only.
type PassRadarConfig struct {
	ActiveCardListID             string   `yaml:"active_card_list_id"`
	BannedCardListID             string   `yaml:"banned_card_list_id"`
	PaymentMethodConfigurationID string   `yaml:"payment_method_configuration_id"`
	Require3DS                   bool     `yaml:"require_3ds"`
	DisableWallets               bool     `yaml:"disable_wallets"`
	BlockPrepaidFunding          bool     `yaml:"block_prepaid_funding"`
	BlockedBINs                  []string `yaml:"blocked_bins"`
}

// TierConfig returns the configuration for tier ("pass" or "pass_plus").
func (c PassPlanConfig) TierConfig(tier string) (PassTierConfig, bool) {
	switch strings.ToLower(strings.TrimSpace(tier)) {
	case PassTierStandard:
		return c.Tiers.Pass, true
	case PassTierPlus:
		return c.Tiers.PassPlus, true
	default:
		return PassTierConfig{}, false
	}
}

// DefaultPassPlanConfig returns safe defaults with sales and waitlist off and
// all card/Radar defenses enabled.
func DefaultPassPlanConfig() PassPlanConfig {
	return PassPlanConfig{
		SalesEnabled:      false,
		WaitlistEnabled:   false,
		Model:             "deepseek/deepseek-v4.1-flash",
		RevocationEnabled: false,
		Tiers: PassTiersConfig{
			Pass: PassTierConfig{
				MaxActiveSubscribers:   20,
				PriceCents:             499,
				UnitsPerPeriod:         104_200_000,
				Day1UnitsCap:           10_400_000,
				Rolling1hUnitsCap:      2_500_000,
				Rolling24hUnitsCap:     12_000_000,
				Rolling7dUnitsCap:      45_000_000,
				MaxConcurrentSlots:     2,
				RPMLimit:               30,
				FairUseInputWeightPPM:  250_000,
				FairUseCachedWeightPPM: 5_000,
			},
			PassPlus: PassTierConfig{
				MaxActiveSubscribers:   20,
				PriceCents:             999,
				UnitsPerPeriod:         216_700_000,
				Day1UnitsCap:           21_700_000,
				Rolling1hUnitsCap:      5_000_000,
				Rolling24hUnitsCap:     25_000_000,
				Rolling7dUnitsCap:      90_000_000,
				MaxConcurrentSlots:     3,
				RPMLimit:               60,
				FairUseInputWeightPPM:  250_000,
				FairUseCachedWeightPPM: 5_000,
			},
		},
		ReputationGate: PassReputationGateCfg{
			MinGitHubAgeDays:      180,
			MinSettledPAYGCredits: 5_000_000,
			MinAccountAgeDays:     14,
			InviteCodesEnabled:    false,
		},
		Radar: PassRadarConfig{
			Require3DS:          true,
			DisableWallets:      true,
			BlockPrepaidFunding: true,
		},
		AbusePacing: PassAbusePacingConfig{
			Enabled:                 false,
			SoftPaceUnitsPerHour:    750_000,
			DeepPaceUnitsPerHour:    250_000,
			SoftScoreThreshold:      50,
			DeepScoreThreshold:      75,
			SharedSubnetMaxPoints:   25,
			TelemetryRetentionHours: 48,
			ScorerIntervalSeconds:   900,
			AutoNonRenewOnDeep:      true,
		},
	}
}

// Clone returns a deep copy of PassPlanConfig suitable for atomic publication.
func (c PassPlanConfig) Clone() PassPlanConfig {
	out := c
	if len(c.Radar.BlockedBINs) > 0 {
		out.Radar.BlockedBINs = append([]string(nil), c.Radar.BlockedBINs...)
	}
	return out
}

func (c Config) validatePassPlan() error {
	p := c.PassPlan
	if p.Model != "" {
		if len(p.Model) > 128 {
			return fmt.Errorf("pass_plan.model must be at most 128 characters")
		}
		for i := 0; i < len(p.Model); i++ {
			ch := p.Model[i]
			valid := (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') ||
				(ch >= '0' && ch <= '9') || ch == '/' || ch == '-' || ch == '_' || ch == '.' || ch == ':'
			if !valid {
				return fmt.Errorf("pass_plan.model contains invalid character %q", ch)
			}
		}
	}
	for _, entry := range []struct {
		name string
		tier PassTierConfig
	}{
		{"pass", p.Tiers.Pass},
		{"pass_plus", p.Tiers.PassPlus},
	} {
		if err := validatePassTier("pass_plan.tiers."+entry.name, entry.tier); err != nil {
			return err
		}
	}
	rg := p.ReputationGate
	if rg.MinGitHubAgeDays < 0 || rg.MinGitHubAgeDays > 3650 {
		return fmt.Errorf("pass_plan.reputation_gate.min_github_age_days must be in [0, 3650]")
	}
	if rg.MinSettledPAYGCredits < 0 || rg.MinSettledPAYGCredits > 1_000_000_000_000 {
		return fmt.Errorf("pass_plan.reputation_gate.min_settled_payg_credits must be in [0, 1000000000000]")
	}
	if rg.MinAccountAgeDays < 0 || rg.MinAccountAgeDays > 3650 {
		return fmt.Errorf("pass_plan.reputation_gate.min_account_age_days must be in [0, 3650]")
	}
	rad := p.Radar
	if v := strings.TrimSpace(rad.ActiveCardListID); v != "" && !stripeValueListIDPattern.MatchString(v) {
		return fmt.Errorf("pass_plan.radar.active_card_list_id must be a Stripe Radar value list id (rsl_...)")
	}
	if v := strings.TrimSpace(rad.BannedCardListID); v != "" && !stripeValueListIDPattern.MatchString(v) {
		return fmt.Errorf("pass_plan.radar.banned_card_list_id must be a Stripe Radar value list id (rsl_...)")
	}
	if strings.TrimSpace(rad.ActiveCardListID) != "" && strings.TrimSpace(rad.ActiveCardListID) == strings.TrimSpace(rad.BannedCardListID) {
		return fmt.Errorf("pass_plan.radar.active_card_list_id and banned_card_list_id must differ")
	}
	if v := strings.TrimSpace(rad.PaymentMethodConfigurationID); v != "" && !stripePaymentMethodConfigIDPattern.MatchString(v) {
		return fmt.Errorf("pass_plan.radar.payment_method_configuration_id must be a Stripe payment method configuration id (pmc_...)")
	}
	if len(rad.BlockedBINs) > 4096 {
		return fmt.Errorf("pass_plan.radar.blocked_bins must have at most 4096 entries")
	}
	for _, raw := range rad.BlockedBINs {
		b := strings.TrimSpace(raw)
		if len(b) < 6 || len(b) > 8 {
			return fmt.Errorf("pass_plan.radar.blocked_bins entries must be 6 to 8 digits")
		}
		for i := 0; i < len(b); i++ {
			if b[i] < '0' || b[i] > '9' {
				return fmt.Errorf("pass_plan.radar.blocked_bins entries must contain digits only")
			}
		}
	}
	ap := p.AbusePacing
	const maxUnits = int64(1_000_000_000_000)
	if ap.SoftPaceUnitsPerHour < 1 || ap.SoftPaceUnitsPerHour > maxUnits || ap.DeepPaceUnitsPerHour < 1 || ap.DeepPaceUnitsPerHour > ap.SoftPaceUnitsPerHour {
		return fmt.Errorf("pass_plan.abuse_pacing pace limits invalid")
	}
	if ap.SoftScoreThreshold < 1 || ap.SoftScoreThreshold > 100 || ap.DeepScoreThreshold <= ap.SoftScoreThreshold || ap.DeepScoreThreshold > 100 {
		return fmt.Errorf("pass_plan.abuse_pacing score thresholds invalid")
	}
	if ap.SharedSubnetMaxPoints < 0 || ap.SharedSubnetMaxPoints > 25 {
		return fmt.Errorf("pass_plan.abuse_pacing.shared_subnet_max_points must be in [0, 25]")
	}
	if ap.TelemetryRetentionHours < 24 || ap.TelemetryRetentionHours > 72 {
		return fmt.Errorf("pass_plan.abuse_pacing.telemetry_retention_hours must be in [24, 72]")
	}
	if ap.ScorerIntervalSeconds < 60 || ap.ScorerIntervalSeconds > 86400 {
		return fmt.Errorf("pass_plan.abuse_pacing.scorer_interval_seconds must be in [60, 86400]")
	}
	return nil
}

func validatePassTier(prefix string, t PassTierConfig) error {
	if t.MaxActiveSubscribers < 0 || t.MaxActiveSubscribers > 1_000_000 {
		return fmt.Errorf("%s.max_active_subscribers must be in [0, 1000000]", prefix)
	}
	if t.PriceCents < 1 || t.PriceCents > 100_000_00 {
		return fmt.Errorf("%s.price_cents must be in [1, 10000000]", prefix)
	}
	if v := strings.TrimSpace(t.StripePriceID); v != "" && !stripePriceIDPattern.MatchString(v) {
		return fmt.Errorf("%s.stripe_price_id must be a Stripe price id (price_...)", prefix)
	}
	const maxUnits = int64(1_000_000_000_000)
	for name, v := range map[string]int64{
		"units_per_period":      t.UnitsPerPeriod,
		"day1_units_cap":        t.Day1UnitsCap,
		"rolling_1h_units_cap":  t.Rolling1hUnitsCap,
		"rolling_24h_units_cap": t.Rolling24hUnitsCap,
		"rolling_7d_units_cap":  t.Rolling7dUnitsCap,
	} {
		if v < 0 || v > maxUnits {
			return fmt.Errorf("%s.%s must be in [0, %d]", prefix, name, maxUnits)
		}
	}
	if t.MaxConcurrentSlots < 1 || t.MaxConcurrentSlots > 100 {
		return fmt.Errorf("%s.max_concurrent_slots must be in [1, 100]", prefix)
	}
	if t.RPMLimit < 0 || t.RPMLimit > 100_000 {
		return fmt.Errorf("%s.rpm_limit must be in [0, 100000]", prefix)
	}
	if t.FairUseInputWeightPPM < 0 || t.FairUseInputWeightPPM > 1_000_000 {
		return fmt.Errorf("%s.fair_use_input_weight_ppm must be in [0, 1000000]", prefix)
	}
	if t.FairUseCachedWeightPPM < 0 || t.FairUseCachedWeightPPM > 1_000_000 {
		return fmt.Errorf("%s.fair_use_cached_weight_ppm must be in [0, 1000000]", prefix)
	}
	return nil
}
