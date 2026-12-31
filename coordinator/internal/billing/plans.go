package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

const plansSchema = `
CREATE TABLE IF NOT EXISTS plan_subscriptions (
    account_id TEXT PRIMARY KEY,
    tier TEXT NOT NULL CHECK(tier IN ('starter','builder','pro','max')),
    price_credits INTEGER NOT NULL CHECK(price_credits > 0),
    wholesale_tier TEXT NOT NULL CHECK(wholesale_tier IN ('t1','t2')),
    daily_bonus_tokens INTEGER NOT NULL CHECK(daily_bonus_tokens >= 0),
    started_at_utc TEXT NOT NULL,
    expires_at_utc TEXT NOT NULL,
    auto_renew INTEGER NOT NULL DEFAULT 0 CHECK(auto_renew IN (0,1)),
    status TEXT NOT NULL CHECK(status IN ('active','canceled','expired')),
    updated_at_utc TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS plan_events (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    account_id TEXT NOT NULL,
    event_type TEXT NOT NULL CHECK(event_type IN ('subscribe','upgrade','renew','cancel')),
    tier TEXT NOT NULL,
    price_credits INTEGER NOT NULL CHECK(price_credits > 0),
    committed_credits INTEGER NOT NULL CHECK(committed_credits >= 0),
    created_at_utc TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_plan_events_account ON plan_events(account_id, id);
CREATE TRIGGER IF NOT EXISTS plan_events_no_update
BEFORE UPDATE ON plan_events BEGIN SELECT RAISE(ABORT, 'plan_events is append-only'); END;
CREATE TRIGGER IF NOT EXISTS plan_events_no_delete
BEFORE DELETE ON plan_events BEGIN SELECT RAISE(ABORT, 'plan_events is append-only'); END;

CREATE TABLE IF NOT EXISTS plan_committed_balances (
    account_id TEXT PRIMARY KEY,
    committed_credits INTEGER NOT NULL DEFAULT 0 CHECK(committed_credits >= 0)
);

CREATE TABLE IF NOT EXISTS plan_idempotency_keys (
    account_id TEXT NOT NULL,
    idempotency_key TEXT NOT NULL,
    tier TEXT NOT NULL CHECK(tier IN ('starter','builder','pro','max')),
    auto_renew INTEGER NOT NULL DEFAULT 0 CHECK(auto_renew IN (0,1)),
    created_at_utc TEXT NOT NULL,
    PRIMARY KEY(account_id, idempotency_key)
);
`

const (
	// PlanDuration is the 30-day validity window for each Malibu Plans activation.
	PlanDuration = 30 * 24 * time.Hour
	// PlanDurationDays is the integer day count exposed in the plan catalog.
	PlanDurationDays = 30
	// PlanRenewalWindow allows early same-tier renewal only within 7 days of expiry.
	PlanRenewalWindow = 7 * 24 * time.Hour
	// PlanMaxExpiryHorizon caps cumulative expiry extension at 60 days from now.
	PlanMaxExpiryHorizon = 60 * 24 * time.Hour

	maxPlanIdempotencyKeyLen = 128
)

var (
	ErrPlanInvalidInput        = errors.New("plans: invalid input")
	ErrPlanInvalidTier         = errors.New("plans: invalid tier")
	ErrPlanInsufficientDeposit = errors.New("plans: insufficient uncommitted deposit balance")
	ErrPlanNotFound            = errors.New("plans: no active plan subscription")
	ErrPlanAlreadyActive       = errors.New("plans: plan tier is already active")
	ErrPlanDowngradeNotAllowed = errors.New("plans: downgrade not allowed while a higher tier is active")
	ErrPlanIdempotencyConflict = errors.New("plans: idempotency key already used with different parameters")
)

func planTierRank(tier string) int {
	switch strings.ToLower(strings.TrimSpace(tier)) {
	case "starter":
		return 1
	case "builder":
		return 2
	case "pro":
		return 3
	case "max":
		return 4
	default:
		return 0
	}
}

// WholesaleModelRate describes the member wholesale per-1M-token rates for a model.
type WholesaleModelRate struct {
	Model                    string `json:"model"`
	PromptCreditsPerMtok     int64  `json:"prompt_credits_per_mtok"`
	CompletionCreditsPerMtok int64  `json:"completion_credits_per_mtok"`
}

