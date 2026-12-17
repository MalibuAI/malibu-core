package config

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

// DefaultUnlimitedRedirectOrigin is the checkout and portal origin used when
// unlimited_plan.redirect_origins is empty.
const DefaultUnlimitedRedirectOrigin = "https://malibu.tech"

var unlimitedStripePriceIDPattern = regexp.MustCompile(`^price_[A-Za-z0-9]+$`)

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
	// StripeMonthlyPriceID is the Stripe Price for $25 per seat per month.
	StripeMonthlyPriceID string `yaml:"stripe_monthly_price_id"`
	// StripeAnnualPriceID is the Stripe Price for $250 per seat per year.
	StripeAnnualPriceID string `yaml:"stripe_annual_price_id"`
	// StripeTrialFeePriceID is the one-time Stripe Price for the $1 trial fee.
	StripeTrialFeePriceID string `yaml:"stripe_trial_fee_price_id"`
	// RedirectOrigins are the https origins allowed on checkout and portal URLs.
	// Empty means DefaultUnlimitedRedirectOrigin.
	RedirectOrigins []string `yaml:"redirect_origins"`
}

// DefaultUnlimitedPlanConfig returns the default Unlimited Plan configuration
// (all fields are configurable via unlimited_plan.*). Sales start disabled so
// deploying the coordinator before the gateway and relay gates never exposes
// unthrottled or uncapped Unlimited Plan subscriptions.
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
		FairUseInputWeightPPM:     250_000,
		FairUseCachedWeightPPM:    25_000,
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
	for name, w := range map[string]int64{
		"fair_use_input_weight_ppm":  u.FairUseInputWeightPPM,
		"fair_use_cached_weight_ppm": u.FairUseCachedWeightPPM,
	} {
		if w < 0 || w > 1_000_000 {
			return fmt.Errorf("unlimited_plan.%s must be in [0, 1000000]", name)
		}
	}
	for _, field := range []struct{ name, id string }{
		{"stripe_monthly_price_id", u.StripeMonthlyPriceID},
		{"stripe_annual_price_id", u.StripeAnnualPriceID},
		{"stripe_trial_fee_price_id", u.StripeTrialFeePriceID},
	} {
		if err := validateUnlimitedPriceID(field.name, field.id); err != nil {
			return err
		}
	}
	if len(u.RedirectOrigins) > 16 {
		return fmt.Errorf("unlimited_plan.redirect_origins must contain at most 16 entries")
	}
	for _, raw := range u.RedirectOrigins {
		if _, err := NormalizeRedirectOrigin(raw); err != nil {
			return fmt.Errorf("unlimited_plan.redirect_origins: %w", err)
		}
	}
	return nil
}

func validateUnlimitedPriceID(field, id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil
	}
	if len(id) > 80 || !unlimitedStripePriceIDPattern.MatchString(id) {
		return fmt.Errorf("unlimited_plan.%s must match price_[A-Za-z0-9]+ and be at most 80 characters", field)
	}
	return nil
}

// NormalizeRedirectOrigin returns the https origin of raw, or an error when
// the URL is not https, carries userinfo, a non-443 port, or a backslash.
func NormalizeRedirectOrigin(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.ContainsAny(raw, "\\\r\n\t ") {
		return "", fmt.Errorf("invalid redirect url")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return "", fmt.Errorf("invalid redirect url")
	}
	if port := u.Port(); port != "" && port != "443" {
		return "", fmt.Errorf("invalid redirect url")
	}
	host := strings.ToLower(u.Hostname())
	if host == "" || strings.Contains(host, "..") {
		return "", fmt.Errorf("invalid redirect url")
	}
	return "https://" + host, nil
}

// EffectiveRedirectOrigins returns the configured origins, or
// DefaultUnlimitedRedirectOrigin when none are set. Invalid entries are
// dropped; validateUnlimitedPlan rejects those at load time.
func (c UnlimitedPlanConfig) EffectiveRedirectOrigins() []string {
	if len(c.RedirectOrigins) == 0 {
		return []string{DefaultUnlimitedRedirectOrigin}
	}
	out := make([]string, 0, len(c.RedirectOrigins))
	seen := map[string]bool{}
	for _, raw := range c.RedirectOrigins {
		origin, err := NormalizeRedirectOrigin(raw)
		if err != nil || seen[origin] {
			continue
		}
		seen[origin] = true
		out = append(out, origin)
	}
	if len(out) == 0 {
		return []string{DefaultUnlimitedRedirectOrigin}
	}
	return out
}

// AllowsRedirectURL reports whether raw's origin is on the allowlist.
func (c UnlimitedPlanConfig) AllowsRedirectURL(raw string) bool {
	origin, err := NormalizeRedirectOrigin(raw)
	if err != nil {
		return false
	}
	for _, allowed := range c.EffectiveRedirectOrigins() {
		if allowed == origin {
			return true
		}
	}
	return false
}
