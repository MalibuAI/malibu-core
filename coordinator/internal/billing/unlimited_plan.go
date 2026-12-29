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

// Unlimited Plan: a flat monthly fee per seat (1 to 5 agents; 5 concurrent
// request slots per seat) for unmetered use of one routed model. Every limit
// scales with the seat count. Unlike the deposit plans in plans.go, the fee is consumed: it is
// recorded in the append-only plan_fee_charges ledger. Balance-funded rows are
// counted as spent in prepaidBalance, so the same credits can never also pay
// for other models. Rows with funding stripe_subscription grant the same
// entitlement but are excluded from prepaid balance and crypto headroom, as
// are free operator_grant rows (unlimited_grant.go).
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
    price_credits INTEGER NOT NULL CHECK(price_credits >= 0 AND (price_credits = 0) = (funding = 'operator_grant')),
    agents INTEGER NOT NULL DEFAULT 1 CHECK(agents BETWEEN 1 AND 5),
    funding TEXT NOT NULL DEFAULT 'balance' CHECK(funding IN ('balance','stripe_subscription','operator_grant')),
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
-- unlimited_pace is the slow-lane pacing state. Legacy clock (burst 0): past
-- the daily allowance a covered request is admitted only once now >=
-- next_admit_ms, and each close in the slow lane pushes next_admit_ms forward
-- by its units at the current slow-lane pace. Token bucket (burst > 0):
-- balance_units as of updated_ms (refilled lazily at the pace, at most the
-- burst; negative is carried debt) and ewma_units, the moving average of the
-- account's request sizes; next_admit_ms then mirrors when the balance is
-- next positive, and mirror_next_ms records the value the bucket wrote, so
-- clock debt another writer adds past it is counted. deferred_units is debt a
-- close spread out instead of taking from the balance at once
-- (slow_lane_close_debit_cap_s); while it is owed the balance gets half the
-- refill and the rest repays it. The bucket columns are added by
-- ensureUnlimitedPaceColumns.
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
CREATE TABLE IF NOT EXISTS unlimited_usage_daily (
    account_id TEXT NOT NULL,
    cycle_start_ms INTEGER NOT NULL,
    fair_use_units INTEGER NOT NULL DEFAULT 0 CHECK(fair_use_units >= 0),
    PRIMARY KEY(account_id, cycle_start_ms)
);

