package billing

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

// Malibu Pass (pass and pass_plus): tiered flat-rate monthly card
// subscriptions for one routed model with hard monthly stops, smooth nested
// rolling caps (day-1 ramp, 1h, 24h, 7d), exact replica-safe concurrency
// ceilings, synchronous card-fingerprint uniqueness, and invite/waitlist
// support.
//
// Usage is bucketed by hour at admittedAt (never closedAt) inside
// pass_usage_hourly so long-running streams cannot shift consumption across
// rolling window boundaries.

const passPlanSchema = `
CREATE TABLE IF NOT EXISTS pass_subscriptions (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    account_id TEXT NOT NULL,
    tier TEXT NOT NULL CHECK(tier IN ('pass','pass_plus')),
    stripe_subscription_id TEXT NOT NULL UNIQUE,
    stripe_customer_id TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL CHECK(status IN ('incomplete','active','past_due','canceled','unpaid','paused','revoked')),
    current_period_start_ms INTEGER NOT NULL DEFAULT 0,
    current_period_end_ms INTEGER NOT NULL DEFAULT 0,
    first_period_start_ms INTEGER NOT NULL DEFAULT 0,
    cancel_at_period_end INTEGER NOT NULL DEFAULT 0 CHECK(cancel_at_period_end IN (0,1)),
    canceled_at_ms INTEGER NOT NULL DEFAULT 0,
    payg_fallback INTEGER NOT NULL DEFAULT 0 CHECK(payg_fallback IN (0,1)),
    abuse_pace_tier TEXT NOT NULL DEFAULT 'none' CHECK(abuse_pace_tier IN ('none','soft','deep')),
    created_at_utc TEXT NOT NULL,
    updated_at_utc TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_pass_subscriptions_account ON pass_subscriptions(account_id, status, current_period_end_ms);
CREATE INDEX IF NOT EXISTS idx_pass_subscriptions_tier_status ON pass_subscriptions(tier, status, current_period_end_ms);
CREATE INDEX IF NOT EXISTS idx_pass_subscriptions_customer ON pass_subscriptions(stripe_customer_id) WHERE stripe_customer_id <> '';

CREATE TABLE IF NOT EXISTS pass_card_fingerprints (
    card_fingerprint TEXT PRIMARY KEY,
    account_id TEXT NOT NULL,
    stripe_customer_id TEXT NOT NULL DEFAULT '',
    stripe_subscription_id TEXT NOT NULL DEFAULT '',
    state TEXT NOT NULL CHECK(state IN ('active','released','banned')),
    funding TEXT NOT NULL DEFAULT '',
    wallet_type TEXT NOT NULL DEFAULT '',
    iin TEXT NOT NULL DEFAULT '',
    issuer TEXT NOT NULL DEFAULT '',
    country TEXT NOT NULL DEFAULT '',
    brand TEXT NOT NULL DEFAULT '',
    radar_active_listed INTEGER NOT NULL DEFAULT 0 CHECK(radar_active_listed IN (0,1)),
    radar_banned_listed INTEGER NOT NULL DEFAULT 0 CHECK(radar_banned_listed IN (0,1)),
    updated_at_utc TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_pass_card_fp_account ON pass_card_fingerprints(account_id);
CREATE INDEX IF NOT EXISTS idx_pass_card_fp_sub ON pass_card_fingerprints(stripe_subscription_id) WHERE stripe_subscription_id <> '';
CREATE INDEX IF NOT EXISTS idx_pass_card_fp_active_radar ON pass_card_fingerprints(state, radar_active_listed, updated_at_utc) WHERE state = 'active' AND radar_active_listed = 0;
CREATE INDEX IF NOT EXISTS idx_pass_card_fp_banned_radar ON pass_card_fingerprints(state, radar_banned_listed, updated_at_utc) WHERE state = 'banned' AND radar_banned_listed = 0;

CREATE TABLE IF NOT EXISTS pass_usage_hourly (
    account_id TEXT NOT NULL,
    hour_bucket_ms INTEGER NOT NULL,
    requests INTEGER NOT NULL DEFAULT 0 CHECK(requests >= 0),
    prompt_tokens INTEGER NOT NULL DEFAULT 0 CHECK(prompt_tokens >= 0),
    cached_prompt_tokens INTEGER NOT NULL DEFAULT 0 CHECK(cached_prompt_tokens >= 0),
    completion_tokens INTEGER NOT NULL DEFAULT 0 CHECK(completion_tokens >= 0),
    fair_use_units INTEGER NOT NULL DEFAULT 0 CHECK(fair_use_units >= 0),
    PRIMARY KEY(account_id, hour_bucket_ms)
);

CREATE TABLE IF NOT EXISTS pass_invite_codes (
    code_hash TEXT PRIMARY KEY,
    created_by TEXT NOT NULL DEFAULT '',
    max_uses INTEGER NOT NULL DEFAULT 1 CHECK(max_uses >= 1),
    used_count INTEGER NOT NULL DEFAULT 0 CHECK(used_count >= 0 AND used_count <= max_uses),
    expires_at_utc TEXT NOT NULL DEFAULT '',
    redeemed_by_account_id TEXT NOT NULL DEFAULT '',
    reserved_by_account_id TEXT NOT NULL DEFAULT '',
    reserved_until_ms INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS pass_rejection_strikes (
    account_id TEXT PRIMARY KEY,
    strike_count INTEGER NOT NULL DEFAULT 0 CHECK(strike_count >= 0),
    last_rejected_at_ms INTEGER NOT NULL DEFAULT 0,
    paused_until_ms INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS pass_waitlist (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    account_id TEXT NOT NULL,
    tier TEXT NOT NULL CHECK(tier IN ('pass','pass_plus')),
    email TEXT NOT NULL DEFAULT '',
    created_at_utc TEXT NOT NULL,
    UNIQUE(account_id, tier)
);
CREATE INDEX IF NOT EXISTS idx_pass_waitlist_tier_created ON pass_waitlist(tier, created_at_utc);

CREATE TABLE IF NOT EXISTS pass_subscription_invoices (
    stripe_invoice_id TEXT PRIMARY KEY,
    stripe_subscription_id TEXT NOT NULL,
    account_id TEXT NOT NULL,
    tier TEXT NOT NULL CHECK(tier IN ('pass','pass_plus')),
    payment_intent_id TEXT NOT NULL DEFAULT '',
    card_fingerprint TEXT NOT NULL DEFAULT '',
    amount_cents INTEGER NOT NULL,
    granted INTEGER NOT NULL DEFAULT 0 CHECK(granted IN (0,1)),
    created_at_utc TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_pass_sub_invoices_sub ON pass_subscription_invoices(stripe_subscription_id);
CREATE INDEX IF NOT EXISTS idx_pass_sub_invoices_account ON pass_subscription_invoices(account_id);
CREATE INDEX IF NOT EXISTS idx_pass_sub_invoices_card ON pass_subscription_invoices(card_fingerprint) WHERE card_fingerprint <> '';
CREATE UNIQUE INDEX IF NOT EXISTS idx_pass_sub_invoices_pi ON pass_subscription_invoices(payment_intent_id) WHERE payment_intent_id <> '';

CREATE TABLE IF NOT EXISTS pass_revocations (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    stripe_subscription_id TEXT NOT NULL,
    account_id TEXT NOT NULL,
    reason TEXT NOT NULL,
    actor TEXT NOT NULL,
    refund_cents INTEGER NOT NULL DEFAULT 0 CHECK(refund_cents >= 0),
    banned_card INTEGER NOT NULL DEFAULT 0 CHECK(banned_card IN (0,1)),
    idempotency_key TEXT NOT NULL DEFAULT '',
    created_at_utc TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_pass_revocations_account ON pass_revocations(account_id);
CREATE UNIQUE INDEX IF NOT EXISTS idx_pass_revocations_idem ON pass_revocations(account_id, idempotency_key) WHERE idempotency_key <> '';
CREATE TRIGGER IF NOT EXISTS pass_revocations_no_update
BEFORE UPDATE ON pass_revocations BEGIN SELECT RAISE(ABORT, 'pass_revocations is append-only'); END;
CREATE TRIGGER IF NOT EXISTS pass_revocations_no_delete
BEFORE DELETE ON pass_revocations BEGIN SELECT RAISE(ABORT, 'pass_revocations is append-only'); END;
`

// Pass tier, state, and abuse-pace constants.
const (
	PassTierStandard = config.PassTierStandard
	PassTierPlus     = config.PassTierPlus

	PassCardStateActive   = "active"
	PassCardStateReleased = "released"
	PassCardStateBanned   = "banned"

	PassAbusePaceNone = "none"
	PassAbusePaceSoft = "soft"
	PassAbusePaceDeep = "deep"

	passLiveStatusSQL = `'active','past_due','unpaid'`
	passHourMs        = int64(time.Hour / time.Millisecond)
	passDayMs         = 24 * passHourMs
	passWeekMs        = 7 * passDayMs
)

var (
	ErrPassSalesClosed         = errors.New("pass: sales are closed")
	ErrPassRevocationDisabled  = errors.New("pass: revocation is disabled")
	ErrPassSoldOut             = errors.New("pass: tier subscriber cap reached")
	ErrPassInvalidTier         = errors.New("pass: invalid tier")
	ErrPassAlreadyActive       = errors.New("pass: subscription already active")
	ErrPassNotFound            = errors.New("pass: no active subscription")
	ErrPassCardInUse           = errors.New("pass: card fingerprint is already active or banned")
	ErrPassCardMissing         = errors.New("pass: card fingerprint is required")
	ErrPassPeriodCapReached    = errors.New("pass: monthly usage limit reached")
	ErrPassRollingCapReached   = errors.New("pass: rolling usage limit reached")
	ErrPassSlowLanePaced       = errors.New("pass: slow lane paced")
	ErrPassSlotsBusy           = errors.New("pass: concurrent slot limit reached")
	ErrPassInviteInvalid       = errors.New("pass: invite code is invalid, expired, or already redeemed")
	ErrPassWaitlistDisabled    = errors.New("pass: waitlist is closed")
	ErrPassInvoiceAmount       = errors.New("pass: invoice amount does not match tier price")
	ErrPassSubscriptionExpired = errors.New("pass: subscription not live")
)

// PassCapError carries window and Retry-After for rolling/day-1 Pass caps.
type PassCapError struct {
	Window     string
	RetryAfter time.Duration
}

func (e *PassCapError) Error() string {
	return fmt.Sprintf("%v (%s): retry after %s", ErrPassRollingCapReached, e.Window, e.RetryAfter)
}

func (e *PassCapError) Unwrap() error { return ErrPassRollingCapReached }

// PassPaceError marks silent soft/deep pacing; Tier stays internal.
type PassPaceError struct {
	Tier       string
	RetryAfter time.Duration
}

func (e *PassPaceError) Error() string {
	return fmt.Sprintf("%v: retry after %s", ErrPassSlowLanePaced, e.RetryAfter)
}
func (e *PassPaceError) Unwrap() error { return ErrPassSlowLanePaced }

// PassAdmit describes a coordinator admit decision under Malibu Pass.
type PassAdmit struct {
	Applied      bool
	PaygFallback bool
	// Paced reports that the Pass is in the slow lane; it is also set on a refusal.
	Paced              bool
	Tier               string
	MaxConcurrentSlots int
	RPMLimit           int
	PeriodEndMs        int64
	// OfflineEligible, OfflineUnits, InputWeightPPM, and CachedWeightPPM are
	// the offline-admission snapshot (offline_admit_version 3): eligible only
	// when the subscription is active (not past_due/unpaid/revoked/canceled),
	// un-paced (abuse_pace_tier == "none"), and not falling back to PAYG.
	// OfflineUnits is the remaining fair-use units to the nearest active cap
	// (monthly, day-1, 1h, 24h, 7d) net of open holds and this request's
	// worst-case units.
	OfflineEligible bool
	OfflineUnits    int64
	InputWeightPPM  int64
	CachedWeightPPM int64
}

