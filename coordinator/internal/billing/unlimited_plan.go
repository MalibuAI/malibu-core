package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

// Unlimited Plan: a flat monthly fee per seat (1 or 2 agents; 2 concurrent
// request slots per seat) for unmetered use of one routed model. Every limit
// scales with the seat count. Unlike the deposit plans in plans.go, the fee is consumed: it is
// recorded in the append-only plan_fee_charges ledger. Balance-funded rows are
// counted as spent in prepaidBalance, so the same credits can never also pay
// for other models. Rows with funding stripe_subscription grant the same
// entitlement but are excluded from prepaid balance and crypto headroom.
//
// plan_fee_charges is the source of truth for entitlement. Each row is one
// paid 30-day period [period_start_ms, period_end_ms); an account is entitled
// while some row covers now, with the row's agents count. unlimited_usage
// holds per-period fair-use counters fed by routed closes of holds admitted
// under the plan; unlimited_pace holds the slow-lane pacing clock.
const unlimitedPlanSchema = `
CREATE TABLE IF NOT EXISTS plan_fee_charges (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    account_id TEXT NOT NULL,
    tier TEXT NOT NULL CHECK(tier = 'unlimited'),
    event_type TEXT NOT NULL CHECK(event_type IN ('subscribe','renew')),
    model TEXT NOT NULL,
    price_credits INTEGER NOT NULL CHECK(price_credits > 0),
    agents INTEGER NOT NULL DEFAULT 1 CHECK(agents IN (1,2)),
    funding TEXT NOT NULL DEFAULT 'balance' CHECK(funding IN ('balance','stripe_subscription')),
    period_start_ms INTEGER NOT NULL CHECK(period_start_ms > 0),
    period_end_ms INTEGER NOT NULL CHECK(period_end_ms > period_start_ms),
    idempotency_key TEXT NOT NULL DEFAULT '',
    created_at_utc TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_plan_fee_charges_account_end ON plan_fee_charges(account_id, period_end_ms);
CREATE INDEX IF NOT EXISTS idx_plan_fee_charges_end ON plan_fee_charges(period_end_ms);
CREATE UNIQUE INDEX IF NOT EXISTS idx_plan_fee_charges_idem ON plan_fee_charges(account_id, idempotency_key) WHERE idempotency_key <> '';
CREATE TRIGGER IF NOT EXISTS plan_fee_charges_no_update
BEFORE UPDATE ON plan_fee_charges BEGIN SELECT RAISE(ABORT, 'plan_fee_charges is append-only'); END;
CREATE TRIGGER IF NOT EXISTS plan_fee_charges_no_delete
BEFORE DELETE ON plan_fee_charges BEGIN SELECT RAISE(ABORT, 'plan_fee_charges is append-only'); END;

-- plan_fee_revocations ends an Unlimited Plan period early without touching
-- the append-only fee ledger: a charge with a revocation row grants no
-- entitlement and holds no seat. restore_credits is the part of the fee given
-- back as PAYG balance: the whole fee on an operator convert-to-PAYG, 0 when
-- the operator returned the money outside the ledger, and on a Stripe refund
-- or lost dispute the unused value (unstarted periods in full, the current
-- one pro rata), from which the refund or clawback is then deducted.
-- UNIQUE(charge_id) makes each charge revocable once.
CREATE TABLE IF NOT EXISTS plan_fee_revocations (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    charge_id INTEGER NOT NULL UNIQUE REFERENCES plan_fee_charges(id),
    account_id TEXT NOT NULL,
    reason TEXT NOT NULL CHECK(reason IN ('operator_refund','operator_convert_payg','operator_abuse','operator_other','stripe_refund','stripe_dispute')),
    restore_credits INTEGER NOT NULL DEFAULT 0 CHECK(restore_credits >= 0),
    actor TEXT NOT NULL CHECK(actor IN ('operator','stripe_webhook')),
    idempotency_key TEXT NOT NULL DEFAULT '',
    created_at_utc TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_plan_fee_revocations_account ON plan_fee_revocations(account_id);
CREATE INDEX IF NOT EXISTS idx_plan_fee_revocations_idem ON plan_fee_revocations(account_id, idempotency_key) WHERE idempotency_key <> '';
CREATE TRIGGER IF NOT EXISTS plan_fee_revocations_check_charge
BEFORE INSERT ON plan_fee_revocations
WHEN NOT EXISTS (
    SELECT 1 FROM plan_fee_charges c
     WHERE c.id = NEW.charge_id AND c.account_id = NEW.account_id AND NEW.restore_credits <= c.price_credits
)
BEGIN SELECT RAISE(ABORT, 'plan_fee_revocations: charge mismatch or restore exceeds fee'); END;
CREATE TRIGGER IF NOT EXISTS plan_fee_revocations_no_update
BEFORE UPDATE ON plan_fee_revocations BEGIN SELECT RAISE(ABORT, 'plan_fee_revocations is append-only'); END;
CREATE TRIGGER IF NOT EXISTS plan_fee_revocations_no_delete
BEFORE DELETE ON plan_fee_revocations BEGIN SELECT RAISE(ABORT, 'plan_fee_revocations is append-only'); END;

CREATE TABLE IF NOT EXISTS unlimited_usage (
    account_id TEXT NOT NULL,
    period_start_ms INTEGER NOT NULL,
    requests INTEGER NOT NULL DEFAULT 0 CHECK(requests >= 0),
    prompt_tokens INTEGER NOT NULL DEFAULT 0 CHECK(prompt_tokens >= 0),
    cached_prompt_tokens INTEGER NOT NULL DEFAULT 0 CHECK(cached_prompt_tokens >= 0),
    completion_tokens INTEGER NOT NULL DEFAULT 0 CHECK(completion_tokens >= 0),
    fair_use_units INTEGER NOT NULL DEFAULT 0 CHECK(fair_use_units >= 0),
    PRIMARY KEY(account_id, period_start_ms)
);
-- unlimited_pace is the slow-lane pacing clock: past the daily allowance a
-- covered request is admitted only once now >= next_admit_ms, and each close
-- in the slow lane pushes next_admit_ms forward by its units at the current
-- slow-lane pace.
CREATE TABLE IF NOT EXISTS unlimited_pace (
    account_id TEXT PRIMARY KEY,
    next_admit_ms INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS unlimited_usage_hourly (
    account_id TEXT NOT NULL,
    hour_bucket_ms INTEGER NOT NULL,
    fair_use_units INTEGER NOT NULL DEFAULT 0 CHECK(fair_use_units >= 0),
    PRIMARY KEY(account_id, hour_bucket_ms)
);

-- Card subscriptions. Creating these empty tables does not raise the compat
-- floor; the first inserted row records contract 13.
CREATE TABLE IF NOT EXISTS unlimited_subscriptions (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    account_id TEXT NOT NULL,
    stripe_subscription_id TEXT NOT NULL UNIQUE,
    stripe_customer_id TEXT NOT NULL DEFAULT '',
    mode TEXT NOT NULL CHECK(mode IN ('trial','monthly','annual')),
    agents INTEGER NOT NULL CHECK(agents IN (1,2)),
    status TEXT NOT NULL CHECK(status IN ('incomplete','trialing','active','past_due','canceled','unpaid','paused')),
    trial_end_ms INTEGER NOT NULL DEFAULT 0,
    current_period_start_ms INTEGER NOT NULL DEFAULT 0,
    current_period_end_ms INTEGER NOT NULL DEFAULT 0,
    cancel_at_period_end INTEGER NOT NULL DEFAULT 0 CHECK(cancel_at_period_end IN (0,1)),
    attribution_src TEXT NOT NULL DEFAULT '',
    referral_code TEXT NOT NULL DEFAULT '',
    created_at_utc TEXT NOT NULL,
    updated_at_utc TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_unlimited_subscriptions_account ON unlimited_subscriptions(account_id);
CREATE TABLE IF NOT EXISTS unlimited_trial_fingerprints (
    account_id TEXT NOT NULL UNIQUE,
    stripe_customer_id TEXT NOT NULL DEFAULT '',
    card_fingerprint TEXT NOT NULL DEFAULT '',
    created_at_utc TEXT NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_unlimited_trial_customer ON unlimited_trial_fingerprints(stripe_customer_id) WHERE stripe_customer_id <> '';
CREATE UNIQUE INDEX IF NOT EXISTS idx_unlimited_trial_card ON unlimited_trial_fingerprints(card_fingerprint) WHERE card_fingerprint <> '';
CREATE TABLE IF NOT EXISTS unlimited_subscription_invoices (
    stripe_invoice_id TEXT PRIMARY KEY,
    stripe_subscription_id TEXT NOT NULL,
    account_id TEXT NOT NULL,
    stripe_customer_id TEXT NOT NULL DEFAULT '',
    charge_id INTEGER NOT NULL DEFAULT 0,
    payment_intent_id TEXT NOT NULL DEFAULT '',
    amount_cents INTEGER NOT NULL,
    created_at_utc TEXT NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_unlimited_sub_invoices_pi ON unlimited_subscription_invoices(payment_intent_id) WHERE payment_intent_id <> '';
CREATE INDEX IF NOT EXISTS idx_unlimited_sub_invoices_sub ON unlimited_subscription_invoices(stripe_subscription_id);
`

