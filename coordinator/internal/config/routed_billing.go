package config

import "fmt"

// DefaultRoutedLateAdmitMaxCredits caps one offline-admitted routed hold at
// $1 in micro-USD credits (1 credit = $0.000001, SPEC-005 §5.1).
const DefaultRoutedLateAdmitMaxCredits int64 = 1_000_000

// maxRoutedLateAdmitMaxCredits bounds the cap at $1,000 so a typo cannot
// open an unbounded overdraft.
const maxRoutedLateAdmitMaxCredits int64 = 1_000_000_000

// RoutedBillingConfig is the routed_billing namespace (SPEC-005 §2.1d).
type RoutedBillingConfig struct {
	LateAdmit RoutedLateAdmitConfig `yaml:"late_admit"`
	// RequireSellerBinding refuses a routed close that names a seller on a
	// hold with no seller recorded through POST
	// /internal/seller-ledger/hold-seller (SPEC-005 Appendix H.3). Off
	// (default) accepts such a close as before, for holds admitted before
	// the record existed and gateways that do not record yet; a close that
	// names a seller other than the recorded one is refused either way.
	// Read at startup.
	RequireSellerBinding bool `yaml:"require_seller_binding"`
}

// RoutedLateAdmitConfig gates POST /internal/routed-billing/late-admit, the
// replay of routed requests the gateway admitted offline (SPEC-005 §2.1d
// item 6). Read at startup.
type RoutedLateAdmitConfig struct {
	// Enabled turns the late-admit route on; off by default (404
	// late_admit_disabled). It is the single switch for offline admission:
	// while off, admit never reports offline_eligible.
	Enabled bool `yaml:"enabled"`
	// MaxCredits caps an offline hold's bound, in micro-USD credits.
	MaxCredits int64 `yaml:"max_credits"`
}

// DefaultRoutedBillingConfig is late admit off with a $1 cap.
func DefaultRoutedBillingConfig() RoutedBillingConfig {
	return RoutedBillingConfig{LateAdmit: RoutedLateAdmitConfig{MaxCredits: DefaultRoutedLateAdmitMaxCredits}}
}

func (c Config) validateRoutedBilling() error {
	if v := c.RoutedBilling.LateAdmit.MaxCredits; v <= 0 || v > maxRoutedLateAdmitMaxCredits {
		return fmt.Errorf("routed_billing.late_admit.max_credits must be in [1, %d]", maxRoutedLateAdmitMaxCredits)
	}
	return nil
}