// PlanSpec defines one Malibu Plans tier.
type PlanSpec struct {
	Tier             string               `json:"tier"`
	BillingMode      string               `json:"billing_mode"`
	PriceCredits     int64                `json:"price_credits"`
	WholesaleTier    string               `json:"wholesale_tier"`
	DailyBonusTokens int64                `json:"daily_bonus_tokens,omitempty"`
	Priority         bool                 `json:"priority,omitempty"`
	DirectSupport    bool                 `json:"direct_support,omitempty"`
	DurationDays     int                  `json:"duration_days"`
	WholesaleRates   []WholesaleModelRate `json:"wholesale_rates"`
}

// PlanSubscription represents an account's stored Malibu Plans subscription.
type PlanSubscription struct {
	AccountID        string `json:"account_id"`
	Tier             string `json:"tier"`
	PriceCredits     int64  `json:"price_credits"`
	WholesaleTier    string `json:"wholesale_tier"`
	DailyBonusTokens int64  `json:"daily_bonus_tokens,omitempty"`
	Priority         bool   `json:"priority,omitempty"`
	DirectSupport    bool   `json:"direct_support,omitempty"`
	StartedAtUTC     string `json:"started_at_utc"`
	ExpiresAtUTC     string `json:"expires_at_utc"`
	AutoRenew        bool   `json:"auto_renew"`
	Status           string `json:"status"`
	UpdatedAtUTC     string `json:"updated_at_utc"`
}

// PlanAccountSummary summarizes an account's active pass, wholesale rates, and
// uncommitted USDC deposit headroom.
type PlanAccountSummary struct {
	AccountID                 string               `json:"account_id"`
	Active                    bool                 `json:"active"`
	Subscription              *PlanSubscription    `json:"subscription,omitempty"`
	WholesaleRates            []WholesaleModelRate `json:"wholesale_rates,omitempty"`
	PaidCredits               int64                `json:"paid_credits"`
	AvailableCredits          int64                `json:"available_credits"`
	CommittedCredits          int64                `json:"committed_credits"`
	UncommittedDepositCredits int64                `json:"uncommitted_deposit_credits"`
	DailyBonusTokens          int64                `json:"daily_bonus_tokens,omitempty"`
	// Unlimited is the account's Unlimited Plan state, held apart
	// from the deposit plan above.
	Unlimited *UnlimitedStatus `json:"unlimited,omitempty"`
	// Pass is the account's Malibu Pass state (pass or pass_plus).
	Pass *PassStatus `json:"pass,omitempty"`
	// Member is the account's member tier (SPEC-005 §5.6.3), present only
	// while member_tiers is enabled.
	Member *MemberSummary `json:"member,omitempty"`
	// HasPaidHistory reports whether the account has any realized paid deposit
	// or non-grant paid plan/subscription record (permanent even after
	// spend-down or full refund; excludes promo credits, operator grants, and
	// unpaid/incomplete checkouts).
	HasPaidHistory *bool `json:"has_paid_history,omitempty"`
	// FreeAccess reports the account's current daily free-model tier and usage.
	FreeAccess *FreeAccessAccountSummary `json:"free_access,omitempty"`
}

// MemberSummary is the member tier an account holds and what it earns.
type MemberSummary struct {
	MemberStatus
	// DiscountBps is the active tier's discount (0 without a tier).
	DiscountBps int64 `json:"discount_bps"`
	// Models are the models the discount applies to.
	Models []string `json:"models"`
}

var wholesaleRatesT1 = []WholesaleModelRate{
	{
		Model:                    "deepseek/deepseek-v4.1-flash",
		PromptCreditsPerMtok:     16000,
		CompletionCreditsPerMtok: 110000,
	},
	{
		Model:                    "deepseek/deepseek-v4.1-flash-uncensored",
		PromptCreditsPerMtok:     135000,
		CompletionCreditsPerMtok: 510000,
	},
	{
		Model:                    "qwen-4-35b-a3b-uncensored",
		PromptCreditsPerMtok:     95000,
		CompletionCreditsPerMtok: 450000,
	},
}