// PassCardTelemetry holds expanded Stripe card details captured on invoice.paid.
type PassCardTelemetry struct {
	Fingerprint string
	Funding     string
	WalletType  string
	IIN         string
	Issuer      string
	Country     string
	Brand       string
}

// PassInvoiceInput describes a paid Pass subscription invoice.
type PassInvoiceInput struct {
	InvoiceID               string
	SubscriptionID          string
	AccountID               string
	CustomerID              string
	Tier                    string
	PaymentIntentID         string
	AmountCents             int64
	PeriodStartMs           int64
	PeriodEndMs             int64
	Card                    PassCardTelemetry
	InviteCodeHash          string
	SubEndedBeforePeriodEnd bool
}

// PassSubscriptionRow represents a stored pass_subscriptions record.
type PassSubscriptionRow struct {
	ID                   int64
	AccountID            string
	Tier                 string
	StripeSubscriptionID string
	StripeCustomerID     string
	Status               string
	CurrentPeriodStartMs int64
	CurrentPeriodEndMs   int64
	FirstPeriodStartMs   int64
	CancelAtPeriodEnd    bool
	CanceledAtMs         int64
	PaygFallback         bool
	AbusePaceTier        string
}

// PassPlanCatalogTier is the public catalog view of a single Pass tier.
// Internal caps, Radar list IDs, and BIN filters are intentionally omitted.
type PassPlanCatalogTier struct {
	Tier            string `json:"tier"`
	PriceCents      int64  `json:"price_cents"`
	SalesEnabled    bool   `json:"sales_enabled"`
	WaitlistEnabled bool   `json:"waitlist_enabled"`
	SeatsTotal      int    `json:"seats_total"`
	SeatsLeft       int    `json:"seats_left"`
	SoldOut         bool   `json:"sold_out"`
	// Sale is the planned or running sale while the waitlist is a line. SeatsLeft
	// and SoldOut describe what anyone can buy, so they open with its last part.
	Sale *PassSaleInfo `json:"sale,omitempty"`
}

// PassPlanCatalogEntry is the public catalog block for Malibu Pass.
type PassPlanCatalogEntry struct {
	Model           string `json:"model"`
	DurationDays    int    `json:"duration_days"`
	SalesEnabled    bool   `json:"sales_enabled"`
	WaitlistEnabled bool   `json:"waitlist_enabled"`
	// WaitlistLine means that the waitlist is a line in which inviting friends
	// moves people up.
	WaitlistLine bool `json:"waitlist_line"`
	// Leaderboard is set while the waitlist is a line, unless it is turned off.
	Leaderboard *PassLeaderboard      `json:"leaderboard,omitempty"`
	Tiers       []PassPlanCatalogTier `json:"tiers"`
}

// PassStatus is an authenticated account's Pass status and usage summary.
type PassStatus struct {
	Active            bool   `json:"active"`
	Tier              string `json:"tier,omitempty"`
	Model             string `json:"model,omitempty"`
	Status            string `json:"status,omitempty"`
	PeriodStartUTC    string `json:"period_start_utc,omitempty"`
	PeriodEndUTC      string `json:"period_end_utc,omitempty"`
	CancelAtPeriodEnd bool   `json:"cancel_at_period_end"`
	// RenewalLocked means Malibu does not renew this Pass. Without an active
	// Pass it means the account cannot buy one; the automatic lock of an ended
	// Pass subscription does not stop a new purchase and is not shown.
	RenewalLocked bool `json:"renewal_locked,omitempty"`
	// SubscriptionsUnavailable means the account can have no plan at all.
	SubscriptionsUnavailable bool `json:"subscriptions_unavailable,omitempty"`

	PaygFallback       bool   `json:"payg_fallback"`
	AbusePaceTier      string `json:"-"`
	MaxConcurrentSlots int    `json:"max_concurrent_slots,omitempty"`
	RPMLimit           int    `json:"rpm_limit,omitempty"`
	Requests           int64  `json:"requests"`
	PeriodUnits        int64  `json:"period_units"`
	UnitsPerPeriod     int64  `json:"units_per_period"`
	Day1Active         bool   `json:"day1_active"`
	Day1Units          int64  `json:"day1_units"`
	Day1UnitsCap       int64  `json:"day1_units_cap"`
	Rolling1hUnits     int64  `json:"rolling_1h_units"`
	Rolling1hUnitsCap  int64  `json:"rolling_1h_units_cap"`
	Rolling24hUnits    int64  `json:"rolling_24h_units"`
	Rolling24hUnitsCap int64  `json:"rolling_24h_units_cap"`
	Rolling7dUnits     int64  `json:"rolling_7d_units"`
	Rolling7dUnitsCap  int64  `json:"rolling_7d_units_cap"`
}

// PassCheckoutCheck contains precheck facts returned before creating a Stripe session.
type PassCheckoutCheck struct {
	StripeCustomerID string
	Tier             string
	PriceCents       int64
	StripePriceID    string
}

// PassReputationStats reports coordinator-side facts for the Pass reputation gate.
type PassReputationStats struct {
	SettledPAYGCredits int64 `json:"settled_payg_credits"`
	FirstActivityMs    int64 `json:"first_activity_ms"`
}

// PassRevokeInput describes an operator revocation of a Pass subscription.
type PassRevokeInput struct {
	AccountID      string
	SubscriptionID string
	Reason         string
	Actor          string
	RefundCents    int64
	BanCard        bool
	IdempotencyKey string
}

// PassRevokeResult reports the outcome of a Pass revocation.
type PassRevokeResult struct {
	AccountID       string `json:"account_id"`
	SubscriptionID  string `json:"subscription_id"`
	Tier            string `json:"tier"`
	Status          string `json:"status"`
	CardFingerprint string `json:"card_fingerprint,omitempty"`
	BannedCard      bool   `json:"banned_card"`
	RefundCents     int64  `json:"refund_cents"`
	AlreadyRevoked  bool   `json:"already_revoked"`
}

// SetPassPlanConfig atomically installs PassPlanConfig at boot and on SIGHUP reload.
func (s *Store) SetPassPlanConfig(cfg config.PassPlanConfig) {
	c := cfg.Clone()
	s.passCfg.Store(&c)
}

// PassPlanConfig returns the active PassPlanConfig (or defaults when unset).
func (s *Store) PassPlanConfig() config.PassPlanConfig {
	if p := s.passCfg.Load(); p != nil {
		return p.Clone()
	}
	return config.DefaultPassPlanConfig()
}

func (s *Store) ensurePassPlanTables(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, passPlanSchema); err != nil {
		return fmt.Errorf("pass plan schema: %w", err)
	}
	for _, col := range []struct{ name, ddl string }{
		{"reserved_by_account_id", `ALTER TABLE pass_invite_codes ADD COLUMN reserved_by_account_id TEXT NOT NULL DEFAULT ''`},
		{"reserved_until_ms", `ALTER TABLE pass_invite_codes ADD COLUMN reserved_until_ms INTEGER NOT NULL DEFAULT 0`},
	} {
		exists, err := s.columnExists(ctx, "pass_invite_codes", col.name)
		if err != nil {
			return fmt.Errorf("pass plan: check pass_invite_codes.%s: %w", col.name, err)
		}
		if exists {
			continue
		}
		if _, err := s.db.ExecContext(ctx, col.ddl); err != nil {
			return fmt.Errorf("pass plan: migrate pass_invite_codes.%s: %w", col.name, err)
		}
	}
	return nil
}

func saturatingAddInt64(a, b int64) int64 {
	if b > 0 && a > math.MaxInt64-b {
		return math.MaxInt64
	}
	if b < 0 && a < math.MinInt64-b {
		return math.MinInt64
	}
	return a + b
}

// IsValidPassTier reports whether tier is "pass" or "pass_plus".
func IsValidPassTier(tier string) bool {
	switch strings.ToLower(strings.TrimSpace(tier)) {
	case PassTierStandard, PassTierPlus:
		return true
	default:
		return false
	}
}

func normalizePassTier(tier string) (string, bool) {
	t := strings.ToLower(strings.TrimSpace(tier))
	if t == PassTierStandard || t == PassTierPlus {
		return t, true
	}
	return "", false
}

// HashPassInviteCode returns the lowercase SHA-256 hex digest of a trimmed invite code.
func HashPassInviteCode(code string) string {
	trimmed := strings.TrimSpace(code)
	if trimmed == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(trimmed))
	return hex.EncodeToString(sum[:])
}

func passCoveredModel(cfg config.PassPlanConfig) string {
	if m := strings.TrimSpace(cfg.Model); m != "" {
		return m
	}
	return UnlimitedModel
}

func isPassCoveredModelFor(cfg config.PassPlanConfig, model, normalizedModel string) bool {
	return IsUnlimitedCoveredModelFor(passCoveredModel(cfg), model, normalizedModel)
}

func passFairUseUnits(tierCfg config.PassTierConfig, prompt, cached, completion int64) int64 {
	return weightedFairUseUnits(tierCfg.FairUseInputWeightPPM, tierCfg.FairUseCachedWeightPPM, prompt, cached, completion)
}

func passStatusIsLive(status string) bool {
	switch status {
	case "active", "past_due", "unpaid":
		return true
	default:
		return false
	}
}

func currentPassSubscriptionTx(ctx context.Context, q allowanceDB, accountID string, nowMs int64) (PassSubscriptionRow, bool, error) {
	var row PassSubscriptionRow
	var cancel, payg int
	err := q.QueryRowContext(ctx, `
SELECT id, account_id, tier, stripe_subscription_id, stripe_customer_id, status,
       current_period_start_ms, current_period_end_ms, first_period_start_ms,
       cancel_at_period_end, canceled_at_ms, payg_fallback, abuse_pace_tier
  FROM pass_subscriptions
 WHERE account_id = ? AND status IN (`+passLiveStatusSQL+`) AND current_period_end_ms > ?
 ORDER BY id DESC LIMIT 1`, accountID, nowMs).Scan(
		&row.ID, &row.AccountID, &row.Tier, &row.StripeSubscriptionID, &row.StripeCustomerID, &row.Status,
		&row.CurrentPeriodStartMs, &row.CurrentPeriodEndMs, &row.FirstPeriodStartMs,
		&cancel, &row.CanceledAtMs, &payg, &row.AbusePaceTier,
	)
	if unlimNoRows(err) {
		return PassSubscriptionRow{}, false, nil
	}
	if err != nil {
		return PassSubscriptionRow{}, false, fmt.Errorf("pass: current subscription: %w", err)
	}
	row.CancelAtPeriodEnd = cancel != 0
	row.PaygFallback = payg != 0
	return row, true, nil
}

// HasActivePassPeriodTx reports whether accountID holds an active Pass subscription at nowMs.
func HasActivePassPeriodTx(ctx context.Context, q allowanceDB, accountID string, nowMs int64) (bool, error) {
	_, ok, err := currentPassSubscriptionTx(ctx, q, accountID, nowMs)
	return ok, err
}

func countPassSubscribersTx(ctx context.Context, q allowanceDB, tier string, nowMs int64) (int, error) {
	var n int
	if err := q.QueryRowContext(ctx, `
SELECT COUNT(*) FROM pass_subscriptions
 WHERE tier = ? AND status IN (`+passLiveStatusSQL+`) AND current_period_end_ms > ?`, tier, nowMs).Scan(&n); err != nil {
		return 0, fmt.Errorf("pass: count subscribers: %w", err)
	}
	return n, nil
}

func sumPassUsageTx(ctx context.Context, q allowanceDB, accountID string, startBucketMs, endBucketMs int64) (units, requests int64, err error) {
	if endBucketMs < startBucketMs {
		return 0, 0, nil
	}
	err = q.QueryRowContext(ctx, `
SELECT COALESCE(SUM(fair_use_units), 0), COALESCE(SUM(requests), 0)
  FROM pass_usage_hourly
 WHERE account_id = ? AND hour_bucket_ms >= ? AND hour_bucket_ms <= ?`, accountID, startBucketMs, endBucketMs).Scan(&units, &requests)
	if err != nil {
		return 0, 0, fmt.Errorf("pass: sum hourly usage: %w", err)
	}
	return units, requests, nil
}

