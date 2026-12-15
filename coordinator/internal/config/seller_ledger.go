package config

import (
	"fmt"
	"sort"
	"strings"
)

// SellerLevelValues holds one value per open-track trust level
// (SPEC-005 Appendix H.1, SPEC-056-R007).
type SellerLevelValues struct {
	New         int64 `yaml:"new" json:"new"`
	Established int64 `yaml:"established" json:"established"`
	Trusted     int64 `yaml:"trusted" json:"trusted"`
}

// For returns the value for level; an unknown level reads as "new", the
// most restrictive one.
func (v SellerLevelValues) For(level string) int64 {
	switch level {
	case "established":
		return v.Established
	case "trusted":
		return v.Trusted
	default:
		return v.New
	}
}

// SellerLedgerConfig is the Coordinator-owned seller ledger policy
// (ADR-002): open-track payout holds and 24-hour payout caps per trust
// level, and the partner seed applied once when seller_accounts is created.
type SellerLedgerConfig struct {
	// HoldHours is the payout hold of an open seller's level at accrual.
	// Partners never hold. Each value MUST be >= 0.
	HoldHours SellerLevelValues `yaml:"hold_hours"`
	// PayoutCap24hCredits is an open seller's 24-hour payout cap per level,
	// in micro-USD credits, unless the account carries its own override.
	PayoutCap24hCredits SellerLevelValues `yaml:"payout_cap_24h_credits"`
	// PartnerSeedAccounts is the operator-supplied partner list
	// (comma-separated seller account IDs, env:NAME supported, "none" = no
	// partners). It is applied once, when the seller_accounts table is first
	// seeded; afterwards only POST /internal/seller-ledger/track changes a
	// track. Empty means not configured: nothing is seeded and no marker is
	// written, so a later boot with the list still applies it.
	PartnerSeedAccounts string `yaml:"partner_seed_accounts"`
}

// Seller ledger level defaults (launch values, SPEC-056-R007).
const (
	DefaultSellerHoldHoursNew         = 72
	DefaultSellerHoldHoursEstablished = 24
	DefaultSellerHoldHoursTrusted     = 0
	maxSellerHoldHours                = 24 * 90
)

// DefaultSellerLedgerConfig returns the launch defaults.
func DefaultSellerLedgerConfig() SellerLedgerConfig {
	return SellerLedgerConfig{
		HoldHours:           SellerLevelValues{New: DefaultSellerHoldHoursNew, Established: DefaultSellerHoldHoursEstablished, Trusted: DefaultSellerHoldHoursTrusted},
		PayoutCap24hCredits: SellerLevelValues{New: 25_000_000, Established: 150_000_000, Trusted: 500_000_000},
	}
}

// PartnerSeedConfigured reports whether the operator set the partner list
// (an explicit "none" counts as set).
func (c SellerLedgerConfig) PartnerSeedConfigured() bool {
	return strings.TrimSpace(c.PartnerSeedAccounts) != ""
}

// PartnerSeedList resolves PartnerSeedAccounts to a sorted, de-duplicated
// list. Empty or case-insensitive "none" is an empty list.
func (c SellerLedgerConfig) PartnerSeedList() []string {
	raw := strings.TrimSpace(c.PartnerSeedAccounts)
	if raw == "" || strings.EqualFold(raw, "none") {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for _, p := range strings.Split(raw, ",") {
		if p = strings.TrimSpace(p); p != "" && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

// ValidateSellerLedger checks the seller_ledger block on its own.
func (c Config) ValidateSellerLedger() error { return c.validateSellerLedger() }

func (c Config) validateSellerLedger() error {
	s := c.SellerLedger
	for name, v := range map[string]int64{"new": s.HoldHours.New, "established": s.HoldHours.Established, "trusted": s.HoldHours.Trusted} {
		if v < 0 || v > maxSellerHoldHours {
			return fmt.Errorf("seller_ledger.hold_hours.%s must be in [0, %d]", name, maxSellerHoldHours)
		}
	}
	for name, v := range map[string]int64{"new": s.PayoutCap24hCredits.New, "established": s.PayoutCap24hCredits.Established, "trusted": s.PayoutCap24hCredits.Trusted} {
		if v <= 0 || v > 1_000_000_000_000 {
			return fmt.Errorf("seller_ledger.payout_cap_24h_credits.%s must be in [1, 1000000000000]", name)
		}
	}
	if strings.HasPrefix(strings.TrimSpace(s.PartnerSeedAccounts), "env:") {
		return fmt.Errorf("seller_ledger.partner_seed_accounts env: reference was not resolved")
	}
	return nil
}
