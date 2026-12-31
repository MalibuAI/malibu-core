package config

import (
	"fmt"
	"net/url"
	"strings"
	"time"
)

// AffiliateConfig governs the lifetime Base USDC referral & affiliate program
// (#2710). All credit amounts are in micro-USD (1 USDC = 1_000_000 credits).
type AffiliateConfig struct {
	Enabled                        bool             `yaml:"enabled"`
	PublicBaseURL                  string           `yaml:"public_base_url"`
	StarterFleetBps                int64            `yaml:"starter_fleet_bps"`
	StarterRoutedBps               int64            `yaml:"starter_routed_bps"`
	PartnerFleetBps                int64            `yaml:"partner_fleet_bps"`
	PartnerRoutedBps               int64            `yaml:"partner_routed_bps"`
	MaxNetMarginShareBps           int64            `yaml:"max_net_margin_share_bps"`
	DefaultRoutedMarginBps         int64            `yaml:"default_routed_margin_bps"`
	RoutedMarginBpsByModel         map[string]int64 `yaml:"routed_margin_bps_by_model"`
	SettlementHoldDays             int              `yaml:"settlement_hold_days"`
	PartnerMinPayingReferrals      int              `yaml:"partner_min_paying_referrals"`
	PartnerMinReferralSpendCredits int64            `yaml:"partner_min_referral_spend_credits"`
	MinWithdrawalCredits           int64            `yaml:"min_withdrawal_credits"`
	FirstDepositBonusBps           int64            `yaml:"first_deposit_bonus_bps"`
	FirstDepositBonusCap           int64            `yaml:"first_deposit_bonus_cap_credits"`
	CreditConversionBonusBps       int64            `yaml:"credit_conversion_bonus_bps"`
	// NewTermsSinceUTC turns on the limited-term program for accounts referred at
	// or after it; empty (default) keeps every referral on the lifetime terms.
	// Payg rates replace the tier rates for those accounts. UnlimitedBps pays on
	// Unlimited fees. CardHoldDays holds card-funded and Unlimited commission.
	PaygCryptoBps    int64  `yaml:"payg_crypto_bps"`
	PaygCardBps      int64  `yaml:"payg_card_bps"`
	UnlimitedBps     int64  `yaml:"unlimited_bps"`
	NewTermsMonths   int    `yaml:"new_terms_months"`
	CardHoldDays     int    `yaml:"card_hold_days"`
	NewTermsSinceUTC string `yaml:"new_terms_since_utc"`
	// Buyer gifts for those accounts: a fixed credit on the first paid Unlimited
	// fee, and a share of a first top-up by card (first_deposit_bonus_bps covers
	// crypto). Both share first_deposit_bonus_cap_credits.
	BuyerUnlimitedGiftCredits int64 `yaml:"buyer_unlimited_gift_credits"`
	BuyerCardTopupBps         int64 `yaml:"buyer_card_topup_bps"`
	BuyerGiftWindowDays       int   `yaml:"buyer_gift_window_days"`
	// MinPayoutCredits is the smallest monthly payout once these terms start.
	MinPayoutCredits int64 `yaml:"min_payout_credits"`
}

// DefaultAffiliateConfig returns the margin-safe defaults for SPEC-053.
func DefaultAffiliateConfig() AffiliateConfig {
	return AffiliateConfig{
		Enabled:                        true,
		PublicBaseURL:                  "https://malibu.tech",
		StarterFleetBps:                1000, // 10%
		StarterRoutedBps:               500,  // 5%
		PartnerFleetBps:                2000, // 20%
		PartnerRoutedBps:               1000, // 10%
		MaxNetMarginShareBps:           5000, // capped <= 50% of net operator margin
		DefaultRoutedMarginBps:         2000, // conservative default margin estimate for routed models
		RoutedMarginBpsByModel:         map[string]int64{},
		SettlementHoldDays:             7,
		PartnerMinPayingReferrals:      5,
		PartnerMinReferralSpendCredits: 10_000_000, // $10.00 paid USDC per qualifying referral
		MinWithdrawalCredits:           10_000_000, // $10.00 Base USDC
		FirstDepositBonusBps:           1000,       // +10%
		FirstDepositBonusCap:           20_000_000, // $20.00 max bonus
		CreditConversionBonusBps:       1000,       // +10% bonus when converting to Malibu credit
		BuyerGiftWindowDays:            30,
		MinPayoutCredits:               50_000_000, // $50.00 Base USDC
		NewTermsMonths:                 12,
		CardHoldDays:                   30,
	}
}