// passCoversAtTx reports whether accountID holds an active (not revoked,
// canceled-past-end, past_due, or unpaid) Pass subscription covering model at
// t, and returns its tier. Used by zero-bound Pass late admit.
func (s *Store) passCoversAtTx(ctx context.Context, q allowanceDB, accountID, model, normalizedModel string, t time.Time) (string, bool, error) {
	cfg := s.PassPlanConfig()
	if !isPassCoveredModelFor(cfg, model, normalizedModel) {
		return "", false, nil
	}
	nowMs := utcNow(t).UnixMilli()
	sub, active, err := currentPassSubscriptionTx(ctx, q, accountID, nowMs)
	if err != nil || !active || sub.Status != "active" || nowMs < sub.CurrentPeriodStartMs {
		return "", false, err
	}
	if _, ok := cfg.TierConfig(sub.Tier); !ok {
		return "", false, nil
	}
	return sub.Tier, true, nil
}

// admitPassCheckTx evaluates Malibu Pass eligibility, hard monthly cap,
// silent slow-lane pacing, day-1 ramp, nested rolling 1h/24h/7d caps, and
// exact replica-safe concurrency ceiling inside the caller's BEGIN IMMEDIATE
// transaction. When payg_fallback is enabled, any usage cap or pacing pause
// returns PassAdmit{PaygFallback: true}, nil so the caller bills normal
// prepaid PAYG credits (never stake allowance or offline prepaid); concurrent
// slot limits (ErrPassSlotsBusy) remain enforced.
func admitPassCheckTx(ctx context.Context, conn *sql.Conn, cfg config.PassPlanConfig, accountID, model, normalizedModel string, maxPromptTokens, maxOutputTokens int64, now time.Time) (admit PassAdmit, err error) {
	if !isPassCoveredModelFor(cfg, model, normalizedModel) {
		return PassAdmit{}, nil
	}
	nowMs := utcNow(now).UnixMilli()
	sub, active, err := currentPassSubscriptionTx(ctx, conn, accountID, nowMs)
	if err != nil || !active {
		return PassAdmit{}, err
	}
	tierCfg, ok := cfg.TierConfig(sub.Tier)
	if !ok {
		return PassAdmit{}, nil
	}
	curBucket := unlimitedHourBucketMs(nowMs)
	paceTier := strings.ToLower(strings.TrimSpace(sub.AbusePaceTier))
	pacingActive := cfg.AbusePacing.Enabled && (paceTier == PassAbusePaceSoft || paceTier == PassAbusePaceDeep)
	effectiveMaxSlots := tierCfg.MaxConcurrentSlots
	var paceCapUnits int64
	if pacingActive {
		defer func() { admit.Paced = true }()
		effectiveMaxSlots, paceCapUnits = 1, cfg.AbusePacing.SoftPaceFor(sub.Tier)
		if paceTier == PassAbusePaceDeep {
			// Never looser than the tier's soft pace.
			paceCapUnits = min(paceCapUnits, cfg.AbusePacing.DeepPaceUnitsPerHour)
		}
	}
	if effectiveMaxSlots <= 0 {
		return PassAdmit{}, ErrPassSlotsBusy
	}
	maxHoldScan := effectiveMaxSlots + 1
	// Offline Pass holds represent already-served requests waiting for close;
	// exclude them from live slot and provisional checks (matching Unlimited).
	holdRows, err := conn.QueryContext(ctx, `
SELECT max_prompt_tokens, max_output_tokens FROM routed_holds
 WHERE account_id = ? AND status = 'active' AND pass_applied = 1 AND offline = 0
 LIMIT ?`, accountID, maxHoldScan)
	if err != nil {
		return PassAdmit{}, fmt.Errorf("pass: active hold lookup: %w", err)
	}
	var openCount int
	var openProvisionalUnits int64
	for holdRows.Next() {
		var maxP, maxO int64
		if err := holdRows.Scan(&maxP, &maxO); err != nil {
			_ = holdRows.Close()
			return PassAdmit{}, fmt.Errorf("pass: scan active hold: %w", err)
		}
		openCount++
		if openCount >= effectiveMaxSlots {
			_ = holdRows.Close()
			return PassAdmit{}, ErrPassSlotsBusy
		}
		openProvisionalUnits = saturatingAddInt64(openProvisionalUnits, passFairUseUnits(tierCfg, maxP, 0, maxO))
	}
	if err := holdRows.Err(); err != nil {
		_ = holdRows.Close()
		return PassAdmit{}, fmt.Errorf("pass: iter active holds: %w", err)
	}
	_ = holdRows.Close()

	incomingUnits := passFairUseUnits(tierCfg, max(maxPromptTokens, 0), 0, max(maxOutputTokens, 0))
	needed := saturatingAddInt64(openProvisionalUnits, incomingUnits)
	offlineRem := int64(math.MaxInt64)
	hasCap := false
	trackOfflineRem := func(capUnits, usedUnits int64) {
		hasCap = true
		rem := satAdd(satAdd(capUnits, -usedUnits), -needed)
		if rem < offlineRem {
			offlineRem = rem
		}
	}

	// 1. Hard monthly stop (opt-in PAYG fallback bypasses the hard stop).
	if tierCfg.UnitsPerPeriod > 0 && sub.CurrentPeriodStartMs > 0 {
		periodStartBucket := unlimitedHourBucketMs(sub.CurrentPeriodStartMs)
		periodUnits, _, err := sumPassUsageTx(ctx, conn, accountID, periodStartBucket, curBucket)
		if err != nil {
			return PassAdmit{}, err
		}
		if saturatingAddInt64(periodUnits, openProvisionalUnits) >= tierCfg.UnitsPerPeriod {
			if sub.PaygFallback {
				return PassAdmit{PaygFallback: true}, nil
			}
			return PassAdmit{}, ErrPassPeriodCapReached
		}
		trackOfflineRem(tierCfg.UnitsPerPeriod, periodUnits)
	}

	// 1b. Slow-lane hourly cap when pacing is active (opt-in PAYG fallback
	// bypasses the pause and falls through to normal prepaid billing). Soft
	// counts the current UTC clock hour; deep also counts the hour before.
	if pacingActive && paceCapUnits > 0 {
		firstBucket := curBucket
		if paceTier == PassAbusePaceDeep {
			firstBucket -= passHourMs
		}
		units, _, err := sumPassUsageTx(ctx, conn, accountID, firstBucket, curBucket)
		if err != nil {
			return PassAdmit{}, err
		}
		if saturatingAddInt64(units, openProvisionalUnits) >= paceCapUnits {
			if sub.PaygFallback {
				return PassAdmit{PaygFallback: true}, nil
			}
			retry := time.Minute
			if paceTier == PassAbusePaceSoft && units >= paceCapUnits {
				// Only the next clock hour makes room again.
				retry = max(time.Duration(curBucket+passHourMs-nowMs)*time.Millisecond, time.Second)
			}
			return PassAdmit{}, &PassPaceError{Tier: paceTier, RetryAfter: retry}
		}
	}

	// 2. Day-1 ramp cap: hours 0..24 of the account's initial Pass period.
	if tierCfg.Day1UnitsCap > 0 && sub.FirstPeriodStartMs > 0 && nowMs < sub.FirstPeriodStartMs+passDayMs {
		startBucket := unlimitedHourBucketMs(sub.FirstPeriodStartMs)
		day1Units, _, err := sumPassUsageTx(ctx, conn, accountID, startBucket, curBucket)
		if err != nil {
			return PassAdmit{}, err
		}
		if saturatingAddInt64(day1Units, openProvisionalUnits) >= tierCfg.Day1UnitsCap {
			if sub.PaygFallback {
				return PassAdmit{PaygFallback: true}, nil
			}
			retry := time.Duration((sub.FirstPeriodStartMs+passDayMs)-nowMs) * time.Millisecond
			if retry < time.Second {
				retry = time.Second
			}
			return PassAdmit{}, &PassCapError{Window: "day1", RetryAfter: retry}
		}
		trackOfflineRem(tierCfg.Day1UnitsCap, day1Units)
	}

	// 3. Smooth nested rolling caps (1h uses 1-hour lookback to prevent 2x boundary bursts).
	for _, w := range []struct {
		name     string
		lookback int64
		capUnits int64
		retry    time.Duration
	}{
		{"1h", passHourMs, tierCfg.Rolling1hUnitsCap, time.Minute},
		{"24h", 23 * passHourMs, tierCfg.Rolling24hUnitsCap, 5 * time.Minute},
		{"7d", 167 * passHourMs, tierCfg.Rolling7dUnitsCap, 15 * time.Minute},
	} {
		if w.capUnits <= 0 {
			continue
		}
		units, _, err := sumPassUsageTx(ctx, conn, accountID, curBucket-w.lookback, curBucket)
		if err != nil {
			return PassAdmit{}, err
		}
		if saturatingAddInt64(units, openProvisionalUnits) >= w.capUnits {
			if sub.PaygFallback {
				return PassAdmit{PaygFallback: true}, nil
			}
			return PassAdmit{}, &PassCapError{Window: w.name, RetryAfter: w.retry}
		}
		trackOfflineRem(w.capUnits, units)
	}

	offlineUnits := int64(0)
	if hasCap {
		offlineUnits = max(offlineRem, 0)
	}
	offlineEligible := hasCap && sub.Status == "active" && !pacingActive && paceTier == PassAbusePaceNone &&
		offlineUnits > 0 && effectiveMaxSlots > 0

	return PassAdmit{
		Applied:            true,
		Tier:               sub.Tier,
		MaxConcurrentSlots: effectiveMaxSlots,
		RPMLimit:           tierCfg.RPMLimit,
		PeriodEndMs:        sub.CurrentPeriodEndMs,
		OfflineEligible:    offlineEligible,
		OfflineUnits:       offlineUnits,
		InputWeightPPM:     max(tierCfg.FairUseInputWeightPPM, 0),
		CachedWeightPPM:    max(tierCfg.FairUseCachedWeightPPM, 0),
	}, nil
}

// recordPassUsageTx records closed request usage into pass_usage_hourly
// bucketed strictly at admittedAt (NOT closedAt) to prevent hour-boundary
// shifting on long-lived streams. Non-served zero-token closes are skipped.
func recordPassUsageTx(ctx context.Context, conn *sql.Conn, cfg config.PassPlanConfig, accountID, tier string, admittedAt time.Time, prompt, cached, completion int64) error {
	prompt = max(prompt, 0)
	cached = min(max(cached, 0), prompt)
	completion = max(completion, 0)
	if prompt == 0 && completion == 0 {
		return nil
	}
	tierCfg, ok := cfg.TierConfig(tier)
	if !ok {
		tierCfg = cfg.Tiers.Pass
	}
	bucketMs := unlimitedHourBucketMs(utcNow(admittedAt).UnixMilli())
	units := passFairUseUnits(tierCfg, prompt, cached, completion)
	if _, err := conn.ExecContext(ctx, `
INSERT INTO pass_usage_hourly (account_id, hour_bucket_ms, requests, prompt_tokens, cached_prompt_tokens, completion_tokens, fair_use_units)
VALUES (?, ?, 1, ?, ?, ?, ?)
ON CONFLICT(account_id, hour_bucket_ms) DO UPDATE SET
    requests = pass_usage_hourly.requests + 1,
    prompt_tokens = pass_usage_hourly.prompt_tokens + excluded.prompt_tokens,
    cached_prompt_tokens = pass_usage_hourly.cached_prompt_tokens + excluded.cached_prompt_tokens,
    completion_tokens = pass_usage_hourly.completion_tokens + excluded.completion_tokens,
    fair_use_units = pass_usage_hourly.fair_use_units + excluded.fair_use_units`,
		accountID, bucketMs, prompt, cached, completion, units); err != nil {
		return fmt.Errorf("pass: record hourly usage: %w", err)
	}
	// Bounded per-account retention prune (60 days) keeping table growth bounded.
	pruneCutoff := bucketMs - 60*passDayMs
	_, _ = conn.ExecContext(ctx, `
DELETE FROM pass_usage_hourly
 WHERE rowid IN (
     SELECT rowid FROM pass_usage_hourly
      WHERE account_id = ? AND hour_bucket_ms < ?
      LIMIT 64
 )`, accountID, pruneCutoff)
	return nil
}

