package config

import (
	"fmt"
	"strings"
	"time"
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
	// Line turns the waitlist into a line (SPEC-005 §2.1m).
	Line PassWaitlistLineConfig `yaml:"waitlist_line"`
}

// PassWaitlistLineConfig governs the Pass waitlist as a line: friends who join
// through someone's link move that person up, and free seats are sold in sales in
// which the front of the line goes first. Outside a sale nothing is sold.
type PassWaitlistLineConfig struct {
	Enabled         bool `yaml:"enabled"`
	PlacesPerFriend int  `yaml:"places_per_friend"`
	MaxFriends      int  `yaml:"max_friends"`
	// LeaderboardDisabled hides the public list of who brought in the most friends.
	LeaderboardDisabled bool           `yaml:"leaderboard_disabled"`
	Sale                PassSaleConfig `yaml:"sale"`
}

// PassSaleConfig plans one sale. StartsAt also names it: a new time is a new
// sale, and an empty one ends the current sale.
type PassSaleConfig struct {
	StartsAt string `yaml:"starts_at"` // RFC 3339
	// GuaranteedHours is how long the first numbers have a seat kept for them;
	// in the LineHours after that the whole line may buy the seats that are left.
	GuaranteedHours int           `yaml:"guaranteed_hours"`
	LineHours       int           `yaml:"line_hours"`
	Pass            PassSaleSeats `yaml:"pass"`
	PassPlus        PassSaleSeats `yaml:"pass_plus"`
}

// PassSaleSeats splits a tier's seats in a sale. With both zero it is not sold.
type PassSaleSeats struct {
	WaitlistSeats int `yaml:"waitlist_seats"`
	OpenSeats     int `yaml:"open_seats"`
}

// Start returns when the sale starts, and false when none is planned.
func (c PassSaleConfig) Start() (time.Time, bool) {
	t, err := time.Parse(time.RFC3339, strings.TrimSpace(c.StartsAt))
	return t.UTC(), err == nil
}

// Tier returns the seats of tier in the sale.
func (c PassSaleConfig) Tier(tier string) PassSaleSeats {
	if tier == "pass_plus" {
		return c.PassPlus
	}
	return c.Pass
}

func (l PassWaitlistLineConfig) validate() error {
	for _, f := range []struct {
		name       string
		v, min, mx int
	}{
		{"places_per_friend", l.PlacesPerFriend, 1, 1000},
		{"max_friends", l.MaxFriends, 1, 100},
		{"sale.guaranteed_hours", l.Sale.GuaranteedHours, 1, 168},
		{"sale.line_hours", l.Sale.LineHours, 1, 168},
		{"sale.pass.waitlist_seats", l.Sale.Pass.WaitlistSeats, 0, 100_000},
		{"sale.pass.open_seats", l.Sale.Pass.OpenSeats, 0, 100_000},
		{"sale.pass_plus.waitlist_seats", l.Sale.PassPlus.WaitlistSeats, 0, 100_000},
		{"sale.pass_plus.open_seats", l.Sale.PassPlus.OpenSeats, 0, 100_000},
	} {
		if f.v < f.min || f.v > f.mx {
			return fmt.Errorf("pass_plan.waitlist_line.%s must be in [%d, %d]", f.name, f.min, f.mx)
		}
	}
	if strings.TrimSpace(l.Sale.StartsAt) == "" {
		return nil
	}
	if _, ok := l.Sale.Start(); !ok {
		return fmt.Errorf("pass_plan.waitlist_line.sale.starts_at must be an RFC 3339 time")
	}
	if l.Sale.Pass.WaitlistSeats+l.Sale.Pass.OpenSeats+l.Sale.PassPlus.WaitlistSeats+l.Sale.PassPlus.OpenSeats == 0 {
		return fmt.Errorf("pass_plan.waitlist_line.sale needs seats when starts_at is set")
	}
	return nil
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
	// SoftPaceUnitsPerHourByTier overrides SoftPaceUnitsPerHour for a tier; 0
	// keeps the shared value. The deep pace is never looser than the result.
	SoftPaceUnitsPerHourByTier PassUnitsByTier   `yaml:"soft_pace_units_per_hour_by_tier"`
	Nonstop                    PassNonstopConfig `yaml:"nonstop"`
}

