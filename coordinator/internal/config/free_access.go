package config

import (
	"fmt"
	"strings"
)

// FreeAccessConfig governs the free routed model perk (free_access.*): one
// or more model ids served at no charge to entitled accounts, with daily
// request limits per account, per tier, per model, and optionally globally.
//
// When Models is empty, legacy single-model fields (Model,
// PerAccountDailyRequests, GlobalDailyRequests) apply unchanged for backwards
// compatibility: accounts holding an active paid subscription (a Malibu Plans
// tier or the Unlimited Plan) share one free model with the configured daily
// limits.
//
// When Models is non-empty, each model declares a minimum tier (test_drive,
// entry_paid, or pro_plus) and its own per-model global daily cap, while Tiers
// defines the per-account and global daily limits for each tier.
//
// It is reloaded on SIGHUP, so enabled: false or removing a model followed by
// SIGHUP turns it off without a restart: every free admit for it is then
// refused and the gateway answers 429 pointing at the paid model.
type FreeAccessConfig struct {
	// Enabled admits free requests. Default false.
	Enabled bool `yaml:"enabled"`
	// Model is the legacy exact public model id of the free perk, as the
	// gateway sends it on admit (default: deepseek-v4.1-flash-1214-free).
	Model string `yaml:"model"`
	// PerAccountDailyRequests is each account's free request limit per UTC
	// day in legacy single-model mode. A request that ends with no tokens
	// served does not count.
	PerAccountDailyRequests int64 `yaml:"per_account_daily_requests"`
	// GlobalDailyRequests caps free requests across all accounts per UTC day
	// (in multi-model mode, 0 falls back to DefaultFreeAccessGlobalDaily so an
	// omitted field never removes the cross-model safety cap).
	GlobalDailyRequests int64 `yaml:"global_daily_requests"`
	// Models configures multi-model tiered free access. When non-empty, it
	// supersedes the legacy single Model field.
	Models []FreeAccessModelConfig `yaml:"models,omitempty"`
	// Tiers configures daily caps and deposit thresholds for multi-model mode.
	Tiers FreeAccessTiersConfig `yaml:"tiers,omitempty"`
}

// Free access entitlement tiers, ordered from lowest to highest.
const (
	FreeAccessTierTestDrive = "test_drive"
	FreeAccessTierEntryPaid = "entry_paid"
	FreeAccessTierProPlus   = "pro_plus"
)

// FreeAccessTierConfig bounds daily free requests for one entitlement tier.
type FreeAccessTierConfig struct {
	PerAccountDailyRequests int64 `yaml:"per_account_daily_requests"`
	GlobalDailyRequests     int64 `yaml:"global_daily_requests"`
}

// FreeAccessTiersConfig holds per-tier daily limits and eligibility thresholds.
// Zero values use defaults (0 means "use default", not "disabled").
type FreeAccessTiersConfig struct {
	TestDrive                  FreeAccessTierConfig `yaml:"test_drive"`
	EntryPaid                  FreeAccessTierConfig `yaml:"entry_paid"`
	ProPlus                    FreeAccessTierConfig `yaml:"pro_plus"`
	EntryPaidMinDepositCredits int64                `yaml:"entry_paid_min_deposit_credits"`
}

// FreeAccessModelConfig configures one free model in multi-model mode.
type FreeAccessModelConfig struct {
	// Model is the lowercase public model id, ending in "-free" (<= 128 chars).
	Model string `yaml:"model"`
	// PaidModel is the optional paid alternative slug for this free model.
	PaidModel string `yaml:"paid_model,omitempty"`
	// MinTier is the minimum tier required: test_drive, entry_paid, or
	// pro_plus (defaults to entry_paid when empty).
	MinTier string `yaml:"min_tier"`
	// GlobalDailyRequests caps daily free requests for this model per UTC day.
	GlobalDailyRequests int64 `yaml:"global_daily_requests"`
}

// Free access defaults.
const (
	DefaultFreeAccessModel           = "deepseek-v4.1-flash-1214-free"
	DefaultFreeAccessPerAccountDaily = 200
	DefaultFreeAccessGlobalDaily     = 90_000

	DefaultFreeAccessTestDrivePerAccountDaily   = 25
	DefaultFreeAccessTestDriveGlobalDaily       = 5_000
	DefaultFreeAccessEntryPaidPerAccountDaily   = 100
	DefaultFreeAccessEntryPaidGlobalDaily       = 15_000
	DefaultFreeAccessProPlusPerAccountDaily     = 250
	DefaultFreeAccessProPlusGlobalDaily         = 25_000
	DefaultFreeAccessEntryPaidMinDepositCredits = 5_000_000 // $5.00 in 1e-6 USDC credits

	maxFreeAccessDailyRequests       = 10_000_000
	maxFreeAccessEntryPaidMinDeposit = 1_000_000_000_000 // $1,000,000 in 1e-6 USDC credits
)