const (
	// UnlimitedTier is the tier ID of the Unlimited Plan.
	UnlimitedTier = "unlimited"
	// UnlimitedModel is the default routed model the plan covers (overridable
	// via unlimited_plan.model in coordinator config).
	UnlimitedModel = "deepseek/deepseek-v4.1-flash"
	// UnlimitedPriceCredits is the per-period fee per seat ($29.00); a
	// period with n agents costs n times this.
	UnlimitedPriceCredits int64 = 29_000_000
	// UnlimitedMaxAgents is the most seats one subscription can have.
	UnlimitedMaxAgents = 2
	// UnlimitedSlotsPerSeat is the number of concurrent streams included per seat.
	UnlimitedSlotsPerSeat = 2
	// UnlimitedMaxConcurrentSlots is the largest per-account in-flight limit
	// the gateway enforces on requests billed under the plan.
	UnlimitedMaxConcurrentSlots = UnlimitedMaxAgents * UnlimitedSlotsPerSeat
	// unlimitedLegacyAgents is the agents value of fee rows written before
	// the agents column existed ($25 periods sold with 2 slots): legacy
	// subscribers map to 1 seat (= UnlimitedSlotsPerSeat = 2 slots) and
	// renew at 1 seat, at the current UnlimitedPriceCredits.
	unlimitedLegacyAgents = 1
	// UnlimitedMaxPaceDebt caps how far one close can push the slow-lane
	// clock ahead of now, so a single huge request never locks an account
	// out for more than an hour.
	UnlimitedMaxPaceDebt = time.Hour
	// unlimitedSlowLaneBusyRetry is the wait given to a slow-lane request
	// while another covered request of the account is still open.
	unlimitedSlowLaneBusyRetry = 2 * time.Second
	// UnlimitedBillingMode marks the fee as consumed, not a retained deposit.
	UnlimitedBillingMode = "subscription_fee"
	// DepositBillingMode is the billing mode of the plans in PlanCatalog.
	DepositBillingMode = "credit_deposit"
)

var (
	ErrUnlimitedSalesClosed     = errors.New("plans: unlimited plan sales are closed")
	ErrUnlimitedSoldOut         = errors.New("plans: unlimited plan subscriber cap reached")
	ErrUnlimitedNotRenewableYet = errors.New("plans: unlimited plan is already active")
	ErrUnlimitedSlotsBusy       = errors.New("plans: unlimited plan concurrent slot cap exceeded")
	// ErrUnlimitedPaced means the account is in the slow lane and must wait
	// before its next covered request; errors.As an *UnlimitedPaceError for
	// the wait.
	ErrUnlimitedPaced = errors.New("plans: unlimited plan slow lane pacing")
	// ErrUnlimitedNotActive means there is no active or future unrevoked
	// Unlimited Plan period to revoke.
	ErrUnlimitedNotActive = errors.New("plans: no active unlimited plan period to revoke")
	// ErrUnlimitedRestoreBlocked refuses to turn a fee back into PAYG credit
	// while the account has an open Stripe dispute or owes a clawback.
	ErrUnlimitedRestoreBlocked = errors.New("plans: unlimited fee restore blocked by stripe dispute or clawback")
	// ErrUnlimitedUseStripeRefund refuses an operator revoke that restores
	// nothing (other than for abuse) on an account with Stripe card payments:
	// refund those through Stripe.
	ErrUnlimitedUseStripeRefund = errors.New("plans: refund card-paid unlimited fees through stripe, or revoke with restore")
	// ErrUnlimitedRevocationDisabled means unlimited_plan.revocation_enabled
	// is off.
	ErrUnlimitedRevocationDisabled = errors.New("plans: unlimited plan revocation is disabled")
	// ErrUnlimitedRevokeOrder refuses to revoke one period while a later
	// unrevoked period exists.
	ErrUnlimitedRevokeOrder              = errors.New("plans: revoke the latest unlimited period first")
	ErrUnlimitedSubscriptionNotFound     = errors.New("plans: unlimited subscription not found")
	ErrUnlimitedPaymentIntentUsed        = errors.New("plans: payment intent is already used on the other rail")
	ErrUnlimitedStripeSubscriptionActive = errors.New("plans: unlimited stripe subscription is already active")
	ErrUnlimitedInvoiceAmount            = errors.New("plans: unlimited invoice amount does not match the subscription")
)

// Daily lanes of covered requests (UnlimitedStatus.Lane, admit's
// unlimited_lane).
const (
	UnlimitedLaneFast    = "fast"
	UnlimitedLaneSlow    = "slow"
	UnlimitedLaneMetered = "metered"
)

// UnlimitedAdmit is what admission decided for a covered request.
type UnlimitedAdmit struct {
	Applied bool
	Agents  int
	// Lane is UnlimitedLaneFast or UnlimitedLaneSlow when Applied.
	Lane string
	// DailyResetMs: see UnlimitedStatus.DailyResetUTC (0 when unknown).
	DailyResetMs int64
}

// UnlimitedPaceError is returned by admission while the account is in the
// slow lane and its pacing clock is ahead of now.
type UnlimitedPaceError struct {
	// RetryAfter is how long until the next covered request is admitted.
	RetryAfter time.Duration
}

func (e *UnlimitedPaceError) Error() string {
	return fmt.Sprintf("%v: retry after %s", ErrUnlimitedPaced, e.RetryAfter)
}

func (e *UnlimitedPaceError) Unwrap() error { return ErrUnlimitedPaced }

// UnlimitedPriceFor returns the per-period fee for agents agents.
func UnlimitedPriceFor(agents int) int64 {
	return int64(agents) * UnlimitedPriceCredits
}

// Revocation reasons and actors stored in plan_fee_revocations.
const (
	UnlimitedRevokeReasonOperatorRefund      = "operator_refund"
	UnlimitedRevokeReasonOperatorConvertPAYG = "operator_convert_payg"
	UnlimitedRevokeReasonOperatorAbuse       = "operator_abuse"
	UnlimitedRevokeReasonOperatorOther       = "operator_other"
	UnlimitedRevokeReasonStripeRefund        = "stripe_refund"
	UnlimitedRevokeReasonStripeDispute       = "stripe_dispute"

	UnlimitedRevokeActorOperator      = "operator"
	UnlimitedRevokeActorStripeWebhook = "stripe_webhook"
)

// IsOperatorUnlimitedRevokeReason reports whether reason may be given by an
// operator. The stripe_* reasons are written only by the webhook handlers.
func IsOperatorUnlimitedRevokeReason(reason string) bool {
	switch reason {
	case UnlimitedRevokeReasonOperatorRefund, UnlimitedRevokeReasonOperatorConvertPAYG,
		UnlimitedRevokeReasonOperatorAbuse, UnlimitedRevokeReasonOperatorOther:
		return true
	}
	return false
}

// unrevokedFeeSQL filters plan_fee_charges rows to those without a revocation.
const unrevokedFeeSQL = `NOT EXISTS (SELECT 1 FROM plan_fee_revocations r WHERE r.charge_id = plan_fee_charges.id)`

const unlimitedStripeRestoreSuffix = "\x1f1"

// UnlimitedPlanSpec is the catalog entry of the Unlimited Plan.
type UnlimitedPlanSpec struct {
	Tier         string `json:"tier"`
	BillingMode  string `json:"billing_mode"`
	PriceCredits int64  `json:"price_credits"`
	DurationDays int    `json:"duration_days"`
	// MaxConcurrentSlots is the concurrent requests per seat.
	MaxConcurrentSlots        int      `json:"max_concurrent_slots"`
	MaxAgents                 int      `json:"max_agents"`
	FairUseUnitsPerDay        int64    `json:"fair_use_units_per_day"`
	SlowLaneStartUnitsPerHour int64    `json:"slow_lane_start_units_per_hour"`
	SlowLaneFloorUnitsPerHour int64    `json:"slow_lane_floor_units_per_hour"`
	CoveredModels             []string `json:"covered_models"`
	AutoRenew                 bool     `json:"auto_renew"`
	SalesEnabled              bool     `json:"sales_enabled"`
	SoldOut                   bool     `json:"sold_out"`
	TrialEnabled              bool     `json:"trial_enabled"`
	AnnualEnabled             bool     `json:"annual_enabled"`
}