var wholesaleRatesT2 = []WholesaleModelRate{
	{
		Model:                    "deepseek/deepseek-v4.1-flash",
		PromptCreditsPerMtok:     14000,
		CompletionCreditsPerMtok: 105000,
	},
	{
		Model:                    "deepseek/deepseek-v4.1-flash-uncensored",
		PromptCreditsPerMtok:     128000,
		CompletionCreditsPerMtok: 485000,
	},
	{
		Model:                    "qwen-4-35b-a3b-uncensored",
		PromptCreditsPerMtok:     82000,
		CompletionCreditsPerMtok: 280000,
	},
}

func cloneWholesaleRates(src []WholesaleModelRate) []WholesaleModelRate {
	out := make([]WholesaleModelRate, len(src))
	copy(out, src)
	return out
}

// WholesaleRatesForTier returns a copy of the wholesale rate card for "t1" or "t2".
func WholesaleRatesForTier(wholesaleTier string) []WholesaleModelRate {
	switch strings.ToLower(strings.TrimSpace(wholesaleTier)) {
	case "t1":
		return cloneWholesaleRates(wholesaleRatesT1)
	case "t2":
		return cloneWholesaleRates(wholesaleRatesT2)
	default:
		return nil
	}
}

// PlanCatalog returns the ordered catalog of Malibu Plans tiers.
// Only live-enforced entitlements are advertised (unwired flags remain zero/false).
func PlanCatalog() []PlanSpec {
	specs := []PlanSpec{
		{
			Tier:           "starter",
			PriceCredits:   9_000_000,
			WholesaleTier:  "t1",
			DurationDays:   PlanDurationDays,
			WholesaleRates: cloneWholesaleRates(wholesaleRatesT1),
		},
		{
			Tier:           "builder",
			PriceCredits:   19_000_000,
			WholesaleTier:  "t2",
			DurationDays:   PlanDurationDays,
			WholesaleRates: cloneWholesaleRates(wholesaleRatesT2),
		},
		{
			Tier:           "pro",
			PriceCredits:   49_000_000,
			WholesaleTier:  "t2",
			DurationDays:   PlanDurationDays,
			WholesaleRates: cloneWholesaleRates(wholesaleRatesT2),
		},
		{
			Tier:           "max",
			PriceCredits:   149_000_000,
			WholesaleTier:  "t2",
			DurationDays:   PlanDurationDays,
			WholesaleRates: cloneWholesaleRates(wholesaleRatesT2),
		},
	}
	for i := range specs {
		specs[i].BillingMode = DepositBillingMode
	}
	return specs
}

// PlanSpecByTier looks up a Malibu Plans tier specification by tier ID.
func PlanSpecByTier(tier string) (PlanSpec, bool) {
	key := strings.ToLower(strings.TrimSpace(tier))
	for _, spec := range PlanCatalog() {
		if spec.Tier == key {
			return spec, true
		}
	}
	return PlanSpec{}, false
}

func (s *Store) ensurePlanTables(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, plansSchema); err != nil {
		return fmt.Errorf("plans schema: %w", err)
	}
	exists, err := s.columnExists(ctx, "plan_idempotency_keys", "auto_renew")
	if err != nil {
		return fmt.Errorf("plans: check plan_idempotency_keys.auto_renew: %w", err)
	}
	if !exists {
		if _, err := s.db.ExecContext(ctx, `ALTER TABLE plan_idempotency_keys ADD COLUMN auto_renew INTEGER NOT NULL DEFAULT 1 CHECK(auto_renew IN (0,1))`); err != nil {
			return fmt.Errorf("plans: migrate plan_idempotency_keys.auto_renew: %w", err)
		}
	}
	return nil
}

func parsePlanTimestamp(raw string) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if ts, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return ts.UTC(), nil
	}
	ts, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return time.Time{}, err
	}
	return ts.UTC(), nil
}

func scanPlanSubscription(ctx context.Context, q allowanceDB, accountID string) (PlanSubscription, bool, error) {
	var sub PlanSubscription
	var autoRenewInt int
	err := q.QueryRowContext(ctx, `
SELECT account_id, tier, price_credits, wholesale_tier, daily_bonus_tokens,
       started_at_utc, expires_at_utc, auto_renew, status, updated_at_utc
  FROM plan_subscriptions
 WHERE account_id = ?`, accountID).Scan(
		&sub.AccountID,
		&sub.Tier,
		&sub.PriceCredits,
		&sub.WholesaleTier,
		&sub.DailyBonusTokens,
		&sub.StartedAtUTC,
		&sub.ExpiresAtUTC,
		&autoRenewInt,
		&sub.Status,
		&sub.UpdatedAtUTC,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return PlanSubscription{}, false, nil
	}
	if err != nil {
		return PlanSubscription{}, false, fmt.Errorf("plans: lookup subscription: %w", err)
	}
	sub.AutoRenew = autoRenewInt == 1
	if spec, ok := PlanSpecByTier(sub.Tier); ok {
		sub.Priority = spec.Priority
		sub.DirectSupport = spec.DirectSupport
	}
	return sub, true, nil
}

