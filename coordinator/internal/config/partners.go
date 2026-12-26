package config

import (
	"fmt"
	"regexp"
	"strings"
)

const (
	// MaxPartnerWholesaleAccounts caps the tracked wholesale/house-pool accounts.
	MaxPartnerWholesaleAccounts = 50
	// MaxPartnerWholesaleRebateBps caps rebate_bps at 50%.
	MaxPartnerWholesaleRebateBps = 5000
	// MaxPartnerWholesaleLabelLen caps optional display labels.
	MaxPartnerWholesaleLabelLen = 128
	// MaxPartnerWholesaleNotesLen caps optional operator notes.
	MaxPartnerWholesaleNotesLen = 500
	// MaxPartnerWholesaleRebateModelLen caps optional rebate model identifiers.
	MaxPartnerWholesaleRebateModelLen = 128
)

var (
	partnerAccountIDPattern    = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,128}$`)
	partnerTermsVersionPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,31}$`)
)

// IsValidPartnerAccountID reports whether raw matches the safe partner/account ID format.
func IsValidPartnerAccountID(raw string) bool {
	return partnerAccountIDPattern.MatchString(raw)
}

// PartnerWholesaleAccountConfig configures an optional wholesale or house-pool
// account tracked in GET /admin/partners/channel.
type PartnerWholesaleAccountConfig struct {
	AccountID               string `yaml:"account_id"`
	Label                   string `yaml:"label"`
	Notes                   string `yaml:"notes"`
	RebateModel             string `yaml:"rebate_model"`
	RebateMinMonthlyCredits int64  `yaml:"rebate_min_monthly_credits"`
	RebateBps               int    `yaml:"rebate_bps"`
}

// PartnersConfig gates the resale partner program: the
// operator routes under /admin/partners and the attribution reconcile loop.
// Off by default; the tables exist either way and stay empty.
type PartnersConfig struct {
	Enabled bool `yaml:"enabled"`
	// PayableAfterDays is how long after a month ends its share becomes
	// payable, so refunds and card disputes land first (default 120).
	PayableAfterDays int `yaml:"payable_after_days"`
	// ReconcileIntervalSeconds is how often attributions are reconciled
	// (default 900).
	ReconcileIntervalSeconds int `yaml:"reconcile_interval_seconds"`
	// ApplicationTermsVersion opens partner applications and names the partner
	// terms version an applicant must accept, such as "2027-01-05". Empty (the
	// default) keeps applications closed.
	ApplicationTermsVersion string `yaml:"application_terms_version"`
	// WholesaleAccounts lists optional wholesale or house-pool accounts
	// tracked by GET /admin/partners/channel.
	WholesaleAccounts []PartnerWholesaleAccountConfig `yaml:"wholesale_accounts"`
}

// Validate checks PartnersConfig bounds (including optional wholesale_accounts).
func (c PartnersConfig) Validate() error {
	if c.ApplicationTermsVersion != "" && !partnerTermsVersionPattern.MatchString(c.ApplicationTermsVersion) {
		return fmt.Errorf("partners.application_terms_version must be 1-32 of [A-Za-z0-9._-]")
	}
	if len(c.WholesaleAccounts) > MaxPartnerWholesaleAccounts {
		return fmt.Errorf("partners.wholesale_accounts has %d entries (max %d)", len(c.WholesaleAccounts), MaxPartnerWholesaleAccounts)
	}
	seen := make(map[string]struct{}, len(c.WholesaleAccounts))
	for i, w := range c.WholesaleAccounts {
		id := strings.TrimSpace(w.AccountID)
		if id == "" || !partnerAccountIDPattern.MatchString(id) {
			return fmt.Errorf("partners.wholesale_accounts[%d].account_id %q is invalid", i, w.AccountID)
		}
		if _, dup := seen[id]; dup {
			return fmt.Errorf("partners.wholesale_accounts[%d].account_id %q is duplicated", i, id)
		}
		seen[id] = struct{}{}
		if len(strings.TrimSpace(w.Label)) > MaxPartnerWholesaleLabelLen {
			return fmt.Errorf("partners.wholesale_accounts[%d].label exceeds %d bytes", i, MaxPartnerWholesaleLabelLen)
		}
		if len(strings.TrimSpace(w.Notes)) > MaxPartnerWholesaleNotesLen {
			return fmt.Errorf("partners.wholesale_accounts[%d].notes exceeds %d bytes", i, MaxPartnerWholesaleNotesLen)
		}
		if len(strings.TrimSpace(w.RebateModel)) > MaxPartnerWholesaleRebateModelLen {
			return fmt.Errorf("partners.wholesale_accounts[%d].rebate_model exceeds %d bytes", i, MaxPartnerWholesaleRebateModelLen)
		}
		if w.RebateBps < 0 || w.RebateBps > MaxPartnerWholesaleRebateBps {
			return fmt.Errorf("partners.wholesale_accounts[%d].rebate_bps (%d) must be in [0, %d]", i, w.RebateBps, MaxPartnerWholesaleRebateBps)
		}
		if w.RebateMinMonthlyCredits < 0 {
			return fmt.Errorf("partners.wholesale_accounts[%d].rebate_min_monthly_credits (%d) must be >= 0", i, w.RebateMinMonthlyCredits)
		}
	}
	return nil
}

// PayableAfterDaysOrDefault returns PayableAfterDays, or 120 when unset.
func (c PartnersConfig) PayableAfterDaysOrDefault() int {
	if c.PayableAfterDays <= 0 {
		return 120
	}
	return c.PayableAfterDays
}

// ReconcileIntervalOrDefault returns ReconcileIntervalSeconds, or 900 when
// unset, never below 60.
func (c PartnersConfig) ReconcileIntervalOrDefault() int {
	switch {
	case c.ReconcileIntervalSeconds <= 0:
		return 900
	case c.ReconcileIntervalSeconds < 60:
		return 60
	}
	return c.ReconcileIntervalSeconds
}