// UnlimitedStatus is an account's Unlimited Plan state.
type UnlimitedStatus struct {
	Active bool   `json:"active"`
	Model  string `json:"model,omitempty"`
	// Agents is the current period's agent count; MaxConcurrentSlots and
	// the fair-use limits below already include it.
	Agents             int    `json:"agents,omitempty"`
	MaxConcurrentSlots int    `json:"max_concurrent_slots,omitempty"`
	PeriodStartUTC     string `json:"period_start_utc,omitempty"`
	PeriodEndUTC       string `json:"period_end_utc,omitempty"`
	// PaidThroughUTC is the end of the last paid period (after a renewal it
	// is later than PeriodEndUTC).
	PaidThroughUTC        string `json:"paid_through_utc,omitempty"`
	RenewableFromUTC      string `json:"renewable_from_utc,omitempty"`
	Requests              int64  `json:"requests"`
	PromptTokens          int64  `json:"prompt_tokens"`
	CachedPromptTokens    int64  `json:"cached_prompt_tokens"`
	CompletionTokens      int64  `json:"completion_tokens"`
	FairUseUnits          int64  `json:"fair_use_units"`
	FairUseUnitsPerPeriod int64  `json:"fair_use_units_per_period"`
	FairUseUnits24h       int64  `json:"fair_use_units_24h"`
	FairUseUnitsPerDay    int64  `json:"fair_use_units_per_day"`
	// FairUseDailyExceeded means the full-speed daily allowance is used up.
	FairUseDailyExceeded bool `json:"fair_use_daily_exceeded"`
	// SlowLane means covered requests are free but paced at
	// SlowLaneUnitsPerHour; NextAdmitUTC is when the next one is admitted.
	SlowLane             bool   `json:"slow_lane"`
	SlowLaneUnitsPerHour int64  `json:"slow_lane_units_per_hour,omitempty"`
	NextAdmitUTC         string `json:"next_admit_utc,omitempty"`
	// FairUseExceeded means covered requests are billed at normal rates:
	// the optional period ceiling is used up, or the daily allowance is and
	// the slow lane is off.
	FairUseExceeded    bool   `json:"fair_use_exceeded"`
	SubscriptionStatus string `json:"subscription_status,omitempty"`
	RenewalDateUTC     string `json:"renewal_date_utc,omitempty"`
	CancelAtPeriodEnd  bool   `json:"cancel_at_period_end"`
	TrialActive        bool   `json:"trial_active"`
	TrialEndsUTC       string `json:"trial_ends_utc,omitempty"`
	TrialEligible      bool   `json:"trial_eligible"`
	// SubscriptionMode and SubscriptionSeats describe the newest card
	// subscription (seats there may differ from Agents until the next
	// renewal after a seat decrease).
	SubscriptionMode  string `json:"subscription_mode,omitempty"`
	SubscriptionSeats int    `json:"subscription_seats,omitempty"`
	// Lane is the daily lane of covered requests while Active: "fast" (within
	// the daily allowance), "slow" (paced slow lane) or "metered" (billed at
	// normal rates). DailyResetUTC is, in the slow or metered-by-day lane,
	// when full speed returns if nothing more is used, and in the fast lane
	// when the oldest counted usage leaves the rolling 24-hour window.
	Lane          string `json:"lane,omitempty"`
	DailyResetUTC string `json:"daily_reset_utc,omitempty"`
}

// SetUnlimitedPlanConfig installs unlimited_plan config at boot and on each
// config reload, so sales can be paused without a restart.
func (s *Store) SetUnlimitedPlanConfig(cfg config.UnlimitedPlanConfig) {
	c := cfg
	s.unlimitedCfg.Store(&c)
}

func (s *Store) unlimitedPlanConfig() config.UnlimitedPlanConfig {
	if p := s.unlimitedCfg.Load(); p != nil {
		return *p
	}
	return config.DefaultUnlimitedPlanConfig()
}

func planFeeChargesHasAgentsColumn(ctx context.Context, q allowanceDB) (bool, error) {
	rows, err := q.QueryContext(ctx, `PRAGMA table_info(plan_fee_charges)`)
	if err != nil {
		return false, fmt.Errorf("unlimited plan: check plan_fee_charges.agents: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, typ string
		var notNull, pk int
		var dflt any
		if err := rows.Scan(&cid, &name, &typ, &notNull, &dflt, &pk); err != nil {
			return false, fmt.Errorf("unlimited plan: scan plan_fee_charges.agents: %w", err)
		}
		if name == "agents" {
			return true, nil
		}
	}
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("unlimited plan: iterate plan_fee_charges.agents: %w", err)
	}
	return false, nil
}