func isPlanActiveAt(sub PlanSubscription, now time.Time) bool {
	if sub.Status == "expired" {
		return false
	}
	expiresAt, err := parsePlanTimestamp(sub.ExpiresAtUTC)
	if err != nil {
		return false
	}
	return expiresAt.After(now.UTC())
}

func getActivePlan(ctx context.Context, q allowanceDB, accountID string, now time.Time) (PlanSubscription, bool, error) {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return PlanSubscription{}, false, nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	sub, found, err := scanPlanSubscription(ctx, q, accountID)
	if err != nil || !found {
		return PlanSubscription{}, false, err
	}
	if !isPlanActiveAt(sub, now) {
		return PlanSubscription{}, false, nil
	}
	return sub, true, nil
}

// GetActivePlan returns the account's currently active Malibu Plans subscription,
// checking that expires_at_utc is strictly after now.
func (s *Store) GetActivePlan(ctx context.Context, accountID string, now time.Time) (PlanSubscription, bool, error) {
	return getActivePlan(ctx, s.db, accountID, now)
}

func lookupWholesaleRateForModel(wholesaleTier, normalizedModel string) (WholesaleModelRate, bool) {
	rates := WholesaleRatesForTier(wholesaleTier)
	if len(rates) == 0 {
		return WholesaleModelRate{}, false
	}
	rawLower := strings.ToLower(strings.TrimSpace(normalizedModel))
	normKey := strings.ToLower(strings.TrimSpace(NormalizeModelKey(normalizedModel)))
	if rawLower == "" && normKey == "" {
		return WholesaleModelRate{}, false
	}
	for _, r := range rates {
		candidate := strings.ToLower(r.Model)
		candidateNorm := strings.ToLower(NormalizeModelKey(r.Model))
		if rawLower == candidate || (normKey != "" && (normKey == candidate || normKey == candidateNorm)) {
			return r, true
		}
	}
	return WholesaleModelRate{}, false
}

func wholesaleRateOverrideTx(ctx context.Context, q allowanceDB, accountID, normalizedModel string, now time.Time) (prompt, completion, cacheHit int64, ok bool, err error) {
	sub, active, err := getActivePlan(ctx, q, accountID, now)
	if err != nil || !active {
		return 0, 0, 0, false, err
	}
	rate, matched := lookupWholesaleRateForModel(sub.WholesaleTier, normalizedModel)
	if !matched {
		return 0, 0, 0, false, nil
	}
	return rate.PromptCreditsPerMtok, rate.CompletionCreditsPerMtok, 0, true, nil
}

// WholesaleRateOverride returns the member wholesale per-1M-token rates when the
// account holds an active Malibu Plans subscription and normalizedModel is
// covered by that tier's wholesale rate card.
func (s *Store) WholesaleRateOverride(ctx context.Context, accountID, normalizedModel string, now time.Time) (prompt, completion, cacheHit int64, ok bool) {
	prompt, completion, cacheHit, ok, err := wholesaleRateOverrideTx(ctx, s.db, accountID, normalizedModel, now)
	if err != nil {
		return 0, 0, 0, false
	}
	return prompt, completion, cacheHit, ok
}