// PassPlanCatalogEntry returns the public catalog entry with live seat counts and sold-out flags.
func (s *Store) PassPlanCatalogEntry(ctx context.Context, now time.Time) (PassPlanCatalogEntry, error) {
	cfg := s.PassPlanConfig()
	nowMs := utcNow(now).UnixMilli()
	entry := PassPlanCatalogEntry{
		Model:           passCoveredModel(cfg),
		DurationDays:    30,
		SalesEnabled:    cfg.SalesEnabled,
		WaitlistEnabled: cfg.WaitlistEnabled,
		WaitlistLine:    cfg.Line.Enabled,
		Tiers:           make([]PassPlanCatalogTier, 0, 2),
	}
	for _, item := range []struct {
		name string
		cfg  config.PassTierConfig
	}{
		{PassTierStandard, cfg.Tiers.Pass},
		{PassTierPlus, cfg.Tiers.PassPlus},
	} {
		n, err := countPassSubscribersTx(ctx, s.db, item.name, nowMs)
		if err != nil {
			return PassPlanCatalogEntry{}, err
		}
		seatsTotal := max(item.cfg.MaxActiveSubscribers, 0)
		seatsLeft := max(seatsTotal-n, 0)
		var sale *PassSaleInfo
		if cfg.Line.Enabled {
			if sale, seatsLeft, err = passSaleInfo(ctx, s.db, cfg, item.name, seatsTotal, nowMs); err != nil {
				return PassPlanCatalogEntry{}, err
			}
		}
		entry.Tiers = append(entry.Tiers, PassPlanCatalogTier{
			Tier:            item.name,
			PriceCents:      item.cfg.PriceCents,
			SalesEnabled:    cfg.SalesEnabled,
			WaitlistEnabled: cfg.WaitlistEnabled,
			SeatsTotal:      seatsTotal,
			SeatsLeft:       seatsLeft,
			SoldOut:         seatsLeft == 0,
			Sale:            sale,
		})
	}
	if b := s.passBoard(ctx, utcNow(now)); b != nil {
		entry.Leaderboard = &b.public
	}
	return entry, nil
}

// PassPlanCatalogStaticEntry returns a fail-closed catalog entry reporting all tiers sold out.
func (s *Store) PassPlanCatalogStaticEntry() PassPlanCatalogEntry {
	cfg := s.PassPlanConfig()
	return PassPlanCatalogEntry{
		Model:           passCoveredModel(cfg),
		DurationDays:    30,
		SalesEnabled:    cfg.SalesEnabled,
		WaitlistEnabled: cfg.WaitlistEnabled,
		WaitlistLine:    cfg.Line.Enabled,
		Tiers: []PassPlanCatalogTier{
			{Tier: PassTierStandard, PriceCents: cfg.Tiers.Pass.PriceCents, SalesEnabled: cfg.SalesEnabled, WaitlistEnabled: cfg.WaitlistEnabled, SeatsTotal: max(cfg.Tiers.Pass.MaxActiveSubscribers, 0), SeatsLeft: 0, SoldOut: true},
			{Tier: PassTierPlus, PriceCents: cfg.Tiers.PassPlus.PriceCents, SalesEnabled: cfg.SalesEnabled, WaitlistEnabled: cfg.WaitlistEnabled, SeatsTotal: max(cfg.Tiers.PassPlus.MaxActiveSubscribers, 0), SeatsLeft: 0, SoldOut: true},
		},
	}
}

// GetPassStatus returns an account's active Pass status and rolling usage windows.
func (s *Store) GetPassStatus(ctx context.Context, accountID string, now time.Time) (PassStatus, error) {
	return passStatusTx(ctx, s.db, s.PassPlanConfig(), accountID, now)
}

func passStatusTx(ctx context.Context, q allowanceDB, cfg config.PassPlanConfig, accountID string, now time.Time) (PassStatus, error) {
	accountID = unlimTrim(accountID)
	if !unlimitedAccountIDPattern.MatchString(accountID) {
		return PassStatus{}, ErrPlanInvalidInput
	}
	now = utcNow(now)
	nowMs := now.UnixMilli()
	sub, active, err := currentPassSubscriptionTx(ctx, q, accountID, nowMs)
	if err != nil {
		return PassStatus{}, err
	}
	// sub is the current subscription, or empty without one. Another
	// subscription's automatic lock never matches (TestPassSummaryShowsAutomaticLock).
	renewalLocked, unavailable, err := planLockFlagsQ(ctx, q, accountID, RenewalLockPlanPass, sub.StripeSubscriptionID)
	if err != nil {
		return PassStatus{}, err
	}
	if !active {
		return PassStatus{Active: false, RenewalLocked: renewalLocked, SubscriptionsUnavailable: unavailable}, nil
	}
	tierCfg, ok := cfg.TierConfig(sub.Tier)
	if !ok {
		return PassStatus{Active: false, RenewalLocked: renewalLocked, SubscriptionsUnavailable: unavailable}, nil
	}
	curBucket := unlimitedHourBucketMs(nowMs)
	periodUnits, periodReqs, err := sumPassUsageTx(ctx, q, accountID, unlimitedHourBucketMs(sub.CurrentPeriodStartMs), curBucket)
	if err != nil {
		return PassStatus{}, err
	}
	r1h, _, err := sumPassUsageTx(ctx, q, accountID, curBucket-passHourMs, curBucket)
	if err != nil {
		return PassStatus{}, err
	}
	r24h, _, err := sumPassUsageTx(ctx, q, accountID, curBucket-23*passHourMs, curBucket)
	if err != nil {
		return PassStatus{}, err
	}
	r7d, _, err := sumPassUsageTx(ctx, q, accountID, curBucket-167*passHourMs, curBucket)
	if err != nil {
		return PassStatus{}, err
	}
	day1Active := sub.FirstPeriodStartMs > 0 && nowMs < sub.FirstPeriodStartMs+passDayMs
	var day1Units int64
	if day1Active {
		day1Units, _, err = sumPassUsageTx(ctx, q, accountID, unlimitedHourBucketMs(sub.FirstPeriodStartMs), curBucket)
		if err != nil {
			return PassStatus{}, err
		}
	}
	return PassStatus{
		Active:            true,
		Tier:              sub.Tier,
		Model:             passCoveredModel(cfg),
		Status:            sub.Status,
		PeriodStartUTC:    time.UnixMilli(sub.CurrentPeriodStartMs).UTC().Format(time.RFC3339),
		PeriodEndUTC:      time.UnixMilli(sub.CurrentPeriodEndMs).UTC().Format(time.RFC3339),
		CancelAtPeriodEnd: sub.CancelAtPeriodEnd,
		RenewalLocked:     renewalLocked,

		SubscriptionsUnavailable: unavailable,

		PaygFallback:       sub.PaygFallback,
		AbusePaceTier:      sub.AbusePaceTier,
		MaxConcurrentSlots: tierCfg.MaxConcurrentSlots,
		RPMLimit:           tierCfg.RPMLimit,
		Requests:           periodReqs,
		PeriodUnits:        periodUnits,
		UnitsPerPeriod:     tierCfg.UnitsPerPeriod,
		Day1Active:         day1Active,
		Day1Units:          day1Units,
		Day1UnitsCap:       tierCfg.Day1UnitsCap,
		Rolling1hUnits:     r1h,
		Rolling1hUnitsCap:  tierCfg.Rolling1hUnitsCap,
		Rolling24hUnits:    r24h,
		Rolling24hUnitsCap: tierCfg.Rolling24hUnitsCap,
		Rolling7dUnits:     r7d,
		Rolling7dUnitsCap:  tierCfg.Rolling7dUnitsCap,
	}, nil
}

// GetPassSubscriptionByAccount returns the account's live Pass subscription row.
func (s *Store) GetPassSubscriptionByAccount(ctx context.Context, accountID string, now time.Time) (PassSubscriptionRow, bool, error) {
	accountID = unlimTrim(accountID)
	if !unlimitedAccountIDPattern.MatchString(accountID) {
		return PassSubscriptionRow{}, false, ErrPlanInvalidInput
	}
	return currentPassSubscriptionTx(ctx, s.db, accountID, utcNow(now).UnixMilli())
}

// GetLivePassSubscription returns the account's newest Pass subscription that
// Stripe can still charge, also when its paid period is over and the renewal is
// unpaid.
func (s *Store) GetLivePassSubscription(ctx context.Context, accountID string) (PassSubscriptionRow, bool, error) {
	accountID = unlimTrim(accountID)
	if !unlimitedAccountIDPattern.MatchString(accountID) {
		return PassSubscriptionRow{}, false, ErrPlanInvalidInput
	}
	return currentPassSubscriptionTx(ctx, s.db, accountID, 0)
}

// GetPassSubscriptionByID returns a Pass subscription row by Stripe subscription ID.
func (s *Store) GetPassSubscriptionByID(ctx context.Context, subID string) (PassSubscriptionRow, bool, error) {
	subID = unlimTrim(subID)
	if !validUnlimitedStripeID(subID) {
		return PassSubscriptionRow{}, false, ErrPlanInvalidInput
	}
	var row PassSubscriptionRow
	var cancel, payg int
	err := s.db.QueryRowContext(ctx, `
SELECT id, account_id, tier, stripe_subscription_id, stripe_customer_id, status,
       current_period_start_ms, current_period_end_ms, first_period_start_ms,
       cancel_at_period_end, canceled_at_ms, payg_fallback, abuse_pace_tier
  FROM pass_subscriptions
 WHERE stripe_subscription_id = ?`, subID).Scan(
		&row.ID, &row.AccountID, &row.Tier, &row.StripeSubscriptionID, &row.StripeCustomerID, &row.Status,
		&row.CurrentPeriodStartMs, &row.CurrentPeriodEndMs, &row.FirstPeriodStartMs,
		&cancel, &row.CanceledAtMs, &payg, &row.AbusePaceTier,
	)
	if unlimNoRows(err) {
		return PassSubscriptionRow{}, false, nil
	}
	if err != nil {
		return PassSubscriptionRow{}, false, fmt.Errorf("pass: subscription by id: %w", err)
	}
	row.CancelAtPeriodEnd = cancel != 0
	row.PaygFallback = payg != 0
	return row, true, nil
}

// SetPassPaygFallback toggles opt-in PAYG fallback when a Pass monthly,
// day-1, rolling (1h/24h/7d), or slow-lane pacing cap is reached. Concurrent
// slot limits remain enforced.
func (s *Store) SetPassPaygFallback(ctx context.Context, accountID string, enabled bool, now time.Time) (PassStatus, error) {
	accountID = unlimTrim(accountID)
	if !unlimitedAccountIDPattern.MatchString(accountID) {
		return PassStatus{}, ErrPlanInvalidInput
	}
	now = utcNow(now)
	nowMs := now.UnixMilli()
	val := 0
	if enabled {
		val = 1
	}
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		sub, active, err := currentPassSubscriptionTx(ctx, conn, accountID, nowMs)
		if err != nil {
			return err
		}
		if !active {
			return ErrPassNotFound
		}
		if err := recordBillingCompatFloorExec(ctx, conn, billingCompatContractPassPlan); err != nil {
			return fmt.Errorf("pass: compat floor: %w", err)
		}
		_, err = conn.ExecContext(ctx, `UPDATE pass_subscriptions SET payg_fallback = ?, updated_at_utc = ? WHERE id = ?`, val, now.Format(unlimTSFmt), sub.ID)
		return err
	})
	if err != nil {
		return PassStatus{}, err
	}
	return s.GetPassStatus(ctx, accountID, now)
}