func (s *Store) ensureUnlimitedPlanTables(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, unlimitedPlanSchema); err != nil {
		return fmt.Errorf("unlimited plan schema: %w", err)
	}
	// Fast-path: avoid taking a write lock on steady-state startups when
	// plan_fee_charges.agents is already present.
	exists, err := planFeeChargesHasAgentsColumn(ctx, s.db)
	if err != nil {
		return err
	}
	// Fee rows written before agents existed represent 1 seat (2 slots),
	// matching UnlimitedSlotsPerSeat = 2 so active buyers keep 2 slots and
	// renew at one seat's price instead of being bumped to 2 seats. Legacy agents=1
	// rows stay rollback-safe under contract 11; floor 12 is recorded lazily
	// only when a contract-12 feature (agents>1 or custom model) is exercised.
	if !exists {
		if err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
			exists, err := planFeeChargesHasAgentsColumn(ctx, conn)
			if err != nil {
				return err
			}
			if !exists {
				if _, err := conn.ExecContext(ctx, `ALTER TABLE plan_fee_charges ADD COLUMN agents INTEGER NOT NULL DEFAULT 1 CHECK(agents IN (1,2))`); err != nil {
					return fmt.Errorf("unlimited plan: migrate plan_fee_charges.agents: %w", err)
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return s.ensureUnlimitedPlanFunding(ctx)
}

// unlimitedCoveredModel returns the configured covered model, falling back to
// UnlimitedModel when unset.
func unlimitedCoveredModel(cfg config.UnlimitedPlanConfig) string {
	if m := strings.TrimSpace(cfg.Model); m != "" {
		return m
	}
	return UnlimitedModel
}

// IsUnlimitedCoveredModelFor reports whether a request for model is covered by
// coveredModel. Both the requested name and the rate-card key must normalize
// to coveredModel, so variants such as uncensored or fast lanes are never
// covered.
func IsUnlimitedCoveredModelFor(coveredModel, model, normalizedModel string) bool {
	if strings.TrimSpace(coveredModel) == "" {
		coveredModel = UnlimitedModel
	}
	want := NormalizeModelKey(coveredModel)
	return want != "" && NormalizeModelKey(model) == want && NormalizeModelKey(normalizedModel) == want
}

// IsUnlimitedCoveredModel reports whether a request for model is covered by
// the default UnlimitedModel.
func IsUnlimitedCoveredModel(model, normalizedModel string) bool {
	return IsUnlimitedCoveredModelFor(UnlimitedModel, model, normalizedModel)
}

type unlimitedPeriod struct {
	model          string
	startMs, endMs int64
	agents         int
}

// currentUnlimitedPeriodTx returns the paid period covering nowMs and the end
// of the account's last paid period.
func currentUnlimitedPeriodTx(ctx context.Context, q allowanceDB, accountID string, nowMs int64) (cur unlimitedPeriod, active bool, paidThroughMs int64, err error) {
	err = q.QueryRowContext(ctx, `
SELECT COALESCE(MAX(period_end_ms), 0) FROM plan_fee_charges WHERE account_id = ? AND tier = 'unlimited' AND `+unrevokedFeeSQL,
		accountID).Scan(&paidThroughMs)
	if err != nil {
		return unlimitedPeriod{}, false, 0, fmt.Errorf("unlimited plan: paid-through lookup: %w", err)
	}
	if paidThroughMs <= nowMs {
		return unlimitedPeriod{}, false, paidThroughMs, nil
	}
	err = q.QueryRowContext(ctx, `
SELECT model, period_start_ms, period_end_ms, agents
  FROM plan_fee_charges
 WHERE account_id = ? AND tier = 'unlimited' AND period_start_ms <= ? AND period_end_ms > ?
   AND `+unrevokedFeeSQL+`
 ORDER BY period_start_ms DESC, id DESC
 LIMIT 1`, accountID, nowMs, nowMs).Scan(&cur.model, &cur.startMs, &cur.endMs, &cur.agents)
	if errors.Is(err, sql.ErrNoRows) {
		return unlimitedPeriod{}, false, paidThroughMs, nil
	}
	if err != nil {
		return unlimitedPeriod{}, false, 0, fmt.Errorf("unlimited plan: period lookup: %w", err)
	}
	if cur.agents < 1 || cur.agents > UnlimitedMaxAgents {
		cur.agents = unlimitedLegacyAgents
	}
	return cur, true, paidThroughMs, nil
}

func unlimitedUsageTx(ctx context.Context, q allowanceDB, accountID string, periodStartMs int64) (requests, prompt, cached, completion, units int64, err error) {
	err = q.QueryRowContext(ctx, `
SELECT requests, prompt_tokens, cached_prompt_tokens, completion_tokens, fair_use_units
  FROM unlimited_usage WHERE account_id = ? AND period_start_ms = ?`, accountID, periodStartMs).
		Scan(&requests, &prompt, &cached, &completion, &units)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, 0, 0, 0, nil
	}
	if err != nil {
		return 0, 0, 0, 0, 0, fmt.Errorf("unlimited plan: usage lookup: %w", err)
	}
	return requests, prompt, cached, completion, units, nil
}

const (
	unlimitedHourMs       int64 = 3_600_000
	unlimitedRollingDayMs int64 = 24 * unlimitedHourMs
)

func unlimitedHourBucketMs(tsMs int64) int64 {
	if tsMs >= 0 {
		return (tsMs / unlimitedHourMs) * unlimitedHourMs
	}
	return ((tsMs - unlimitedHourMs + 1) / unlimitedHourMs) * unlimitedHourMs
}

func unlimitedDailyUsageTx(ctx context.Context, q allowanceDB, accountID string, nowMs int64) (int64, error) {
	total, _, err := unlimitedDailyWindowTx(ctx, q, accountID, nowMs, 0)
	return total, err
}

// unlimitedDailyWindowTx returns the rolling 24-hour usage and resetMs: with
// usage at or over limit (> 0), the first time it falls back under limit if
// nothing more is used; otherwise when the oldest counted bucket leaves the
// window (0 with no usage). An hour bucket b is counted while now < b + 25h.
func unlimitedDailyWindowTx(ctx context.Context, q allowanceDB, accountID string, nowMs, limit int64) (total, resetMs int64, err error) {
	cutoffBucketMs := unlimitedHourBucketMs(nowMs - unlimitedRollingDayMs)
	rows, err := q.QueryContext(ctx, `
SELECT hour_bucket_ms, fair_use_units
  FROM unlimited_usage_hourly
 WHERE account_id = ? AND hour_bucket_ms >= ?
 ORDER BY hour_bucket_ms`, accountID, cutoffBucketMs)
	if err != nil {
		return 0, 0, fmt.Errorf("unlimited plan: daily usage lookup: %w", err)
	}
	defer rows.Close()

	type bucket struct{ hour, units int64 }
	var buckets []bucket
	for rows.Next() {
		var b bucket
		if err := rows.Scan(&b.hour, &b.units); err != nil {
			return 0, 0, fmt.Errorf("unlimited plan: daily usage scan: %w", err)
		}
		if b.units <= 0 {
			continue
		}
		buckets = append(buckets, b)
		if total > math.MaxInt64-b.units {
			total = math.MaxInt64
		} else {
			total += b.units
		}
	}
	if err := rows.Err(); err != nil {
		return 0, 0, fmt.Errorf("unlimited plan: daily usage iter: %w", err)
	}
	if len(buckets) == 0 {
		return total, 0, nil
	}
	const expireAfter = unlimitedRollingDayMs + unlimitedHourMs
	if limit <= 0 || total < limit {
		return total, buckets[0].hour + expireAfter, nil
	}
	left := total
	for _, b := range buckets {
		left -= b.units
		if left < limit {
			return total, b.hour + expireAfter, nil
		}
	}
	return total, buckets[len(buckets)-1].hour + expireAfter, nil
}

// unlimitedLimits are the account's Unlimited Plan limits for one period,
// already multiplied by its agent count. Zero disables a limit.
type unlimitedLimits struct {
	agents        int
	periodUnits   int64
	dailyUnits    int64
	slowStart     int64
	slowFloor     int64
	slowDecayStep int64
}

func unlimitedLimitsFor(cfg config.UnlimitedPlanConfig, agents int) unlimitedLimits {
	n := int64(agents)
	return unlimitedLimits{
		agents:        agents,
		periodUnits:   satMul(cfg.FairUseUnitsPerPeriod, n),
		dailyUnits:    satMul(cfg.FairUseUnitsPerDay, n),
		slowStart:     satMul(cfg.SlowLaneStartUnitsPerHour, n),
		slowFloor:     satMul(cfg.SlowLaneFloorUnitsPerHour, n),
		slowDecayStep: satMul(cfg.SlowLaneDecayStepUnits, n),
	}
}

func satMul(a, b int64) int64 {
	if a <= 0 || b <= 0 {
		return 0
	}
	if a > math.MaxInt64/b {
		return math.MaxInt64
	}
	return a * b
}

// slowLaneOn reports whether usage past the daily allowance is paced
// instead of billed.
func (l unlimitedLimits) slowLaneOn() bool {
	return l.dailyUnits > 0 && l.slowStart > 0 && l.slowFloor > 0
}

// slowLaneRate is the slow-lane pace in units per hour once rolling 24h usage
// is over units past the daily allowance: the start pace, halved for every
// whole decay step, never below the floor.
func (l unlimitedLimits) slowLaneRate(over int64) int64 {
	rate := l.slowStart
	if l.slowDecayStep > 0 && over > 0 {
		for steps := over / l.slowDecayStep; steps > 0 && rate > l.slowFloor; steps-- {
			rate /= 2
		}
	}
	return max(rate, l.slowFloor)
}

func unlimitedNextAdmitTx(ctx context.Context, q allowanceDB, accountID string) (int64, error) {
	var next int64
	err := q.QueryRowContext(ctx, `SELECT next_admit_ms FROM unlimited_pace WHERE account_id = ?`, accountID).Scan(&next)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("unlimited plan: pace lookup: %w", err)
	}
	return next, nil
}

// admitUnlimitedCheckTx reports whether a covered request admitted now should
// be billed under the Unlimited Plan, and with how many agents.
//
//   - No current period, or the optional period ceiling (settled + open holds
//   - this request's worst case) is used up: not applied; the request is
//     billed like any prepaid routed request.
//   - With slow lane off and daily allowance used up: not applied (billed at
//     normal rates).
//   - Open unlimited holds at twice the agents' slots: ErrUnlimitedSlotsBusy.
//   - Rolling 24h usage below the daily allowance: applied at full speed (one
//     request may finish past the allowance; that overshoot is paced).
//   - Otherwise, with the slow lane on: applied once the pacing clock allows,
//     else an *UnlimitedPaceError with the wait.
func admitUnlimitedCheckTx(ctx context.Context, q allowanceDB, cfg config.UnlimitedPlanConfig, accountID, model, normalizedModel string, maxPrompt, maxOutput int64, now time.Time) (UnlimitedAdmit, error) {
	nowMs := now.UnixMilli()
	cur, active, _, err := currentUnlimitedPeriodTx(ctx, q, accountID, nowMs)
	if err != nil || !active {
		return UnlimitedAdmit{}, err
	}
	periodModel := strings.TrimSpace(cur.model)
	if periodModel == "" {
		periodModel = unlimitedCoveredModel(cfg)
	}
	if !IsUnlimitedCoveredModelFor(periodModel, model, normalizedModel) {
		return UnlimitedAdmit{}, nil
	}
	lim := unlimitedLimitsFor(cfg, cur.agents)
	incomingUnits := unlimitedFairUseUnits(cfg, maxPrompt, 0, maxOutput)
	var remPeriod int64
	if lim.periodUnits > 0 {
		_, _, _, _, settledUnits, err := unlimitedUsageTx(ctx, q, accountID, cur.startMs)
		if err != nil {
			return UnlimitedAdmit{}, err
		}
		remPeriod = lim.periodUnits - settledUnits
		if settledUnits >= lim.periodUnits || incomingUnits > remPeriod {
			return UnlimitedAdmit{}, nil
		}
	}
	var dailyUnits, resetMs int64
	if lim.dailyUnits > 0 {
		dailyUnits, resetMs, err = unlimitedDailyWindowTx(ctx, q, accountID, nowMs, lim.dailyUnits)
		if err != nil {
			return UnlimitedAdmit{}, err
		}
		if !lim.slowLaneOn() && (dailyUnits >= lim.dailyUnits || incomingUnits > lim.dailyUnits-dailyUnits) {
			return UnlimitedAdmit{}, nil
		}
	}

	rows, err := q.QueryContext(ctx, `
SELECT max_prompt_tokens, max_output_tokens
  FROM routed_holds
 WHERE account_id = ? AND unlimited_applied = 1 AND status = 'active'`, accountID)
	if err != nil {
		return UnlimitedAdmit{}, fmt.Errorf("unlimited plan: active holds lookup: %w", err)
	}
	defer rows.Close()
	var openCount int
	var reservedUnits int64
	for rows.Next() {
		var holdPrompt, holdOutput int64
		if err := rows.Scan(&holdPrompt, &holdOutput); err != nil {
			return UnlimitedAdmit{}, fmt.Errorf("unlimited plan: scan active hold: %w", err)
		}
		openCount++
		u := unlimitedFairUseUnits(cfg, holdPrompt, 0, holdOutput)
		if reservedUnits > math.MaxInt64-u {
			reservedUnits = math.MaxInt64
		} else {
			reservedUnits += u
		}
	}
	if err := rows.Err(); err != nil {
		return UnlimitedAdmit{}, fmt.Errorf("unlimited plan: active holds iter: %w", err)
	}
	_ = rows.Close()

	needed := reservedUnits
	if needed > math.MaxInt64-incomingUnits {
		needed = math.MaxInt64
	} else {
		needed += incomingUnits
	}
	if lim.periodUnits > 0 && needed > remPeriod {
		return UnlimitedAdmit{}, nil
	}
	if lim.dailyUnits > 0 && !lim.slowLaneOn() && needed > lim.dailyUnits-dailyUnits {
		return UnlimitedAdmit{}, nil
	}
	// Hard coordinator ceiling allows gateway-side bounded waiters while
	// stopping unbounded concurrency even across multiple gateway replicas.
	slots := cur.agents * UnlimitedSlotsPerSeat
	if openCount >= slots*2 {
		return UnlimitedAdmit{}, ErrUnlimitedSlotsBusy
	}
	fast := UnlimitedAdmit{Applied: true, Agents: cur.agents, Lane: UnlimitedLaneFast, DailyResetMs: resetMs}
	if lim.dailyUnits == 0 || !lim.slowLaneOn() {
		return fast, nil
	}
	if dailyUnits < lim.dailyUnits {
		// Wait for existing holds to settle if combined reserved + incoming
		// worst-case exceeds remaining daily allowance, bounding burst
		// overshoot to at most a single request across openCount == 0.
		if openCount > 0 && needed > lim.dailyUnits-dailyUnits {
			return UnlimitedAdmit{}, &UnlimitedPaceError{RetryAfter: unlimitedSlowLaneBusyRetry}
		}
		return fast, nil
	}
	// Slow lane: one request at a time. The pacing clock only moves at
	// close, so concurrent admits would all pass it; a second request waits
	// for the open one to close and pay its pace.
	if openCount > 0 {
		return UnlimitedAdmit{}, &UnlimitedPaceError{RetryAfter: unlimitedSlowLaneBusyRetry}
	}
	next, err := unlimitedNextAdmitTx(ctx, q, accountID)
	if err != nil {
		return UnlimitedAdmit{}, err
	}
	if nowMs >= next {
		return UnlimitedAdmit{Applied: true, Agents: cur.agents, Lane: UnlimitedLaneSlow, DailyResetMs: resetMs}, nil
	}
	waitMs := next - nowMs
	if maxMs := UnlimitedMaxPaceDebt.Milliseconds(); waitMs > maxMs {
		waitMs = maxMs
	}
	wait := time.Duration(waitMs) * time.Millisecond
	return UnlimitedAdmit{}, &UnlimitedPaceError{RetryAfter: wait}
}