-- Card subscriptions. Creating these empty tables does not raise the compat
-- floor; the first inserted row records contract 13.
CREATE TABLE IF NOT EXISTS unlimited_subscriptions (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    account_id TEXT NOT NULL,
    stripe_subscription_id TEXT NOT NULL UNIQUE,
    stripe_customer_id TEXT NOT NULL DEFAULT '',
    mode TEXT NOT NULL CHECK(mode IN ('trial','monthly','annual')),
    agents INTEGER NOT NULL CHECK(agents BETWEEN 1 AND 5),
    status TEXT NOT NULL CHECK(status IN ('incomplete','trialing','active','past_due','canceled','unpaid','paused')),
    trial_end_ms INTEGER NOT NULL DEFAULT 0,
    current_period_start_ms INTEGER NOT NULL DEFAULT 0,
    current_period_end_ms INTEGER NOT NULL DEFAULT 0,
    cancel_at_period_end INTEGER NOT NULL DEFAULT 0 CHECK(cancel_at_period_end IN (0,1)),
    cancel_requested_at_ms INTEGER NOT NULL DEFAULT 0,
    canceled_at_ms INTEGER NOT NULL DEFAULT 0,
    attribution_src TEXT NOT NULL DEFAULT '',
    referral_code TEXT NOT NULL DEFAULT '',
    created_at_utc TEXT NOT NULL,
    updated_at_utc TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_unlimited_subscriptions_account ON unlimited_subscriptions(account_id);
CREATE TABLE IF NOT EXISTS unlimited_paced_hourly (
    account_id TEXT NOT NULL,
    hour_bucket_ms INTEGER NOT NULL,
    paced_count INTEGER NOT NULL DEFAULT 0 CHECK(paced_count >= 0),
    long_wait_count INTEGER NOT NULL DEFAULT 0 CHECK(long_wait_count >= 0),
    max_retry_after_ms INTEGER NOT NULL DEFAULT 0 CHECK(max_retry_after_ms >= 0),
    last_paced_at_ms INTEGER NOT NULL DEFAULT 0 CHECK(last_paced_at_ms >= 0),
    PRIMARY KEY(account_id, hour_bucket_ms)
);
CREATE INDEX IF NOT EXISTS idx_unlimited_paced_hourly_bucket ON unlimited_paced_hourly(hour_bucket_ms);
CREATE TABLE IF NOT EXISTS unlimited_subscription_events (
    event_id TEXT PRIMARY KEY,
    stripe_subscription_id TEXT NOT NULL,
    account_id TEXT NOT NULL,
    event_type TEXT NOT NULL,
    status TEXT NOT NULL,
    cancel_at_period_end INTEGER NOT NULL DEFAULT 0 CHECK(cancel_at_period_end IN (0, 1)),
    agents INTEGER NOT NULL DEFAULT 1,
    canceled_at_ms INTEGER NOT NULL DEFAULT 0,
    cancel_at_ms INTEGER NOT NULL DEFAULT 0,
    event_created_ms INTEGER NOT NULL DEFAULT 0,
    recorded_at_utc TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_unlimited_sub_events_sub ON unlimited_subscription_events(stripe_subscription_id, event_created_ms);
CREATE INDEX IF NOT EXISTS idx_unlimited_sub_events_account ON unlimited_subscription_events(account_id, event_created_ms);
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
	UnlimitedMaxAgents = 5
	// unlimitedLegacyMaxAgents is the seat ceiling enforced by contract-18 and
	// earlier binaries; writing agents above it records compat floor 19.
	unlimitedLegacyMaxAgents = 2
	// UnlimitedSlotsPerSeat is the number of concurrent streams included per seat.
	UnlimitedSlotsPerSeat = 5
	// UnlimitedMaxConcurrentSlots is the largest per-account in-flight limit
	// the gateway enforces on requests billed under the plan.
	UnlimitedMaxConcurrentSlots = UnlimitedMaxAgents * UnlimitedSlotsPerSeat
	// unlimitedLegacyAgents is the agents value of fee rows written before
	// the agents column existed ($25 periods sold with 2 slots): legacy
	// subscribers map to 1 seat (= UnlimitedSlotsPerSeat slots) and
	// renew at 1 seat, at the current UnlimitedPriceCredits.
	unlimitedLegacyAgents = 1
	// UnlimitedMaxPaceDebt caps how far one close can push the legacy
	// slow-lane clock ahead of now (burst 0), so a single huge request never
	// locks an account out for more than an hour. The token bucket carries
	// all debt.
	UnlimitedMaxPaceDebt = time.Hour
	// UnlimitedMaxReportedWait is the longest wait a paced refusal reports
	// (unlimited_plan.slow_lane_max_reported_wait_s may lower it). It never
	// caps the debt.
	UnlimitedMaxReportedWait = time.Hour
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
	// while the account is frozen, has an open Stripe dispute or owes a
	// clawback.
	ErrUnlimitedRestoreBlocked = errors.New("plans: unlimited fee restore blocked by account freeze, stripe dispute or clawback")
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

// Daily allowance reset modes (UnlimitedStatus.DailyResetMode and
// config.UnlimitedPlanConfig.DailyResetMode).
const (
	UnlimitedDailyResetFixed   = "fixed"
	UnlimitedDailyResetRolling = "rolling"
)

func unlimitedDailyResetMode(cfg config.UnlimitedPlanConfig) string {
	if cfg.DailyResetMode == UnlimitedDailyResetRolling {
		return UnlimitedDailyResetRolling
	}
	return UnlimitedDailyResetFixed
}

// UnlimitedAdmit is what admission decided for a covered request.
type UnlimitedAdmit struct {
	Applied bool
	Agents  int
	// Lane is UnlimitedLaneFast or UnlimitedLaneSlow when Applied. With
	// ErrUnlimitedSlotsBusy (Applied false) it is the lane the refused
	// request is in, for the I.17 overflow rule; empty on other refusals.
	Lane string
	// DailyResetMs: see UnlimitedStatus.DailyResetUTC (0 when unknown).
	DailyResetMs int64
	// ProvisionalUnits is the slow-lane bucket charge the hold reserves while
	// open (routed_holds.unlimited_provisional_units; 0 on the legacy clock).
	ProvisionalUnits int64
	// OfflineUnits is, on a fast-lane admit, the fair-use units left before
	// the daily or period allowance after every open hold's worst case and
	// this request's (math.MaxInt64 when neither allowance is set); 0 on
	// the slow lane. A gateway may admit Unlimited requests offline within
	// it (SPEC-005 §2.1d item 6).
	OfflineUnits int64
}

// Closed-vocabulary internal pace reasons attached to UnlimitedPaceError for
// operator telemetry and gateway busy-retry classification (never sent to
// buyer-facing responses).
const (
	UnlimitedPaceReasonDailyBoundaryOpenHold = "daily_boundary_open_hold"
	UnlimitedPaceReasonSlowLaneInflight      = "slow_lane_inflight"
	UnlimitedPaceReasonSlowLaneProvisional   = "slow_lane_provisional"
	UnlimitedPaceReasonSlowLaneBucket        = "slow_lane_bucket"
	UnlimitedPaceReasonSlowLaneClock         = "slow_lane_clock"
)

// UnlimitedPaceReasons enumerates every valid closed-vocabulary pace reason.
// Keep in sync with gateway/internal/router/unlimited_plan.go
// (normalizeInternalPaceReason, isBusyPaceReason).
var UnlimitedPaceReasons = []string{
	UnlimitedPaceReasonDailyBoundaryOpenHold,
	UnlimitedPaceReasonSlowLaneInflight,
	UnlimitedPaceReasonSlowLaneProvisional,
	UnlimitedPaceReasonSlowLaneBucket,
	UnlimitedPaceReasonSlowLaneClock,
}

// NormalizeUnlimitedPaceReason maps any non-canonical or empty pace reason to
// "unknown" so Prometheus label cardinality stays strictly bounded.
func NormalizeUnlimitedPaceReason(reason string) string {
	switch reason {
	case UnlimitedPaceReasonDailyBoundaryOpenHold,
		UnlimitedPaceReasonSlowLaneInflight,
		UnlimitedPaceReasonSlowLaneProvisional,
		UnlimitedPaceReasonSlowLaneBucket,
		UnlimitedPaceReasonSlowLaneClock:
		return reason
	default:
		return "unknown"
	}
}

// UnlimitedPaceError is returned by admission while the account is in the
// slow lane and its pacing clock is ahead of now.
type UnlimitedPaceError struct {
	// RetryAfter is how long until the next covered request is admitted.
	RetryAfter time.Duration
	// Reason is a closed-vocabulary internal classification of why the
	// request was paced (never exposed to buyers).
	Reason string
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
	WalletEnabled             bool     `json:"wallet_enabled"`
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
	// TrialCardRefusedUTC is when a trial payment of this account was last
	// refused because its card already had a trial on another account, for
	// UnlimitedTrialCardRefusalTTL. It is set while TrialEligible, and while the
	// refused payment's own trial subscription is still incomplete.
	TrialCardRefusedUTC string `json:"trial_card_refused_utc,omitempty"`
	// SubscriptionMode and SubscriptionSeats describe the newest card
	// subscription (seats there may differ from Agents until the next
	// renewal after a seat decrease).
	SubscriptionMode  string `json:"subscription_mode,omitempty"`
	SubscriptionSeats int    `json:"subscription_seats,omitempty"`
	// Lane is the daily lane of covered requests while Active: "fast" (within
	// the daily allowance), "slow" (paced slow lane) or "metered" (billed at
	// normal rates). DailyResetUTC is, in "fixed" mode, the next fixed 24-hour
	// reset timestamp anchored to period_start_ms (always populated while
	// Active and daily allowance > 0, even at zero usage); in "rolling" mode,
	// in the slow or metered-by-day lane, when full speed returns if nothing
	// more is used, and in the fast lane when the oldest counted usage leaves
	// the rolling 24-hour window.
	Lane           string `json:"lane,omitempty"`
	DailyResetMode string `json:"daily_reset_mode,omitempty"`
	DailyResetUTC  string `json:"daily_reset_utc,omitempty"`
	// DailyResetRolloffUnits is how many weighted units reset or leave the
	// daily window by DailyResetUTC (assuming no new usage): in "fixed" mode,
	// the current day's total usage; in "rolling" mode, the oldest counted
	// hour bucket in the fast lane, or the cumulative oldest buckets that roll
	// off to bring usage back under the daily allowance in the slow or
	// metered-by-day lane. Zero when DailyResetUTC is empty or there is no
	// usage. In "fixed" mode, DailyResetMode, DailyResetUTC, and
	// DailyResetRolloffUnits are omitted when FairUseUnitsPerDay is 0, and
	// DailyResetUTC / DailyResetRolloffUnits are omitted when the period
	// ceiling is exceeded.
	DailyResetRolloffUnits int64 `json:"daily_reset_rolloff_units,omitempty"`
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
	// Fee rows written before agents existed represent 1 seat
	// (UnlimitedSlotsPerSeat slots), so active buyers keep one seat and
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
				if _, err := conn.ExecContext(ctx, `ALTER TABLE plan_fee_charges ADD COLUMN agents INTEGER NOT NULL DEFAULT 1 CHECK(agents BETWEEN 1 AND 5)`); err != nil {
					return fmt.Errorf("unlimited plan: migrate plan_fee_charges.agents: %w", err)
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	if err := s.ensureUnlimitedAgentsCheck(ctx); err != nil {
		return err
	}
	if err := s.ensureUnlimitedPaceColumns(ctx); err != nil {
		return err
	}
	if err := s.ensureUnlimitedDailyBackfill(ctx); err != nil {
		return err
	}
	if err := s.ensureUnlimitedSubscriptionTelemetryColumns(ctx); err != nil {
		return err
	}
	if err := s.ensureUnlimitedPlanFunding(ctx); err != nil {
		return err
	}
	if err := s.ensureUnlimitedGrants(ctx); err != nil {
		return err
	}
	if err := s.ensureUnlimitedTrialCards(ctx); err != nil {
		return err
	}
	if err := s.ensureUnlimitedInvoicePromoColumns(ctx); err != nil {
		return err
	}
	return s.ensurePromoCodeTables(ctx)
}

const (
	unlimitedAgentsCheckV1 = "CHECK(agents IN (1,2))"
	unlimitedAgentsCheckV2 = "CHECK(agents BETWEEN 1 AND 5)"
)

// ensureUnlimitedAgentsCheck widens the legacy CHECK(agents IN (1,2))
// constraints on plan_fee_charges and unlimited_subscriptions to
// CHECK(agents BETWEEN 1 AND 5) without bumping billing_compat_floor at startup, so
// rollback to contract 18 stays safe until a row with agents > 2 is written.
func (s *Store) ensureUnlimitedAgentsCheck(ctx context.Context) error {
	return s.widenSchemaChecks(ctx, []schemaCheckWidening{
		{table: "plan_fee_charges", from: unlimitedAgentsCheckV1, to: unlimitedAgentsCheckV2},
		{table: "unlimited_subscriptions", from: unlimitedAgentsCheckV1, to: unlimitedAgentsCheckV2},
	}, 0)
}

// ensureUnlimitedSubscriptionTelemetryColumns adds cancel timestamp columns
// to unlimited_subscriptions without bumping billing_compat_floor, so older
// binaries remain safe to read and update existing rows.
func (s *Store) ensureUnlimitedSubscriptionTelemetryColumns(ctx context.Context) error {
	for _, item := range []struct{ column, sql string }{
		{"cancel_requested_at_ms", `ALTER TABLE unlimited_subscriptions ADD COLUMN cancel_requested_at_ms INTEGER NOT NULL DEFAULT 0`},
		{"canceled_at_ms", `ALTER TABLE unlimited_subscriptions ADD COLUMN canceled_at_ms INTEGER NOT NULL DEFAULT 0`},
	} {
		exists, err := s.columnExists(ctx, "unlimited_subscriptions", item.column)
		if err != nil {
			return fmt.Errorf("unlimited plan: check unlimited_subscriptions.%s: %w", item.column, err)
		}
		if exists {
			continue
		}
		if err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
			inTxExists, err := tableHasColumn(ctx, conn, "unlimited_subscriptions", item.column)
			if err != nil {
				return fmt.Errorf("unlimited plan: recheck unlimited_subscriptions.%s: %w", item.column, err)
			}
			if inTxExists {
				return nil
			}
			if _, err := conn.ExecContext(ctx, item.sql); err != nil {
				return fmt.Errorf("unlimited plan: migrate unlimited_subscriptions.%s: %w", item.column, err)
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

func tableHasColumn(ctx context.Context, q allowanceDB, table, column string) (bool, error) {
	rows, err := q.QueryContext(ctx, `SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return false, err
		}
		if name == column {
			return true, nil
		}
	}
	return false, rows.Err()
}

const (
	unlimitedLongPaceWaitThresholdMs int64 = 210_000
	unlimitedPacedRetentionMs        int64 = 90 * 24 * unlimitedHourMs
	unlimitedPacedFlushChunkSize           = 256
	unlimitedPacedPruneBatchLimit          = 1000
)

// UnlimitedPacedBatchEntry holds coalesced slow-lane paced refusal counts for
// one (account_id, hour_bucket_ms) bucket.
type UnlimitedPacedBatchEntry struct {
	AccountID       string
	HourBucketMs    int64
	PacedCount      int64
	LongWaitCount   int64
	MaxRetryAfterMs int64
	LastPacedAtMs   int64
}

// FlushUnlimitedPacedRefusals writes a batch of coalesced slow-lane refusal
// buckets in chunked transactions and separately prunes a bounded batch of
// buckets older than 90 days (at most once per hour).
func (s *Store) FlushUnlimitedPacedRefusals(ctx context.Context, entries []UnlimitedPacedBatchEntry, now time.Time) error {
	if len(entries) == 0 {
		return nil
	}
	valid := make([]UnlimitedPacedBatchEntry, 0, len(entries))
	for _, e := range entries {
		accountID := unlimTrim(e.AccountID)
		if !unlimitedAccountIDPattern.MatchString(accountID) || e.PacedCount <= 0 || e.HourBucketMs < 0 {
			continue
		}
		valid = append(valid, UnlimitedPacedBatchEntry{
			AccountID:       accountID,
			HourBucketMs:    unlimitedHourBucketMs(e.HourBucketMs),
			PacedCount:      e.PacedCount,
			LongWaitCount:   min(max(e.LongWaitCount, 0), e.PacedCount),
			MaxRetryAfterMs: max(e.MaxRetryAfterMs, 0),
			LastPacedAtMs:   max(e.LastPacedAtMs, 0),
		})
	}
	if len(valid) == 0 {
		return nil
	}
	for start := 0; start < len(valid); start += unlimitedPacedFlushChunkSize {
		chunk := valid[start:min(start+unlimitedPacedFlushChunkSize, len(valid))]
		if err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
			for _, e := range chunk {
				if _, err := conn.ExecContext(ctx, `
INSERT INTO unlimited_paced_hourly (account_id, hour_bucket_ms, paced_count, long_wait_count, max_retry_after_ms, last_paced_at_ms)
VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT(account_id, hour_bucket_ms) DO UPDATE SET
    paced_count = unlimited_paced_hourly.paced_count + excluded.paced_count,
    long_wait_count = unlimited_paced_hourly.long_wait_count + excluded.long_wait_count,
    max_retry_after_ms = MAX(unlimited_paced_hourly.max_retry_after_ms, excluded.max_retry_after_ms),
    last_paced_at_ms = MAX(unlimited_paced_hourly.last_paced_at_ms, excluded.last_paced_at_ms)`,
					e.AccountID, e.HourBucketMs, e.PacedCount, e.LongWaitCount, e.MaxRetryAfterMs, e.LastPacedAtMs); err != nil {
					return uErr("flush paced refusals", err)
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	nowMs := utcNow(now).UnixMilli()
	cutoffMs := unlimitedHourBucketMs(nowMs - unlimitedPacedRetentionMs)
	prevPrune := s.lastPacedPruneMs.Load()
	if prevPrune == 0 || nowMs-prevPrune >= unlimitedHourMs || prevPrune-nowMs >= unlimitedHourMs {
		if s.lastPacedPruneMs.CompareAndSwap(prevPrune, nowMs) {
			if pruneErr := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
				if _, err := conn.ExecContext(ctx, `DELETE FROM unlimited_paced_hourly WHERE rowid IN (SELECT rowid FROM unlimited_paced_hourly WHERE hour_bucket_ms < ? LIMIT ?)`, cutoffMs, unlimitedPacedPruneBatchLimit); err != nil {
					return uErr("prune paced refusals", err)
				}
				return nil
			}); pruneErr != nil {
				s.lastPacedPruneMs.CompareAndSwap(nowMs, prevPrune)
			}
		}
	}
	return nil
}

// RecordUnlimitedPacedRefusal records one slow-lane paced refusal for
// accountID in the hourly unlimited_paced_hourly rollup. Waits strictly above
// unlimitedLongPaceWaitThresholdMs (the gateway's default hold) also increment
// long_wait_count.
func (s *Store) RecordUnlimitedPacedRefusal(ctx context.Context, accountID string, retryAfterMs int64, now time.Time) error {
	accountID = unlimTrim(accountID)
	if !unlimitedAccountIDPattern.MatchString(accountID) {
		return ErrPlanInvalidInput
	}
	if retryAfterMs < 0 {
		retryAfterMs = 0
	}
	nowMs := utcNow(now).UnixMilli()
	var longWait int64
	if retryAfterMs > unlimitedLongPaceWaitThresholdMs {
		longWait = 1
	}
	return s.FlushUnlimitedPacedRefusals(ctx, []UnlimitedPacedBatchEntry{{
		AccountID:       accountID,
		HourBucketMs:    unlimitedHourBucketMs(nowMs),
		PacedCount:      1,
		LongWaitCount:   longWait,
		MaxRetryAfterMs: retryAfterMs,
		LastPacedAtMs:   nowMs,
	}}, now)
}

// ensureUnlimitedPaceColumns adds the token-bucket columns to unlimited_pace.
// A binary that predates them keeps reading and writing next_admit_ms, which
// the bucket mirrors, so the columns record no compat floor. A binary that
// predates deferred_units leaves it untouched: the debt in it waits there,
// unapplied, until a binary that reads it runs again (never forgiven).
func (s *Store) ensureUnlimitedPaceColumns(ctx context.Context) error {
	for _, item := range []struct{ column, sql string }{
		{"balance_units", `ALTER TABLE unlimited_pace ADD COLUMN balance_units INTEGER NOT NULL DEFAULT 0`},
		{"updated_ms", `ALTER TABLE unlimited_pace ADD COLUMN updated_ms INTEGER NOT NULL DEFAULT 0`},
		{"ewma_units", `ALTER TABLE unlimited_pace ADD COLUMN ewma_units INTEGER NOT NULL DEFAULT 0 CHECK(ewma_units >= 0)`},
		{"mirror_next_ms", `ALTER TABLE unlimited_pace ADD COLUMN mirror_next_ms INTEGER NOT NULL DEFAULT 0`},
		{"deferred_units", `ALTER TABLE unlimited_pace ADD COLUMN deferred_units INTEGER NOT NULL DEFAULT 0 CHECK(deferred_units >= 0)`},
		{"legacy_updated_ms", `ALTER TABLE unlimited_pace ADD COLUMN legacy_updated_ms INTEGER NOT NULL DEFAULT 0`},
	} {
		exists, err := s.columnExists(ctx, "unlimited_pace", item.column)
		if err != nil {
			return fmt.Errorf("unlimited plan: check unlimited_pace.%s: %w", item.column, err)
		}
		if exists {
			continue
		}
		if _, err := s.db.ExecContext(ctx, item.sql); err != nil {
			return fmt.Errorf("unlimited plan: migrate unlimited_pace.%s: %w", item.column, err)
		}
	}
	return nil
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
	chargeID       int64
	idempotencyKey string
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
SELECT id, idempotency_key, model, period_start_ms, period_end_ms, agents
  FROM plan_fee_charges
 WHERE account_id = ? AND tier = 'unlimited' AND period_start_ms <= ? AND period_end_ms > ?
   AND `+unrevokedFeeSQL+`
 ORDER BY period_start_ms DESC, id DESC
 LIMIT 1`, accountID, nowMs, nowMs).Scan(&cur.chargeID, &cur.idempotencyKey, &cur.model, &cur.startMs, &cur.endMs, &cur.agents)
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

// ensureUnlimitedDailyBackfill performs a one-time idempotent backfill of
// the current fixed daily cycle from unlimited_usage_hourly when upgrading an
// existing database whose unlimited_usage_daily table is empty. It only reads
// hourly buckets at or after cycleStartMs so pre-period trial usage is never
// pulled into a paid cycle.
func (s *Store) ensureUnlimitedDailyBackfill(ctx context.Context) error {
	var hasDaily, hasHourly int
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM unlimited_usage_daily LIMIT 1)`).Scan(&hasDaily); err != nil {
		return fmt.Errorf("unlimited plan: check daily backfill: %w", err)
	}
	if hasDaily == 1 {
		return nil
	}
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM unlimited_usage_hourly LIMIT 1)`).Scan(&hasHourly); err != nil {
		return fmt.Errorf("unlimited plan: check hourly for daily backfill: %w", err)
	}
	if hasHourly == 0 {
		return nil
	}
	nowMs := time.Now().UTC().UnixMilli()
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		var inTxDaily int
		if err := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM unlimited_usage_daily LIMIT 1)`).Scan(&inTxDaily); err != nil {
			return fmt.Errorf("unlimited plan: recheck daily backfill: %w", err)
		}
		if inTxDaily == 1 {
			return nil
		}
		type activeRow struct {
			accountID string
			period    unlimitedPeriod
		}
		rows, err := conn.QueryContext(ctx, `
SELECT account_id, id, idempotency_key, model, period_start_ms, period_end_ms, agents
  FROM plan_fee_charges
 WHERE tier = 'unlimited' AND period_start_ms <= ? AND period_end_ms > ?
   AND `+unrevokedFeeSQL+`
 ORDER BY period_start_ms DESC, id DESC`, nowMs, nowMs)
		if err != nil {
			return fmt.Errorf("unlimited plan: daily backfill periods: %w", err)
		}
		seen := make(map[string]bool)
		var active []activeRow
		for rows.Next() {
			var r activeRow
			if err := rows.Scan(&r.accountID, &r.period.chargeID, &r.period.idempotencyKey, &r.period.model, &r.period.startMs, &r.period.endMs, &r.period.agents); err != nil {
				_ = rows.Close()
				return fmt.Errorf("unlimited plan: daily backfill scan: %w", err)
			}
			if seen[r.accountID] {
				continue
			}
			seen[r.accountID] = true
			active = append(active, r)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return fmt.Errorf("unlimited plan: daily backfill iter: %w", err)
		}
		_ = rows.Close()
		for _, r := range active {
			anchor, err := unlimitedFixedCycleAnchorTx(ctx, conn, r.accountID, r.period)
			if err != nil {
				return err
			}
			cycleStartMs, _ := unlimitedFixedDailyCycle(anchor, nowMs)
			if cycleStartMs <= 0 {
				continue
			}
			var total int64
			hRows, err := conn.QueryContext(ctx, `
SELECT fair_use_units FROM unlimited_usage_hourly
 WHERE account_id = ? AND hour_bucket_ms >= ?`, r.accountID, cycleStartMs)
			if err != nil {
				return fmt.Errorf("unlimited plan: daily backfill hourly lookup: %w", err)
			}
			for hRows.Next() {
				var u int64
				if err := hRows.Scan(&u); err != nil {
					_ = hRows.Close()
					return fmt.Errorf("unlimited plan: daily backfill hourly scan: %w", err)
				}
				if u > 0 {
					total = satAdd(total, u)
				}
			}
			if err := hRows.Err(); err != nil {
				_ = hRows.Close()
				return fmt.Errorf("unlimited plan: daily backfill hourly iter: %w", err)
			}
			_ = hRows.Close()
			if total <= 0 {
				continue
			}
			if _, err := conn.ExecContext(ctx, `
INSERT OR IGNORE INTO unlimited_usage_daily (account_id, cycle_start_ms, fair_use_units)
VALUES (?, ?, ?)`, r.accountID, cycleStartMs, total); err != nil {
				return fmt.Errorf("unlimited plan: daily backfill insert: %w", err)
			}
		}
		return nil
	})
}

// unlimitedFixedCycleAnchorTx returns the period start time anchoring fixed
// 24-hour daily cycles for cur. Annual card subscriptions are split into 12
// slices of ~30d10h ("stripe:<invoice_id>:<slice>"); anchoring all slices of
// the same invoice to slice 0 keeps reset time-of-day fixed across the year
// with no 10-hour double-reset or orphaned cross-slice rows.
func unlimitedFixedCycleAnchorTx(ctx context.Context, q allowanceDB, accountID string, cur unlimitedPeriod) (int64, error) {
	if cur.startMs <= 0 {
		return 0, nil
	}
	key := cur.idempotencyKey
	if strings.Contains(key, ":seat:") {
		var baseKey string
		err := q.QueryRowContext(ctx, `
SELECT idempotency_key
  FROM plan_fee_charges
 WHERE account_id = ? AND tier = 'unlimited' AND funding = ?
   AND period_start_ms = ? AND period_end_ms = ?
   AND instr(idempotency_key, ':seat:') = 0
   AND `+unrevokedFeeSQL+`
 ORDER BY id ASC LIMIT 1`, accountID, UnlimitedFundingStripe, cur.startMs, cur.endMs).Scan(&baseKey)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return 0, fmt.Errorf("unlimited plan: seat base anchor lookup: %w", err)
		}
		if err == nil {
			key = baseKey
		}
	}
	if strings.HasPrefix(key, "stripe:") && !strings.Contains(key, ":seat:") {
		if idx := strings.LastIndexByte(key, ':'); idx > len("stripe:")-1 {
			suffix := key[idx+1:]
			allDigits := len(suffix) > 0
			for i := 0; i < len(suffix); i++ {
				if suffix[i] < '0' || suffix[i] > '9' {
					allDigits = false
					break
				}
			}
			if allDigits && suffix != "0" {
				slice0Key := key[:idx] + ":0"
				var firstStart int64
				err := q.QueryRowContext(ctx, `
SELECT period_start_ms
  FROM plan_fee_charges
 WHERE account_id = ? AND tier = 'unlimited' AND funding = ? AND idempotency_key = ?
   AND `+unrevokedFeeSQL+`
 ORDER BY id ASC LIMIT 1`, accountID, UnlimitedFundingStripe, slice0Key).Scan(&firstStart)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return 0, fmt.Errorf("unlimited plan: annual anchor lookup: %w", err)
				}
				if err == nil && firstStart > 0 {
					return firstStart, nil
				}
			}
		}
	}
	return cur.startMs, nil
}

// unlimitedFixedDailyCycle returns the [cycleStartMs, cycleEndMs) 24-hour
// window anchored to periodStartMs that contains nowMs.
func unlimitedFixedDailyCycle(periodStartMs, nowMs int64) (cycleStartMs, cycleEndMs int64) {
	if periodStartMs <= 0 {
		return 0, 0
	}
	var dayIndex int64
	if nowMs > periodStartMs {
		dayIndex = (nowMs - periodStartMs) / unlimitedRollingDayMs
	}
	cycleStartMs = satAdd(periodStartMs, satMul(dayIndex, unlimitedRollingDayMs))
	cycleEndMs = satAdd(cycleStartMs, unlimitedRollingDayMs)
	return cycleStartMs, cycleEndMs
}

func unlimitedFixedDailyUsageTx(ctx context.Context, q allowanceDB, accountID string, cycleStartMs int64) (int64, error) {
	if cycleStartMs <= 0 {
		return 0, nil
	}
	var units int64
	err := q.QueryRowContext(ctx, `
SELECT fair_use_units
  FROM unlimited_usage_daily
 WHERE account_id = ? AND cycle_start_ms = ?`, accountID, cycleStartMs).Scan(&units)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("unlimited plan: daily cycle usage lookup: %w", err)
	}
	return max(units, 0), nil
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
	total, resetMs, _, err = unlimitedDailyWindowAfterTx(ctx, q, accountID, nowMs, limit, -1)
	return total, resetMs, err
}

func unlimitedDailyWindowAfterTx(ctx context.Context, q allowanceDB, accountID string, nowMs, limit, afterBucketMs int64) (total, resetMs, rolloffUnits int64, err error) {
	cutoffBucketMs := unlimitedHourBucketMs(nowMs - unlimitedRollingDayMs)
	var rows *sql.Rows
	if afterBucketMs >= 0 && afterBucketMs >= cutoffBucketMs {
		rows, err = q.QueryContext(ctx, `
SELECT hour_bucket_ms, fair_use_units
  FROM unlimited_usage_hourly
 WHERE account_id = ? AND hour_bucket_ms > ?
 ORDER BY hour_bucket_ms`, accountID, afterBucketMs)
	} else {
		rows, err = q.QueryContext(ctx, `
SELECT hour_bucket_ms, fair_use_units
  FROM unlimited_usage_hourly
 WHERE account_id = ? AND hour_bucket_ms >= ?
 ORDER BY hour_bucket_ms`, accountID, cutoffBucketMs)
	}
	if err != nil {
		return 0, 0, 0, fmt.Errorf("unlimited plan: daily usage lookup: %w", err)
	}
	defer rows.Close()

	type bucket struct{ hour, units int64 }
	var buckets []bucket
	for rows.Next() {
		var b bucket
		if err := rows.Scan(&b.hour, &b.units); err != nil {
			return 0, 0, 0, fmt.Errorf("unlimited plan: daily usage scan: %w", err)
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
		return 0, 0, 0, fmt.Errorf("unlimited plan: daily usage iter: %w", err)
	}
	if len(buckets) == 0 {
		return total, 0, 0, nil
	}
	const expireAfter = unlimitedRollingDayMs + unlimitedHourMs
	if limit <= 0 || total < limit {
		return total, buckets[0].hour + expireAfter, buckets[0].units, nil
	}
	left := total
	var rolloff int64
	for _, b := range buckets {
		if rolloff > math.MaxInt64-b.units {
			rolloff = math.MaxInt64
		} else {
			rolloff += b.units
		}
		left -= b.units
		if left < limit {
			return total, b.hour + expireAfter, rolloff, nil
		}
	}
	return total, buckets[len(buckets)-1].hour + expireAfter, rolloff, nil
}

// unlimitedTrialInvoiceMatchSQL matches a plan_fee_charges alias p against
// unlimited_subscription_invoices alias i for a $1 trial invoice. Filtering on
// i.account_id = p.account_id ensures SQLite resolves i through
// idx_unlimited_sub_invoices_account rather than scanning the invoices table.
const unlimitedTrialInvoiceMatchSQL = `i.account_id = p.account_id AND i.charge_id = p.id AND (i.invoice_kind = 'trial' OR (i.invoice_kind = '' AND i.amount_cents = ? AND instr(p.idempotency_key, ':seat:') = 0))`

func isUnlimitedTrialChargeTx(ctx context.Context, q allowanceDB, accountID string, chargeID int64, idempotencyKey string) (bool, error) {
	if chargeID <= 0 {
		return false, nil
	}
	var isTrial int
	if err := q.QueryRowContext(ctx, `
SELECT EXISTS(
  SELECT 1
    FROM unlimited_subscription_invoices i
   WHERE i.account_id = ?
     AND i.charge_id = ?
     AND (i.invoice_kind = 'trial' OR (i.invoice_kind = '' AND i.amount_cents = ? AND instr(?, ':seat:') = 0))
)`, accountID, chargeID, UnlimitedTrialFeeCents, idempotencyKey).Scan(&isTrial); err != nil {
		return false, fmt.Errorf("unlimited plan: trial charge lookup: %w", err)
	}
	return isTrial == 1, nil
}

func eligibleTrialCarryoverResetTx(ctx context.Context, q allowanceDB, accountID string, excludeChargeID, periodStartMs int64) (bool, error) {
	if periodStartMs <= 0 {
		return false, nil
	}
	var trialChargeID, trialStartMs, trialEndMs int64
	err := q.QueryRowContext(ctx, `
SELECT p.id, p.period_start_ms, p.period_end_ms
  FROM plan_fee_charges p
  JOIN unlimited_subscription_invoices i ON `+unlimitedTrialInvoiceMatchSQL+`
 WHERE p.account_id = ?
   AND p.tier = 'unlimited'
   AND NOT EXISTS (SELECT 1 FROM plan_fee_revocations r WHERE r.charge_id = p.id)
 ORDER BY p.period_end_ms DESC, p.id DESC
 LIMIT 1`, UnlimitedTrialFeeCents, accountID).Scan(&trialChargeID, &trialStartMs, &trialEndMs)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("unlimited plan: trial carryover lookup: %w", err)
	}
	if trialStartMs >= periodStartMs || trialEndMs <= periodStartMs-(unlimitedRollingDayMs+unlimitedHourMs) {
		return false, nil
	}
	var priorPaid int
	if excludeChargeID <= 0 {
		err = q.QueryRowContext(ctx, `
SELECT EXISTS(
  SELECT 1
    FROM plan_fee_charges p
   WHERE p.account_id = ?
     AND p.tier = 'unlimited'
     AND p.period_start_ms >= ?
     AND (p.id > ? OR NOT EXISTS (SELECT 1 FROM plan_fee_revocations r WHERE r.charge_id = p.id))
     AND NOT EXISTS (
       SELECT 1 FROM unlimited_subscription_invoices i
        WHERE `+unlimitedTrialInvoiceMatchSQL+`
     )
)`, accountID, trialStartMs, trialChargeID, UnlimitedTrialFeeCents).Scan(&priorPaid)
	} else {
		err = q.QueryRowContext(ctx, `
SELECT EXISTS(
  SELECT 1
    FROM plan_fee_charges p
   WHERE p.account_id = ?
     AND p.tier = 'unlimited'
     AND p.id <> ?
     AND p.period_start_ms >= ?
     AND (p.period_start_ms < ? OR (p.period_start_ms = ? AND EXISTS (SELECT 1 FROM plan_fee_revocations r WHERE r.charge_id = p.id)))
     AND (p.id > ? OR NOT EXISTS (SELECT 1 FROM plan_fee_revocations r WHERE r.charge_id = p.id))
     AND NOT EXISTS (
       SELECT 1 FROM unlimited_subscription_invoices i
        WHERE `+unlimitedTrialInvoiceMatchSQL+`
     )
)`, accountID, excludeChargeID, trialStartMs, periodStartMs, periodStartMs, trialChargeID, UnlimitedTrialFeeCents).Scan(&priorPaid)
	}
	if err != nil {
		return false, fmt.Errorf("unlimited plan: trial carryover prior paid check: %w", err)
	}
	return priorPaid == 0, nil
}

func clearUnlimitedTrialCarryoverTx(ctx context.Context, conn *sql.Conn, accountID string, periodStartMs int64, lazy bool) error {
	cutBucket := unlimitedHourBucketMs(periodStartMs)
	if _, err := conn.ExecContext(ctx, `
DELETE FROM unlimited_usage_hourly WHERE account_id = ? AND hour_bucket_ms <= ?`,
		accountID, cutBucket); err != nil {
		return fmt.Errorf("unlimited plan: clear trial hourly usage: %w", err)
	}
	if _, err := conn.ExecContext(ctx, `
DELETE FROM unlimited_usage_daily WHERE account_id = ? AND cycle_start_ms <= ?`,
		accountID, periodStartMs); err != nil {
		return fmt.Errorf("unlimited plan: clear trial daily usage: %w", err)
	}
	if lazy {
		if _, err := conn.ExecContext(ctx, `DELETE FROM unlimited_pace WHERE account_id = ? AND updated_ms < ? AND legacy_updated_ms < ?`, accountID, periodStartMs, periodStartMs); err != nil {
			return fmt.Errorf("unlimited plan: clear trial pace: %w", err)
		}
		return nil
	}
	if _, err := conn.ExecContext(ctx, `DELETE FROM unlimited_pace WHERE account_id = ?`, accountID); err != nil {
		return fmt.Errorf("unlimited plan: clear trial pace: %w", err)
	}
	return nil
}

// resetUnlimitedTrialCarryoverTx clears rolling 24-hour usage buckets and
// slow-lane pace debt left behind by an unrevoked $1 trial when the account
// enters its first paid Unlimited period immediately following that trial.
// Runs eagerly only when nowMs >= periodStartMs so an active trial is never
// reset early; early webhooks are cleared lazily on the first covered paid
// admission once periodStartMs arrives. Must run inside the caller's
// BEGIN IMMEDIATE transaction before inserting the newly granted paid
// plan_fee_charges row(s).
func resetUnlimitedTrialCarryoverTx(ctx context.Context, conn *sql.Conn, accountID string, periodStartMs, nowMs int64) error {
	if periodStartMs <= 0 || nowMs < periodStartMs {
		return nil
	}
	ok, err := eligibleTrialCarryoverResetTx(ctx, conn, accountID, 0, periodStartMs)
	if err != nil || !ok {
		return err
	}
	return clearUnlimitedTrialCarryoverTx(ctx, conn, accountID, periodStartMs, false)
}

func pendingTrialCarryoverResetTx(ctx context.Context, q allowanceDB, accountID string, cur unlimitedPeriod, nowMs, periodRequests int64) (bool, error) {
	if cur.startMs <= 0 || nowMs < cur.startMs || periodRequests > 0 {
		return false, nil
	}
	if periodRequests < 0 {
		var hasUsage int
		if err := q.QueryRowContext(ctx, `
SELECT EXISTS(
  SELECT 1
    FROM unlimited_usage
   WHERE account_id = ? AND period_start_ms = ? AND requests > 0
)`, accountID, cur.startMs).Scan(&hasUsage); err != nil {
			return false, fmt.Errorf("unlimited plan: trial carryover usage check: %w", err)
		}
		if hasUsage == 1 {
			return false, nil
		}
	}
	isTrial, err := isUnlimitedTrialChargeTx(ctx, q, accountID, cur.chargeID, cur.idempotencyKey)
	if err != nil || isTrial {
		return false, err
	}
	return eligibleTrialCarryoverResetTx(ctx, q, accountID, cur.chargeID, cur.startMs)
}

func trialSupersededByPaidTx(ctx context.Context, q allowanceDB, accountID string, cur unlimitedPeriod, effectiveMs int64) (bool, error) {
	isTrial, err := isUnlimitedTrialChargeTx(ctx, q, accountID, cur.chargeID, cur.idempotencyKey)
	if err != nil || !isTrial {
		return false, err
	}
	var superseded int
	if err := q.QueryRowContext(ctx, `
SELECT EXISTS(
  SELECT 1
    FROM plan_fee_charges p
   WHERE p.account_id = ?
     AND p.tier = 'unlimited'
     AND p.period_start_ms > ?
     AND p.period_start_ms <= ?
     AND NOT EXISTS (SELECT 1 FROM plan_fee_revocations r WHERE r.charge_id = p.id)
     AND NOT EXISTS (
       SELECT 1 FROM unlimited_subscription_invoices i
        WHERE `+unlimitedTrialInvoiceMatchSQL+`
     )
)`, accountID, cur.startMs, effectiveMs, UnlimitedTrialFeeCents).Scan(&superseded); err != nil {
		return false, fmt.Errorf("unlimited plan: trial superseded check: %w", err)
	}
	return superseded == 1, nil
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
	// Slow-lane token bucket (burst > 0); see slowLaneBucketOn.
	burst    int64
	inflight int
	provMin  int64
	provMax  int64
	// maxWaitMs caps the reported wait of a paced refusal, never the debt.
	maxWaitMs int64
	// Deferred-debt spreading (see deferOn): closeCapMs is how far below
	// zero, in refill time, one close may take the balance; deferredMax is
	// the deferred debt past which nothing is admitted.
	closeCapMs  int64
	deferredMax int64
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
		burst:         satMul(cfg.SlowLaneBurstUnits, n),
		inflight:      max(cfg.SlowLaneInflightPerSeat, 1) * max(agents, 1),
		provMin:       max(cfg.SlowLaneProvisionalMinUnits, 1),
		provMax:       max(cfg.SlowLaneProvisionalMaxUnits, cfg.SlowLaneProvisionalMinUnits, 1),
		maxWaitMs:     unlimitedMaxReportedWaitMs(cfg),
		closeCapMs:    satMul(max(cfg.SlowLaneCloseDebitCapS, 0), 1000),
		deferredMax:   satMul(unlimitedDeferredMaxPerSeat(cfg), n),
	}
}

func unlimitedDeferredMaxPerSeat(cfg config.UnlimitedPlanConfig) int64 {
	if cfg.SlowLaneDeferredMaxUnits > 0 {
		return cfg.SlowLaneDeferredMaxUnits
	}
	return config.DefaultSlowLaneDeferredMaxUnits
}

// deferOn reports whether slow-lane closes spread debt past the close cap
// into deferred_units instead of taking it from the balance at once.
func (l unlimitedLimits) deferOn() bool {
	return l.slowLaneBucketOn() && l.closeCapMs > 0
}

// closeCapUnits is how far below zero one close may take the balance at
// rate: one unit less than closeCapMs of refill at half the rate (the
// balance's share while deferred debt is owed), so the balance is positive
// again within closeCapMs and the wait fits a gateway hold of that length.
func (l unlimitedLimits) closeCapUnits(rate int64) int64 {
	return max(unlimitedRefillUnits(l.closeCapMs, rate/2)-1, 0)
}

func unlimitedMaxReportedWaitMs(cfg config.UnlimitedPlanConfig) int64 {
	maxMs := UnlimitedMaxReportedWait.Milliseconds()
	if s := cfg.SlowLaneMaxReportedWaitS; s > 0 && s*1000 < maxMs {
		return s * 1000
	}
	return maxMs
}

// slowLaneBucketOn reports whether the slow lane paces with the token bucket
// (debt carried, provisional charges at admit) instead of the legacy clock.
func (l unlimitedLimits) slowLaneBucketOn() bool {
	return l.slowLaneOn() && l.burst > 0
}

// provisionalUnits is the charge one open request reserves against the
// bucket: the account's moving average request size, clamped.
func (l unlimitedLimits) provisionalUnits(ewma int64) int64 {
	return min(max(ewma, l.provMin), l.provMax)
}

// admitProvisionalUnits is the provisional charge of an incoming request on
// the bucket: provisionalUnits, never above the request's own worst case
// when that is known (incomingUnits > 0).
func (l unlimitedLimits) admitProvisionalUnits(ewma, incomingUnits int64) int64 {
	p := l.provisionalUnits(ewma)
	if incomingUnits > 0 {
		p = min(p, incomingUnits)
	}
	return p
}

// dailyBoundaryWait reports whether, inside the daily allowance, a request
// waits for open holds to settle (UnlimitedPaceReasonDailyBoundaryOpenHold):
// another hold is open and units (open holds' plus this request's: worst
// cases on the legacy clock, provisional charges on the bucket) exceed what
// is left of the allowance. One test for both admit paths and the ceiling's
// lane hint.
func (l unlimitedLimits) dailyBoundaryWait(openCount int, units, dailyUnits int64) bool {
	return openCount > 0 && units > l.dailyUnits-dailyUnits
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

// unlimitedPaceRow is one unlimited_pace row (zero when absent).
type unlimitedPaceRow struct {
	found       bool
	nextAdmitMs int64
	balance     int64
	updatedMs   int64
	ewma        int64
	// mirrorMs is the next_admit_ms the bucket last wrote (0 when it never
	// has).
	mirrorMs int64
	// deferred is the deferred debt (deferred_units).
	deferred int64
	// legacyUpdatedMs records the last legacy-clock write timestamp when
	// updatedMs is 0 (burst == 0).
	legacyUpdatedMs int64
}

// paceLastMs returns the last write timestamp for either the token bucket
// (updatedMs > 0) or the legacy clock (legacyUpdatedMs > 0).
func (r unlimitedPaceRow) paceLastMs() int64 {
	if r.updatedMs > 0 {
		return r.updatedMs
	}
	return r.legacyUpdatedMs
}

// resetForFixedCycle clears slow-lane debt from a previous fixed daily cycle
// while preserving ewma (the moving average request size).
//
// On the token bucket (updated_ms > 0) and legacy clock (legacy_updated_ms > 0),
// any row last written before cycleStartMs resets completely to a full burst
// with zero deferred debt and zero next_admit_ms. On pre-migration legacy rows
// (both timestamps 0), clear once next_admit_ms precedes cycleStartMs so
// in-cycle legacy debt is never wiped.
func (r unlimitedPaceRow) resetForFixedCycle(cycleStartMs, burst int64) unlimitedPaceRow {
	if !r.found || cycleStartMs <= 0 {
		return r
	}
	if lastMs := r.paceLastMs(); lastMs > 0 {
		if lastMs < cycleStartMs {
			return unlimitedPaceRow{found: true, balance: burst, ewma: r.ewma}
		}
		return r
	}
	if r.nextAdmitMs < cycleStartMs {
		return unlimitedPaceRow{found: true, balance: burst, ewma: r.ewma}
	}
	return r
}

func unlimitedPaceTx(ctx context.Context, q allowanceDB, accountID string) (unlimitedPaceRow, error) {
	var r unlimitedPaceRow
	err := q.QueryRowContext(ctx, `SELECT next_admit_ms, balance_units, updated_ms, ewma_units, mirror_next_ms, deferred_units, legacy_updated_ms FROM unlimited_pace WHERE account_id = ?`, accountID).
		Scan(&r.nextAdmitMs, &r.balance, &r.updatedMs, &r.ewma, &r.mirrorMs, &r.deferred, &r.legacyUpdatedMs)
	if errors.Is(err, sql.ErrNoRows) {
		return unlimitedPaceRow{}, nil
	}
	if err != nil {
		return unlimitedPaceRow{}, fmt.Errorf("unlimited plan: pace lookup: %w", err)
	}
	r.found = true
	return r, nil
}

// unlimitedRefillUnits is floor(elapsedMs * rate / 1h), saturating.
func unlimitedRefillUnits(elapsedMs, rate int64) int64 {
	if elapsedMs <= 0 || rate <= 0 {
		return 0
	}
	v := new(big.Int).Mul(big.NewInt(elapsedMs), big.NewInt(rate))
	v.Quo(v, big.NewInt(unlimitedHourMs))
	if !v.IsInt64() {
		return math.MaxInt64
	}
	return v.Int64()
}

// unlimitedRefillWaitMs is how long the bucket takes to refill units at rate:
// ceil(units * 1h / rate) ms, saturating.
func unlimitedRefillWaitMs(units, rate int64) int64 {
	if units <= 0 {
		return 0
	}
	if rate <= 0 {
		return math.MaxInt64
	}
	v := new(big.Int).Mul(big.NewInt(units), big.NewInt(unlimitedHourMs))
	v.Add(v, big.NewInt(rate-1))
	v.Quo(v, big.NewInt(rate))
	if !v.IsInt64() {
		return math.MaxInt64
	}
	return v.Int64()
}

func satAdd(a, b int64) int64 {
	if b > 0 && a > math.MaxInt64-b {
		return math.MaxInt64
	}
	if b < 0 && a < math.MinInt64-b {
		return math.MinInt64
	}
	return a + b
}

// unlimitedBucket is the token-bucket state at one instant: the balance
// (negative = debt that blocks admits) and the deferred debt (never
// negative).
type unlimitedBucket struct {
	bal      int64
	deferred int64
}

// advance refills elapsedMs at rate, up to burst. Deferred debt above
// deferredMax (when nothing is admitted anyway) takes the whole refill
// first. Then, while deferred debt is owed, the balance gets half the
// refill (rounded down) and the rest repays the debt; once it is repaid the
// rest of the span's refill goes to the balance. Refill past the burst repays deferred debt too, so no refill is
// lost while any debt is owed. Every unit of refill goes somewhere, so the
// sum of balance and deferred debt moves exactly as a bucket without
// deferral would.
func (b unlimitedBucket) advance(elapsedMs, rate, burst, deferredMax int64) unlimitedBucket {
	refill := unlimitedRefillUnits(elapsedMs, rate)
	if over := b.deferred - max(deferredMax, 0); over > 0 && refill > 0 {
		x := min(over, refill)
		b.deferred -= x
		refill -= x
	}
	if b.deferred > 0 && refill > 0 {
		toBal := refill / 2
		if toDebt := refill - toBal; toDebt >= b.deferred {
			toBal = refill - b.deferred
			b.deferred = 0
		} else {
			b.deferred -= toDebt
		}
		refill = toBal
	}
	b.bal = satAdd(b.bal, refill)
	if b.bal > burst {
		b.deferred -= min(b.bal-burst, b.deferred)
		b.bal = burst
	}
	return b
}

// bucketAt is the bucket at nowMs, refilled at rate up to burst. An account
// with no bucket state yet starts full. With deferral off any deferred debt
// left from when it was on is folded into the balance (never forgiven).
// Clock debt another writer put on next_admit_ms past the bucket's own
// mirror (the legacy clock before the switch, or a binary or config without
// the bucket since) and still ahead of now is taken out of the balance too,
// so no mode change forgives it; the next close folds it in.
func (r unlimitedPaceRow) bucketAt(nowMs int64, lim unlimitedLimits, rate int64) unlimitedBucket {
	b := unlimitedBucket{bal: lim.burst, deferred: max(r.deferred, 0)}
	if r.found && r.updatedMs > 0 {
		b.bal = r.balance
	}
	if !lim.deferOn() {
		b.bal, b.deferred = satAdd(b.bal, -b.deferred), 0
	}
	if r.found && r.updatedMs > 0 {
		// Clamp the stored state first, so every read follows the path the
		// reported wait assumed even before a close writes the clamp.
		b = lim.clampToCap(b, rate)
		b = b.advance(nowMs-r.updatedMs, rate, lim.burst, lim.deferredMax)
	} else if b.bal > lim.burst {
		b.bal = lim.burst
	}
	if from := max(r.mirrorMs, nowMs); r.found && r.nextAdmitMs > from {
		b.bal = satAdd(b.bal, -unlimitedRefillUnits(r.nextAdmitMs-from, rate))
	}
	return lim.clampToCap(b, rate)
}

// clampToCap moves a balance below -closeCapUnits into the deferred debt
// when deferral is on (the sum owed is unchanged), so no wait drawn from
// the balance exceeds the cap: debt from before deferral was turned on, a
// pace that fell since another close drew the balance, or clock debt folded
// in.
func (l unlimitedLimits) clampToCap(b unlimitedBucket, rate int64) unlimitedBucket {
	if !l.deferOn() {
		return b
	}
	if c := l.closeCapUnits(rate); b.bal < -c {
		b.deferred = satAdd(b.deferred, satAdd(-c, -b.bal))
		b.bal = -c
	}
	return b
}

// balanceAt is the bucket balance at nowMs with deferral off (the bucket
// without deferred debt; tests and callers that need only the balance).
func (r unlimitedPaceRow) balanceAt(nowMs, burst, rate int64) int64 {
	return r.bucketAt(nowMs, unlimitedLimits{burst: burst}, rate).bal
}

// unlimitedBucketNextAdmitMs is when a balance of bal at nowMs is next
// positive at rate (nowMs when it already is), with no deferred debt.
func unlimitedBucketNextAdmitMs(nowMs, bal, rate int64) int64 {
	if bal > 0 {
		return nowMs
	}
	if bal == math.MinInt64 {
		return math.MaxInt64
	}
	return satAdd(nowMs, unlimitedRefillWaitMs(satAdd(1, -bal), rate))
}

// unlimitedBucketWhenMs is the first time at or after nowMs when bucket b
// (as of nowMs) satisfies ok, advancing at rate up to burst. ok must stay
// true once true (the balance only grows and the deferred debt only shrinks
// as time passes). It saturates at math.MaxInt64.
func unlimitedBucketWhenMs(nowMs int64, b unlimitedBucket, rate, burst, deferredMax int64, ok func(unlimitedBucket) bool) int64 {
	if ok(b) {
		return nowMs
	}
	if rate <= 0 {
		return math.MaxInt64
	}
	// Even at half the refill the balance and the debt are cleared within
	// twice the time a full-rate refill of both would take.
	owed := satAdd(satAdd(b.deferred, 1), -min(b.bal, 0))
	hi := satAdd(satMul(unlimitedRefillWaitMs(owed, rate), 2), 1)
	if !ok(b.advance(hi, rate, burst, deferredMax)) {
		return math.MaxInt64
	}
	lo := int64(0)
	for hi-lo > 1 {
		mid := lo + (hi-lo)/2
		if ok(b.advance(mid, rate, burst, deferredMax)) {
			hi = mid
		} else {
			lo = mid
		}
	}
	return satAdd(nowMs, hi)
}

// admitReady reports whether bucket b lets the slow lane admit: a positive
// balance and deferred debt within the limit.
func (l unlimitedLimits) admitReady(b unlimitedBucket) bool {
	return b.bal > 0 && b.deferred <= l.deferredMax
}

// nextAdmitMs is when the slow lane next admits for bucket b as of nowMs
// (nowMs when it already does), not counting open requests.
func (l unlimitedLimits) nextAdmitMs(nowMs int64, b unlimitedBucket, rate int64) int64 {
	if b.deferred == 0 {
		return unlimitedBucketNextAdmitMs(nowMs, b.bal, rate)
	}
	return unlimitedBucketWhenMs(nowMs, b, rate, l.burst, l.deferredMax, l.admitReady)
}

// clearMs is when bucket b as of nowMs owes nothing at all: a positive
// balance and no deferred debt. The bucket writes it to next_admit_ms, so a
// binary or config that paces with the legacy clock from next_admit_ms
// keeps every unit of the debt, deferred included.
func (l unlimitedLimits) clearMs(nowMs int64, b unlimitedBucket, rate int64) int64 {
	if b.deferred == 0 {
		return unlimitedBucketNextAdmitMs(nowMs, b.bal, rate)
	}
	return unlimitedBucketWhenMs(nowMs, b, rate, l.burst, l.deferredMax, func(x unlimitedBucket) bool { return x.bal > 0 && x.deferred == 0 })
}

// admitUnlimitedCheckTx reports whether a covered request admitted now should
// be billed under the Unlimited Plan, and with how many agents.
//
//   - No current period, or the optional period ceiling (settled + open holds
//   - this request's worst case) is used up: not applied; the request is
//     billed like any prepaid routed request.
//   - With slow lane off and daily allowance used up: not applied (billed at
//     normal rates).
//   - Open unlimited holds at twice the agents' slots: ErrUnlimitedSlotsBusy
//     (the returned Lane says whether the slow lane would carry or pace the
//     request).
//   - Rolling 24h usage below the daily allowance: applied at full speed (one
//     request may finish past the allowance; that overshoot is paced).
//   - Otherwise, with the slow lane on: applied once the pacing clock allows,
//     else an *UnlimitedPaceError with the wait.
func admitUnlimitedCheckTx(ctx context.Context, conn *sql.Conn, cfg config.UnlimitedPlanConfig, accountID, model, normalizedModel string, maxPrompt, maxOutput int64, now time.Time) (UnlimitedAdmit, error) {
	nowMs := now.UnixMilli()
	cur, active, _, err := currentUnlimitedPeriodTx(ctx, conn, accountID, nowMs)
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
	pendingReset, err := pendingTrialCarryoverResetTx(ctx, conn, accountID, cur, nowMs, -1)
	if err != nil {
		return UnlimitedAdmit{}, err
	}
	if pendingReset {
		if err := clearUnlimitedTrialCarryoverTx(ctx, conn, accountID, cur.startMs, true); err != nil {
			return UnlimitedAdmit{}, err
		}
	}
	lim := unlimitedLimitsFor(cfg, cur.agents)
	incomingUnits := unlimitedFairUseUnits(cfg, maxPrompt, 0, maxOutput)
	var remPeriod int64
	if lim.periodUnits > 0 {
		_, _, _, _, settledUnits, err := unlimitedUsageTx(ctx, conn, accountID, cur.startMs)
		if err != nil {
			return UnlimitedAdmit{}, err
		}
		remPeriod = lim.periodUnits - settledUnits
		if settledUnits >= lim.periodUnits || incomingUnits > remPeriod {
			return UnlimitedAdmit{}, nil
		}
	}
	resetMode := unlimitedDailyResetMode(cfg)
	var dailyUnits, resetMs, fixedCycleStartMs int64
	if lim.dailyUnits > 0 {
		if resetMode == UnlimitedDailyResetFixed {
			anchorMs, err := unlimitedFixedCycleAnchorTx(ctx, conn, accountID, cur)
			if err != nil {
				return UnlimitedAdmit{}, err
			}
			var cycleEndMs int64
			fixedCycleStartMs, cycleEndMs = unlimitedFixedDailyCycle(anchorMs, nowMs)
			dailyUnits, err = unlimitedFixedDailyUsageTx(ctx, conn, accountID, fixedCycleStartMs)
			if err != nil {
				return UnlimitedAdmit{}, err
			}
			resetMs = cycleEndMs
		} else {
			dailyUnits, resetMs, err = unlimitedDailyWindowTx(ctx, conn, accountID, nowMs, lim.dailyUnits)
			if err != nil {
				return UnlimitedAdmit{}, err
			}
		}
		if !lim.slowLaneOn() && (dailyUnits >= lim.dailyUnits || incomingUnits > lim.dailyUnits-dailyUnits) {
			return UnlimitedAdmit{}, nil
		}
	}

	// Offline holds are not open requests: a gateway late-admits one only
	// after the request was served and its routed grace window passed, so it
	// neither takes a slot nor blocks the boundary; its close records the
	// usage. Every other active hold counts, however old: a live routed
	// request may last up to the reaper age. Leaving an offline hold's worst
	// case out of the reserved units cannot let the allowance be overrun by
	// more than the outage already did: its request was served before the
	// coordinator saw it at all (the gateway bounded it by the headroom of
	// its last snapshot), and the gateway sends the close right after the
	// late admit, which records the real usage.
	rows, err := conn.QueryContext(ctx, `
SELECT max_prompt_tokens, max_output_tokens, unlimited_provisional_units
  FROM routed_holds
 WHERE account_id = ? AND unlimited_applied = 1 AND status = 'active'
   AND offline = 0`, accountID)
	if err != nil {
		return UnlimitedAdmit{}, fmt.Errorf("unlimited plan: active holds lookup: %w", err)
	}
	defer rows.Close()
	var openCount int
	var reservedUnits, provisionalOpen int64
	for rows.Next() {
		var holdPrompt, holdOutput, holdProvisional int64
		if err := rows.Scan(&holdPrompt, &holdOutput, &holdProvisional); err != nil {
			return UnlimitedAdmit{}, fmt.Errorf("unlimited plan: scan active hold: %w", err)
		}
		openCount++
		provisionalOpen = satAdd(provisionalOpen, max(holdProvisional, 0))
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
	// Hard coordinator ceiling (2 x slots open holds) allows gateway-side
	// bounded waiters while stopping unbounded concurrency even across
	// multiple gateway replicas.
	slots := cur.agents * UnlimitedSlotsPerSeat
	if openCount >= slots*2 {
		// The refusal carries the lane the request is in (nothing else),
		// so the I.17 overflow rule can tell a slow-lane refusal: past the
		// daily allowance, or inside it where below the ceiling the slow
		// lane would pace the request with the daily-boundary wait (the
		// same test as the admit paths below: provisional charges on the
		// bucket, worst case on the legacy clock).
		// slowLaneOn implies dailyUnits > 0, so an account without a
		// daily allowance is always fast, as below.
		refused := UnlimitedAdmit{Lane: UnlimitedLaneFast}
		if lim.slowLaneOn() {
			slow := dailyUnits >= lim.dailyUnits
			if !slow && lim.slowLaneBucketOn() {
				row, err := unlimitedPaceTx(ctx, conn, accountID)
				if err != nil {
					return UnlimitedAdmit{}, err
				}
				row = row.resetForFixedCycle(fixedCycleStartMs, lim.burst)
				slow = lim.dailyBoundaryWait(openCount, satAdd(provisionalOpen, lim.admitProvisionalUnits(row.ewma, incomingUnits)), dailyUnits)
			} else if !slow {
				slow = lim.dailyBoundaryWait(openCount, needed, dailyUnits)
			}
			if slow {
				refused.Lane = UnlimitedLaneSlow
			}
		}
		return refused, ErrUnlimitedSlotsBusy
	}
	fast := UnlimitedAdmit{Applied: true, Agents: cur.agents, Lane: UnlimitedLaneFast, DailyResetMs: resetMs}
	if lim.dailyUnits == 0 || dailyUnits < lim.dailyUnits {
		fast.OfflineUnits = unlimitedOfflineUnits(lim, remPeriod, dailyUnits, needed)
	}
	if lim.dailyUnits == 0 || !lim.slowLaneOn() {
		return fast, nil
	}
	if lim.slowLaneBucketOn() {
		return admitUnlimitedBucketTx(ctx, conn, lim, accountID, nowMs, dailyUnits, fixedCycleStartMs, openCount, provisionalOpen, incomingUnits, fast)
	}
	if dailyUnits < lim.dailyUnits {
		// Wait for existing holds to settle if combined reserved + incoming
		// worst-case exceeds remaining daily allowance, bounding burst
		// overshoot to at most a single request across openCount == 0.
		if lim.dailyBoundaryWait(openCount, needed, dailyUnits) {
			return UnlimitedAdmit{}, &UnlimitedPaceError{
				RetryAfter: unlimitedSlowLaneBusyRetry,
				Reason:     UnlimitedPaceReasonDailyBoundaryOpenHold,
			}
		}
		return fast, nil
	}
	// Slow lane: one request at a time. The pacing clock only moves at
	// close, so concurrent admits would all pass it; a second request waits
	// for the open one to close and pay its pace.
	if openCount > 0 {
		return UnlimitedAdmit{}, &UnlimitedPaceError{
			RetryAfter: unlimitedSlowLaneBusyRetry,
			Reason:     UnlimitedPaceReasonSlowLaneInflight,
		}
	}
	paceRow, err := unlimitedPaceTx(ctx, conn, accountID)
	if err != nil {
		return UnlimitedAdmit{}, err
	}
	paceRow = paceRow.resetForFixedCycle(fixedCycleStartMs, lim.burst)
	if nowMs >= paceRow.nextAdmitMs {
		return UnlimitedAdmit{Applied: true, Agents: cur.agents, Lane: UnlimitedLaneSlow, DailyResetMs: resetMs}, nil
	}
	waitMs := min(paceRow.nextAdmitMs-nowMs, lim.maxWaitMs)
	wait := time.Duration(waitMs) * time.Millisecond
	return UnlimitedAdmit{}, &UnlimitedPaceError{
		RetryAfter: wait,
		Reason:     UnlimitedPaceReasonSlowLaneClock,
	}
}

// admitUnlimitedBucketTx is the token-bucket admission of a covered request
// once the slow lane is on (fast is the full-speed admit to return):
//
//   - Every admit reserves a provisional charge (the account's moving average
//     request size, clamped), stored on the hold until it closes.
//   - Within the daily allowance: admitted at full speed, except that while
//     another hold is open, open provisional charges plus this one must fit
//     what is left of the allowance (else the 2 s busy wait).
//   - Past it: at most inflight open holds (else the 2 s busy wait); admitted
//     when the bucket is ready (positive balance and deferred debt within
//     slow_lane_deferred_max_units) and open provisional charges fit the
//     remaining headroom: under deferred-debt spreading (deferOn), deferred
//     debt plus open provisional charges must stay within
//     slow_lane_deferred_max_units; without deferral, refilled balance less
//     open provisional charges must stay positive. Otherwise an
//     *UnlimitedPaceError with the wait until both hold (the 2 s busy wait
//     when only open holds block), capped at the reported-wait limit. The debt
//     itself is never capped.
func admitUnlimitedBucketTx(ctx context.Context, q allowanceDB, lim unlimitedLimits, accountID string, nowMs, dailyUnits, fixedCycleStartMs int64, openCount int, provisionalOpen, incomingUnits int64, fast UnlimitedAdmit) (UnlimitedAdmit, error) {
	row, err := unlimitedPaceTx(ctx, q, accountID)
	if err != nil {
		return UnlimitedAdmit{}, err
	}
	row = row.resetForFixedCycle(fixedCycleStartMs, lim.burst)
	provisional := lim.admitProvisionalUnits(row.ewma, incomingUnits)
	if dailyUnits < lim.dailyUnits {
		if lim.dailyBoundaryWait(openCount, satAdd(provisionalOpen, provisional), dailyUnits) {
			return UnlimitedAdmit{}, &UnlimitedPaceError{
				RetryAfter: unlimitedSlowLaneBusyRetry,
				Reason:     UnlimitedPaceReasonDailyBoundaryOpenHold,
			}
		}
		fast.ProvisionalUnits = provisional
		return fast, nil
	}
	if openCount >= lim.inflight {
		return UnlimitedAdmit{}, &UnlimitedPaceError{
			RetryAfter: unlimitedSlowLaneBusyRetry,
			Reason:     UnlimitedPaceReasonSlowLaneInflight,
		}
	}
	rate := lim.slowLaneRate(dailyUnits - lim.dailyUnits)
	b := row.bucketAt(nowMs, lim, rate)
	if lim.admitReady(b) {
		if lim.deferOn() {
			if satAdd(b.deferred, provisionalOpen) <= lim.deferredMax {
				return UnlimitedAdmit{Applied: true, Agents: fast.Agents, Lane: UnlimitedLaneSlow, DailyResetMs: fast.DailyResetMs, ProvisionalUnits: provisional}, nil
			}
		} else if satAdd(b.bal, -provisionalOpen) > 0 {
			return UnlimitedAdmit{Applied: true, Agents: fast.Agents, Lane: UnlimitedLaneSlow, DailyResetMs: fast.DailyResetMs, ProvisionalUnits: provisional}, nil
		}
		// Only the open requests' provisional charges block: their closes
		// settle the real units, so look again shortly.
		return UnlimitedAdmit{}, &UnlimitedPaceError{
			RetryAfter: unlimitedSlowLaneBusyRetry,
			Reason:     UnlimitedPaceReasonSlowLaneProvisional,
		}
	}
	waitMs := min(max(satAdd(lim.nextAdmitMs(nowMs, b, rate), -nowMs), 1), lim.maxWaitMs)
	return UnlimitedAdmit{}, &UnlimitedPaceError{
		RetryAfter: time.Duration(waitMs) * time.Millisecond,
		Reason:     UnlimitedPaceReasonSlowLaneBucket,
	}
}

// unlimitedOfflineUnits is a fast-lane admit's offline headroom: what is
// left of the period and daily allowances once needed (every open hold's
// worst case plus this request's) is taken, never below 0; math.MaxInt64
// when neither allowance is set.
func unlimitedOfflineUnits(lim unlimitedLimits, remPeriod, dailyUnits, needed int64) int64 {
	left := int64(math.MaxInt64)
	if lim.periodUnits > 0 {
		left = min(left, satAdd(remPeriod, -needed))
	}
	if lim.dailyUnits > 0 {
		left = min(left, satAdd(satAdd(lim.dailyUnits, -dailyUnits), -needed))
	}
	return max(left, 0)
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

// isUnlimitedUpstreamFaultSettleReason reports whether a UseBound close was
// caused by an upstream response/stream failure rather than buyer completion
// or disconnect. Those closes return an error to the buyer and must not burn
// Unlimited fair-use allowance or slow-lane pace debt.
func isUnlimitedUpstreamFaultSettleReason(reason string) bool {
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case "invalid_provider_response",
		"stream_incomplete",
		"stream_truncated",
		"stream_malformed",
		"upstream_read_failed",
		"upstream_parse_failed":
		return true
	default:
		return false
	}
}

// unlimitedUseBoundTokensForClose returns the (prompt, cached, completion) token
// counts to record when an Unlimited hold closes with UseBound == true.
//
//   - Upstream-fault closes return (0, 0, 0) so provider failures never burn
//     Unlimited fair-use allowance or slow-lane pace debt.
//   - When observed is true (gateway explicitly supplied observed estimates via
//     use_bound_observed), those estimates are clamped to [0, maxPrompt] and
//     [0, maxOutput] with cached = 0 and never fall back to full hold bounds,
//     even when both observed values are 0.
//   - When observed is false (older gateway, stale_hold_reaped, or
//     crash_recovery): if both are non-zero, clamp both; if only prompt is
//     non-zero, clamp prompt and keep completion at 0; if only completion is
//     non-zero, fall back prompt to maxPrompt and clamp completion; if both are
//     0, fall back to full hold bounds (maxPrompt, 0, maxOutput).
func unlimitedUseBoundTokensForClose(settleReason string, observedPrompt, observedComp, maxPrompt, maxOutput int64, observed bool) (int64, int64, int64) {
	if isUnlimitedUpstreamFaultSettleReason(settleReason) {
		return 0, 0, 0
	}
	maxP := max(maxPrompt, 0)
	maxC := max(maxOutput, 0)
	obsP := max(observedPrompt, 0)
	obsC := max(observedComp, 0)
	if observed {
		return min(obsP, maxP), 0, min(obsC, maxC)
	}
	if obsP > 0 && obsC > 0 {
		return min(obsP, maxP), 0, min(obsC, maxC)
	}
	if obsP > 0 {
		return min(obsP, maxP), 0, 0
	}
	if obsC > 0 {
		return maxP, 0, min(obsC, maxC)
	}
	return maxP, 0, maxC
}

// recordUnlimitedUsageTx adds a closed request's tokens to the fair-use
// counter of the period that covered its admission and records the hourly rolling
// bucket at close time (max(admittedAt, closedAt)), pruning expired buckets
// older than 48h for that account in the same transaction. Zero-usage closes
// (such as pre-dispatch slot rejections) do not increment the served request count.
func recordUnlimitedUsageTx(ctx context.Context, conn *sql.Conn, cfg config.UnlimitedPlanConfig, accountID string, admittedAt, closedAt time.Time, prompt, cached, completion int64) error {
	return recordUnlimitedUsageWithOptionsTx(ctx, conn, cfg, accountID, admittedAt, closedAt, prompt, cached, completion, true)
}

func recordUnlimitedUsageWithOptionsTx(ctx context.Context, conn *sql.Conn, cfg config.UnlimitedPlanConfig, accountID string, admittedAt, closedAt time.Time, prompt, cached, completion int64, updateEWMA bool) error {
	return recordUnlimitedUsageFullTx(ctx, conn, cfg, accountID, admittedAt, closedAt, prompt, cached, completion, updateEWMA, false)
}

func recordUnlimitedUsageFullTx(ctx context.Context, conn *sql.Conn, cfg config.UnlimitedPlanConfig, accountID string, admittedAt, closedAt time.Time, prompt, cached, completion int64, updateEWMA, offline bool) error {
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
	superseded, err := trialSupersededByPaidTx(ctx, conn, accountID, cur, effectiveAt.UnixMilli())
	if err != nil {
		return err
	}
	if superseded {
		return nil
	}
	effectiveMs := effectiveAt.UnixMilli()
	hourBucketMs := unlimitedHourBucketMs(effectiveMs)
	if _, err := conn.ExecContext(ctx, `
INSERT INTO unlimited_usage_hourly (account_id, hour_bucket_ms, fair_use_units)
VALUES (?, ?, ?)
ON CONFLICT(account_id, hour_bucket_ms) DO UPDATE SET
    fair_use_units = CASE WHEN fair_use_units > 9223372036854775807 - excluded.fair_use_units THEN 9223372036854775807 ELSE fair_use_units + excluded.fair_use_units END`,
		accountID, hourBucketMs, units); err != nil {
		return fmt.Errorf("unlimited plan: record daily usage: %w", err)
	}
	pruneBeforeMs := unlimitedHourBucketMs(effectiveMs - 2*unlimitedRollingDayMs)
	if _, err := conn.ExecContext(ctx, `
DELETE FROM unlimited_usage_hourly WHERE account_id = ? AND hour_bucket_ms < ?`,
		accountID, pruneBeforeMs); err != nil {
		return fmt.Errorf("unlimited plan: prune daily usage: %w", err)
	}
	anchorMs, err := unlimitedFixedCycleAnchorTx(ctx, conn, accountID, cur)
	if err != nil {
		return err
	}
	dailyAtMs := effectiveMs
	if offline && !admittedAt.IsZero() {
		// Late-admitted offline holds charge the fixed daily cycle in which
		// they were served, preventing a Day-1 outage from consuming Day-2 quota.
		dailyAtMs = admittedAt.UnixMilli()
	}
	cycleStartMs, cycleEndMs := unlimitedFixedDailyCycle(anchorMs, dailyAtMs)
	if cycleStartMs > 0 {
		if _, err := conn.ExecContext(ctx, `
INSERT INTO unlimited_usage_daily (account_id, cycle_start_ms, fair_use_units)
VALUES (?, ?, ?)
ON CONFLICT(account_id, cycle_start_ms) DO UPDATE SET
    fair_use_units = CASE WHEN fair_use_units > 9223372036854775807 - excluded.fair_use_units THEN 9223372036854775807 ELSE fair_use_units + excluded.fair_use_units END`,
			accountID, cycleStartMs, units); err != nil {
			return fmt.Errorf("unlimited plan: record fixed daily usage: %w", err)
		}
		pruneDailyBeforeMs := satAdd(cycleStartMs, -2*unlimitedRollingDayMs)
		if _, err := conn.ExecContext(ctx, `
DELETE FROM unlimited_usage_daily WHERE account_id = ? AND cycle_start_ms < ?`,
			accountID, pruneDailyBeforeMs); err != nil {
			return fmt.Errorf("unlimited plan: prune fixed daily usage: %w", err)
		}
	}
	lim := unlimitedLimitsFor(cfg, cur.agents)
	if !lim.slowLaneOn() || units <= 0 {
		return nil
	}
	resetMode := unlimitedDailyResetMode(cfg)
	var daily, fixedCycleStartMs int64
	if resetMode == UnlimitedDailyResetFixed {
		fixedCycleStartMs = cycleStartMs
		if offline && cycleEndMs > 0 && effectiveMs >= cycleEndMs {
			// Late-admitted offline close for an already-ended fixed cycle:
			// usage was attributed to its served cycle above, so do not stamp
			// its slow-lane debt with effectiveMs into a newer cycle.
			return nil
		}
		if effectiveMs >= cur.endMs {
			if nextCur, nextActive, _, nErr := currentUnlimitedPeriodTx(ctx, conn, accountID, effectiveMs); nErr != nil {
				return nErr
			} else if nextActive {
				nextAnchor, aErr := unlimitedFixedCycleAnchorTx(ctx, conn, accountID, nextCur)
				if aErr != nil {
					return aErr
				}
				if nextAnchor != anchorMs {
					// A newer non-slice period has started; do not carry debt
					// from the expired period onto the new period's pace row.
					return nil
				}
			}
		}
		daily, err = unlimitedFixedDailyUsageTx(ctx, conn, accountID, cycleStartMs)
	} else {
		daily, err = unlimitedDailyUsageTx(ctx, conn, accountID, effectiveMs)
	}
	if err != nil {
		return err
	}
	if lim.slowLaneBucketOn() {
		return settleUnlimitedBucketTx(ctx, conn, lim, accountID, effectiveMs, daily, units, fixedCycleStartMs, cycleEndMs, updateEWMA)
	}
	if daily <= lim.dailyUnits {
		return nil
	}
	over := daily - lim.dailyUnits
	paced := min(units, over)
	rate := lim.slowLaneRate(over)
	// paced units take paced/rate hours of the slow-lane clock. Compute the
	// next_admit_ms advance atomically inside the caller's BEGIN IMMEDIATE
	// transaction so concurrent closes never lose pace debt, capped at
	// effectiveMs + UnlimitedMaxPaceDebt.
	debtBig := new(big.Int).Mul(big.NewInt(paced), big.NewInt(unlimitedHourMs))
	debtBig.Quo(debtBig, big.NewInt(rate))
	maxDebtMs := UnlimitedMaxPaceDebt.Milliseconds()
	debtMs := maxDebtMs
	if debtBig.IsInt64() && debtBig.Int64() < maxDebtMs {
		debtMs = debtBig.Int64()
	}
	capMs := satAdd(effectiveMs, maxDebtMs)
	paceRow, err := unlimitedPaceTx(ctx, conn, accountID)
	if err != nil {
		return err
	}
	if fixedCycleStartMs > 0 && paceRow.paceLastMs() >= cycleEndMs {
		// Out-of-order close from an earlier cycle: do not stack its debt onto
		// a pace row that has already advanced into a later cycle.
		return nil
	}
	resetRow := paceRow.resetForFixedCycle(fixedCycleStartMs, 0)
	baseNext := max(resetRow.nextAdmitMs, effectiveMs)
	nextAdmitMs := max(resetRow.nextAdmitMs, min(capMs, satAdd(baseNext, debtMs)))
	legacyUpdatedMs := max(resetRow.legacyUpdatedMs, effectiveMs)
	if err := recordBillingCompatFloorExec(ctx, conn, billingCompatContractUnlimitedAgents); err != nil {
		return fmt.Errorf("unlimited plan: record compat floor on pace: %w", err)
	}
	// Reset bucket columns on legacy-clock writes so switching from token
	// bucket (updated_ms > 0) back to legacy clock never leaves stale
	// updated_ms that resetForFixedCycle would mistake for a prior-cycle
	// bucket row, while preserving ewma_units.
	if _, err := conn.ExecContext(ctx, `
INSERT INTO unlimited_pace (account_id, next_admit_ms, balance_units, updated_ms, ewma_units, mirror_next_ms, deferred_units, legacy_updated_ms)
VALUES (?, ?, 0, 0, 0, 0, 0, ?)
ON CONFLICT(account_id) DO UPDATE SET
    next_admit_ms = ?,
    balance_units = 0,
    updated_ms = 0,
    mirror_next_ms = 0,
    deferred_units = 0,
    legacy_updated_ms = ?`,
		accountID, nextAdmitMs, legacyUpdatedMs, nextAdmitMs, legacyUpdatedMs); err != nil {
		return fmt.Errorf("unlimited plan: advance pace: %w", err)
	}
	return nil
}

// settleUnlimitedBucketTx settles one covered close on the token bucket:
// refill to the close time, take out the units past the daily allowance
// (min(units, over), as the legacy clock's paced units; no floor and no
// forgiveness), and fold units into the moving average. With deferral on
// (deferOn), the balance gives up only what leaves it at -closeCapUnits at
// the lowest (nothing when it is already there); the rest of the paced
// units, and any balance already below -closeCapUnits, are added to the
// deferred debt, which the refill repays before the balance gets all of it
// again. The hold's
// provisional charge was never taken out of the balance, so closing the hold
// releases it. Runs inside the close's BEGIN IMMEDIATE transaction, so
// concurrent closes never lose debt. next_admit_ms mirrors when the balance
// is next positive, which keeps status and a binary without the bucket
// pacing from the same state; clock debt another writer added past the
// previous mirror is folded into the balance here (balanceAt), so
// overwriting next_admit_ms loses none of it.
func settleUnlimitedBucketTx(ctx context.Context, conn *sql.Conn, lim unlimitedLimits, accountID string, effectiveMs, daily, units, fixedCycleStartMs, fixedCycleEndMs int64, updateEWMA bool) error {
	row, err := unlimitedPaceTx(ctx, conn, accountID)
	if err != nil {
		return err
	}
	if fixedCycleStartMs > 0 && fixedCycleEndMs > 0 && row.paceLastMs() >= fixedCycleEndMs {
		// Out-of-order close from an earlier fixed cycle: the pace row has
		// already moved to a newer cycle, so do not debit prior-cycle debt
		// against it or rewind/overwrite its state.
		return nil
	}
	row = row.resetForFixedCycle(fixedCycleStartMs, lim.burst)
	over := max(daily-lim.dailyUnits, 0)
	rate := lim.slowLaneRate(over)
	nowMs := max(effectiveMs, row.updatedMs)
	b := row.bucketAt(nowMs, lim, rate)
	if over > 0 {
		paced := min(units, over)
		debit := paced
		if lim.deferOn() {
			debit = min(paced, max(satAdd(b.bal, lim.closeCapUnits(rate)), 0))
		}
		b.bal = satAdd(b.bal, -debit)
		b.deferred = satAdd(b.deferred, paced-debit)
	}
	b = lim.clampToCap(b, rate)
	ewma := row.ewma
	if updateEWMA {
		ewma = units
		if row.ewma > 0 {
			v := new(big.Int).Mul(big.NewInt(row.ewma), big.NewInt(3))
			v.Add(v, big.NewInt(units))
			v.Quo(v, big.NewInt(4))
			if v.IsInt64() {
				ewma = v.Int64()
			} else {
				ewma = math.MaxInt64
			}
		}
	}
	next := lim.clearMs(nowMs, b, rate)
	if err := recordBillingCompatFloorExec(ctx, conn, billingCompatContractUnlimitedAgents); err != nil {
		return fmt.Errorf("unlimited plan: record compat floor on pace: %w", err)
	}
	if _, err := conn.ExecContext(ctx, `
INSERT INTO unlimited_pace (account_id, next_admit_ms, balance_units, updated_ms, ewma_units, mirror_next_ms, deferred_units, legacy_updated_ms) VALUES (?, ?, ?, ?, ?, ?, ?, 0)
ON CONFLICT(account_id) DO UPDATE SET
    next_admit_ms = excluded.next_admit_ms,
    balance_units = excluded.balance_units,
    updated_ms = excluded.updated_ms,
    ewma_units = excluded.ewma_units,
    mirror_next_ms = excluded.mirror_next_ms,
    deferred_units = excluded.deferred_units,
    legacy_updated_ms = 0`,
		accountID, next, b.bal, nowMs, ewma, next, b.deferred); err != nil {
		return fmt.Errorf("unlimited plan: settle pace bucket: %w", err)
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
	spec.WalletEnabled = cfg.WalletOpen()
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
	resetMode := unlimitedDailyResetMode(cfg)
	var resetMs, rolloffUnits, fixedCycleStartMs int64
	if lim.dailyUnits > 0 {
		st.DailyResetMode = resetMode
	}
	if resetMode == UnlimitedDailyResetFixed && lim.dailyUnits > 0 {
		anchorMs, err := unlimitedFixedCycleAnchorTx(ctx, q, accountID, cur)
		if err != nil {
			return UnlimitedStatus{}, err
		}
		var cycleEndMs int64
		fixedCycleStartMs, cycleEndMs = unlimitedFixedDailyCycle(anchorMs, nowMs)
		st.FairUseUnits24h, err = unlimitedFixedDailyUsageTx(ctx, q, accountID, fixedCycleStartMs)
		if err != nil {
			return UnlimitedStatus{}, err
		}
		resetMs = cycleEndMs
		rolloffUnits = st.FairUseUnits24h
	} else {
		pendingReset, err := pendingTrialCarryoverResetTx(ctx, q, accountID, cur, nowMs, st.Requests)
		if err != nil {
			return UnlimitedStatus{}, err
		}
		afterBucket := int64(-1)
		if pendingReset {
			afterBucket = unlimitedHourBucketMs(cur.startMs)
		}
		st.FairUseUnits24h, resetMs, rolloffUnits, err = unlimitedDailyWindowAfterTx(ctx, q, accountID, nowMs, lim.dailyUnits, afterBucket)
		if err != nil {
			return UnlimitedStatus{}, err
		}
	}
	st.FairUseDailyExceeded = lim.dailyUnits > 0 && st.FairUseUnits24h >= lim.dailyUnits
	periodExceeded := lim.periodUnits > 0 && st.FairUseUnits >= lim.periodUnits
	if resetMs > 0 && ((lim.dailyUnits > 0 && !(resetMode == UnlimitedDailyResetFixed && periodExceeded)) || resetMode == UnlimitedDailyResetRolling) {
		st.DailyResetUTC = time.UnixMilli(resetMs).UTC().Format(time.RFC3339)
		if rolloffUnits > 0 {
			st.DailyResetRolloffUnits = rolloffUnits
		}
	}
	if st.FairUseDailyExceeded && lim.slowLaneOn() && !periodExceeded {
		st.SlowLane = true
		st.SlowLaneUnitsPerHour = lim.slowLaneRate(st.FairUseUnits24h - lim.dailyUnits)
		row, err := unlimitedPaceTx(ctx, q, accountID)
		if err != nil {
			return UnlimitedStatus{}, err
		}
		row = row.resetForFixedCycle(fixedCycleStartMs, lim.burst)
		next := row.nextAdmitMs
		if lim.slowLaneBucketOn() {
			next = lim.nextAdmitMs(nowMs, row.bucketAt(nowMs, lim, st.SlowLaneUnitsPerHour), st.SlowLaneUnitsPerHour)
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
	if accountID == "" || len(idempotencyKey) > maxPlanIdempotencyKeyLen || strings.HasPrefix(idempotencyKey, unlimitedPaymentKeyPrefix) || agents < 0 || agents > UnlimitedMaxAgents {
		return UnlimitedStatus{}, ErrPlanInvalidInput
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowUTC := now.UTC()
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
		if err := buyUnlimitedPeriodTx(ctx, conn, cfg, accountID, agents, idempotencyKey, nowUTC); err != nil {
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

// buyUnlimitedPeriodTx charges the balance for the next period of the account.
// It writes nothing when it returns a refusal (isUnlimitedRefusal).
func buyUnlimitedPeriodTx(ctx context.Context, conn *sql.Conn, cfg config.UnlimitedPlanConfig, accountID string, agents int, idempotencyKey string, now time.Time) error {
	nowMs := now.UnixMilli()
	next, err := nextUnlimitedBalancePeriodTx(ctx, conn, cfg, accountID, agents, nowMs)
	if err != nil {
		return err
	}
	price := UnlimitedPriceFor(next.agents)
	bal, _, eligible, err := eligiblePlanBalanceTx(ctx, conn, accountID)
	if err != nil {
		return fmt.Errorf("unlimited plan: balance: %w", err)
	}
	if bal.StripeBlocked() || eligible < price {
		return ErrPlanInsufficientDeposit
	}
	model := unlimitedCoveredModel(cfg)
	if err := resetUnlimitedTrialCarryoverTx(ctx, conn, accountID, next.startMs, nowMs); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, `
INSERT INTO plan_fee_charges (account_id, tier, event_type, model, price_credits, agents, period_start_ms, period_end_ms, idempotency_key, created_at_utc)
VALUES (?, 'unlimited', ?, ?, ?, ?, ?, ?, ?, ?)`,
		accountID, next.eventType, model, price, next.agents, next.startMs, next.endMs, idempotencyKey,
		now.Format(time.RFC3339Nano)); err != nil {
		return fmt.Errorf("unlimited plan: insert fee charge: %w", err)
	}
	// Monotonic MAX floor (19 > 12): recorded after insert succeeds in this tx.
	if next.agents > unlimitedLegacyMaxAgents {
		if err := recordBillingCompatFloorExec(ctx, conn, billingCompatContractUnlimitedMultiSeat); err != nil {
			return fmt.Errorf("unlimited plan: record billing compat floor: %w", err)
		}
	} else if next.agents > 1 || NormalizeModelKey(model) != NormalizeModelKey(UnlimitedModel) {
		if err := recordBillingCompatFloorExec(ctx, conn, billingCompatContractUnlimitedAgents); err != nil {
			return fmt.Errorf("unlimited plan: record billing compat floor: %w", err)
		}
	}
	// Consume any crypto headroom matched to this spend so card-funded fees
	// cannot inflate seller-eligible crypto headroom.
	_, err = debitCryptoHeadroomTx(ctx, conn, accountID, price)
	return err
}

// isUnlimitedRefusal reports whether err is a rule that stops the purchase of a
// period, rather than a failure worth another try.
func isUnlimitedRefusal(err error) bool {
	for _, refusal := range []error{ErrPlanInsufficientDeposit, ErrUnlimitedStripeSubscriptionActive, ErrUnlimitedNotRenewableYet, ErrUnlimitedSalesClosed, ErrUnlimitedSoldOut, ErrPlanInvalidInput} {
		if errors.Is(err, refusal) {
			return true
		}
	}
	return false
}

// unlimitedBalancePeriod is the period a purchase from balance would add.
type unlimitedBalancePeriod struct {
	eventType      string
	startMs, endMs int64
	agents         int
}

// nextUnlimitedBalancePeriodTx applies every rule of a purchase from balance
// except the balance itself, and returns the period it would buy.
func nextUnlimitedBalancePeriodTx(ctx context.Context, q allowanceDB, cfg config.UnlimitedPlanConfig, accountID string, agents int, nowMs int64) (unlimitedBalancePeriod, error) {
	if !cfg.SalesEnabled {
		return unlimitedBalancePeriod{}, ErrUnlimitedSalesClosed
	}
	var liveStripe int
	if err := q.QueryRowContext(ctx, `
SELECT EXISTS(SELECT 1 FROM unlimited_subscriptions WHERE account_id = ?1 AND status IN (`+unlimitedLiveStatusSQL+`))
    OR EXISTS(SELECT 1 FROM plan_fee_charges WHERE account_id = ?1 AND tier = 'unlimited' AND funding = ?2 AND period_end_ms > ?3 AND `+unrevokedFeeSQL+`)`,
		accountID, UnlimitedFundingStripe, nowMs).Scan(&liveStripe); err != nil {
		return unlimitedBalancePeriod{}, fmt.Errorf("unlimited plan: stripe subscription lookup: %w", err)
	}
	if liveStripe == 1 {
		return unlimitedBalancePeriod{}, ErrUnlimitedStripeSubscriptionActive
	}
	_, _, paidThroughMs, err := currentUnlimitedPeriodTx(ctx, q, accountID, nowMs)
	if err != nil {
		return unlimitedBalancePeriod{}, err
	}
	next := unlimitedBalancePeriod{eventType: "subscribe", startMs: nowMs, agents: agents}
	if paidThroughMs > nowMs {
		if paidThroughMs-nowMs > PlanRenewalWindow.Milliseconds() {
			return unlimitedBalancePeriod{}, ErrUnlimitedNotRenewableYet
		}
		next.eventType, next.startMs = "renew", paidThroughMs
		if agents == 0 {
			if err := q.QueryRowContext(ctx, `
SELECT agents FROM plan_fee_charges
 WHERE account_id = ? AND tier = 'unlimited' AND `+unrevokedFeeSQL+`
 ORDER BY period_end_ms DESC, id DESC LIMIT 1`, accountID).Scan(&next.agents); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return unlimitedBalancePeriod{}, fmt.Errorf("unlimited plan: renewal agents lookup: %w", err)
			}
		}
	} else {
		n, err := countUnlimitedSubscribersTx(ctx, q, nowMs)
		if err != nil {
			return unlimitedBalancePeriod{}, err
		}
		if n >= cfg.MaxActiveSubscribers {
			return unlimitedBalancePeriod{}, ErrUnlimitedSoldOut
		}
	}
	next.endMs = next.startMs + PlanDuration.Milliseconds()
	if next.agents < 1 || next.agents > UnlimitedMaxAgents {
		next.agents = 1
	}
	return next, nil
}

// ErrUnlimitedWalletUnavailable refuses a wallet payment while
// unlimited_plan.wallet_enabled is off, or revocation is: a refund could not
// end the period then.
var ErrUnlimitedWalletUnavailable = errors.New("plans: unlimited wallet payment is not available")

// UnlimitedPaymentShortError refuses a wallet payment that could not buy the
// period, because part of it would go to what the account already owes.
type UnlimitedPaymentShortError struct{ ShortCredits int64 }

func (e *UnlimitedPaymentShortError) Error() string {
	return fmt.Sprintf("plans: payment would leave %d credits short of the unlimited period", e.ShortCredits)
}

// QuoteUnlimitedPeriod returns the agent count and price of the period that a
// wallet payment of that price would buy now, or the reason it would buy none.
// It changes nothing.
func (s *Store) QuoteUnlimitedPeriod(ctx context.Context, accountID string, agents int, now time.Time) (int, int64, error) {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" || agents < 0 || agents > UnlimitedMaxAgents {
		return 0, 0, ErrPlanInvalidInput
	}
	cfg := s.unlimitedPlanConfig()
	if !cfg.WalletOpen() {
		return 0, 0, ErrUnlimitedWalletUnavailable
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return 0, 0, fmt.Errorf("unlimited plan: begin quote: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	next, err := nextUnlimitedBalancePeriodTx(ctx, tx, cfg, accountID, agents, now.UTC().UnixMilli())
	if err != nil {
		return 0, 0, err
	}
	price := UnlimitedPriceFor(next.agents)
	bal, err := prepaidBalance(ctx, tx, accountID)
	if err != nil {
		return 0, 0, fmt.Errorf("unlimited plan: quote balance: %w", err)
	}
	_, consumed, err := committedPlanCreditsTx(ctx, tx, accountID)
	if err != nil {
		return 0, 0, err
	}
	// The payment first settles a clawback, as CreditStripeDeposit does. Only a
	// Stripe payment settles one, so the balance cannot make up for a debt above
	// the price: the account would stay blocked.
	owed := bal.StripeClawbackOwed
	paid := bal.PaidCredits + price - owed
	if short := max(owed-price, price-min(paid-consumed, paid-bal.SpentCredits-bal.HeldCredits)); short > 0 {
		return 0, 0, &UnlimitedPaymentShortError{ShortCredits: short}
	}
	return next.agents, price, nil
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
// re-credited, and a restore is refused while the account is frozen, has an
// open Stripe dispute or owes a clawback. Restoring nothing is refused on accounts with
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
	var pendingEvents []UnlimitedSubscriptionEvent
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
		nowMs := nowUTC.UnixMilli()
		type revokedSub struct {
			id                string
			agents            int
			cancelAtPeriodEnd int
			canceledAtMs      int64
		}
		var revokedSubs []revokedSub
		rows, err := conn.QueryContext(ctx, `SELECT stripe_subscription_id, agents, cancel_at_period_end, canceled_at_ms FROM unlimited_subscriptions WHERE account_id=? AND status IN (`+unlimitedLiveStatusSQL+`) AND NOT EXISTS (SELECT 1 FROM plan_fee_charges WHERE account_id=? AND tier='unlimited' AND funding=? AND period_end_ms>? AND `+unrevokedFeeSQL+`)`,
			in.AccountID, in.AccountID, UnlimitedFundingStripe, nowMs)
		if err != nil {
			return fmt.Errorf("unlimited plan: list canceled subs: %w", err)
		}
		for rows.Next() {
			var rs revokedSub
			if err := rows.Scan(&rs.id, &rs.agents, &rs.cancelAtPeriodEnd, &rs.canceledAtMs); err != nil {
				_ = rows.Close()
				return fmt.Errorf("unlimited plan: scan canceled sub: %w", err)
			}
			revokedSubs = append(revokedSubs, rs)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return fmt.Errorf("unlimited plan: iter canceled subs: %w", err)
		}
		_ = rows.Close()
		if len(revokedSubs) > 0 {
			if _, err := conn.ExecContext(ctx, `UPDATE unlimited_subscriptions SET status='canceled',canceled_at_ms=CASE WHEN canceled_at_ms>0 THEN canceled_at_ms ELSE ? END,updated_at_utc=? WHERE account_id=? AND status IN (`+unlimitedLiveStatusSQL+`) AND NOT EXISTS (SELECT 1 FROM plan_fee_charges WHERE account_id=? AND tier='unlimited' AND funding=? AND period_end_ms>? AND `+unrevokedFeeSQL+`)`,
				nowMs, nowUTC.Format(time.RFC3339Nano), in.AccountID, in.AccountID, UnlimitedFundingStripe, nowMs); err != nil {
				return fmt.Errorf("unlimited plan: cancel sub: %w", err)
			}
			for _, rs := range revokedSubs {
				evKey := in.IdempotencyKey
				if evKey == "" {
					evKey = fmt.Sprintf("unkeyed:%d", nowUTC.UnixNano())
				}
				evCanceledMs := rs.canceledAtMs
				if evCanceledMs <= 0 {
					evCanceledMs = nowMs
				}
				evID := ledgerSubEventID("ledger:revoke:", evKey+":"+rs.id)
				pendingEvents = append(pendingEvents, UnlimitedSubscriptionEvent{
					EventID:              evID,
					StripeSubscriptionID: rs.id,
					AccountID:            in.AccountID,
					EventType:            "ledger.operator_revoked",
					Status:               "canceled",
					CancelAtPeriodEnd:    rs.cancelAtPeriodEnd != 0,
					Agents:               rs.agents,
					CanceledAtMs:         evCanceledMs,
					EventCreatedMs:       nowMs,
				})
			}
		}
		out.RevokedCount, out.RestoredCredits = n, restored
		st, err := unlimitedStatusTx(ctx, conn, cfg, in.AccountID, nowUTC)
		out.Unlimited = st
		return err
	})
	if err != nil {
		return RevokeUnlimitedResult{}, err
	}
	s.recordSubEventsBestEffort(ctx, pendingEvents, nowUTC)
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
		// A granted period was never paid for, so there is nothing to refund.
		paid := false
		for _, f := range fees {
			paid = paid || f.funding != UnlimitedFundingGrant
		}
		if paid && mode == unlimitedRestoreNone && reason != UnlimitedRevokeReasonOperatorAbuse {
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
		if f.funding != UnlimitedFundingBalance {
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