// WithDefaults fills omitted structural fields while preserving explicit zero
// rates, margins, and bonus caps configured by the operator.
func (a AffiliateConfig) WithDefaults() AffiliateConfig {
	def := DefaultAffiliateConfig()
	if strings.TrimSpace(a.PublicBaseURL) == "" {
		a.PublicBaseURL = def.PublicBaseURL
	}
	if a.RoutedMarginBpsByModel == nil {
		a.RoutedMarginBpsByModel = map[string]int64{}
	}
	if a.SettlementHoldDays == 0 {
		a.SettlementHoldDays = def.SettlementHoldDays
	}
	if a.PartnerMinPayingReferrals == 0 {
		a.PartnerMinPayingReferrals = def.PartnerMinPayingReferrals
	}
	if a.PartnerMinReferralSpendCredits == 0 {
		a.PartnerMinReferralSpendCredits = def.PartnerMinReferralSpendCredits
	}
	if a.MinWithdrawalCredits == 0 {
		a.MinWithdrawalCredits = def.MinWithdrawalCredits
	}
	if a.NewTermsMonths == 0 {
		a.NewTermsMonths = def.NewTermsMonths
	}
	if a.CardHoldDays == 0 {
		a.CardHoldDays = def.CardHoldDays
	}
	if a.MinPayoutCredits == 0 {
		a.MinPayoutCredits = def.MinPayoutCredits
	}
	if a.BuyerGiftWindowDays == 0 {
		a.BuyerGiftWindowDays = def.BuyerGiftWindowDays
	}
	return a
}

func (c Config) validateAffiliate() error {
	a := c.Affiliate
	if !a.Enabled {
		return nil
	}
	if u, err := url.Parse(strings.TrimSpace(a.PublicBaseURL)); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return fmt.Errorf("affiliate.public_base_url must be a valid http(s) URL")
	}
	for name, bps := range map[string]int64{
		"starter_fleet_bps":           a.StarterFleetBps,
		"starter_routed_bps":          a.StarterRoutedBps,
		"partner_fleet_bps":           a.PartnerFleetBps,
		"partner_routed_bps":          a.PartnerRoutedBps,
		"default_routed_margin_bps":   a.DefaultRoutedMarginBps,
		"first_deposit_bonus_bps":     a.FirstDepositBonusBps,
		"credit_conversion_bonus_bps": a.CreditConversionBonusBps,
	} {
		if bps < 0 || bps > 10000 {
			return fmt.Errorf("affiliate.%s must be in [0, 10000]", name)
		}
	}
	if a.MaxNetMarginShareBps < 0 || a.MaxNetMarginShareBps > 5000 {
		return fmt.Errorf("affiliate.max_net_margin_share_bps must be in [0, 5000]")
	}
	for model, bps := range a.RoutedMarginBpsByModel {
		if strings.TrimSpace(model) == "" || bps < 0 || bps > 10000 {
			return fmt.Errorf("affiliate.routed_margin_bps_by_model[%q] must have non-empty key and bps in [0, 10000]", model)
		}
	}
	if a.SettlementHoldDays < 1 || a.SettlementHoldDays > 90 {
		return fmt.Errorf("affiliate.settlement_hold_days must be in [1, 90]")
	}
	if a.PartnerMinPayingReferrals < 1 || a.PartnerMinPayingReferrals > 1000 {
		return fmt.Errorf("affiliate.partner_min_paying_referrals must be in [1, 1000]")
	}
	if a.MinWithdrawalCredits <= 0 || a.FirstDepositBonusCap < 0 {
		return fmt.Errorf("affiliate withdrawal minimum must be > 0 and bonus cap >= 0")
	}
	for name, bps := range map[string]int64{
		"payg_crypto_bps":      a.PaygCryptoBps,
		"payg_card_bps":        a.PaygCardBps,
		"unlimited_bps":        a.UnlimitedBps,
		"buyer_card_topup_bps": a.BuyerCardTopupBps,
	} {
		if bps < 0 || bps > 5000 {
			return fmt.Errorf("affiliate.%s must be in [0, 5000]", name)
		}
	}
	if a.MinPayoutCredits < 0 {
		return fmt.Errorf("affiliate.min_payout_credits must be > 0")
	}
	if a.BuyerUnlimitedGiftCredits < 0 || a.BuyerUnlimitedGiftCredits > a.FirstDepositBonusCap {
		return fmt.Errorf("affiliate.buyer_unlimited_gift_credits must be in [0, first_deposit_bonus_cap_credits]")
	}
	since := strings.TrimSpace(a.NewTermsSinceUTC)
	if since == "" {
		if a.PaygCryptoBps > 0 || a.PaygCardBps > 0 || a.UnlimitedBps > 0 || a.BuyerCardTopupBps > 0 || a.BuyerUnlimitedGiftCredits > 0 {
			return fmt.Errorf("affiliate.new_terms_since_utc must be set with the limited-term rates and buyer gifts")
		}
		return nil
	}
	if _, err := time.Parse(time.RFC3339, since); err != nil {
		return fmt.Errorf("affiliate.new_terms_since_utc must be RFC3339")
	}
	if a.PaygCryptoBps == 0 {
		return fmt.Errorf("affiliate.payg_crypto_bps must be > 0 when new_terms_since_utc is set")
	}
	if t := a.WithDefaults(); t.NewTermsMonths < 1 || t.NewTermsMonths > 36 || t.CardHoldDays < 1 || t.CardHoldDays > 90 || t.BuyerGiftWindowDays < 1 || t.BuyerGiftWindowDays > 365 {
		return fmt.Errorf("affiliate.new_terms_months must be in [1, 36], card_hold_days in [1, 90] and buyer_gift_window_days in [1, 365]")
	}
	return nil
}