// unlimitedFairUseUnits weights one request's tokens into output-token
// equivalents, saturating instead of overflowing.
func unlimitedFairUseUnits(cfg config.UnlimitedPlanConfig, prompt, cached, completion int64) int64 {
	prompt = max(prompt, 0)
	cached = min(max(cached, 0), prompt)
	completion = max(completion, 0)
	total := new(big.Int).SetInt64(completion)
	total.Mul(total, big.NewInt(1_000_000))
	total.Add(total, new(big.Int).Mul(big.NewInt(prompt-cached), big.NewInt(cfg.FairUseInputWeightPPM)))
	total.Add(total, new(big.Int).Mul(big.NewInt(cached), big.NewInt(cfg.FairUseCachedWeightPPM)))
	total.Quo(total, big.NewInt(1_000_000))
	if !total.IsInt64() {
		return math.MaxInt64
	}
	return total.Int64()
}

// recordUnlimitedUsageTx adds a closed request's tokens to the fair-use
// counter of the period that covered its admission and records the hourly rolling
// bucket at close time (max(admittedAt, closedAt)), pruning expired buckets
// older than 48h for that account in the same transaction. Zero-usage closes
// (such as pre-dispatch slot rejections) do not increment the served request count.
func recordUnlimitedUsageTx(ctx context.Context, conn *sql.Conn, cfg config.UnlimitedPlanConfig, accountID string, admittedAt, closedAt time.Time, prompt, cached, completion int64) error {
	prompt = max(prompt, 0)
	completion = max(completion, 0)
	if prompt == 0 && completion == 0 {
		return nil
	}
	cur, active, _, err := currentUnlimitedPeriodTx(ctx, conn, accountID, admittedAt.UnixMilli())
	if err != nil || !active {
		return err
	}
	units := unlimitedFairUseUnits(cfg, prompt, cached, completion)
	cached = min(max(cached, 0), prompt)
	if _, err := conn.ExecContext(ctx, `
INSERT INTO unlimited_usage (account_id, period_start_ms, requests, prompt_tokens, cached_prompt_tokens, completion_tokens, fair_use_units)
VALUES (?, ?, 1, ?, ?, ?, ?)
ON CONFLICT(account_id, period_start_ms) DO UPDATE SET
    requests = CASE WHEN requests > 9223372036854775806 THEN 9223372036854775807 ELSE requests + 1 END,
    prompt_tokens = CASE WHEN prompt_tokens > 9223372036854775807 - excluded.prompt_tokens THEN 9223372036854775807 ELSE prompt_tokens + excluded.prompt_tokens END,
    cached_prompt_tokens = CASE WHEN cached_prompt_tokens > 9223372036854775807 - excluded.cached_prompt_tokens THEN 9223372036854775807 ELSE cached_prompt_tokens + excluded.cached_prompt_tokens END,
    completion_tokens = CASE WHEN completion_tokens > 9223372036854775807 - excluded.completion_tokens THEN 9223372036854775807 ELSE completion_tokens + excluded.completion_tokens END,
    fair_use_units = CASE WHEN fair_use_units > 9223372036854775807 - excluded.fair_use_units THEN 9223372036854775807 ELSE fair_use_units + excluded.fair_use_units END`,
		accountID, cur.startMs, prompt, cached, completion, units); err != nil {
		return fmt.Errorf("unlimited plan: record usage: %w", err)
	}
	effectiveAt := closedAt
	if effectiveAt.IsZero() || effectiveAt.Before(admittedAt) {
		effectiveAt = admittedAt
	}
	hourBucketMs := unlimitedHourBucketMs(effectiveAt.UnixMilli())
	if _, err := conn.ExecContext(ctx, `
INSERT INTO unlimited_usage_hourly (account_id, hour_bucket_ms, fair_use_units)
VALUES (?, ?, ?)
ON CONFLICT(account_id, hour_bucket_ms) DO UPDATE SET
    fair_use_units = CASE WHEN fair_use_units > 9223372036854775807 - excluded.fair_use_units THEN 9223372036854775807 ELSE fair_use_units + excluded.fair_use_units END`,
		accountID, hourBucketMs, units); err != nil {
		return fmt.Errorf("unlimited plan: record daily usage: %w", err)
	}
	pruneBeforeMs := unlimitedHourBucketMs(effectiveAt.UnixMilli() - 2*unlimitedRollingDayMs)
	if _, err := conn.ExecContext(ctx, `
DELETE FROM unlimited_usage_hourly WHERE account_id = ? AND hour_bucket_ms < ?`,
		accountID, pruneBeforeMs); err != nil {
		return fmt.Errorf("unlimited plan: prune daily usage: %w", err)
	}
	lim := unlimitedLimitsFor(cfg, cur.agents)
	if !lim.slowLaneOn() || units <= 0 {
		return nil
	}
	effectiveMs := effectiveAt.UnixMilli()
	daily, err := unlimitedDailyUsageTx(ctx, conn, accountID, effectiveMs)
	if err != nil {
		return err
	}
	if daily <= lim.dailyUnits {
		return nil
	}
	over := daily - lim.dailyUnits
	paced := min(units, over)
	rate := lim.slowLaneRate(over)
	// paced units take paced/rate hours of the slow-lane clock. Compute the
	// next_admit_ms advance atomically inside the SQL UPSERT (and inside the
	// caller's BEGIN IMMEDIATE transaction) so concurrent closes never lose
	// pace debt, capped at effectiveMs + UnlimitedMaxPaceDebt.
	debtBig := new(big.Int).Mul(big.NewInt(paced), big.NewInt(unlimitedHourMs))
	debtBig.Quo(debtBig, big.NewInt(rate))
	maxDebtMs := UnlimitedMaxPaceDebt.Milliseconds()
	debtMs := maxDebtMs
	if debtBig.IsInt64() && debtBig.Int64() < maxDebtMs {
		debtMs = debtBig.Int64()
	}
	capMs := effectiveMs + maxDebtMs
	initialNext := effectiveMs + debtMs
	if initialNext > capMs {
		initialNext = capMs
	}
	if err := recordBillingCompatFloorExec(ctx, conn, billingCompatContractUnlimitedAgents); err != nil {
		return fmt.Errorf("unlimited plan: record compat floor on pace: %w", err)
	}
	if _, err := conn.ExecContext(ctx, `
INSERT INTO unlimited_pace (account_id, next_admit_ms) VALUES (?, ?)
ON CONFLICT(account_id) DO UPDATE SET
    next_admit_ms = MAX(
        next_admit_ms,
        MIN(?, MAX(next_admit_ms, ?) + ?)
    )`,
		accountID, initialNext, capMs, effectiveMs, debtMs); err != nil {
		return fmt.Errorf("unlimited plan: advance pace: %w", err)
	}
	return nil
}