// FreeAccessTierRank returns the ordinal rank of a free access tier
// (test_drive=1, entry_paid=2, pro_plus=3; 0 for unknown).
func FreeAccessTierRank(tier string) int {
	switch strings.ToLower(strings.TrimSpace(tier)) {
	case FreeAccessTierTestDrive:
		return 1
	case FreeAccessTierEntryPaid:
		return 2
	case FreeAccessTierProPlus:
		return 3
	default:
		return 0
	}
}

// DefaultFreeAccessConfig returns the default (disabled) free access config.
func DefaultFreeAccessConfig() FreeAccessConfig {
	return FreeAccessConfig{
		Enabled:                 false,
		Model:                   DefaultFreeAccessModel,
		PerAccountDailyRequests: DefaultFreeAccessPerAccountDaily,
		GlobalDailyRequests:     DefaultFreeAccessGlobalDaily,
	}
}

// EffectiveGlobalDailyRequests returns GlobalDailyRequests, falling back to
// DefaultFreeAccessGlobalDaily when zero so an omitted field never disables
// the cross-model daily cap.
func (f FreeAccessConfig) EffectiveGlobalDailyRequests() int64 {
	if f.GlobalDailyRequests <= 0 {
		return DefaultFreeAccessGlobalDaily
	}
	return f.GlobalDailyRequests
}

// EffectiveTiers returns Tiers with defaults filled in for any zero field.
func (f FreeAccessConfig) EffectiveTiers() FreeAccessTiersConfig {
	t := f.Tiers
	if t.TestDrive.PerAccountDailyRequests == 0 {
		t.TestDrive.PerAccountDailyRequests = DefaultFreeAccessTestDrivePerAccountDaily
	}
	if t.TestDrive.GlobalDailyRequests == 0 {
		t.TestDrive.GlobalDailyRequests = DefaultFreeAccessTestDriveGlobalDaily
	}
	if t.EntryPaid.PerAccountDailyRequests == 0 {
		t.EntryPaid.PerAccountDailyRequests = DefaultFreeAccessEntryPaidPerAccountDaily
	}
	if t.EntryPaid.GlobalDailyRequests == 0 {
		t.EntryPaid.GlobalDailyRequests = DefaultFreeAccessEntryPaidGlobalDaily
	}
	if t.ProPlus.PerAccountDailyRequests == 0 {
		t.ProPlus.PerAccountDailyRequests = DefaultFreeAccessProPlusPerAccountDaily
	}
	if t.ProPlus.GlobalDailyRequests == 0 {
		t.ProPlus.GlobalDailyRequests = DefaultFreeAccessProPlusGlobalDaily
	}
	if t.EntryPaidMinDepositCredits == 0 {
		t.EntryPaidMinDepositCredits = DefaultFreeAccessEntryPaidMinDepositCredits
	}
	return t
}

// TierConfig returns the effective daily limits for tier.
func (t FreeAccessTiersConfig) TierConfig(tier string) (FreeAccessTierConfig, bool) {
	switch strings.ToLower(strings.TrimSpace(tier)) {
	case FreeAccessTierTestDrive:
		return t.TestDrive, true
	case FreeAccessTierEntryPaid:
		return t.EntryPaid, true
	case FreeAccessTierProPlus:
		return t.ProPlus, true
	default:
		return FreeAccessTierConfig{}, false
	}
}

func normalizeFreeAccessModelID(model string) string {
	return strings.TrimPrefix(strings.ToLower(strings.TrimSpace(model)), "malibu/")
}