// applyWholesaleRateOverride applies a Malibu Plans wholesale rate override to
// a base rate-card entry and multiplier, guaranteeing members never pay more
// than non-members on either prompt or completion legs (even if
// multiplierPPM < 1_000_000 or PAYG rates drop below wholesale). When applied,
// the returned entry carries already-scaled rates with multiplier 1_000_000.
func applyWholesaleRateOverride(base RateCardEntry, multiplierPPM int64, wsPrompt, wsCompletion, wsCacheHit int64) (RateCardEntry, int64, bool) {
	normalPrompt := scaleRateByMultiplierPPM(base.PromptCreditsPerMtok, multiplierPPM)
	normalCache := scaleRateByMultiplierPPM(base.EffectivePromptCacheHitCreditsPerMtok(), multiplierPPM)
	normalCompletion := scaleRateByMultiplierPPM(base.CompletionCreditsPerMtok, multiplierPPM)
	if wsPrompt >= normalPrompt && wsCompletion >= normalCompletion {
		return base, multiplierPPM, false
	}
	chosenPrompt := min(normalPrompt, wsPrompt)
	chosenCompletion := min(normalCompletion, wsCompletion)
	if chosenPrompt <= 0 || chosenCompletion <= 0 {
		return base, multiplierPPM, false
	}
	chosenCache := min(normalCache, chosenPrompt)
	if wsCacheHit > 0 {
		chosenCache = min(chosenCache, wsCacheHit)
	}
	out := RateCardEntry{
		PromptCreditsPerMtok:     chosenPrompt,
		CompletionCreditsPerMtok: chosenCompletion,
	}
	out.SetPromptCacheHitCreditsPerMtok(effectiveRoutedCacheRate(chosenPrompt, chosenCache))
	return out, globalMultiplierDenom, true
}

func eligiblePlanBalanceTx(ctx context.Context, q allowanceDB, accountID string) (PrepaidBalance, int64, int64, error) {
	bal, err := prepaidBalance(ctx, q, accountID)
	if err != nil {
		return PrepaidBalance{}, 0, 0, fmt.Errorf("plans: account balance lookup: %w", err)
	}
	committedCredits, consumed, err := committedPlanCreditsTx(ctx, q, accountID)
	if err != nil {
		return PrepaidBalance{}, 0, 0, err
	}
	// FIFO lifetime-deposit commitment + consumed fee rule:
	// - (paid_credits - committed_credits - fee_spent) ensures each deposited
	//   dollar can back at most one deposit-plan commitment or one consumed
	//   Unlimited fee (no double-counting one deposit across Builder + Unlimited).
	//   A fee restored to PAYG by a revocation is no longer consumed.
	// - min(..., USDCAvailable()) ensures the account also holds unspent, unheld
	//   funds (closing spend-first-subscribe-free) and passes Stripe blocks.
	uncommitted := max(bal.PaidCredits-consumed, 0)
	eligible := min(uncommitted, bal.USDCAvailable())
	return bal, committedCredits, eligible, nil
}

// committedPlanCreditsTx returns the deposits committed to deposit plans, and
// that sum plus the Unlimited fees paid from the balance and not restored.
func committedPlanCreditsTx(ctx context.Context, q allowanceDB, accountID string) (committed, consumed int64, err error) {
	var feeSpent int64
	if err := q.QueryRowContext(ctx, `
SELECT COALESCE((SELECT committed_credits FROM plan_committed_balances WHERE account_id = ?1), 0),
       MAX(
           COALESCE((SELECT SUM(price_credits) FROM plan_fee_charges WHERE account_id = ?1 AND funding = 'balance'), 0)
         - COALESCE((SELECT SUM(r.restore_credits) FROM plan_fee_revocations r
                      JOIN plan_fee_charges c ON c.id = r.charge_id
                     WHERE r.account_id = ?1 AND c.funding = 'balance'), 0),
           0
       )`,
		accountID).Scan(&committed, &feeSpent); err != nil {
		return 0, 0, fmt.Errorf("plans: committed balance lookup: %w", err)
	}
	return committed, committed + feeSpent, nil
}

