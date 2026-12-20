package config

import (
	"fmt"
	"strings"
)

// MemberTierIDs are the member tiers in ascending rank order. Their deposit
// thresholds live in billing (MemberTierThresholdCredits); the discount each
// tier earns and the models it applies to are operator config.
var MemberTierIDs = []string{"starter", "builder", "pro", "max"}

// MaxMemberDiscountBps caps any member tier discount at 50% of the
// pay-as-you-go price, so a config typo cannot price a model near zero.
const MaxMemberDiscountBps = 5000

// MemberTiersConfig is the member-tier pricing for pay-as-you-go (SPEC-005
// §5.6.3). An account's tier follows from its paid deposits in the last 30
// days; while a tier is active, the listed models bill at the live
// pay-as-you-go rate less the tier's discount. SIGHUP-reloadable.
//
// When Enabled is false (the default) no member discount applies and the
// legacy Malibu Plans subscriptions keep their fixed wholesale rates.
type MemberTiersConfig struct {
	Enabled bool `yaml:"enabled"`
	// DiscountBps maps each tier ID to its discount in basis points
	// (500 = 5%). Required for every tier when enabled; must not decrease
	// from one tier to the next.
	DiscountBps map[string]int `yaml:"discount_bps"`
	// Models lists the rate-card keys the discount applies to. Matching
	// uses the billing model-key normalisation, so public aliases resolve.
	Models []string `yaml:"models"`
}

// Validate checks member_tiers. A disabled block is not checked, so an
// operator can stage values before switching it on.
func (c MemberTiersConfig) Validate() error {
	if !c.Enabled {
		return nil
	}
	prev := 0
	for _, tier := range MemberTierIDs {
		bps, ok := c.DiscountBps[tier]
		if !ok {
			return fmt.Errorf("member_tiers.discount_bps.%s is required when member_tiers.enabled is true", tier)
		}
		if bps <= 0 || bps > MaxMemberDiscountBps {
			return fmt.Errorf("member_tiers.discount_bps.%s (%d) must be in [1, %d]", tier, bps, MaxMemberDiscountBps)
		}
		if bps < prev {
			return fmt.Errorf("member_tiers.discount_bps.%s (%d) must not be below the previous tier (%d)", tier, bps, prev)
		}
		prev = bps
	}
	for key := range c.DiscountBps {
		if !isMemberTierID(key) {
			return fmt.Errorf("member_tiers.discount_bps.%s is not a member tier (want one of %s)", key, strings.Join(MemberTierIDs, ", "))
		}
	}
	if len(c.Models) == 0 {
		return fmt.Errorf("member_tiers.models must list at least one model when member_tiers.enabled is true")
	}
	seen := make(map[string]struct{}, len(c.Models))
	for i, m := range c.Models {
		key := strings.ToLower(strings.TrimSpace(m))
		if key == "" {
			return fmt.Errorf("member_tiers.models[%d] is empty", i)
		}
		if _, dup := seen[key]; dup {
			return fmt.Errorf("member_tiers.models[%d] %q is listed twice", i, m)
		}
		seen[key] = struct{}{}
	}
	return nil
}

func isMemberTierID(id string) bool {
	for _, t := range MemberTierIDs {
		if t == id {
			return true
		}
	}
	return false
}