// PassUnitsByTier is one unit count per Pass tier.
type PassUnitsByTier struct {
	Pass     int64 `yaml:"pass"`
	PassPlus int64 `yaml:"pass_plus"`
}

// For returns the value of tier, 0 for an unknown one.
func (u PassUnitsByTier) For(tier string) int64 {
	switch strings.ToLower(strings.TrimSpace(tier)) {
	case PassTierStandard:
		return u.Pass
	case PassTierPlus:
		return u.PassPlus
	default:
		return 0
	}
}

// SoftPaceFor returns the soft pace of tier.
func (c PassAbusePacingConfig) SoftPaceFor(tier string) int64 {
	if v := c.SoftPaceUnitsPerHourByTier.For(tier); v > 0 {
		return v
	}
	return c.SoftPaceUnitsPerHour
}

// Modes of the nonstop-use rule.
const (
	PassNonstopOff     = "off"
	PassNonstopDryRun  = "dry_run"
	PassNonstopEnforce = "enforce"
)

// PassNonstopConfig governs the daily rule that moves a Pass in nonstop use to
// the soft pace and back (SPEC-005 §2.1l). The limits have no defaults: they
// are set in the private deployment config and are required unless the mode is
// off. Enforcing also needs abuse_pacing.enabled; without it the rule only logs.
type PassNonstopConfig struct {
	Mode               string          `yaml:"mode"` // off (default), dry_run or enforce
	MinRequestsPerHour int64           `yaml:"min_requests_per_hour"`
	MinActiveHours     int             `yaml:"min_active_hours"`
	ConsecutiveDays    int             `yaml:"consecutive_days"`
	MinUnitsPerDay     PassUnitsByTier `yaml:"min_units_per_day"`
	ReleaseDays        int             `yaml:"release_days"`
	RepeatWindowDays   int             `yaml:"repeat_window_days"`
	// RollingHours and RollingMinActiveHours describe a second check that is
	// only recorded, for comparison; 0 turns it off.
	RollingHours          int `yaml:"rolling_hours"`
	RollingMinActiveHours int `yaml:"rolling_min_active_hours"`
	// NonRenewal decides what a second detection inside repeat_window_days does
	// besides slowing the Pass.
	NonRenewal PassNonstopNonRenewalConfig `yaml:"non_renewal"`
}

// PassNonstopNonRenewalConfig governs whether a Pass that runs nonstop again
// after a warning is not renewed (SPEC-005 §2.1l). It acts only while the
// nonstop rule itself enforces.
type PassNonstopNonRenewalConfig struct {
	Mode string `yaml:"mode"` // off (default), dry_run or enforce
	// A Pass that started at or after TermsFrom is covered at once, an earlier
	// one only by use from EarlierPassesFrom on. Both are RFC 3339 times and are
	// required unless the mode is off.
	TermsFrom         string `yaml:"terms_from"`
	EarlierPassesFrom string `yaml:"earlier_passes_from"`
}

// On reports whether second detections are decided at all.
func (c PassNonstopNonRenewalConfig) On() bool {
	return c.Mode == PassNonstopDryRun || c.Mode == PassNonstopEnforce
}

// CoversUse reports whether nonstop use that began at useStart may end the
// renewal of a Pass that started at passStart. Unreadable times cover nothing.
func (c PassNonstopNonRenewalConfig) CoversUse(passStart, useStart time.Time) bool {
	from, err := time.Parse(time.RFC3339, c.TermsFrom)
	if err != nil {
		return false
	}
	if !passStart.Before(from) {
		return true
	}
	earlier, err := time.Parse(time.RFC3339, c.EarlierPassesFrom)
	return err == nil && !useStart.Before(earlier)
}