// GetPlanAccountSummary returns the account's active pass status, wholesale rate
// table (when active), and uncommitted USDC deposit headroom.
func (s *Store) GetPlanAccountSummary(ctx context.Context, accountID string, now time.Time) (PlanAccountSummary, error) {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return PlanAccountSummary{}, ErrPlanInvalidInput
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return PlanAccountSummary{}, fmt.Errorf("plans: begin summary tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	bal, committedCredits, eligible, err := eligiblePlanBalanceTx(ctx, tx, accountID)
	if err != nil {
		return PlanAccountSummary{}, err
	}
	summary := PlanAccountSummary{
		AccountID:                 accountID,
		PaidCredits:               bal.PaidCredits,
		AvailableCredits:          bal.Available(),
		CommittedCredits:          committedCredits,
		UncommittedDepositCredits: eligible,
	}
	sub, active, err := getActivePlan(ctx, tx, accountID, now)
	if err != nil {
		return PlanAccountSummary{}, err
	}
	if active {
		subCopy := sub
		summary.Active = true
		summary.Subscription = &subCopy
		summary.WholesaleRates = WholesaleRatesForTier(sub.WholesaleTier)
		summary.DailyBonusTokens = sub.DailyBonusTokens
	}
	unlimited, err := unlimitedStatusTx(ctx, tx, s.unlimitedPlanConfig(), accountID, now)
	if err != nil {
		return PlanAccountSummary{}, err
	}
	summary.Unlimited = &unlimited
	passCfg := s.PassPlanConfig()
	if passStatus, pErr := passStatusTx(ctx, tx, passCfg, accountID, now); pErr != nil {
		return PlanAccountSummary{}, pErr
	} else if passStatus.Active || passCfg.SalesEnabled {
		summary.Pass = &passStatus
	}
	if policy := s.memberTiers(); policy != nil {
		deposits, err := memberDepositsTx(ctx, tx, accountID, now)
		if err != nil {
			return PlanAccountSummary{}, err
		}
		st := memberStatusAt(deposits, now)
		summary.Member = &MemberSummary{
			MemberStatus: st,
			DiscountBps:  policy.discountBps[st.Tier],
			Models:       append([]string(nil), policy.modelsList...),
		}
	}
	hasPaid, err := hasPaidHistoryTx(ctx, tx, accountID)
	if err != nil {
		return PlanAccountSummary{}, err
	}
	summary.HasPaidHistory = &hasPaid
	return summary, nil
}

// hasPaidHistoryTx reports whether accountID has any realized paid deposit or
// non-grant paid plan/subscription charge on record. Matches affiliate prior-
// funding rules plus legacy plan_subscriptions; excludes promo credits,
// operator grants, and unpaid/incomplete Unlimited checkout rows.
func hasPaidHistoryTx(ctx context.Context, q allowanceDB, accountID string) (bool, error) {
	var found int
	if err := q.QueryRowContext(ctx, `
SELECT EXISTS(SELECT 1 FROM prepaid_balances WHERE account_id = ?1 AND paid_credits > 0)
    OR EXISTS(SELECT 1 FROM plan_fee_charges WHERE account_id = ?1 AND funding IN ('balance', 'stripe_subscription'))
    OR EXISTS(SELECT 1 FROM prepaid_stripe_payments WHERE account_id = ?1)
    OR EXISTS(SELECT 1 FROM prepaid_payments WHERE account_id = ?1 AND status = 'credited')
    OR EXISTS(SELECT 1 FROM plan_subscriptions WHERE account_id = ?1)`, accountID).Scan(&found); err != nil {
		return false, fmt.Errorf("plans: check paid history: %w", err)
	}
	return found == 1, nil
}

// MemberTierCatalogEntry is one member tier as the public catalog shows it.
type MemberTierCatalogEntry struct {
	Tier              string `json:"tier"`
	MinDepositCredits int64  `json:"min_deposit_credits"`
	DiscountBps       int64  `json:"discount_bps"`
}

// MemberTiersCatalog is the public member-tier catalog.
type MemberTiersCatalog struct {
	WindowDays int                      `json:"window_days"`
	Tiers      []MemberTierCatalogEntry `json:"tiers"`
	Models     []string                 `json:"models"`
}

// MemberTiersCatalog returns the member-tier catalog, or nil while
// member_tiers is disabled.
func (s *Store) MemberTiersCatalog() *MemberTiersCatalog {
	policy := s.memberTiers()
	if policy == nil {
		return nil
	}
	out := &MemberTiersCatalog{
		WindowDays: int(MemberTierWindow / (24 * time.Hour)),
		Models:     append([]string(nil), policy.modelsList...),
	}
	for _, t := range memberTierThresholds {
		out.Tiers = append(out.Tiers, MemberTierCatalogEntry{
			Tier:              t.Tier,
			MinDepositCredits: t.MinDepositCredits,
			DiscountBps:       policy.discountBps[t.Tier],
		})
	}
	return out
}

// SubscribePlan activates, upgrades, or renews a 30-day Malibu Plans tier against
// real uncommitted deposited USDC credits in prepaid_balances.paid_credits.
// 100% of prepaid_balances.paid_credits remains spendable across all models;
// plan_committed_balances prevents reusing the same deposit for multiple passes.
func (s *Store) SubscribePlan(ctx context.Context, accountID, tierID string, autoRenew bool, now time.Time) (PlanSubscription, error) {
	return s.SubscribePlanWithIdempotency(ctx, accountID, tierID, autoRenew, "", now)
}

// SubscribePlanWithIdempotency activates, upgrades, or renews a 30-day
// Malibu Plans subscription with optional per-account idempotency key deduplication.
func (s *Store) SubscribePlanWithIdempotency(ctx context.Context, accountID, tierID string, autoRenew bool, idempotencyKey string, now time.Time) (PlanSubscription, error) {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return PlanSubscription{}, ErrPlanInvalidInput
	}
	idempotencyKey = strings.TrimSpace(idempotencyKey)
	if len(idempotencyKey) > maxPlanIdempotencyKeyLen {
		return PlanSubscription{}, ErrPlanInvalidInput
	}
	spec, ok := PlanSpecByTier(tierID)
	if !ok {
		return PlanSubscription{}, ErrPlanInvalidTier
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowUTC := now.UTC()
	startedAt := nowUTC.Format(time.RFC3339Nano)
	autoRenewInt := 0
	if autoRenew {
		autoRenewInt = 1
	}

	var out PlanSubscription
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if idempotencyKey != "" {
			var storedTier string
			var storedAutoRenew int
			err := conn.QueryRowContext(ctx, `
SELECT tier, auto_renew FROM plan_idempotency_keys WHERE account_id = ? AND idempotency_key = ?`,
				accountID, idempotencyKey).Scan(&storedTier, &storedAutoRenew)
			if err == nil {
				if storedTier != spec.Tier || (storedAutoRenew == 1) != autoRenew {
					return ErrPlanIdempotencyConflict
				}
				sub, found, scanErr := scanPlanSubscription(ctx, conn, accountID)
				if scanErr != nil {
					return scanErr
				}
				if found {
					out = sub
				}
				return nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("plans: idempotency lookup: %w", err)
			}
			var unlimitedSeen int
			if err := conn.QueryRowContext(ctx, `
SELECT EXISTS(SELECT 1 FROM plan_fee_charges WHERE account_id = ? AND idempotency_key = ?)`,
				accountID, idempotencyKey).Scan(&unlimitedSeen); err != nil {
				return fmt.Errorf("plans: cross-tier idempotency lookup: %w", err)
			}
			if unlimitedSeen == 1 {
				return ErrPlanIdempotencyConflict
			}
		}
		if err := subscriptionsAllowedQ(ctx, conn, accountID); err != nil {
			return err
		}

		eventType := "subscribe"
		expiresAtTime := nowUTC.Add(PlanDuration)
		existing, found, err := scanPlanSubscription(ctx, conn, accountID)
		if err != nil {
			return err
		}
		if found && isPlanActiveAt(existing, nowUTC) {
			newRank := planTierRank(spec.Tier)
			existingRank := planTierRank(existing.Tier)
			switch {
			case newRank < existingRank:
				return ErrPlanDowngradeNotAllowed
			case newRank == existingRank:
				existingExpiresAt, parseErr := parsePlanTimestamp(existing.ExpiresAtUTC)
				if parseErr == nil && existingExpiresAt.Sub(nowUTC) > PlanRenewalWindow {
					return ErrPlanAlreadyActive
				}
				eventType = "renew"
				if parseErr == nil && existingExpiresAt.After(nowUTC) {
					extended := existingExpiresAt.Add(PlanDuration)
					maxExpiry := nowUTC.Add(PlanMaxExpiryHorizon)
					if extended.After(maxExpiry) {
						extended = maxExpiry
					}
					expiresAtTime = extended
				}
			default:
				eventType = "upgrade"
			}
		}

		_, _, eligible, err := eligiblePlanBalanceTx(ctx, conn, accountID)
		if err != nil {
			return err
		}
		if eligible < spec.PriceCredits {
			return ErrPlanInsufficientDeposit
		}

		expiresAt := expiresAtTime.Format(time.RFC3339Nano)

		if _, err := conn.ExecContext(ctx, `
INSERT INTO plan_committed_balances (account_id, committed_credits)
VALUES (?, ?)
ON CONFLICT(account_id) DO UPDATE SET
    committed_credits = committed_credits + excluded.committed_credits`,
			accountID, spec.PriceCredits); err != nil {
			return fmt.Errorf("plans: commit balance: %w", err)
		}

		if _, err := conn.ExecContext(ctx, `
INSERT INTO plan_subscriptions (
    account_id, tier, price_credits, wholesale_tier, daily_bonus_tokens,
    started_at_utc, expires_at_utc, auto_renew, status, updated_at_utc
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'active', ?)
ON CONFLICT(account_id) DO UPDATE SET
    tier = excluded.tier,
    price_credits = excluded.price_credits,
    wholesale_tier = excluded.wholesale_tier,
    daily_bonus_tokens = excluded.daily_bonus_tokens,
    started_at_utc = excluded.started_at_utc,
    expires_at_utc = excluded.expires_at_utc,
    auto_renew = excluded.auto_renew,
    status = 'active',
    updated_at_utc = excluded.updated_at_utc`,
			accountID, spec.Tier, spec.PriceCredits, spec.WholesaleTier, spec.DailyBonusTokens,
			startedAt, expiresAt, autoRenewInt, startedAt); err != nil {
			return fmt.Errorf("plans: upsert subscription: %w", err)
		}

		if _, err := conn.ExecContext(ctx, `
INSERT INTO plan_events (account_id, event_type, tier, price_credits, committed_credits, created_at_utc)
VALUES (?, ?, ?, ?, ?, ?)`,
			accountID, eventType, spec.Tier, spec.PriceCredits, spec.PriceCredits, startedAt); err != nil {
			return fmt.Errorf("plans: insert event: %w", err)
		}

		if idempotencyKey != "" {
			if _, err := conn.ExecContext(ctx, `
INSERT INTO plan_idempotency_keys (account_id, idempotency_key, tier, auto_renew, created_at_utc)
VALUES (?, ?, ?, ?, ?)`,
				accountID, idempotencyKey, spec.Tier, autoRenewInt, startedAt); err != nil {
				return fmt.Errorf("plans: insert idempotency key: %w", err)
			}
		}

		out = PlanSubscription{
			AccountID:        accountID,
			Tier:             spec.Tier,
			PriceCredits:     spec.PriceCredits,
			WholesaleTier:    spec.WholesaleTier,
			DailyBonusTokens: spec.DailyBonusTokens,
			Priority:         spec.Priority,
			DirectSupport:    spec.DirectSupport,
			StartedAtUTC:     startedAt,
			ExpiresAtUTC:     expiresAt,
			AutoRenew:        autoRenew,
			Status:           "active",
			UpdatedAtUTC:     startedAt,
		}
		return nil
	})
	if err != nil {
		return PlanSubscription{}, err
	}
	return out, nil
}