func countUnlimitedSubscribersTx(ctx context.Context, q allowanceDB, nowMs int64) (int, error) {
	var n int
	if err := q.QueryRowContext(ctx, `
SELECT COUNT(DISTINCT account_id) FROM plan_fee_charges WHERE tier = 'unlimited' AND period_end_ms > ? AND `+unrevokedFeeSQL, nowMs).Scan(&n); err != nil {
		return 0, fmt.Errorf("unlimited plan: subscriber count: %w", err)
	}
	return n, nil
}

// UnlimitedPlanStaticEntry returns the Unlimited Plan catalog fields that
// need no database read. SalesEnabled and SoldOut are left false.
func UnlimitedPlanStaticEntry() UnlimitedPlanSpec {
	return unlimitedPlanEntry(config.DefaultUnlimitedPlanConfig())
}

func unlimitedPlanEntry(cfg config.UnlimitedPlanConfig) UnlimitedPlanSpec {
	model := unlimitedCoveredModel(cfg)
	lim := unlimitedLimitsFor(cfg, 1)
	var slowStart, slowFloor int64
	if lim.slowLaneOn() {
		slowStart, slowFloor = lim.slowStart, lim.slowFloor
	}
	return UnlimitedPlanSpec{
		Tier:                      UnlimitedTier,
		BillingMode:               UnlimitedBillingMode,
		PriceCredits:              UnlimitedPriceCredits,
		DurationDays:              PlanDurationDays,
		MaxConcurrentSlots:        UnlimitedSlotsPerSeat,
		MaxAgents:                 UnlimitedMaxAgents,
		FairUseUnitsPerDay:        lim.dailyUnits,
		SlowLaneStartUnitsPerHour: slowStart,
		SlowLaneFloorUnitsPerHour: slowFloor,
		CoveredModels:             []string{model},
	}
}

// UnlimitedPlanCatalogEntry returns the catalog entry with live sales state.
func (s *Store) UnlimitedPlanCatalogEntry(ctx context.Context, now time.Time) (UnlimitedPlanSpec, error) {
	cfg := s.unlimitedPlanConfig()
	spec := unlimitedPlanEntry(cfg)
	spec.SalesEnabled = cfg.SalesEnabled
	spec.TrialEnabled = cfg.TrialEnabled
	spec.AnnualEnabled = cfg.AnnualEnabled
	if now.IsZero() {
		now = time.Now().UTC()
	}
	n, err := countUnlimitedSubscribersTx(ctx, s.db, now.UnixMilli())
	if err != nil {
		return UnlimitedPlanSpec{}, err
	}
	spec.SoldOut = n >= cfg.MaxActiveSubscribers
	return spec, nil
}

func unlimitedStatusTx(ctx context.Context, q allowanceDB, cfg config.UnlimitedPlanConfig, accountID string, now time.Time) (UnlimitedStatus, error) {
	base := unlimitedLimitsFor(cfg, 1)
	st := UnlimitedStatus{
		FairUseUnitsPerPeriod: base.periodUnits,
		FairUseUnitsPerDay:    base.dailyUnits,
	}
	nowMs := now.UnixMilli()
	cur, active, paidThroughMs, err := currentUnlimitedPeriodTx(ctx, q, accountID, nowMs)
	if err != nil {
		return st, err
	}
	if !active {
		return st, attachUnlimitedBillingStatus(ctx, q, cfg, accountID, now, &st)
	}
	lim := unlimitedLimitsFor(cfg, cur.agents)
	periodModel := strings.TrimSpace(cur.model)
	if periodModel == "" {
		periodModel = unlimitedCoveredModel(cfg)
	}
	st.Active = true
	st.Model = periodModel
	st.Agents = cur.agents
	st.MaxConcurrentSlots = cur.agents * UnlimitedSlotsPerSeat
	st.FairUseUnitsPerPeriod = lim.periodUnits
	st.FairUseUnitsPerDay = lim.dailyUnits
	st.PeriodStartUTC = time.UnixMilli(cur.startMs).UTC().Format(time.RFC3339)
	st.PeriodEndUTC = time.UnixMilli(cur.endMs).UTC().Format(time.RFC3339)
	st.PaidThroughUTC = time.UnixMilli(paidThroughMs).UTC().Format(time.RFC3339)
	st.RenewableFromUTC = time.UnixMilli(paidThroughMs).Add(-PlanRenewalWindow).UTC().Format(time.RFC3339)
	st.Requests, st.PromptTokens, st.CachedPromptTokens, st.CompletionTokens, st.FairUseUnits, err = unlimitedUsageTx(ctx, q, accountID, cur.startMs)
	if err != nil {
		return UnlimitedStatus{}, err
	}
	var resetMs int64
	st.FairUseUnits24h, resetMs, err = unlimitedDailyWindowTx(ctx, q, accountID, nowMs, lim.dailyUnits)
	if err != nil {
		return UnlimitedStatus{}, err
	}
	if resetMs > 0 {
		st.DailyResetUTC = time.UnixMilli(resetMs).UTC().Format(time.RFC3339)
	}
	st.FairUseDailyExceeded = lim.dailyUnits > 0 && st.FairUseUnits24h >= lim.dailyUnits
	periodExceeded := lim.periodUnits > 0 && st.FairUseUnits >= lim.periodUnits
	if st.FairUseDailyExceeded && lim.slowLaneOn() && !periodExceeded {
		st.SlowLane = true
		st.SlowLaneUnitsPerHour = lim.slowLaneRate(st.FairUseUnits24h - lim.dailyUnits)
		next, err := unlimitedNextAdmitTx(ctx, q, accountID)
		if err != nil {
			return UnlimitedStatus{}, err
		}
		st.NextAdmitUTC = time.UnixMilli(max(next, nowMs)).UTC().Format(time.RFC3339)
	}
	st.FairUseExceeded = periodExceeded || (st.FairUseDailyExceeded && !lim.slowLaneOn())
	switch {
	case st.FairUseExceeded:
		st.Lane = UnlimitedLaneMetered
	case st.SlowLane:
		st.Lane = UnlimitedLaneSlow
	default:
		st.Lane = UnlimitedLaneFast
	}
	return st, attachUnlimitedBillingStatus(ctx, q, cfg, accountID, now, &st)
}