func (c PassNonstopNonRenewalConfig) validate() error {
	if c.Mode == "" || c.Mode == PassNonstopOff {
		return nil
	}
	if !c.On() {
		return fmt.Errorf("pass_plan.abuse_pacing.nonstop.non_renewal.mode must be off, dry_run or enforce")
	}
	from, err := time.Parse(time.RFC3339, c.TermsFrom)
	if err != nil {
		return fmt.Errorf("pass_plan.abuse_pacing.nonstop.non_renewal.terms_from must be an RFC 3339 time")
	}
	earlier, err := time.Parse(time.RFC3339, c.EarlierPassesFrom)
	if err != nil || earlier.Before(from) {
		return fmt.Errorf("pass_plan.abuse_pacing.nonstop.non_renewal.earlier_passes_from must be an RFC 3339 time, not before terms_from")
	}
	return nil
}

// On reports whether the rule runs at all.
func (n PassNonstopConfig) On() bool {
	return n.Mode == PassNonstopDryRun || n.Mode == PassNonstopEnforce
}

func (n PassNonstopConfig) validate() error {
	if err := n.NonRenewal.validate(); err != nil {
		return err
	}
	if n.Mode == "" || n.Mode == PassNonstopOff {
		return nil
	}
	if !n.On() {
		return fmt.Errorf("pass_plan.abuse_pacing.nonstop.mode must be off, dry_run or enforce")
	}
	const maxUnits = int64(1_000_000_000_000)
	for _, f := range []struct {
		name       string
		v, min, mx int64
	}{
		{"min_requests_per_hour", n.MinRequestsPerHour, 1, 100_000},
		{"min_active_hours", int64(n.MinActiveHours), 1, 24},
		{"consecutive_days", int64(n.ConsecutiveDays), 1, 14},
		{"min_units_per_day.pass", n.MinUnitsPerDay.Pass, 1, maxUnits},
		{"min_units_per_day.pass_plus", n.MinUnitsPerDay.PassPlus, 1, maxUnits},
		{"release_days", int64(n.ReleaseDays), 1, 14},
		{"repeat_window_days", int64(n.RepeatWindowDays), 1, 366},
		{"rolling_hours", int64(n.RollingHours), 0, 168},
	} {
		if f.v < f.min || f.v > f.mx {
			return fmt.Errorf("pass_plan.abuse_pacing.nonstop.%s must be in [%d, %d]", f.name, f.min, f.mx)
		}
	}
	if n.RollingHours > 0 && (n.RollingMinActiveHours < 1 || n.RollingMinActiveHours > n.RollingHours) {
		return fmt.Errorf("pass_plan.abuse_pacing.nonstop.rolling_min_active_hours must be in [1, rolling_hours]")
	}
	return nil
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
			Nonstop:                 PassNonstopConfig{Mode: PassNonstopOff},
		},
		Line: PassWaitlistLineConfig{PlacesPerFriend: 10, MaxFriends: 5, Sale: PassSaleConfig{GuaranteedHours: 24, LineHours: 24}},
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
	if bt := ap.SoftPaceUnitsPerHourByTier; bt.Pass < 0 || bt.Pass > maxUnits || bt.PassPlus < 0 || bt.PassPlus > maxUnits {
		return fmt.Errorf("pass_plan.abuse_pacing.soft_pace_units_per_hour_by_tier must be in [0, %d]", maxUnits)
	}
	if err := ap.Nonstop.validate(); err != nil {
		return err
	}
	if err := p.Line.validate(); err != nil {
		return err
	}
	if _, planned := p.Line.Sale.Start(); planned && p.Line.Enabled {
		for _, tier := range []string{PassTierStandard, PassTierPlus} {
			t, _ := p.TierConfig(tier)
			if s := p.Line.Sale.Tier(tier); s.WaitlistSeats+s.OpenSeats > t.MaxActiveSubscribers {
				return fmt.Errorf("pass_plan.waitlist_line.sale.%s has more seats than tiers.%s.max_active_subscribers", tier, tier)
			}
		}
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