// CancelPlanAutoRenew disables auto-renewal for an active Malibu Plans subscription while
// preserving expires_at_utc so the member keeps access through the paid period.
func (s *Store) CancelPlanAutoRenew(ctx context.Context, accountID string, now time.Time) (PlanSubscription, error) {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return PlanSubscription{}, ErrPlanInvalidInput
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowUTC := now.UTC()
	stamp := nowUTC.Format(time.RFC3339Nano)

	var out PlanSubscription
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		sub, found, err := scanPlanSubscription(ctx, conn, accountID)
		if err != nil {
			return err
		}
		if !found || !isPlanActiveAt(sub, nowUTC) {
			return ErrPlanNotFound
		}
		if !sub.AutoRenew {
			out = sub
			return nil
		}
		if _, err := conn.ExecContext(ctx, `
UPDATE plan_subscriptions
   SET auto_renew = 0,
       updated_at_utc = ?
 WHERE account_id = ?`, stamp, accountID); err != nil {
			return fmt.Errorf("plans: cancel auto renew: %w", err)
		}
		if _, err := conn.ExecContext(ctx, `
INSERT INTO plan_events (account_id, event_type, tier, price_credits, committed_credits, created_at_utc)
VALUES (?, 'cancel', ?, ?, 0, ?)`,
			accountID, sub.Tier, sub.PriceCredits, stamp); err != nil {
			return fmt.Errorf("plans: insert cancel event: %w", err)
		}
		sub.AutoRenew = false
		sub.UpdatedAtUTC = stamp
		out = sub
		return nil
	})
	if err != nil {
		return PlanSubscription{}, err
	}
	return out, nil
}