// GetUnlimitedStatus returns the account's Unlimited Plan state from one read snapshot.
func (s *Store) GetUnlimitedStatus(ctx context.Context, accountID string, now time.Time) (UnlimitedStatus, error) {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return UnlimitedStatus{}, ErrPlanInvalidInput
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return UnlimitedStatus{}, fmt.Errorf("unlimited plan: status tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	return unlimitedStatusTx(ctx, tx, s.unlimitedPlanConfig(), accountID, now)
}

// SubscribeUnlimited charges one 30-day Unlimited Plan period. A new
// subscription starts now; a renewal, allowed within PlanRenewalWindow of the
// paid-through time, starts when the last paid period ends. The fee is paid
// from unspent, unheld paid balance (Stripe card, Base USDC, or Tron USDT, never
// promo credits) and is recorded in plan_fee_charges. A repeated idempotency
// key returns the current status without charging again; reusing a deposit
// plan's key returns ErrPlanIdempotencyConflict. It buys the default agent
// count (see SubscribeUnlimitedAgents).
func (s *Store) SubscribeUnlimited(ctx context.Context, accountID, idempotencyKey string, now time.Time) (UnlimitedStatus, error) {
	return s.SubscribeUnlimitedAgents(ctx, accountID, 0, idempotencyKey, now)
}

// SubscribeUnlimitedAgents is SubscribeUnlimited for agents agents (1 to
// UnlimitedMaxAgents) at UnlimitedPriceFor(agents). agents 0 picks the
// default: 1 for a new subscription, the last period's count for a renewal.
// The agent count of a period is fixed; a renewal may change it for the next
// period.
func (s *Store) SubscribeUnlimitedAgents(ctx context.Context, accountID string, agents int, idempotencyKey string, now time.Time) (UnlimitedStatus, error) {
	accountID = strings.TrimSpace(accountID)
	idempotencyKey = strings.TrimSpace(idempotencyKey)
	if accountID == "" || len(idempotencyKey) > maxPlanIdempotencyKeyLen || agents < 0 || agents > UnlimitedMaxAgents {
		return UnlimitedStatus{}, ErrPlanInvalidInput
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowUTC := now.UTC()
	nowMs := nowUTC.UnixMilli()
	cfg := s.unlimitedPlanConfig()

	var out UnlimitedStatus
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if idempotencyKey != "" {
			var storedAgents int
			err := conn.QueryRowContext(ctx, `
SELECT agents FROM plan_fee_charges WHERE account_id = ? AND tier = 'unlimited' AND idempotency_key = ? LIMIT 1`,
				accountID, idempotencyKey).Scan(&storedAgents)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("unlimited plan: idempotency lookup: %w", err)
			}
			if err == nil {
				if agents > 0 && agents != storedAgents {
					return ErrPlanIdempotencyConflict
				}
				st, err := unlimitedStatusTx(ctx, conn, cfg, accountID, nowUTC)
				out = st
				return err
			}
			var depositSeen int
			if err := conn.QueryRowContext(ctx, `
SELECT EXISTS(SELECT 1 FROM plan_idempotency_keys WHERE account_id = ? AND idempotency_key = ?)`,
				accountID, idempotencyKey).Scan(&depositSeen); err != nil {
				return fmt.Errorf("unlimited plan: cross-tier idempotency lookup: %w", err)
			}
			if depositSeen == 1 {
				return ErrPlanIdempotencyConflict
			}
		}
		if !cfg.SalesEnabled {
			return ErrUnlimitedSalesClosed
		}
		var liveStripe int
		if err := conn.QueryRowContext(ctx, `
SELECT EXISTS(SELECT 1 FROM unlimited_subscriptions WHERE account_id = ?1 AND status IN (`+unlimitedLiveStatusSQL+`))
    OR EXISTS(SELECT 1 FROM plan_fee_charges WHERE account_id = ?1 AND tier = 'unlimited' AND funding = ?2 AND period_end_ms > ?3 AND `+unrevokedFeeSQL+`)`,
			accountID, UnlimitedFundingStripe, nowMs).Scan(&liveStripe); err != nil {
			return fmt.Errorf("unlimited plan: stripe subscription lookup: %w", err)
		}
		if liveStripe == 1 {
			return ErrUnlimitedStripeSubscriptionActive
		}
		_, _, paidThroughMs, err := currentUnlimitedPeriodTx(ctx, conn, accountID, nowMs)
		if err != nil {
			return err
		}
		eventType := "subscribe"
		startMs := nowMs
		if paidThroughMs > nowMs {
			if paidThroughMs-nowMs > PlanRenewalWindow.Milliseconds() {
				return ErrUnlimitedNotRenewableYet
			}
			eventType = "renew"
			startMs = paidThroughMs
			if agents == 0 {
				if err := conn.QueryRowContext(ctx, `
SELECT agents FROM plan_fee_charges
 WHERE account_id = ? AND tier = 'unlimited' AND `+unrevokedFeeSQL+`
 ORDER BY period_end_ms DESC, id DESC LIMIT 1`, accountID).Scan(&agents); err != nil && !errors.Is(err, sql.ErrNoRows) {
					return fmt.Errorf("unlimited plan: renewal agents lookup: %w", err)
				}
			}
		} else {
			n, err := countUnlimitedSubscribersTx(ctx, conn, nowMs)
			if err != nil {
				return err
			}
			if n >= cfg.MaxActiveSubscribers {
				return ErrUnlimitedSoldOut
			}
		}
		endMs := startMs + PlanDuration.Milliseconds()
		if agents < 1 || agents > UnlimitedMaxAgents {
			agents = 1
		}
		price := UnlimitedPriceFor(agents)

		bal, _, eligible, err := eligiblePlanBalanceTx(ctx, conn, accountID)
		if err != nil {
			return fmt.Errorf("unlimited plan: balance: %w", err)
		}
		if bal.StripeBlocked() || eligible < price {
			return ErrPlanInsufficientDeposit
		}
		model := unlimitedCoveredModel(cfg)
		// A contract-11 binary ignores agents > 1 and custom unlimited_plan.model
		// values, so record floor 12 lazily once either contract-12 feature is sold.
		if agents > 1 || NormalizeModelKey(model) != NormalizeModelKey(UnlimitedModel) {
			if err := recordBillingCompatFloorExec(ctx, conn, billingCompatContractUnlimitedAgents); err != nil {
				return fmt.Errorf("unlimited plan: record billing compat floor: %w", err)
			}
		}
		if _, err := conn.ExecContext(ctx, `
INSERT INTO plan_fee_charges (account_id, tier, event_type, model, price_credits, agents, period_start_ms, period_end_ms, idempotency_key, created_at_utc)
VALUES (?, 'unlimited', ?, ?, ?, ?, ?, ?, ?, ?)`,
			accountID, eventType, model, price, agents, startMs, endMs, idempotencyKey,
			nowUTC.Format(time.RFC3339Nano)); err != nil {
			return fmt.Errorf("unlimited plan: insert fee charge: %w", err)
		}
		// Consume any crypto headroom matched to this spend so card-funded fees
		// cannot inflate seller-eligible crypto headroom.
		if _, err := debitCryptoHeadroomTx(ctx, conn, accountID, price); err != nil {
			return err
		}
		st, err := unlimitedStatusTx(ctx, conn, cfg, accountID, nowUTC)
		out = st
		return err
	})
	if err != nil {
		return UnlimitedStatus{}, err
	}
	return out, nil
}

// RevokeUnlimitedInput asks to end an account's Unlimited Plan early.
type RevokeUnlimitedInput struct {
	AccountID string
	// ChargeID, when > 0, revokes only that plan_fee_charges row; otherwise
	// every active or future unrevoked period of the account is revoked.
	ChargeID int64
	// Reason is one of the operator_* reasons (IsOperatorUnlimitedRevokeReason).
	Reason string
	// RestoreCredits gives each revoked fee back as PAYG balance (convert to
	// pay-as-you-go). False means the money went back outside the ledger.
	RestoreCredits bool
	// IdempotencyKey makes a retry return the first call's result.
	IdempotencyKey string
}

// RevokeUnlimitedResult reports what a revocation did.
type RevokeUnlimitedResult struct {
	AccountID       string          `json:"account_id"`
	RevokedCount    int64           `json:"revoked_count"`
	RestoredCredits int64           `json:"restored_credits"`
	Unlimited       UnlimitedStatus `json:"unlimited"`
}