func normalizePassAbusePaceTier(tier string) (string, bool) {
	switch t := strings.ToLower(strings.TrimSpace(tier)); t {
	case PassAbusePaceNone, PassAbusePaceSoft, PassAbusePaceDeep:
		return t, true
	default:
		return "", false
	}
}

func passAbusePaceRank(tier string) int {
	if tier == PassAbusePaceSoft {
		return 1
	}
	if tier == PassAbusePaceDeep {
		return 2
	}
	return 0
}

// SetPassAbusePaceTier unconditionally sets abuse_pace_tier (operator override/clear).
// note is optional and kept in the pace history. Returns the Stripe subscription
// ID and whether tier transitioned to deep. Never revokes.
func (s *Store) SetPassAbusePaceTier(ctx context.Context, accountID, tier, note string, now time.Time) (string, bool, error) {
	if note = strings.TrimSpace(note); note == "" {
		note = "set by operator"
	} else if !validAccountFreezeNote(note) {
		return "", false, ErrPlanInvalidInput
	}
	return s.setPassAbusePaceTier(ctx, accountID, tier, passPaceSourceOperator, note, now)
}

// EscalatePassAbusePaceTier monotonically escalates abuse_pace_tier (none -> soft -> deep).
func (s *Store) EscalatePassAbusePaceTier(ctx context.Context, accountID, tier string, now time.Time) (string, bool, error) {
	if norm, ok := normalizePassAbusePaceTier(tier); !ok || norm == PassAbusePaceNone {
		return "", false, ErrPlanInvalidInput
	}
	return s.setPassAbusePaceTier(ctx, accountID, tier, passPaceSourceScorer, "abuse score", now)
}

func (s *Store) setPassAbusePaceTier(ctx context.Context, accountID, tier, source, reason string, now time.Time) (subID string, transitionedToDeep bool, err error) {
	accountID = unlimTrim(accountID)
	normTier, ok := normalizePassAbusePaceTier(tier)
	if !unlimitedAccountIDPattern.MatchString(accountID) || !ok {
		return "", false, ErrPlanInvalidInput
	}
	now = utcNow(now)
	nowMs := now.UnixMilli()
	err = s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		sub, active, err := currentPassSubscriptionTx(ctx, conn, accountID, nowMs)
		if err != nil {
			return err
		}
		if !active {
			return ErrPassNotFound
		}
		subID = sub.StripeSubscriptionID
		prevTier := strings.ToLower(strings.TrimSpace(sub.AbusePaceTier))
		if prevTier == normTier {
			if normTier != PassAbusePaceSoft {
				return nil
			}
			// Whoever confirms a slowdown of the nonstop rule takes it over, so
			// that the rule does not release it (SPEC-005 §2.1l).
			if owner, _, err := passPaceOwnerQ(ctx, conn, sub); err != nil || owner != passPaceSourceNonstop {
				return err
			}
		} else if source == passPaceSourceScorer && passAbusePaceRank(normTier) < passAbusePaceRank(prevTier) {
			return nil
		}
		if err := changePassPaceTx(ctx, conn, sub, normTier, source, reason, false, now); err != nil {
			return err
		}
		transitionedToDeep = prevTier != PassAbusePaceDeep && normTier == PassAbusePaceDeep
		return nil
	})
	if err != nil {
		return "", false, err
	}
	return subID, transitionedToDeep, nil
}

// GetPassReputationStats returns settled PAYG credits and earliest recorded
// prepaid/routed activity timestamp for the Pass reputation gate.
func (s *Store) GetPassReputationStats(ctx context.Context, accountID string) (PassReputationStats, error) {
	accountID = unlimTrim(accountID)
	if !unlimitedAccountIDPattern.MatchString(accountID) {
		return PassReputationStats{}, ErrPlanInvalidInput
	}
	bal, err := s.PrepaidBalanceFor(ctx, accountID)
	if err != nil {
		return PassReputationStats{}, err
	}
	var earliest string
	if err := s.db.QueryRowContext(ctx, `
SELECT COALESCE(MIN(ts), '') FROM (
    SELECT created_at_utc AS ts FROM prepaid_payments WHERE account_id = ?1 AND status = 'credited'
    UNION ALL
    SELECT created_at_utc AS ts FROM prepaid_stripe_payments WHERE account_id = ?1
)`, accountID).Scan(&earliest); err != nil {
		return PassReputationStats{}, fmt.Errorf("pass: reputation first payment: %w", err)
	}
	var earliestMs int64
	if earliest != "" {
		if t, parseErr := time.Parse(time.RFC3339Nano, earliest); parseErr == nil {
			earliestMs = t.UTC().UnixMilli()
		}
	}
	return PassReputationStats{
		SettledPAYGCredits: max(bal.SpentCredits, 0),
		FirstActivityMs:    earliestMs,
	}, nil
}

// PassInviteCodeValid reports whether codeHash refers to an unredeemed, non-expired invite code.
func (s *Store) PassInviteCodeValid(ctx context.Context, codeHash string, now time.Time) (bool, error) {
	codeHash = strings.ToLower(strings.TrimSpace(codeHash))
	if codeHash == "" {
		return false, nil
	}
	return passInviteCodeValidTx(ctx, s.db, codeHash, utcNow(now))
}

func passInviteCodeValidTx(ctx context.Context, q allowanceDB, codeHash string, now time.Time) (bool, error) {
	return passInviteCodeAvailableForTx(ctx, q, codeHash, "", now)
}

func passInviteCodeAvailableForTx(ctx context.Context, q allowanceDB, codeHash, accountID string, now time.Time) (bool, error) {
	var maxUses, usedCount int
	var expires, reservedBy string
	var reservedUntilMs int64
	err := q.QueryRowContext(ctx, `SELECT max_uses, used_count, expires_at_utc, reserved_by_account_id, reserved_until_ms FROM pass_invite_codes WHERE code_hash = ?`, codeHash).
		Scan(&maxUses, &usedCount, &expires, &reservedBy, &reservedUntilMs)
	if unlimNoRows(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("pass: invite lookup: %w", err)
	}
	if usedCount >= maxUses {
		return false, nil
	}
	if strings.TrimSpace(expires) != "" {
		exp, parseErr := time.Parse(time.RFC3339Nano, expires)
		if parseErr != nil || !now.Before(exp) {
			return false, nil
		}
	}
	if maxUses == 1 && reservedBy != "" && reservedUntilMs > now.UnixMilli() && reservedBy != accountID {
		return false, nil
	}
	return true, nil
}

// ReservePassInviteCode atomically places a short TTL reservation on a single-use
// invite code before creating Stripe Checkout so concurrent buyers cannot both
// pay and burn duplicate-refund fees.
func (s *Store) ReservePassInviteCode(ctx context.Context, codeHash, accountID string, ttl time.Duration, now time.Time) error {
	codeHash = strings.ToLower(strings.TrimSpace(codeHash))
	accountID = unlimTrim(accountID)
	if codeHash == "" || accountID == "" {
		return ErrPassInviteInvalid
	}
	now = utcNow(now)
	untilMs := now.Add(ttl).UnixMilli()
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		ok, err := passInviteCodeAvailableForTx(ctx, conn, codeHash, accountID, now)
		if err != nil {
			return err
		}
		if !ok {
			return ErrPassInviteInvalid
		}
		if err := recordBillingCompatFloorExec(ctx, conn, billingCompatContractPassPlan); err != nil {
			return fmt.Errorf("pass: compat floor: %w", err)
		}
		res, err := conn.ExecContext(ctx, `
UPDATE pass_invite_codes
   SET reserved_by_account_id = ?, reserved_until_ms = ?
 WHERE code_hash = ? AND used_count < max_uses
   AND (max_uses > 1 OR reserved_by_account_id = '' OR reserved_until_ms <= ? OR reserved_by_account_id = ?)`,
			accountID, untilMs, codeHash, now.UnixMilli(), accountID)
		if err != nil {
			return fmt.Errorf("pass: reserve invite: %w", err)
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return ErrPassInviteInvalid
		}
		return nil
	})
}

// ReleasePassInviteCode clears an active reservation held by accountID.
func (s *Store) ReleasePassInviteCode(ctx context.Context, codeHash, accountID string) error {
	codeHash = strings.ToLower(strings.TrimSpace(codeHash))
	accountID = unlimTrim(accountID)
	if codeHash == "" || accountID == "" {
		return nil
	}
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `
UPDATE pass_invite_codes
   SET reserved_by_account_id = '', reserved_until_ms = 0
 WHERE code_hash = ? AND reserved_by_account_id = ?`, codeHash, accountID)
		return err
	})
}

// CreatePassInviteCode inserts a hashed invite code (single-use by default).
func (s *Store) CreatePassInviteCode(ctx context.Context, codeHash, createdBy string, maxUses int, expiresAt time.Time) error {
	codeHash = strings.ToLower(strings.TrimSpace(codeHash))
	if len(codeHash) != 64 || maxUses < 1 {
		return ErrPlanInvalidInput
	}
	expStr := ""
	if !expiresAt.IsZero() {
		expStr = expiresAt.UTC().Format(time.RFC3339Nano)
	}
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if err := recordBillingCompatFloorExec(ctx, conn, billingCompatContractPassPlan); err != nil {
			return fmt.Errorf("pass: compat floor: %w", err)
		}
		_, err := conn.ExecContext(ctx, `
INSERT INTO pass_invite_codes (code_hash, created_by, max_uses, used_count, expires_at_utc, redeemed_by_account_id)
VALUES (?, ?, ?, 0, ?, '')`, codeHash, strings.TrimSpace(createdBy), maxUses, expStr)
		return err
	})
}