// EffectiveModels returns the normalized list of configured free models.
// When Models is non-empty, it is returned normalized. Otherwise a non-empty
// legacy Model is mapped to a 1-element slice with min_tier entry_paid.
func (f FreeAccessConfig) EffectiveModels() []FreeAccessModelConfig {
	if len(f.Models) > 0 {
		out := make([]FreeAccessModelConfig, 0, len(f.Models))
		for _, m := range f.Models {
			minTier := strings.ToLower(strings.TrimSpace(m.MinTier))
			if minTier == "" {
				minTier = FreeAccessTierEntryPaid
			}
			out = append(out, FreeAccessModelConfig{
				Model:               normalizeFreeAccessModelID(m.Model),
				PaidModel:           strings.ToLower(strings.TrimSpace(m.PaidModel)),
				MinTier:             minTier,
				GlobalDailyRequests: m.GlobalDailyRequests,
			})
		}
		return out
	}
	if model := normalizeFreeAccessModelID(f.Model); model != "" {
		return []FreeAccessModelConfig{{
			Model:               model,
			MinTier:             FreeAccessTierEntryPaid,
			GlobalDailyRequests: f.GlobalDailyRequests,
		}}
	}
	return nil
}

// LookupModel looks up model (stripping one optional "malibu/" prefix,
// case-insensitive) against EffectiveModels.
func (f FreeAccessConfig) LookupModel(model string) (FreeAccessModelConfig, bool) {
	want := normalizeFreeAccessModelID(model)
	if want == "" {
		return FreeAccessModelConfig{}, false
	}
	for _, m := range f.EffectiveModels() {
		if m.Model == want {
			return m, true
		}
	}
	return FreeAccessModelConfig{}, false
}