// RevokeUnlimited ends an account's Unlimited Plan now. It appends one
// plan_fee_revocations row per active or future unrevoked fee charge, so the
// account reports active: false and frees its subscriber seat at once; holds
// already admitted under the plan still close at zero cost. With
// RestoreCredits each revoked fee stops counting as spent, returning exactly
// price_credits to the PAYG balance; crypto headroom consumed by the fee is not
// re-credited, and a restore is refused while the account has an open Stripe
// dispute or owes a clawback. Restoring nothing is refused on accounts with
// Stripe card payments unless the reason is operator_abuse
// (ErrUnlimitedUseStripeRefund): refund those in Stripe, whose webhook revokes
// and restores the fee against the refund. operator_convert_payg requires a
// restore. A repeated idempotency key returns the first call's counts;
// reusing it with a different reason or restore choice, for another charge, or
// (for a revoke-all call) while the account has a live Unlimited fee returns
// ErrPlanIdempotencyConflict.
func (s *Store) RevokeUnlimited(ctx context.Context, in RevokeUnlimitedInput, now time.Time) (RevokeUnlimitedResult, error) {
	in.AccountID = strings.TrimSpace(in.AccountID)
	in.Reason = strings.TrimSpace(in.Reason)
	in.IdempotencyKey = strings.TrimSpace(in.IdempotencyKey)
	if in.AccountID == "" || in.ChargeID < 0 || !IsOperatorUnlimitedRevokeReason(in.Reason) ||
		len(in.IdempotencyKey) > maxPlanIdempotencyKeyLen || strings.ContainsRune(in.IdempotencyKey, '\x1f') ||
		(in.Reason == UnlimitedRevokeReasonOperatorConvertPAYG && !in.RestoreCredits) {
		return RevokeUnlimitedResult{}, ErrPlanInvalidInput
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowUTC := now.UTC()
	cfg := s.unlimitedPlanConfig()
	out := RevokeUnlimitedResult{AccountID: in.AccountID}
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if in.IdempotencyKey != "" {
			var n, restored, otherReason, balanceRows, minRestore, sameCharge, askedRestore int64
			if err := conn.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(SUM(r.restore_credits),0),COALESCE(SUM(CASE WHEN r.reason<>? THEN 1 ELSE 0 END),0),COALESCE(SUM(CASE WHEN c.funding='balance' THEN 1 ELSE 0 END),0),COALESCE(MIN(CASE WHEN c.funding='balance' THEN r.restore_credits END),0),COALESCE(SUM(CASE WHEN r.charge_id=? THEN 1 ELSE 0 END),0),COALESCE(MAX(r.idempotency_key<>?),0) FROM plan_fee_revocations r JOIN plan_fee_charges c ON c.id=r.charge_id WHERE r.account_id=? AND (r.idempotency_key=? OR r.idempotency_key=?)`,
				in.Reason, in.ChargeID, in.IdempotencyKey, in.AccountID, in.IdempotencyKey, in.IdempotencyKey+unlimitedStripeRestoreSuffix).Scan(&n, &restored, &otherReason, &balanceRows, &minRestore, &sameCharge, &askedRestore); err != nil {
				return fmt.Errorf("unlimited plan: revoke idempotency lookup: %w", err)
			}
			if n > 0 {
				restoreMismatch := in.RestoreCredits != (askedRestore == 1)
				if balanceRows > 0 {
					restoreMismatch = in.RestoreCredits != (minRestore > 0)
				}
				if otherReason != 0 || restoreMismatch || (in.ChargeID > 0 && (sameCharge == 0 || n != 1)) {
					return ErrPlanIdempotencyConflict
				}
				// A revoke-all call left no live fee behind, so a live fee now
				// means a period bought since: the key cannot answer for it.
				if in.ChargeID == 0 {
					var live int
					if err := conn.QueryRowContext(ctx, `
SELECT EXISTS(SELECT 1 FROM plan_fee_charges
 WHERE account_id = ? AND tier = 'unlimited' AND period_end_ms > ? AND `+unrevokedFeeSQL+`)`,
						in.AccountID, nowUTC.UnixMilli()).Scan(&live); err != nil {
						return fmt.Errorf("unlimited plan: revoke idempotency live lookup: %w", err)
					}
					if live != 0 {
						return ErrPlanIdempotencyConflict
					}
				}
				out.RevokedCount, out.RestoredCredits = n, restored
				st, err := unlimitedStatusTx(ctx, conn, cfg, in.AccountID, nowUTC)
				out.Unlimited = st
				return err
			}
		}
		if !cfg.RevocationEnabled {
			return ErrUnlimitedRevocationDisabled
		}
		mode := unlimitedRestoreNone
		if in.RestoreCredits {
			mode = unlimitedRestoreFull
		}
		n, restored, err := revokeUnlimitedTx(ctx, conn, in.AccountID, in.ChargeID, "", in.Reason,
			UnlimitedRevokeActorOperator, mode, in.IdempotencyKey, nowUTC)
		if err != nil {
			return err
		}
		if n == 0 {
			return ErrUnlimitedNotActive
		}
		if _, err := conn.ExecContext(ctx, `UPDATE unlimited_subscriptions SET status='canceled',updated_at_utc=? WHERE account_id=? AND status IN (`+unlimitedLiveStatusSQL+`) AND NOT EXISTS (SELECT 1 FROM plan_fee_charges WHERE account_id=? AND tier='unlimited' AND funding=? AND period_end_ms>? AND `+unrevokedFeeSQL+`)`,
			nowUTC.Format(time.RFC3339Nano), in.AccountID, in.AccountID, UnlimitedFundingStripe, nowUTC.UnixMilli()); err != nil {
			return fmt.Errorf("unlimited plan: cancel sub: %w", err)
		}
		out.RevokedCount, out.RestoredCredits = n, restored
		st, err := unlimitedStatusTx(ctx, conn, cfg, in.AccountID, nowUTC)
		out.Unlimited = st
		return err
	})
	if err != nil {
		return RevokeUnlimitedResult{}, err
	}
	return out, nil
}

// unlimitedRestoreMode says how much of each revoked fee goes back to PAYG.
type unlimitedRestoreMode int

const (
	// unlimitedRestoreNone restores nothing.
	unlimitedRestoreNone unlimitedRestoreMode = iota
	// unlimitedRestoreFull restores each fee in full (operator convert to PAYG).
	unlimitedRestoreFull
	// unlimitedRestoreUnused restores each fee's unused value: a period that
	// has not started in full, the current one pro rata to whole days not yet
	// served, so days already served stay paid for (Stripe refund and lost
	// dispute).
	unlimitedRestoreUnused
)

// unusedUnlimitedFee is the part of a period's fee not yet served at nowMs,
// counting whole days served (a period not yet started, or in its first day,
// is wholly unused).
func unusedUnlimitedFee(price, startMs, endMs, nowMs int64) int64 {
	const dayMs = int64(24 * time.Hour / time.Millisecond)
	if nowMs <= startMs {
		return price
	}
	if nowMs >= endMs || endMs <= startMs {
		return 0
	}
	totalDays := max((endMs-startMs)/dayMs, 1)
	servedDays := min((nowMs-startMs)/dayMs, totalDays)
	v := new(big.Int).Mul(big.NewInt(price), big.NewInt(totalDays-servedDays))
	v.Quo(v, big.NewInt(totalDays))
	return v.Int64()
}

// revokeUnlimitedTx revokes the account's active or future unrevoked
// Unlimited fee charges (or only chargeID when > 0) inside the caller's
// BEGIN IMMEDIATE transaction and returns how many it revoked and how many
// credits it restored, per mode. It never touches paid_credits or crypto headroom,
// and records billing compat floor 11 before the first revocation row.
//
// Operator calls (actor operator) restoring nothing are refused on an account
// with Stripe card payments unless the reason is operator_abuse: a card refund
// goes through Stripe, whose charge.refunded handler revokes and restores
// against the refund. Operator restores are refused while the account has an
// open Stripe dispute or owes a clawback; Stripe callers deduct from the
// restore in the same transaction, so they bypass that check.
func revokeUnlimitedTx(ctx context.Context, conn *sql.Conn, accountID string, chargeID int64, funding, reason, actor string, mode unlimitedRestoreMode, idempotencyKey string, now time.Time) (int64, int64, error) {
	nowMs := now.UnixMilli()
	q := `
SELECT id, price_credits, period_start_ms, period_end_ms, funding FROM plan_fee_charges
 WHERE account_id = ? AND tier = 'unlimited' AND period_end_ms > ? AND ` + unrevokedFeeSQL
	args := []any{accountID, nowMs}
	if funding != "" {
		q += ` AND funding = ?`
		args = append(args, funding)
	}
	if chargeID > 0 {
		q += ` AND id = ?`
		args = append(args, chargeID)
	}
	q += ` ORDER BY period_start_ms DESC, id DESC`
	rows, err := conn.QueryContext(ctx, q, args...)
	if err != nil {
		return 0, 0, fmt.Errorf("unlimited plan: revoke lookup: %w", err)
	}
	type feeRow struct {
		id, price, startMs, endMs int64
		funding                   string
	}
	var fees []feeRow
	for rows.Next() {
		var f feeRow
		if err := rows.Scan(&f.id, &f.price, &f.startMs, &f.endMs, &f.funding); err != nil {
			_ = rows.Close()
			return 0, 0, fmt.Errorf("unlimited plan: revoke scan: %w", err)
		}
		fees = append(fees, f)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, 0, fmt.Errorf("unlimited plan: revoke iter: %w", err)
	}
	_ = rows.Close()
	if len(fees) == 0 {
		return 0, 0, nil
	}
	if chargeID > 0 {
		// Revoking one period must not leave a later unrevoked one behind it,
		// or the account would report no plan while it cannot buy one either.
		var later int
		if err := conn.QueryRowContext(ctx, `
SELECT EXISTS(SELECT 1 FROM plan_fee_charges
 WHERE account_id = ? AND tier = 'unlimited' AND id <> ?
   AND period_start_ms > (SELECT period_start_ms FROM plan_fee_charges WHERE id = ?)
   AND `+unrevokedFeeSQL+`)`, accountID, chargeID, chargeID).Scan(&later); err != nil {
			return 0, 0, fmt.Errorf("unlimited plan: revoke later-period lookup: %w", err)
		}
		if later == 1 {
			return 0, 0, ErrUnlimitedRevokeOrder
		}
	}
	if actor == UnlimitedRevokeActorOperator {
		if mode == unlimitedRestoreNone && reason != UnlimitedRevokeReasonOperatorAbuse {
			var hasStripe int
			if err := conn.QueryRowContext(ctx, `
SELECT EXISTS(SELECT 1 FROM prepaid_stripe_payments WHERE account_id = ?)`, accountID).Scan(&hasStripe); err != nil {
				return 0, 0, fmt.Errorf("unlimited plan: stripe payment lookup: %w", err)
			}
			if hasStripe == 1 {
				return 0, 0, ErrUnlimitedUseStripeRefund
			}
		}
		if mode != unlimitedRestoreNone {
			bal, err := prepaidBalance(ctx, conn, accountID)
			if err != nil {
				return 0, 0, err
			}
			if bal.StripeBlocked() {
				return 0, 0, ErrUnlimitedRestoreBlocked
			}
		}
	}
	if err := recordBillingCompatFloorExec(ctx, conn, billingCompatContractUnlimitedRevocation); err != nil {
		return 0, 0, fmt.Errorf("unlimited plan: record billing compat floor: %w", err)
	}

	stamp := now.UTC().Format(time.RFC3339Nano)
	var restored int64
	for _, f := range fees {
		var credits int64
		switch mode {
		case unlimitedRestoreFull:
			credits = f.price
		case unlimitedRestoreUnused:
			credits = unusedUnlimitedFee(f.price, f.startMs, f.endMs, nowMs)
		}
		key := idempotencyKey
		if f.funding == UnlimitedFundingStripe {
			credits = 0
			if key != "" && mode != unlimitedRestoreNone {
				key += unlimitedStripeRestoreSuffix
			}
		}
		if _, err := conn.ExecContext(ctx, `
INSERT INTO plan_fee_revocations (charge_id, account_id, reason, restore_credits, actor, idempotency_key, created_at_utc)
VALUES (?, ?, ?, ?, ?, ?, ?)`, f.id, accountID, reason, credits, actor, key, stamp); err != nil {
			return 0, 0, fmt.Errorf("unlimited plan: insert revocation: %w", err)
		}
		restored += credits
	}
	return int64(len(fees)), restored, nil
}