func redeemPassInviteCodeTx(ctx context.Context, conn *sql.Conn, codeHash, accountID string, now time.Time) error {
	codeHash = strings.ToLower(strings.TrimSpace(codeHash))
	if codeHash == "" {
		return ErrPassInviteInvalid
	}
	ok, err := passInviteCodeAvailableForTx(ctx, conn, codeHash, accountID, now)
	if err != nil {
		return err
	}
	if !ok {
		return ErrPassInviteInvalid
	}
	res, err := conn.ExecContext(ctx, `
UPDATE pass_invite_codes
   SET used_count = used_count + 1,
       redeemed_by_account_id = ?,
       reserved_by_account_id = '',
       reserved_until_ms = 0
 WHERE code_hash = ? AND used_count < max_uses`, accountID, codeHash)
	if err != nil {
		return fmt.Errorf("pass: redeem invite: %w", err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrPassInviteInvalid
	}
	return nil
}

// PassCheckoutPrecheck verifies eligibility, capacity, and account standing before creating Stripe Checkout.
func (s *Store) PassCheckoutPrecheck(ctx context.Context, accountID, tier, inviteCodeHash string, now time.Time) (PassCheckoutCheck, error) {
	accountID = unlimTrim(accountID)
	normTier, ok := normalizePassTier(tier)
	if !unlimitedAccountIDPattern.MatchString(accountID) || !ok {
		return PassCheckoutCheck{}, ErrPassInvalidTier
	}
	cfg := s.PassPlanConfig()
	if !cfg.SalesEnabled {
		return PassCheckoutCheck{}, ErrPassSalesClosed
	}
	if !cfg.RevocationEnabled {
		return PassCheckoutCheck{}, ErrPassRevocationDisabled
	}
	tierCfg, _ := cfg.TierConfig(normTier)
	now = utcNow(now)
	nowMs := now.UnixMilli()

	var out PassCheckoutCheck
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return PassCheckoutCheck{}, fmt.Errorf("pass: precheck tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var frozen int
	err = tx.QueryRowContext(ctx, `SELECT stripe_customer_id, dispute_frozen FROM prepaid_stripe_customers WHERE account_id = ?`, accountID).Scan(&out.StripeCustomerID, &frozen)
	if err != nil && !unlimNoRows(err) {
		return PassCheckoutCheck{}, fmt.Errorf("pass: precheck customer: %w", err)
	}
	if frozen != 0 {
		return PassCheckoutCheck{}, ErrStripeAccountFrozen
	}
	if err := cardPaymentsAllowedQ(ctx, tx, accountID); err != nil {
		return PassCheckoutCheck{}, err
	}
	if err := planPurchaseAllowedQ(ctx, tx, accountID, RenewalLockPlanPass); err != nil {
		return PassCheckoutCheck{}, err
	}
	if _, active, err := currentPassSubscriptionTx(ctx, tx, accountID, nowMs); err != nil {
		return PassCheckoutCheck{}, err
	} else if active {
		return PassCheckoutCheck{}, ErrPassAlreadyActive
	}
	if inviteCodeHash != "" {
		if !cfg.ReputationGate.InviteCodesEnabled {
			return PassCheckoutCheck{}, ErrPassInviteInvalid
		}
		valid, err := passInviteCodeValidTx(ctx, tx, inviteCodeHash, now)
		if err != nil {
			return PassCheckoutCheck{}, err
		}
		if !valid {
			return PassCheckoutCheck{}, ErrPassInviteInvalid
		}
	}
	n, err := countPassSubscribersTx(ctx, tx, normTier, nowMs)
	if err != nil {
		return PassCheckoutCheck{}, err
	}
	if _, err := passSeatQ(ctx, tx, cfg, accountID, normTier, n, tierCfg.MaxActiveSubscribers, true, inviteCodeHash != "", nowMs); err != nil {
		return PassCheckoutCheck{}, err
	}
	out.Tier = normTier
	out.PriceCents = tierCfg.PriceCents
	out.StripePriceID = strings.TrimSpace(tierCfg.StripePriceID)
	return out, nil
}

// CheckAndMintPassInvoice synchronously validates card-fingerprint uniqueness,
// per-tier subscriber cap (exempting renewals), and invite redemption inside a
// single BEGIN IMMEDIATE transaction before activating or extending a Pass period.
func (s *Store) CheckAndMintPassInvoice(ctx context.Context, in PassInvoiceInput, now time.Time) (granted bool, replay bool, err error) {
	in.InvoiceID = unlimTrim(in.InvoiceID)
	in.SubscriptionID = unlimTrim(in.SubscriptionID)
	in.AccountID = unlimTrim(in.AccountID)
	in.CustomerID = unlimTrim(in.CustomerID)
	in.PaymentIntentID = unlimTrim(in.PaymentIntentID)
	in.Card.Fingerprint = unlimTrim(in.Card.Fingerprint)
	normTier, ok := normalizePassTier(in.Tier)
	if !validUnlimitedStripeID(in.InvoiceID) || !validUnlimitedStripeID(in.SubscriptionID) || !unlimitedAccountIDPattern.MatchString(in.AccountID) || !ok {
		return false, false, ErrPlanInvalidInput
	}
	if in.PeriodEndMs <= in.PeriodStartMs || in.PeriodStartMs <= 0 {
		return false, false, ErrPlanInvalidInput
	}
	cfg := s.PassPlanConfig()
	tierCfg, _ := cfg.TierConfig(normTier)
	if in.Card.Fingerprint == "" {
		return false, false, ErrPassCardMissing
	}
	now = utcNow(now)
	nowMs := now.UnixMilli()
	stamp := now.Format(unlimTSFmt)

	err = s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		var prevGranted int
		qErr := conn.QueryRowContext(ctx, `SELECT granted FROM pass_subscription_invoices WHERE stripe_invoice_id = ?`, in.InvoiceID).Scan(&prevGranted)
		if qErr == nil {
			replay = true
			granted = prevGranted == 1
			return nil
		}
		if !unlimNoRows(qErr) {
			return fmt.Errorf("pass: invoice replay lookup: %w", qErr)
		}

		// Check if this is a renewal of an existing subscription (exempt from sold-out cap).
		var existingID, existingFirstStart int64
		var existingStatus, existingAcct string
		subErr := conn.QueryRowContext(ctx, `SELECT id, account_id, status, first_period_start_ms FROM pass_subscriptions WHERE stripe_subscription_id = ?`, in.SubscriptionID).
			Scan(&existingID, &existingAcct, &existingStatus, &existingFirstStart)
		isExisting := subErr == nil
		if subErr != nil && !unlimNoRows(subErr) {
			return fmt.Errorf("pass: lookup existing subscription: %w", subErr)
		}
		if isExisting && existingAcct != in.AccountID {
			return ErrStripeCustomerMismatch
		}
		// Never resurrect a revoked or canceled subscription on delayed invoice.paid.
		if isExisting && (existingStatus == "revoked" || existingStatus == "canceled" || in.SubEndedBeforePeriodEnd) {
			if existingStatus != "revoked" {
				if err := subscriptionStoppedQ(ctx, conn, in.AccountID, RenewalLockPlanPass, in.SubscriptionID); err != nil {
					return err
				}
				if in.SubEndedBeforePeriodEnd {
					banned, err := subscriptionsBannedQ(ctx, conn, in.AccountID)
					if err != nil {
						return err
					}
					if banned {
						return ErrSubscriptionsUnavailable
					}
					locked, err := planLockedQ(ctx, conn, in.AccountID, RenewalLockPlanPass, in.SubscriptionID)
					if err != nil {
						return err
					}
					if locked {
						return ErrPlanNotRenewed
					}
				}
			}
			return ErrPassSubscriptionExpired
		}
		// Enforce exact configured tier price on initial subscription creation only
		// so future price updates never break/refund paying renewals.
		if !isExisting && in.AmountCents != tierCfg.PriceCents {
			return ErrPassInvoiceAmount
		}
		var seat passSeat
		if isExisting {
			// A renewal charged while Stripe had not ended the plan yet.
			if err := planEndedAtOnceQ(ctx, conn, in.AccountID, RenewalLockPlanPass); err != nil {
				return err
			}
		} else {
			// A Checkout page opened before a ban can still be paid.
			if err := planPurchaseAllowedQ(ctx, conn, in.AccountID, RenewalLockPlanPass); err != nil {
				return err
			}
			// Enforce one live Pass subscription per account atomically inside the mint tx.
			if _, active, err := currentPassSubscriptionTx(ctx, conn, in.AccountID, nowMs); err != nil {
				return err
			} else if active {
				return ErrPassAlreadyActive
			}
			n, err := countPassSubscribersTx(ctx, conn, normTier, nowMs)
			if err != nil {
				return err
			}
			if seat, err = passSeatQ(ctx, conn, cfg, in.AccountID, normTier, n, tierCfg.MaxActiveSubscribers, false, in.InviteCodeHash != "", nowMs); err != nil {
				return err
			}
		}

		// Synchronous card fingerprint uniqueness check.
		var fpAcct, fpSub, fpState string
		fpErr := conn.QueryRowContext(ctx, `SELECT account_id, stripe_subscription_id, state FROM pass_card_fingerprints WHERE card_fingerprint = ?`, in.Card.Fingerprint).
			Scan(&fpAcct, &fpSub, &fpState)
		if fpErr == nil {
			if fpState == PassCardStateBanned {
				return ErrPassCardInUse
			}
			if fpState == PassCardStateActive && !(fpAcct == in.AccountID && fpSub == in.SubscriptionID) {
				return ErrPassCardInUse
			}
		} else if !unlimNoRows(fpErr) {
			return fmt.Errorf("pass: card fingerprint lookup: %w", fpErr)
		}

		if err := recordBillingCompatFloorExec(ctx, conn, billingCompatContractPassPlan); err != nil {
			return fmt.Errorf("pass: compat floor: %w", err)
		}

		// Consume invite code atomically on initial purchase when provided.
		if !isExisting && in.InviteCodeHash != "" {
			if !cfg.ReputationGate.InviteCodesEnabled {
				return ErrPassInviteInvalid
			}
			if err := redeemPassInviteCodeTx(ctx, conn, in.InviteCodeHash, in.AccountID, now); err != nil {
				return err
			}
		}

		if isExisting {
			firstStart := existingFirstStart
			if firstStart <= 0 {
				firstStart = in.PeriodStartMs
			}
			// Stripe charges a renewal about an hour after the period begins. A
			// cancel that the ledger already has for that period stays; one of an
			// earlier period was taken back, or Stripe would not have renewed.
			if _, err := conn.ExecContext(ctx, `
UPDATE pass_subscriptions
   SET tier = ?, stripe_customer_id = ?, status = 'active',
       cancel_at_period_end = CASE WHEN current_period_start_ms >= ? THEN cancel_at_period_end ELSE 0 END,
       canceled_at_ms = CASE WHEN current_period_start_ms >= ? THEN canceled_at_ms ELSE 0 END,
       current_period_start_ms = ?, current_period_end_ms = ?,
       first_period_start_ms = ?, updated_at_utc = ?
 WHERE id = ?`, normTier, in.CustomerID, in.PeriodStartMs, in.PeriodStartMs, in.PeriodStartMs, in.PeriodEndMs, firstStart, stamp, existingID); err != nil {
				return fmt.Errorf("pass: update subscription: %w", err)
			}
		} else {
			if _, err := conn.ExecContext(ctx, `
INSERT INTO pass_subscriptions (
    account_id, tier, stripe_subscription_id, stripe_customer_id, status,
    current_period_start_ms, current_period_end_ms, first_period_start_ms,
    cancel_at_period_end, canceled_at_ms, payg_fallback, abuse_pace_tier,
    created_at_utc, updated_at_utc
) VALUES (?, ?, ?, ?, 'active', ?, ?, ?, 0, 0, 0, 'none', ?, ?)`,
				in.AccountID, normTier, in.SubscriptionID, in.CustomerID,
				in.PeriodStartMs, in.PeriodEndMs, in.PeriodStartMs, stamp, stamp); err != nil {
				return fmt.Errorf("pass: insert subscription: %w", err)
			}
			if err := passBoughtTx(ctx, conn, in.AccountID, normTier, seat, nowMs); err != nil {
				return err
			}
		}

		if _, err := conn.ExecContext(ctx, `
INSERT INTO pass_card_fingerprints (
    card_fingerprint, account_id, stripe_customer_id, stripe_subscription_id,
    state, funding, wallet_type, iin, issuer, country, brand,
    radar_active_listed, radar_banned_listed, updated_at_utc
) VALUES (?, ?, ?, ?, 'active', ?, ?, ?, ?, ?, ?, 0, 0, ?)
ON CONFLICT(card_fingerprint) DO UPDATE SET
    account_id = excluded.account_id,
    stripe_customer_id = excluded.stripe_customer_id,
    stripe_subscription_id = excluded.stripe_subscription_id,
    state = 'active',
    funding = excluded.funding,
    wallet_type = excluded.wallet_type,
    iin = excluded.iin,
    issuer = excluded.issuer,
    country = excluded.country,
    brand = excluded.brand,
    radar_active_listed = CASE WHEN pass_card_fingerprints.state = 'active' AND pass_card_fingerprints.stripe_subscription_id = excluded.stripe_subscription_id THEN pass_card_fingerprints.radar_active_listed ELSE 0 END,
    updated_at_utc = excluded.updated_at_utc`,
			in.Card.Fingerprint, in.AccountID, in.CustomerID, in.SubscriptionID,
			strings.ToLower(strings.TrimSpace(in.Card.Funding)),
			strings.ToLower(strings.TrimSpace(in.Card.WalletType)),
			strings.TrimSpace(in.Card.IIN),
			strings.TrimSpace(in.Card.Issuer),
			strings.ToUpper(strings.TrimSpace(in.Card.Country)),
			strings.ToLower(strings.TrimSpace(in.Card.Brand)),
			stamp); err != nil {
			return fmt.Errorf("pass: upsert card fingerprint: %w", err)
		}

		if _, err := conn.ExecContext(ctx, `
INSERT INTO pass_subscription_invoices (
    stripe_invoice_id, stripe_subscription_id, account_id, tier,
    payment_intent_id, card_fingerprint, amount_cents, granted, created_at_utc
) VALUES (?, ?, ?, ?, ?, ?, ?, 1, ?)`,
			in.InvoiceID, in.SubscriptionID, in.AccountID, normTier,
			in.PaymentIntentID, in.Card.Fingerprint, in.AmountCents, stamp); err != nil {
			return fmt.Errorf("pass: insert invoice: %w", err)
		}
		if err := reclaimDuplicateBuyerGiftsTx(ctx, conn, in.AccountID); err != nil {
			return err
		}
		granted = true
		return nil
	})
	return granted, replay, err
}