func validateFreeAccessModelID(field, raw string, requireSuffix, requireNonEmpty bool) error {
	model := strings.TrimSpace(raw)
	if requireNonEmpty && model == "" {
		return fmt.Errorf("%s is required when free_access.enabled is true", field)
	}
	if model == "" {
		return nil
	}
	if len(model) > 128 {
		return fmt.Errorf("%s must be at most 128 characters", field)
	}
	for i := 0; i < len(model); i++ {
		ch := model[i]
		if !((ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == '-' || ch == '.' || ch == '_') {
			return fmt.Errorf("%s must be a lowercase public model id; invalid character %q", field, ch)
		}
	}
	if requireSuffix && !strings.HasSuffix(model, "-free") {
		return fmt.Errorf("%s must end in -free", field)
	}
	return nil
}

func validateFreeAccessTierConfig(field string, tc FreeAccessTierConfig) error {
	if tc.PerAccountDailyRequests < 0 || tc.PerAccountDailyRequests > maxFreeAccessDailyRequests {
		return fmt.Errorf("%s.per_account_daily_requests must be in [0, %d]", field, maxFreeAccessDailyRequests)
	}
	if tc.GlobalDailyRequests < 0 || tc.GlobalDailyRequests > maxFreeAccessDailyRequests {
		return fmt.Errorf("%s.global_daily_requests must be in [0, %d]", field, maxFreeAccessDailyRequests)
	}
	return nil
}

func (c Config) validateFreeAccess() error {
	f := c.FreeAccess
	if f.PerAccountDailyRequests < 0 || f.PerAccountDailyRequests > maxFreeAccessDailyRequests {
		return fmt.Errorf("free_access.per_account_daily_requests must be in [0, %d]", maxFreeAccessDailyRequests)
	}
	if f.GlobalDailyRequests < 0 || f.GlobalDailyRequests > maxFreeAccessDailyRequests {
		return fmt.Errorf("free_access.global_daily_requests must be in [0, %d]", maxFreeAccessDailyRequests)
	}
	if err := validateFreeAccessTierConfig("free_access.tiers.test_drive", f.Tiers.TestDrive); err != nil {
		return err
	}
	if err := validateFreeAccessTierConfig("free_access.tiers.entry_paid", f.Tiers.EntryPaid); err != nil {
		return err
	}
	if err := validateFreeAccessTierConfig("free_access.tiers.pro_plus", f.Tiers.ProPlus); err != nil {
		return err
	}
	if f.Tiers.EntryPaidMinDepositCredits < 0 || f.Tiers.EntryPaidMinDepositCredits > maxFreeAccessEntryPaidMinDeposit {
		return fmt.Errorf("free_access.tiers.entry_paid_min_deposit_credits must be in [0, %d]", maxFreeAccessEntryPaidMinDeposit)
	}

	if len(f.Models) > 0 {
		seen := make(map[string]struct{}, len(f.Models))
		for i, m := range f.Models {
			field := fmt.Sprintf("free_access.models[%d]", i)
			if err := validateFreeAccessModelID(field+".model", m.Model, true, true); err != nil {
				return err
			}
			key := normalizeFreeAccessModelID(m.Model)
			if _, dup := seen[key]; dup {
				return fmt.Errorf("%s.model duplicates %q", field, key)
			}
			seen[key] = struct{}{}
			minTier := strings.ToLower(strings.TrimSpace(m.MinTier))
			if minTier == "" {
				minTier = FreeAccessTierEntryPaid
			}
			if FreeAccessTierRank(minTier) == 0 {
				return fmt.Errorf("%s.min_tier must be one of %q, %q, %q", field, FreeAccessTierTestDrive, FreeAccessTierEntryPaid, FreeAccessTierProPlus)
			}
			if m.GlobalDailyRequests < 0 || m.GlobalDailyRequests > maxFreeAccessDailyRequests {
				return fmt.Errorf("%s.global_daily_requests must be in [0, %d]", field, maxFreeAccessDailyRequests)
			}
			if f.Enabled && m.GlobalDailyRequests == 0 {
				return fmt.Errorf("%s.global_daily_requests must be positive when free_access.enabled is true", field)
			}
			if strings.TrimSpace(m.PaidModel) != "" {
				paid := strings.TrimSpace(m.PaidModel)
				if len(paid) > 128 {
					return fmt.Errorf("%s.paid_model must be at most 128 characters", field)
				}
				for j := 0; j < len(paid); j++ {
					ch := paid[j]
					if !((ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == '-' || ch == '.' || ch == '_' || ch == '/') {
						return fmt.Errorf("%s.paid_model must be a lowercase public model id; invalid character %q", field, ch)
					}
				}
				if strings.HasSuffix(normalizeFreeAccessModelID(paid), "-free") {
					return fmt.Errorf("%s.paid_model must not end in -free", field)
				}
			}
		}
		if f.Enabled && len(c.Rewards.RateCard) > 0 {
			if err := validateFreeAccessRateCard(f, c.Rewards.RateCard, c.Billing.RoutedRateCard); err != nil {
				return err
			}
		}
		return nil
	}

	if err := validateFreeAccessModelID("free_access.model", f.Model, f.Enabled, f.Enabled); err != nil {
		return err
	}
	if f.Enabled && (f.PerAccountDailyRequests == 0 || f.GlobalDailyRequests == 0) {
		return fmt.Errorf("free_access daily limits must be positive when free_access.enabled is true")
	}
	if f.Enabled && len(c.Rewards.RateCard) > 0 {
		if err := validateFreeAccessRateCard(f, c.Rewards.RateCard, c.Billing.RoutedRateCard); err != nil {
			return err
		}
	}
	return nil
}

// validateFreeAccessRateCard verifies every effective free model resolves to a
// positive non-default rate-card row (via model, paid_model, or stripped -free
// base) without importing billing (avoiding a config -> billing import cycle).
func validateFreeAccessRateCard(f FreeAccessConfig, rateCard map[string]RateCardEntry, routedCard RoutedRateCard) error {
	exact := make(map[string]struct{}, len(rateCard)+len(routedCard))
	bare := make(map[string]struct{}, len(rateCard)+len(routedCard))
	addKey := func(raw string, prompt, completion int64) {
		if raw == "default" || prompt <= 0 || completion <= 0 {
			return
		}
		norm := normalizeFreeAccessModelID(raw)
		if norm == "" || norm == "default" {
			return
		}
		exact[norm] = struct{}{}
		if _, after, ok := strings.Cut(norm, "/"); ok && after != "" && after != "default" {
			bare[after] = struct{}{}
		}
	}
	for k, e := range rateCard {
		addKey(k, e.PromptCreditsPerMtok, e.CompletionCreditsPerMtok)
	}
	for k, e := range routedCard {
		addKey(k, e.PromptCreditsPerMtok, e.CompletionCreditsPerMtok)
	}
	hasRow := func(candidate string) bool {
		norm := normalizeFreeAccessModelID(candidate)
		if norm == "" || norm == "default" {
			return false
		}
		if _, ok := exact[norm]; ok {
			return true
		}
		if !strings.Contains(norm, "/") {
			_, ok := bare[norm]
			return ok
		}
		return false
	}
	for _, m := range f.EffectiveModels() {
		stripped := strings.TrimSuffix(normalizeFreeAccessModelID(m.Model), "-free")
		if hasRow(m.Model) || hasRow(m.PaidModel) || hasRow(stripped) {
			continue
		}
		return fmt.Errorf("free_access model %q has no positive non-default rate-card row", m.Model)
	}
	return nil
}