// RecordPassInvoiceRejected records a rejected invoice with granted=0 idempotently
// and reports whether a new rejection row was inserted (false on replay).
func (s *Store) RecordPassInvoiceRejected(ctx context.Context, in PassInvoiceInput, now time.Time) (bool, error) {
	in.InvoiceID = unlimTrim(in.InvoiceID)
	in.SubscriptionID = unlimTrim(in.SubscriptionID)
	in.AccountID = unlimTrim(in.AccountID)
	normTier, ok := normalizePassTier(in.Tier)
	if !ok {
		normTier = PassTierStandard
	}
	if !validUnlimitedStripeID(in.InvoiceID) || !validUnlimitedStripeID(in.SubscriptionID) || !unlimitedAccountIDPattern.MatchString(in.AccountID) {
		return false, ErrPlanInvalidInput
	}
	stamp := utcNow(now).Format(unlimTSFmt)
	var inserted bool
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if err := recordBillingCompatFloorExec(ctx, conn, billingCompatContractPassPlan); err != nil {
			return fmt.Errorf("pass: compat floor: %w", err)
		}
		res, err := conn.ExecContext(ctx, `
INSERT OR IGNORE INTO pass_subscription_invoices (
    stripe_invoice_id, stripe_subscription_id, account_id, tier,
    payment_intent_id, card_fingerprint, amount_cents, granted, created_at_utc
) VALUES (?, ?, ?, ?, ?, ?, ?, 0, ?)`,
			in.InvoiceID, in.SubscriptionID, in.AccountID, normTier,
			unlimTrim(in.PaymentIntentID), unlimTrim(in.Card.Fingerprint), max(in.AmountCents, 0), stamp)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		inserted = n > 0
		return nil
	})
	return inserted, err
}

// SetPassSubscriptionStatus updates a Pass subscription row from Stripe state.
// When the subscription cleanly cancels in good standing, all active card
// fingerprints linked to it are released and returned so the caller can remove
// them from the Radar active list (banned cards are never released).
func (s *Store) SetPassSubscriptionStatus(ctx context.Context, subID, status string, cancelAtPeriodEnd bool, periodStartMs, periodEndMs, canceledAtMs int64, now time.Time) (releasedFPs []string, err error) {
	subID = unlimTrim(subID)
	if !validUnlimitedStripeID(subID) {
		return nil, ErrPlanInvalidInput
	}
	switch status {
	case "incomplete", "active", "past_due", "canceled", "unpaid", "paused", "revoked":
	case "incomplete_expired":
		// Abandoned 3DS/initial payment is terminal and never grants entitlement.
		status = "canceled"
	default:
		status = "canceled"
	}
	cancelInt := 0
	if cancelAtPeriodEnd {
		cancelInt = 1
	}
	stamp := utcNow(now).Format(unlimTSFmt)
	err = s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		var curStatus string
		qErr := conn.QueryRowContext(ctx, `SELECT status FROM pass_subscriptions WHERE stripe_subscription_id = ?`, subID).Scan(&curStatus)
		if unlimNoRows(qErr) {
			return nil
		}
		if qErr != nil {
			return fmt.Errorf("pass: status lookup: %w", qErr)
		}
		// Never resurrect a revoked or canceled subscription via delayed webhook replay.
		if curStatus == "revoked" {
			status = "revoked"
		} else if curStatus == "canceled" && status != "revoked" {
			status = "canceled"
		}
		if _, err := conn.ExecContext(ctx, `
UPDATE pass_subscriptions
   SET status = ?, cancel_at_period_end = ?,
       current_period_start_ms = CASE WHEN ? > 0 THEN ? ELSE current_period_start_ms END,
       current_period_end_ms = CASE WHEN ? > 0 THEN ? ELSE current_period_end_ms END,
       canceled_at_ms = CASE WHEN ? > 0 THEN ? ELSE canceled_at_ms END,
       updated_at_utc = ?
 WHERE stripe_subscription_id = ?`,
			status, cancelInt, periodStartMs, periodStartMs, periodEndMs, periodEndMs, canceledAtMs, canceledAtMs, stamp, subID); err != nil {
			return fmt.Errorf("pass: update status: %w", err)
		}
		if status == "canceled" {
			rows, fpErr := conn.QueryContext(ctx, `
SELECT card_fingerprint FROM pass_card_fingerprints
 WHERE stripe_subscription_id = ? AND stripe_subscription_id <> '' AND state = 'active' ORDER BY updated_at_utc DESC`, subID)
			if fpErr != nil {
				return fmt.Errorf("pass: lookup active card fingerprints: %w", fpErr)
			}
			var activeFPs []string
			for rows.Next() {
				var fp string
				if err := rows.Scan(&fp); err != nil {
					_ = rows.Close()
					return fmt.Errorf("pass: scan active card fingerprint: %w", err)
				}
				activeFPs = append(activeFPs, fp)
			}
			if err := rows.Err(); err != nil {
				_ = rows.Close()
				return fmt.Errorf("pass: iter active card fingerprints: %w", err)
			}
			_ = rows.Close()
			if len(activeFPs) > 0 {
				if _, err := conn.ExecContext(ctx, `
UPDATE pass_card_fingerprints
   SET state = 'released', radar_active_listed = 0, updated_at_utc = ?
 WHERE stripe_subscription_id = ? AND stripe_subscription_id <> '' AND state = 'active'`, stamp, subID); err != nil {
					return fmt.Errorf("pass: release card fingerprints: %w", err)
				}
				releasedFPs = activeFPs
			}
		}
		return nil
	})
	return releasedFPs, err
}

// RevokePassSubscription revokes a Pass subscription in the ledger, records an
// append-only pass_revocations entry, and optionally bans the card fingerprint.
func (s *Store) RevokePassSubscription(ctx context.Context, in PassRevokeInput, now time.Time) (PassRevokeResult, error) {
	in.AccountID = unlimTrim(in.AccountID)
	in.SubscriptionID = unlimTrim(in.SubscriptionID)
	in.Reason = unlimTrim(in.Reason)
	in.Actor = unlimTrim(in.Actor)
	in.IdempotencyKey = unlimTrim(in.IdempotencyKey)
	if !unlimitedAccountIDPattern.MatchString(in.AccountID) || in.RefundCents < 0 {
		return PassRevokeResult{}, ErrPlanInvalidInput
	}
	if in.Actor == "" {
		in.Actor = UnlimitedRevokeActorOperator
	}
	if !s.PassPlanConfig().RevocationEnabled {
		return PassRevokeResult{}, ErrPassRevocationDisabled
	}
	now = utcNow(now)
	stamp := now.Format(unlimTSFmt)
	var out PassRevokeResult
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if in.IdempotencyKey != "" {
			var prevSub, prevAcct string
			var prevRefund int64
			var prevBan int
			err := conn.QueryRowContext(ctx, `
SELECT stripe_subscription_id, account_id, refund_cents, banned_card
  FROM pass_revocations
 WHERE account_id = ? AND idempotency_key = ?`, in.AccountID, in.IdempotencyKey).
				Scan(&prevSub, &prevAcct, &prevRefund, &prevBan)
			if err == nil {
				var prevTier, prevFP string
				_ = conn.QueryRowContext(ctx, `SELECT tier FROM pass_subscriptions WHERE stripe_subscription_id = ?`, prevSub).Scan(&prevTier)
				prevFP, _ = lookupPassCardFingerprintTx(ctx, conn, prevSub)
				out = PassRevokeResult{
					AccountID:       prevAcct,
					SubscriptionID:  prevSub,
					Tier:            prevTier,
					Status:          "revoked",
					CardFingerprint: prevFP,
					BannedCard:      prevBan == 1,
					RefundCents:     prevRefund,
					AlreadyRevoked:  true,
				}
				return nil
			}
			if !unlimNoRows(err) {
				return fmt.Errorf("pass: revoke idem lookup: %w", err)
			}
		}

		var subID, tier, status string
		var qErr error
		if in.SubscriptionID != "" {
			qErr = conn.QueryRowContext(ctx, `SELECT stripe_subscription_id, tier, status FROM pass_subscriptions WHERE stripe_subscription_id = ? AND account_id = ?`, in.SubscriptionID, in.AccountID).
				Scan(&subID, &tier, &status)
		} else {
			qErr = conn.QueryRowContext(ctx, `SELECT stripe_subscription_id, tier, status FROM pass_subscriptions WHERE account_id = ? AND status IN (`+passLiveStatusSQL+`) ORDER BY id DESC LIMIT 1`, in.AccountID).
				Scan(&subID, &tier, &status)
		}
		if unlimNoRows(qErr) {
			return ErrPassNotFound
		}
		if qErr != nil {
			return fmt.Errorf("pass: revoke sub lookup: %w", qErr)
		}

		// Bound refund_cents by total granted paid amount minus prior refunds.
		if in.RefundCents > 0 {
			var paidTotal, prevRefunded int64
			if err := conn.QueryRowContext(ctx, `SELECT COALESCE(SUM(amount_cents), 0) FROM pass_subscription_invoices WHERE stripe_subscription_id = ? AND granted = 1`, subID).Scan(&paidTotal); err != nil {
				return fmt.Errorf("pass: revoke paid sum: %w", err)
			}
			if err := conn.QueryRowContext(ctx, `SELECT COALESCE(SUM(refund_cents), 0) FROM pass_revocations WHERE stripe_subscription_id = ?`, subID).Scan(&prevRefunded); err != nil {
				return fmt.Errorf("pass: revoke prior refund sum: %w", err)
			}
			if in.RefundCents > max(paidTotal-prevRefunded, 0) {
				return ErrPlanInvalidInput
			}
		}

		if err := recordBillingCompatFloorExec(ctx, conn, billingCompatContractPassPlan); err != nil {
			return fmt.Errorf("pass: compat floor: %w", err)
		}
		if _, err := conn.ExecContext(ctx, `
UPDATE pass_subscriptions
   SET canceled_at_ms = CASE WHEN status IN ('canceled','revoked') AND canceled_at_ms > 0 THEN canceled_at_ms ELSE ? END, -- a refund keeps the time the plan ended
       status = 'revoked', cancel_at_period_end = 0, updated_at_utc = ?
 WHERE stripe_subscription_id = ?`, now.UnixMilli(), stamp, subID); err != nil {
			return fmt.Errorf("pass: revoke update: %w", err)
		}

		fp, fpErr := lookupPassCardFingerprintTx(ctx, conn, subID)
		if fpErr != nil {
			return fpErr
		}
		banInt := 0
		if in.BanCard && fp != "" {
			banInt = 1
			res, err := conn.ExecContext(ctx, `
UPDATE pass_card_fingerprints
   SET state = 'banned', radar_banned_listed = 0, updated_at_utc = ?
 WHERE card_fingerprint = ?`, stamp, fp)
			if err != nil {
				return fmt.Errorf("pass: ban card fingerprint: %w", err)
			}
			if n, _ := res.RowsAffected(); n == 0 {
				if _, err := conn.ExecContext(ctx, `
INSERT INTO pass_card_fingerprints (card_fingerprint, account_id, stripe_subscription_id, state, radar_banned_listed, updated_at_utc)
VALUES (?, ?, ?, 'banned', 0, ?)`, fp, in.AccountID, subID, stamp); err != nil {
					return fmt.Errorf("pass: insert banned card fingerprint: %w", err)
				}
			}
		} else if fp != "" {
			if _, err := conn.ExecContext(ctx, `
UPDATE pass_card_fingerprints
   SET state = 'released', radar_active_listed = 0, updated_at_utc = ?
 WHERE stripe_subscription_id = ? AND stripe_subscription_id <> '' AND state = 'active'`, stamp, subID); err != nil {
				return fmt.Errorf("pass: release card fingerprint on revoke: %w", err)
			}
		}

		// Avoid duplicate pass_revocations rows when Stripe fires charge.refunded
		// for a refund already initiated by an operator revoke.
		if !(status == "revoked" && in.Actor == UnlimitedRevokeActorStripeWebhook && !in.BanCard) {
			if _, err := conn.ExecContext(ctx, `
INSERT INTO pass_revocations (
    stripe_subscription_id, account_id, reason, actor, refund_cents, banned_card, idempotency_key, created_at_utc
) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
				subID, in.AccountID, in.Reason, in.Actor, in.RefundCents, banInt, in.IdempotencyKey, stamp); err != nil {
				return fmt.Errorf("pass: insert revocation: %w", err)
			}
		}
		out = PassRevokeResult{
			AccountID:       in.AccountID,
			SubscriptionID:  subID,
			Tier:            tier,
			Status:          "revoked",
			CardFingerprint: fp,
			BannedCard:      banInt == 1,
			RefundCents:     in.RefundCents,
			AlreadyRevoked:  status == "revoked",
		}
		return nil
	})
	return out, err
}

// LookupPassInvoicePaymentIntent returns the latest payment_intent_id recorded for subID.
func (s *Store) LookupPassInvoicePaymentIntent(ctx context.Context, subID string) (string, error) {
	var pi string
	err := s.db.QueryRowContext(ctx, `
SELECT payment_intent_id FROM pass_subscription_invoices
 WHERE stripe_subscription_id = ? AND granted = 1 AND payment_intent_id <> ''
 ORDER BY rowid DESC LIMIT 1`, unlimTrim(subID)).Scan(&pi)
	if unlimNoRows(err) {
		return "", nil
	}
	return pi, err
}

// LookupPassInvoiceByPaymentIntent returns the subscription/account for a payment intent
// and whether that invoice granted Pass access (preferring a granted row if multiple exist).
func (s *Store) LookupPassInvoiceByPaymentIntent(ctx context.Context, pi string) (accountID, subID string, granted, found bool, err error) {
	pi = unlimTrim(pi)
	if pi == "" {
		return "", "", false, false, nil
	}
	var grantedInt int
	err = s.db.QueryRowContext(ctx, `
SELECT account_id, stripe_subscription_id, granted FROM pass_subscription_invoices
 WHERE payment_intent_id = ? ORDER BY granted DESC, rowid DESC LIMIT 1`, pi).Scan(&accountID, &subID, &grantedInt)
	if unlimNoRows(err) {
		return "", "", false, false, nil
	}
	if err != nil {
		return "", "", false, false, fmt.Errorf("pass: invoice by pi: %w", err)
	}
	return accountID, subID, grantedInt == 1, true, nil
}

// UnlistedPassCards returns card fingerprints waiting to be added to the Radar
// active or banned list (state is PassCardStateActive or PassCardStateBanned).
func (s *Store) UnlistedPassCards(ctx context.Context, state string, limit int) ([]string, error) {
	if limit <= 0 {
		limit = 50
	}
	var query string
	switch state {
	case PassCardStateActive:
		query = `SELECT card_fingerprint FROM pass_card_fingerprints WHERE state = 'active' AND radar_active_listed = 0 ORDER BY updated_at_utc ASC LIMIT ?`
	case PassCardStateBanned:
		query = `SELECT card_fingerprint FROM pass_card_fingerprints WHERE state = 'banned' AND radar_banned_listed = 0 ORDER BY updated_at_utc ASC LIMIT ?`
	default:
		return nil, ErrPlanInvalidInput
	}
	rows, err := s.db.QueryContext(ctx, query, limit)
	if err != nil {
		return nil, fmt.Errorf("pass: unlisted radar cards: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var fp string
		if err := rows.Scan(&fp); err != nil {
			return nil, fmt.Errorf("pass: scan unlisted radar card: %w", err)
		}
		out = append(out, fp)
	}
	return out, rows.Err()
}

// MarkPassCardRadarListed records that fingerprint has been synced to the Radar active or banned list.
func (s *Store) MarkPassCardRadarListed(ctx context.Context, state, fingerprint string) error {
	fp := unlimTrim(fingerprint)
	if fp == "" {
		return nil
	}
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		switch state {
		case PassCardStateActive:
			return txExec(ctx, conn, "mark pass active radar listed", `UPDATE pass_card_fingerprints SET radar_active_listed = 1 WHERE card_fingerprint = ?`, fp)
		case PassCardStateBanned:
			return txExec(ctx, conn, "mark pass banned radar listed", `UPDATE pass_card_fingerprints SET radar_banned_listed = 1 WHERE card_fingerprint = ?`, fp)
		default:
			return ErrPlanInvalidInput
		}
	})
}

// lookupPassCardFingerprintTx resolves the card fingerprint for subID,
// falling back to pass_subscription_invoices if the card was previously
// released and reused by another subscription.
func lookupPassCardFingerprintTx(ctx context.Context, q allowanceDB, subID string) (string, error) {
	var fp string
	err := q.QueryRowContext(ctx, `SELECT card_fingerprint FROM pass_card_fingerprints WHERE stripe_subscription_id = ? ORDER BY updated_at_utc DESC LIMIT 1`, subID).Scan(&fp)
	if err == nil && fp != "" {
		return fp, nil
	}
	if err != nil && !unlimNoRows(err) {
		return "", fmt.Errorf("pass: lookup card fingerprint: %w", err)
	}
	err = q.QueryRowContext(ctx, `SELECT card_fingerprint FROM pass_subscription_invoices WHERE stripe_subscription_id = ? AND card_fingerprint <> '' ORDER BY rowid DESC LIMIT 1`, subID).Scan(&fp)
	if unlimNoRows(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("pass: lookup invoice card fingerprint: %w", err)
	}
	return fp, nil
}

// FreezeAccountOnPassDispute marks the account dispute-frozen so
// bal.StripeBlocked() blocks PAYG and new checkouts without colliding on
// prepaid_stripe_customers.stripe_customer_id UNIQUE.
func (s *Store) FreezeAccountOnPassDispute(ctx context.Context, accountID, customerID string) error {
	accountID = unlimTrim(accountID)
	customerID = unlimTrim(customerID)
	if accountID == "" {
		return ErrPlanInvalidInput
	}
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if customerID == "" {
			_ = conn.QueryRowContext(ctx, `SELECT stripe_customer_id FROM pass_subscriptions WHERE account_id = ? AND stripe_customer_id <> '' ORDER BY id DESC LIMIT 1`, accountID).Scan(&customerID)
		}
		if customerID != "" {
			// Check whether another account already owns stripe_customer_id so a
			// UNIQUE collision never aborts the dispute freeze transaction.
			var owner string
			err := conn.QueryRowContext(ctx, `SELECT account_id FROM prepaid_stripe_customers WHERE stripe_customer_id = ? LIMIT 1`, customerID).Scan(&owner)
			if err != nil && !unlimNoRows(err) {
				return fmt.Errorf("pass: lookup stripe customer owner: %w", err)
			}
			if owner == "" || owner == accountID {
				_, err := conn.ExecContext(ctx, `
INSERT INTO prepaid_stripe_customers (account_id, stripe_customer_id, dispute_frozen, clawback_owed_credits, created_at_utc, updated_at_utc)
VALUES (?, ?, 1, 0, datetime('now'), datetime('now'))
ON CONFLICT(account_id) DO UPDATE SET dispute_frozen = 1, updated_at_utc = datetime('now')`,
					accountID, customerID)
				if err != nil {
					return fmt.Errorf("pass: freeze account on dispute: %w", err)
				}
				return nil
			}
		}
		// No usable Stripe customer ID (empty or owned by a different account):
		// update existing row if present, else record an account_freezes entry so
		// StripeBlocked() still turns true without colliding on the UNIQUE column.
		res, err := conn.ExecContext(ctx, `UPDATE prepaid_stripe_customers SET dispute_frozen = 1, updated_at_utc = datetime('now') WHERE account_id = ?`, accountID)
		if err != nil {
			return fmt.Errorf("pass: freeze existing customer on dispute: %w", err)
		}
		if n, _ := res.RowsAffected(); n > 0 {
			return nil
		}
		_, err = conn.ExecContext(ctx, `
INSERT INTO account_freezes (account_id, source, warning_id, payment_intent_id, note, frozen_at_utc)
VALUES (?, 'early_fraud_warning', ?, '', 'pass_dispute', datetime('now'))
ON CONFLICT DO NOTHING`, accountID, "pass_dispute:"+accountID)
		if err != nil {
			return fmt.Errorf("pass: freeze account_freezes on dispute: %w", err)
		}
		return nil
	})
}

const (
	passRejectionPauseThreshold = 2
	passRejectionWindow         = 24 * time.Hour
)

// IsPassCheckoutPaused reports whether accountID is temporarily paused after
// repeated post-charge Pass rejections (preventing duplicate-refund fee farming).
func (s *Store) IsPassCheckoutPaused(ctx context.Context, accountID string, now time.Time) (bool, error) {
	var pausedUntilMs int64
	err := s.db.QueryRowContext(ctx, `SELECT paused_until_ms FROM pass_rejection_strikes WHERE account_id = ?`, unlimTrim(accountID)).Scan(&pausedUntilMs)
	if unlimNoRows(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("pass: rejection pause lookup: %w", err)
	}
	return pausedUntilMs > utcNow(now).UnixMilli(), nil
}

// RecordPassRejectionStrike increments the account's post-charge rejection
// counter and pauses Pass checkout for 24h after reaching the threshold.
func (s *Store) RecordPassRejectionStrike(ctx context.Context, accountID string, now time.Time) error {
	accountID = unlimTrim(accountID)
	if accountID == "" {
		return nil
	}
	now = utcNow(now)
	nowMs := now.UnixMilli()
	windowCutoffMs := now.Add(-passRejectionWindow).UnixMilli()
	pauseMs := now.Add(passRejectionWindow).UnixMilli()
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if err := recordBillingCompatFloorExec(ctx, conn, billingCompatContractPassPlan); err != nil {
			return fmt.Errorf("pass: compat floor: %w", err)
		}
		var count int
		var lastMs int64
		err := conn.QueryRowContext(ctx, `SELECT strike_count, last_rejected_at_ms FROM pass_rejection_strikes WHERE account_id = ?`, accountID).Scan(&count, &lastMs)
		if err != nil && !unlimNoRows(err) {
			return fmt.Errorf("pass: strike lookup: %w", err)
		}
		if unlimNoRows(err) || lastMs < windowCutoffMs {
			count = 0
		}
		count++
		pausedUntil := int64(0)
		if count >= passRejectionPauseThreshold {
			pausedUntil = pauseMs
		}
		_, err = conn.ExecContext(ctx, `
INSERT INTO pass_rejection_strikes (account_id, strike_count, last_rejected_at_ms, paused_until_ms)
VALUES (?, ?, ?, ?)
ON CONFLICT(account_id) DO UPDATE SET
    strike_count = excluded.strike_count,
    last_rejected_at_ms = excluded.last_rejected_at_ms,
    paused_until_ms = CASE WHEN excluded.paused_until_ms > 0 THEN excluded.paused_until_ms ELSE pass_rejection_strikes.paused_until_ms END`,
			accountID, count, nowMs, pausedUntil)
		return err
	})
}
