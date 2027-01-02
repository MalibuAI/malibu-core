package billing

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/eip55"
)

const routedBillingSchema = `
CREATE TABLE IF NOT EXISTS routed_holds (
    hold_id TEXT PRIMARY KEY,
    account_id TEXT NOT NULL,
    request_id TEXT NOT NULL UNIQUE,
    model TEXT NOT NULL,
    normalized_model TEXT NOT NULL,
    funding TEXT NOT NULL CHECK(funding IN ('prepaid','allowance')),
    day TEXT NOT NULL,
    max_prompt_tokens INTEGER NOT NULL CHECK(max_prompt_tokens >= 0),
    max_output_tokens INTEGER NOT NULL CHECK(max_output_tokens >= 0),
    bound_credits INTEGER NOT NULL CHECK(bound_credits >= 0),
    prompt_rate_per_mtok INTEGER NOT NULL CHECK(prompt_rate_per_mtok > 0),
    prompt_cache_hit_rate_per_mtok INTEGER NOT NULL DEFAULT 0 CHECK(prompt_cache_hit_rate_per_mtok >= 0),
    completion_rate_per_mtok INTEGER NOT NULL CHECK(completion_rate_per_mtok > 0),
    global_multiplier_ppm INTEGER NOT NULL CHECK(global_multiplier_ppm > 0),
    wholesale_applied INTEGER NOT NULL DEFAULT 0 CHECK(wholesale_applied IN (0,1)),
    member_discount_bps INTEGER NOT NULL DEFAULT 0 CHECK(member_discount_bps >= 0 AND member_discount_bps < 10000),
    video_pricing_mode TEXT NOT NULL DEFAULT '',
    video_max_units INTEGER NOT NULL DEFAULT 0 CHECK(video_max_units >= 0),
    video_unit_rate INTEGER NOT NULL DEFAULT 0 CHECK(video_unit_rate >= 0),
    video_bound_credits INTEGER NOT NULL DEFAULT 0 CHECK(video_bound_credits >= 0),
    video_rate_card_sha256 TEXT NOT NULL DEFAULT '',
    video_visual_included_in_prompt INTEGER NOT NULL DEFAULT 1 CHECK(video_visual_included_in_prompt IN (0,1)),
    prompt_cache_write_ppm INTEGER NOT NULL DEFAULT 0 CHECK(prompt_cache_write_ppm >= 0),
    status TEXT NOT NULL CHECK(status IN ('active','closed')),
    created_at TEXT NOT NULL,
    closed_at TEXT NULL
);
CREATE INDEX IF NOT EXISTS idx_routed_holds_account_status ON routed_holds(account_id, status, funding, day);
CREATE INDEX IF NOT EXISTS idx_routed_holds_active_created ON routed_holds(created_at) WHERE status = 'active';
CREATE TABLE IF NOT EXISTS routed_billing_charges (
    charge_id INTEGER PRIMARY KEY AUTOINCREMENT,
    hold_id TEXT NOT NULL UNIQUE,
    request_id TEXT NOT NULL UNIQUE,
    account_id TEXT NOT NULL,
    model TEXT NOT NULL,
    normalized_model TEXT NOT NULL,
    funding TEXT NOT NULL CHECK(funding IN ('prepaid','allowance')),
    day TEXT NOT NULL,
    prompt_tokens INTEGER NOT NULL CHECK(prompt_tokens >= 0),
    completion_tokens INTEGER NOT NULL CHECK(completion_tokens >= 0),
    cached_prompt_tokens INTEGER NOT NULL DEFAULT 0 CHECK(cached_prompt_tokens >= 0 AND cached_prompt_tokens <= prompt_tokens),
    prompt_rate_per_mtok INTEGER NOT NULL CHECK(prompt_rate_per_mtok > 0),
    prompt_cache_hit_rate_per_mtok INTEGER NOT NULL DEFAULT 0 CHECK(prompt_cache_hit_rate_per_mtok >= 0),
    completion_rate_per_mtok INTEGER NOT NULL CHECK(completion_rate_per_mtok > 0),
    global_multiplier_ppm INTEGER NOT NULL CHECK(global_multiplier_ppm > 0),
    wholesale_applied INTEGER NOT NULL DEFAULT 0 CHECK(wholesale_applied IN (0,1)),
    video_pricing_mode TEXT NOT NULL DEFAULT '',
    video_billed_units INTEGER NOT NULL DEFAULT 0 CHECK(video_billed_units >= 0),
    video_unit_rate INTEGER NOT NULL DEFAULT 0 CHECK(video_unit_rate >= 0),
    video_credits INTEGER NOT NULL DEFAULT 0 CHECK(video_credits >= 0),
    video_visual_tokens_deducted INTEGER NOT NULL DEFAULT 0 CHECK(video_visual_tokens_deducted >= 0),
    cache_write_prompt_tokens INTEGER NOT NULL DEFAULT 0 CHECK(cache_write_prompt_tokens >= 0),
    prompt_cache_write_rate_per_mtok INTEGER NOT NULL DEFAULT 0 CHECK(prompt_cache_write_rate_per_mtok >= 0),
    provider_share_bps INTEGER NOT NULL DEFAULT 0 CHECK(provider_share_bps = 0),
    gross_credits INTEGER NOT NULL CHECK(gross_credits >= 0),
    provider_credits INTEGER NOT NULL DEFAULT 0 CHECK(provider_credits = 0),
    operator_credits INTEGER NOT NULL CHECK(operator_credits = gross_credits),
    settle_reason TEXT NOT NULL,
    charged_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_routed_charges_account ON routed_billing_charges(account_id, funding, day);
CREATE INDEX IF NOT EXISTS idx_routed_charges_charged_at ON routed_billing_charges(charged_at);
CREATE INDEX IF NOT EXISTS idx_routed_charges_account_id ON routed_billing_charges(account_id, charge_id);
CREATE TRIGGER IF NOT EXISTS routed_billing_charges_no_update
BEFORE UPDATE ON routed_billing_charges BEGIN SELECT RAISE(ABORT, 'routed_billing_charges is append-only'); END;
CREATE TRIGGER IF NOT EXISTS routed_billing_charges_no_delete
BEFORE DELETE ON routed_billing_charges BEGIN SELECT RAISE(ABORT, 'routed_billing_charges is append-only'); END;
`

const routedOverdraftsSchema = `
CREATE TABLE IF NOT EXISTS routed_overdrafts (
    hold_id TEXT PRIMARY KEY,
    account_id TEXT NOT NULL,
    request_id TEXT NOT NULL,
    overdraft_credits INTEGER NOT NULL CHECK(overdraft_credits > 0),
    available_before_credits INTEGER NOT NULL CHECK(available_before_credits >= 0),
    gross_credits INTEGER NOT NULL CHECK(gross_credits >= overdraft_credits),
    cap_credits INTEGER NOT NULL CHECK(cap_credits >= gross_credits),
    created_at TEXT NOT NULL,
    -- An overdraft is recorded only for the part of the charge the funds
    -- available to it (USDC left after settled spend and funded holds,
    -- plus the promo applied) could not cover.
    CHECK(overdraft_credits = gross_credits - available_before_credits)
);
CREATE INDEX IF NOT EXISTS idx_routed_overdrafts_account ON routed_overdrafts(account_id, created_at);
CREATE TRIGGER IF NOT EXISTS routed_overdrafts_no_update
BEFORE UPDATE ON routed_overdrafts BEGIN SELECT RAISE(ABORT, 'routed_overdrafts is append-only'); END;
CREATE TRIGGER IF NOT EXISTS routed_overdrafts_no_delete
BEFORE DELETE ON routed_overdrafts BEGIN SELECT RAISE(ABORT, 'routed_overdrafts is append-only'); END;
`

// routedChargeMemberDiscountsSchema keeps the member discount of a charge
// written before routed_billing_charges.member_discount_bps existed (NULL
// there) once routed hold retention deletes its hold: the retention job
// inserts the row in the transaction that deletes the hold, and only when the
// discount is not 0. Append-only; read by the partner split (SPEC-005 §2.1d).
const routedChargeMemberDiscountsSchema = `
CREATE TABLE IF NOT EXISTS routed_charge_member_discounts (
    hold_id TEXT PRIMARY KEY,
    member_discount_bps INTEGER NOT NULL CHECK(member_discount_bps > 0 AND member_discount_bps < 10000)
);
CREATE TRIGGER IF NOT EXISTS routed_charge_member_discounts_no_update
BEFORE UPDATE ON routed_charge_member_discounts BEGIN SELECT RAISE(ABORT, 'routed_charge_member_discounts is append-only'); END;
CREATE TRIGGER IF NOT EXISTS routed_charge_member_discounts_no_delete
BEFORE DELETE ON routed_charge_member_discounts BEGIN SELECT RAISE(ABORT, 'routed_charge_member_discounts is append-only'); END;
`

var (
	ErrRoutedInvalid             = errors.New("routed billing: invalid input")
	ErrRoutedHoldNotFound        = errors.New("routed billing: hold not found")
	ErrRoutedHoldConflict        = errors.New("routed billing: hold conflict")
	ErrRoutedInsufficientPrepaid = errors.New("routed billing: insufficient prepaid balance")
	// ErrRoutedNoPrepaidAccount wraps ErrRoutedInsufficientPrepaid when the
	// account has no prepaid balance row, is Stripe-blocked, or has available <= 0,
	// so retrying with ClampOutputTokens=true cannot succeed.
	ErrRoutedNoPrepaidAccount   = fmt.Errorf("%w: no spendable prepaid balance", ErrRoutedInsufficientPrepaid)
	ErrRoutedAllowanceExhausted = errors.New("routed billing: allowance exhausted")
	ErrRoutedBillingUnsupported = errors.New("routed billing: account billing mode unsupported")
	// ErrRoutedAccountNotFound reports a late admit for an account the
	// coordinator cannot bill on the prepaid lane (SPEC-005 §2.1d item 6).
	ErrRoutedAccountNotFound = errors.New("routed billing: account not found")
	// ErrRoutedRequestAlreadySettled reports a late admit whose request_id
	// already has a charge under another hold: the gateway must seal its
	// journal record and never charge the request twice.
	ErrRoutedRequestAlreadySettled = errors.New("routed billing: request already settled")
	// ErrRoutedRequestOpenHold reports a late admit whose request_id already
	// has an open hold (the ambiguous online admit did land, or another
	// offline hold id was used). The error is a *RoutedOpenHoldError naming
	// that hold; the gateway seals its offline record without closing it
	// (SPEC-005 v0.6.58): the hold's owner closes it, or the stale-hold
	// reaper at its bound.
	ErrRoutedRequestOpenHold = errors.New("routed billing: request has an open hold")
	// ErrRoutedLateAdmitNotEligible reports a late admit for a request the
	// account's Unlimited Plan covers now: the service is free under the
	// plan, so the gateway seals its record without a charge.
	ErrRoutedLateAdmitNotEligible = errors.New("routed billing: late admit not eligible")
)

// RoutedOpenHoldError is ErrRoutedRequestOpenHold with the open hold's id.
type RoutedOpenHoldError struct{ HoldID string }

func (e *RoutedOpenHoldError) Error() string {
	return ErrRoutedRequestOpenHold.Error() + ": " + e.HoldID
}

// Unwrap lets errors.Is match ErrRoutedRequestOpenHold.
func (e *RoutedOpenHoldError) Unwrap() error { return ErrRoutedRequestOpenHold }

// routedLateAdmitClockWindow bounds a trusted offline_admitted_at: outside
// [now - past, now + future] the hold's day comes from the coordinator's
// clock instead (the given value is still stored).
const (
	routedLateAdmitClockPast   = 6 * time.Hour
	routedLateAdmitClockFuture = 5 * time.Minute
)

const (
	RoutedFundingAuto      = "auto"
	RoutedFundingPrepaid   = "prepaid"
	RoutedFundingAllowance = "allowance"

	maxSellerShareBps int64 = 9500

	// minRoutedClampedOutputTokens is the smallest output budget allowed when
	// clamping an over-budget prepaid admission down to the buyer's available
	// balance (MalibuAI/malibu-core#268).
	minRoutedClampedOutputTokens int64 = 64
)

type RoutedHoldAdmission struct {
	HoldID                    string
	AccountID                 string
	RequestID                 string
	Model                     string
	NormalizedModel           string
	Funding                   string
	Day                       string
	MaxPromptTokens           int64
	MaxOutputTokens           int64
	ClampOutputTokens         bool
	PromptRatePerMtok         int64
	PromptCacheHitRatePerMtok int64
	CompletionRateMtok        int64
	GlobalMultiplierPPM       int64
	// PromptCacheWritePPM is set when the gateway forwards prompt-cache
	// breakpoints, so the upstream may write its prompt cache: the cache-write
	// rate as a multiple of the prompt rate (parts per million, >=
	// 1_000_000). The hold's bound prices every prompt token at that rate
	// and a close prices reported cache-write tokens at it. 0: none.
	PromptCacheWritePPM int64
	// KeyID is the API key that started the request, empty without one
	// (SPEC-052-R006).
	KeyID string
	// Optional frozen video-input pricing snapshot (SPEC-005 §2.1d, #64).
	VideoPricingMode            string
	VideoMaxUnits               int64
	VideoUnitRate               int64
	VideoRateCardSHA256         string
	VideoVisualIncludedInPrompt bool
	// FreeAccess asks for the free access admit (free_access.*): Model must
	// be a configured free model, and the account must meet the model's
	// minimum tier and have daily free requests left. It is never admitted
	// as a paid request.
	FreeAccess bool
	// AccountVerified reports whether the gateway confirmed a verified OAuth
	// identity (github or google) for AccountID. Defaults to false
	// (fail-closed) so older gateways, bare wallets, and instant_email
	// accounts never gain test_drive access.
	AccountVerified bool
	// UnlimitedOverflow says the request carries no X-Wait-For-Slot header,
	// so the account's busy behavior (unlimited_busy_settings) decides a
	// covered request refused for busy slots or slow-lane pacing: with
	// payg_overflow it is admitted as an ordinary prepaid hold instead
	// (SPEC-005 Appendix I.17). The account setting is authoritative: the flag
	// alone never overflows a request.
	UnlimitedOverflow bool
	// UnlimitedSlotsFull says every Unlimited slot the gateway runs for the
	// account is taken; with UnlimitedOverflow and payg_overflow it
	// overflows a covered request the coordinator would admit under the plan.
	UnlimitedSlotsFull bool
	// ChildKey marks a request sent with a reseller child key (mp_subkey1...).
	// The coordinator also checks prepaid_key_budgets.is_reseller_child = 1
	// authoritatively and enforces strict PAYG-USDC-only isolation.
	ChildKey bool
	Now      time.Time
}

type RoutedHold struct {
	HoldID            string `json:"hold_id"`
	AccountID         string `json:"account_id"`
	RequestID         string `json:"request_id"`
	Model             string `json:"model"`
	NormalizedModel   string `json:"normalized_model"`
	Funding           string `json:"funding"`
	Day               string `json:"day"`
	MaxPromptTokens   int64  `json:"max_prompt_tokens"`
	MaxOutputTokens   int64  `json:"max_output_tokens"`
	BoundCredits      int64  `json:"bound_credits"`
	PromoBoundCredits int64  `json:"promo_bound_credits,omitempty"`
	// StripeFunded records whether the account had any Stripe card deposit at admit
	// for observability/diagnostics; seller & affiliate crypto eligibility at close
	// is enforced cumulatively against non-Stripe crypto headroom.
	StripeFunded              bool  `json:"stripe_funded,omitempty"`
	PromptRatePerMtok         int64 `json:"prompt_rate_per_mtok"`
	PromptCacheHitRatePerMtok int64 `json:"prompt_cache_hit_rate_per_mtok"`
	CompletionRateMtok        int64 `json:"completion_rate_per_mtok"`
	GlobalMultiplierPPM       int64 `json:"global_multiplier_ppm"`
	// PromptCacheWritePPM is the admission's cache-write multiple of the
	// prompt rate (0: no cache writes expected; they price as prompt).
	PromptCacheWritePPM int64 `json:"prompt_cache_write_ppm,omitempty"`
	WholesaleApplied    bool  `json:"wholesale_applied,omitempty"`
	// MemberDiscountBps records the member-tier percentage discount when no
	// legacy flat wholesale rate lowered any token class below it (0 for list
	// pricing and legacy flat wholesale). Not serialized to S2S/API JSON.
	MemberDiscountBps int64 `json:"-"`
	// UnlimitedApplied marks a hold admitted under the Unlimited Plan:
	// its bound is 0, so it settles at 0 credits while still recording usage.
	UnlimitedApplied bool `json:"unlimited_applied,omitempty"`
	// PassApplied marks a hold admitted under Malibu Pass (pass or pass_plus):
	// its bound is 0, so it settles at 0 credits while recording hourly usage
	// bucketed at admittedAt.
	PassApplied bool   `json:"pass_applied,omitempty"`
	PassTier    string `json:"pass_tier,omitempty"`
	PassRPM     int    `json:"pass_rpm_limit,omitempty"`
	// UnlimitedAgents is the subscription's seat count on an Unlimited
	// admit (gateway allows UnlimitedAgents * UnlimitedSlotsPerSeat slots);
	// not stored, 0 when not applied.
	UnlimitedAgents int `json:"unlimited_agents,omitempty"`
	// UnlimitedLane ("fast" or "slow") and UnlimitedDailyResetMs report the
	// account's daily lane on an Unlimited admit, for the gateway's
	// X-Malibu-Priority and X-Malibu-Daily-Reset-At headers; not stored.
	UnlimitedLane         string `json:"unlimited_lane,omitempty"`
	UnlimitedDailyResetMs int64  `json:"unlimited_daily_reset_ms,omitempty"`
	// UnlimitedDebtPct and UnlimitedDebtWarning report, on a slow-lane
	// Unlimited admit with deferred-debt spreading on, the deferred debt in
	// percent of its ceiling and whether it reached the early-warning band
	// (SPEC-005 I.13a), for the gateway's X-Malibu-Slow-Lane-Debt header;
	// not stored.
	UnlimitedDebtPct     int  `json:"unlimited_debt_pct,omitempty"`
	UnlimitedDebtWarning bool `json:"unlimited_debt_warning,omitempty"`
	// BillingMode is RoutedBillingModePaygOverflow on a prepaid hold that an
	// Unlimited subscriber's busy slots or slow lane overflowed onto PAYG
	// credits (routed_holds.payg_overflow), else "".
	BillingMode string `json:"billing_mode,omitempty"`
	// UnlimitedBusyBehavior is the account's busy behavior, reported on an
	// Unlimited or overflow admit for the gateway's account default; not
	// stored on the hold.
	UnlimitedBusyBehavior string `json:"-"`
	// FreeAccessApplied marks a free access hold (free_access.*): bound 0,
	// settled at 0 credits with no seller attribution.
	FreeAccessApplied bool `json:"free_access_applied,omitempty"`
	// FreeAccessTier records the entitlement tier granted in multi-model
	// free access mode (test_drive, entry_paid, pro_plus); empty in legacy mode.
	FreeAccessTier string `json:"free_access_tier,omitempty"`
	// freeAccessModelCounted tracks whether admit incremented *m:<model> in
	// free_access_usage, so zero-token release only decrements what admit wrote.
	freeAccessModelCounted      bool
	VideoPricingMode            string `json:"video_pricing_mode,omitempty"`
	VideoMaxUnits               int64  `json:"video_max_units,omitempty"`
	VideoUnitRate               int64  `json:"video_unit_rate,omitempty"`
	VideoBoundCredits           int64  `json:"video_bound_credits,omitempty"`
	VideoRateCardSHA256         string `json:"video_rate_card_sha256,omitempty"`
	VideoVisualIncludedInPrompt bool   `json:"video_visual_included_in_prompt,omitempty"`
	// Offline marks a hold the gateway admitted locally while the
	// coordinator was unreachable and replayed through late admit
	// (SPEC-005 §2.1d item 6). It skipped the balance check, so its close
	// records any overdraft in routed_overdrafts.
	Offline bool `json:"offline,omitempty"`
	// OfflineAdmittedAt is the gateway's local admit time of an offline hold.
	OfflineAdmittedAt string `json:"offline_admitted_at,omitempty"`
	// OfflineEligible, PrepaidAvailableCredits and KeyRemainingCredits are
	// the admit-time snapshot the gateway keeps for offline admission
	// (SPEC-005 §2.1d item 6); not stored.
	OfflineEligible         bool   `json:"offline_eligible,omitempty"`
	PrepaidAvailableCredits int64  `json:"prepaid_available_credits,omitempty"`
	KeyRemainingCredits     *int64 `json:"key_remaining_credits,omitempty"`
	// UnlimitedOfflineUnits and UnlimitedInputWeightPPM are the offline
	// snapshot of an offline-eligible Unlimited Plan admit (fast lane only):
	// the fair-use units left before the daily or period allowance, net of
	// every open hold including this one, and the prompt-token weight the
	// gateway prices a request's worst-case units with. Not stored.
	UnlimitedOfflineUnits   int64 `json:"unlimited_offline_units,omitempty"`
	UnlimitedInputWeightPPM int64 `json:"unlimited_input_weight_ppm,omitempty"`
	// PassOfflineUnits, PassInputWeightPPM, PassCachedWeightPPM, and
	// PassMaxConcurrentSlots are the offline snapshot of an offline-eligible
	// Malibu Pass admit (active, un-paced, non-revoked, non-PAYG-fallback):
	// the fair-use units left to the nearest active cap (net of open live
	// holds including this one), the tier's prompt and cached token weights,
	// and max_concurrent_slots. Not stored.
	PassOfflineUnits       int64 `json:"pass_offline_units,omitempty"`
	PassInputWeightPPM     int64 `json:"pass_input_weight_ppm,omitempty"`
	PassCachedWeightPPM    int64 `json:"pass_cached_weight_ppm,omitempty"`
	PassMaxConcurrentSlots int   `json:"pass_max_concurrent_slots,omitempty"`
	// FreeAccessRemainingRequests and FreeAccessGlobalRemaining are the
	// offline snapshot of an offline-eligible free access admit: the
	// account's and the global daily free requests left after this one.
	// Not stored.
	FreeAccessRemainingRequests int64 `json:"free_access_remaining_requests,omitempty"`
	FreeAccessGlobalRemaining   int64 `json:"free_access_global_remaining,omitempty"`
	// OfflineClass is the late-admit class of an offline hold:
	// RoutedOfflineClassUnlimited, RoutedOfflineClassFreeAccess, or
	// RoutedOfflineClassPass, "" for a prepaid one. Not stored.
	OfflineClass string `json:"offline_class,omitempty"`
	// offlineClockSkew reports that a late admit's offline_admitted_at was
	// outside the trusted window; not stored.
	offlineClockSkew bool
	CryptoOnly       bool   `json:"crypto_only,omitempty"`
	IsResellerChild  bool   `json:"is_reseller_child,omitempty"`
	Status           string `json:"status"`
	CreatedAt        string `json:"created_at"`
	ClosedAt         string `json:"closed_at,omitempty"`
}

type RoutedCloseInput struct {
	HoldID             string
	PromptTokens       int64
	CachedPromptTokens int64
	// CacheWritePromptTokens are prompt tokens the upstream wrote to its
	// prompt cache; part of PromptTokens, disjoint from CachedPromptTokens.
	CacheWritePromptTokens int64
	CompletionTokens       int64
	VideoInput             *VideoInputUsage
	UseBound               bool
	UseBoundObserved       bool
	SettleReason           string
	SupplierOfferID        string
	SellerAccountID        string
	SellerPayoutAddress    string
	SellerEarnedCredits    int64
	// RequireSellerBinding refuses a close that names a seller on a hold
	// with no recorded seller (routed_billing.require_seller_binding).
	RequireSellerBinding bool
	Now                  time.Time
}

type RoutedCharge struct {
	ChargeID                  int64  `json:"charge_id"`
	HoldID                    string `json:"hold_id"`
	RequestID                 string `json:"request_id"`
	AccountID                 string `json:"account_id"`
	Model                     string `json:"model"`
	NormalizedModel           string `json:"normalized_model"`
	Funding                   string `json:"funding"`
	Day                       string `json:"day"`
	PromptTokens              int64  `json:"prompt_tokens"`
	CompletionTokens          int64  `json:"completion_tokens"`
	CachedPromptTokens        int64  `json:"cached_prompt_tokens"`
	PromptRatePerMtok         int64  `json:"prompt_rate_per_mtok"`
	PromptCacheHitRatePerMtok int64  `json:"prompt_cache_hit_rate_per_mtok"`
	CompletionRateMtok        int64  `json:"completion_rate_per_mtok"`
	GlobalMultiplierPPM       int64  `json:"global_multiplier_ppm"`
	// CacheWritePromptTokens are the prompt tokens priced at
	// PromptCacheWriteRatePerMtok (0 rate: none were).
	CacheWritePromptTokens      int64 `json:"cache_write_prompt_tokens,omitempty"`
	PromptCacheWriteRatePerMtok int64 `json:"prompt_cache_write_rate_per_mtok,omitempty"`
	WholesaleApplied            bool  `json:"wholesale_applied,omitempty"`
	UnlimitedApplied            bool  `json:"unlimited_applied,omitempty"`
	PassApplied                 bool  `json:"pass_applied,omitempty"`
	// FreeAccessApplied marks a free access charge (always 0 gross), so
	// sales and usage views can exclude it from the paid model's figures.
	FreeAccessApplied         bool   `json:"free_access_applied,omitempty"`
	VideoPricingMode          string `json:"video_pricing_mode,omitempty"`
	VideoBilledUnits          int64  `json:"video_billed_units,omitempty"`
	VideoUnitRate             int64  `json:"video_unit_rate,omitempty"`
	VideoCredits              int64  `json:"video_credits,omitempty"`
	VideoVisualTokensDeducted int64  `json:"video_visual_tokens_deducted,omitempty"`
	ProviderShareBps          int64  `json:"provider_share_bps"`
	GrossCredits              int64  `json:"gross_credits"`
	USDCChargeCredits         int64  `json:"usdc_charge_credits,omitempty"`
	ProviderCredits           int64  `json:"provider_credits"`
	OperatorCredits           int64  `json:"operator_credits"`
	SupplierOfferID           string `json:"supplier_offer_id,omitempty"`
	SellerEarnedCredits       int64  `json:"seller_earned_credits,omitempty"`
	// OverdraftCredits is the part of an offline hold's charge the account
	// could not fund (its routed_overdrafts row); 0 otherwise.
	OverdraftCredits int64  `json:"overdraft_credits,omitempty"`
	SettleReason     string `json:"settle_reason"`
	ChargedAt        string `json:"charged_at"`
	// SellerBinding is how the close's seller compared with the seller
	// recorded on the hold (RoutedSellerBinding*); set only by the close
	// that wrote the charge.
	SellerBinding string `json:"-"`
}

func (s *Store) ensureRoutedBillingTables(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, routedBillingSchema); err != nil {
		return fmt.Errorf("routed billing schema: %w", err)
	}
	for _, item := range []struct {
		table  string
		column string
		sql    string
	}{
		{"routed_holds", "wholesale_applied", `ALTER TABLE routed_holds ADD COLUMN wholesale_applied INTEGER NOT NULL DEFAULT 0 CHECK(wholesale_applied IN (0,1))`},
		{"routed_holds", "member_discount_bps", `ALTER TABLE routed_holds ADD COLUMN member_discount_bps INTEGER NOT NULL DEFAULT 0 CHECK(member_discount_bps >= 0 AND member_discount_bps < 10000)`},
		{"routed_holds", "prompt_cache_hit_rate_per_mtok", `ALTER TABLE routed_holds ADD COLUMN prompt_cache_hit_rate_per_mtok INTEGER NOT NULL DEFAULT 0 CHECK(prompt_cache_hit_rate_per_mtok >= 0)`},
		{"routed_holds", "promo_bound_credits", `ALTER TABLE routed_holds ADD COLUMN promo_bound_credits INTEGER NOT NULL DEFAULT 0 CHECK(promo_bound_credits >= 0)`},
		{"routed_holds", "stripe_funded", `ALTER TABLE routed_holds ADD COLUMN stripe_funded INTEGER NOT NULL DEFAULT 0 CHECK(stripe_funded IN (0,1))`},
		{"routed_billing_charges", "wholesale_applied", `ALTER TABLE routed_billing_charges ADD COLUMN wholesale_applied INTEGER NOT NULL DEFAULT 0 CHECK(wholesale_applied IN (0,1))`},
	} {
		exists, err := s.columnExists(ctx, item.table, item.column)
		if err != nil {
			return fmt.Errorf("routed billing: check %s.%s: %w", item.table, item.column, err)
		}
		if exists {
			continue
		}
		if _, err := s.db.ExecContext(ctx, item.sql); err != nil {
			return fmt.Errorf("routed billing: migrate %s.%s: %w", item.table, item.column, err)
		}
	}
	if err := s.migrateRoutedBillingChargesCacheSchema(ctx); err != nil {
		return err
	}
	for _, item := range []struct {
		table  string
		column string
		sql    string
	}{
		{"routed_holds", "video_pricing_mode", `ALTER TABLE routed_holds ADD COLUMN video_pricing_mode TEXT NOT NULL DEFAULT ''`},
		{"routed_holds", "video_max_units", `ALTER TABLE routed_holds ADD COLUMN video_max_units INTEGER NOT NULL DEFAULT 0 CHECK(video_max_units >= 0)`},
		{"routed_holds", "video_unit_rate", `ALTER TABLE routed_holds ADD COLUMN video_unit_rate INTEGER NOT NULL DEFAULT 0 CHECK(video_unit_rate >= 0)`},
		{"routed_holds", "video_bound_credits", `ALTER TABLE routed_holds ADD COLUMN video_bound_credits INTEGER NOT NULL DEFAULT 0 CHECK(video_bound_credits >= 0)`},
		{"routed_holds", "video_rate_card_sha256", `ALTER TABLE routed_holds ADD COLUMN video_rate_card_sha256 TEXT NOT NULL DEFAULT ''`},
		{"routed_holds", "video_visual_included_in_prompt", `ALTER TABLE routed_holds ADD COLUMN video_visual_included_in_prompt INTEGER NOT NULL DEFAULT 1 CHECK(video_visual_included_in_prompt IN (0,1))`},
		{"routed_billing_charges", "video_pricing_mode", `ALTER TABLE routed_billing_charges ADD COLUMN video_pricing_mode TEXT NOT NULL DEFAULT ''`},
		{"routed_billing_charges", "video_billed_units", `ALTER TABLE routed_billing_charges ADD COLUMN video_billed_units INTEGER NOT NULL DEFAULT 0 CHECK(video_billed_units >= 0)`},
		{"routed_billing_charges", "video_unit_rate", `ALTER TABLE routed_billing_charges ADD COLUMN video_unit_rate INTEGER NOT NULL DEFAULT 0 CHECK(video_unit_rate >= 0)`},
		{"routed_billing_charges", "video_credits", `ALTER TABLE routed_billing_charges ADD COLUMN video_credits INTEGER NOT NULL DEFAULT 0 CHECK(video_credits >= 0)`},
		{"routed_billing_charges", "video_visual_tokens_deducted", `ALTER TABLE routed_billing_charges ADD COLUMN video_visual_tokens_deducted INTEGER NOT NULL DEFAULT 0 CHECK(video_visual_tokens_deducted >= 0)`},
		{"routed_holds", "unlimited_applied", `ALTER TABLE routed_holds ADD COLUMN unlimited_applied INTEGER NOT NULL DEFAULT 0 CHECK(unlimited_applied IN (0,1))`},
		{"routed_holds", "unlimited_provisional_units", `ALTER TABLE routed_holds ADD COLUMN unlimited_provisional_units INTEGER NOT NULL DEFAULT 0 CHECK(unlimited_provisional_units >= 0)`},
		{"routed_holds", "payg_overflow", `ALTER TABLE routed_holds ADD COLUMN payg_overflow INTEGER NOT NULL DEFAULT 0 CHECK(payg_overflow IN (0,1) AND (payg_overflow = 0 OR unlimited_applied = 0))`},
		{"routed_billing_charges", "unlimited_applied", `ALTER TABLE routed_billing_charges ADD COLUMN unlimited_applied INTEGER NOT NULL DEFAULT 0 CHECK(unlimited_applied IN (0,1))`},
		{"routed_holds", "offline", `ALTER TABLE routed_holds ADD COLUMN offline INTEGER NOT NULL DEFAULT 0 CHECK(offline IN (0,1))`},
		{"routed_holds", "offline_admitted_at", `ALTER TABLE routed_holds ADD COLUMN offline_admitted_at TEXT NOT NULL DEFAULT ''`},
		{"routed_holds", "free_access_applied", `ALTER TABLE routed_holds ADD COLUMN free_access_applied INTEGER NOT NULL DEFAULT 0 CHECK(free_access_applied IN (0,1))`},
		{"routed_holds", "free_access_tier", `ALTER TABLE routed_holds ADD COLUMN free_access_tier TEXT NOT NULL DEFAULT ''`},
		{"routed_holds", "free_access_model_counted", `ALTER TABLE routed_holds ADD COLUMN free_access_model_counted INTEGER NOT NULL DEFAULT 0 CHECK(free_access_model_counted IN (0,1))`},
		{"routed_billing_charges", "free_access_applied", `ALTER TABLE routed_billing_charges ADD COLUMN free_access_applied INTEGER NOT NULL DEFAULT 0 CHECK(free_access_applied IN (0,1))`},
		{"routed_holds", "prompt_cache_write_ppm", `ALTER TABLE routed_holds ADD COLUMN prompt_cache_write_ppm INTEGER NOT NULL DEFAULT 0 CHECK(prompt_cache_write_ppm >= 0)`},
		{"routed_billing_charges", "cache_write_prompt_tokens", `ALTER TABLE routed_billing_charges ADD COLUMN cache_write_prompt_tokens INTEGER NOT NULL DEFAULT 0 CHECK(cache_write_prompt_tokens >= 0)`},
		{"routed_billing_charges", "prompt_cache_write_rate_per_mtok", `ALTER TABLE routed_billing_charges ADD COLUMN prompt_cache_write_rate_per_mtok INTEGER NOT NULL DEFAULT 0 CHECK(prompt_cache_write_rate_per_mtok >= 0)`},
		{"routed_holds", "pass_applied", `ALTER TABLE routed_holds ADD COLUMN pass_applied INTEGER NOT NULL DEFAULT 0 CHECK(pass_applied IN (0,1))`},
		{"routed_holds", "pass_tier", `ALTER TABLE routed_holds ADD COLUMN pass_tier TEXT NOT NULL DEFAULT ''`},
		{"routed_billing_charges", "pass_applied", `ALTER TABLE routed_billing_charges ADD COLUMN pass_applied INTEGER NOT NULL DEFAULT 0 CHECK(pass_applied IN (0,1))`},
		{"routed_holds", "crypto_only", `ALTER TABLE routed_holds ADD COLUMN crypto_only INTEGER NOT NULL DEFAULT 0 CHECK(crypto_only IN (0,1))`},
		{"routed_holds", "is_reseller_child", `ALTER TABLE routed_holds ADD COLUMN is_reseller_child INTEGER NOT NULL DEFAULT 0 CHECK(is_reseller_child IN (0,1))`},
		// The hold's member discount, copied onto the charge so the partner
		// split reads it from the append-only ledger once routed hold
		// retention has deleted the hold. NULL on charges written before the
		// column (the append-only trigger forbids a backfill): readers fall
		// back to routed_charge_member_discounts, where retention copies the
		// discount when it deletes such a hold, and then to the hold. No
		// DEFAULT and no CHECK, so the ADD COLUMN is a schema-only change
		// that reads no existing row; the value comes from
		// routed_holds.member_discount_bps, which carries the CHECK.
		{"routed_billing_charges", "member_discount_bps", `ALTER TABLE routed_billing_charges ADD COLUMN member_discount_bps INTEGER`},
	} {
		exists, err := s.columnExists(ctx, item.table, item.column)
		if err != nil {
			return fmt.Errorf("routed billing: check %s.%s: %w", item.table, item.column, err)
		}
		if exists {
			continue
		}
		if _, err := s.db.ExecContext(ctx, item.sql); err != nil {
			return fmt.Errorf("routed billing: migrate %s.%s: %w", item.table, item.column, err)
		}
	}
	if _, err := s.db.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_routed_holds_pass_active ON routed_holds(account_id) WHERE status = 'active' AND pass_applied = 1`); err != nil {
		return fmt.Errorf("routed billing: ensure idx_routed_holds_pass_active: %w", err)
	}
	// Authoritative coordinator attribution table linking routed charges to
	// supplier_offer_id using integer micro-USD credits matching
	// routed_billing_charges.gross_credits. Follow-up Coordinator seller-ledger
	// wiring consumes this clamped seller_earned_credits value directly (never
	// pre-clamp caller input) and pays strictly to seller_account_id's
	// Coordinator-bound payout wallet; payout_address here is persisted solely
	// as a self-dealing detection and audit snapshot. Gateway holds no seller
	// earnings ledger.
	if _, err := s.db.ExecContext(ctx, `
CREATE TABLE IF NOT EXISTS routed_charge_suppliers (
	charge_id INTEGER PRIMARY KEY,
	hold_id TEXT NOT NULL UNIQUE,
	request_id TEXT NOT NULL UNIQUE,
	supplier_offer_id TEXT NOT NULL,
	seller_account_id TEXT NOT NULL DEFAULT '',
	payout_address TEXT NOT NULL DEFAULT '',
	seller_earned_credits INTEGER NOT NULL DEFAULT 0 CHECK(seller_earned_credits >= 0),
	usdc_charge_credits INTEGER NOT NULL DEFAULT 0 CHECK(usdc_charge_credits >= 0),
	eligible_usdc_credits INTEGER NOT NULL DEFAULT 0 CHECK(eligible_usdc_credits >= 0),
	created_at TEXT NOT NULL
)`); err != nil {
		return fmt.Errorf("routed billing: ensure routed_charge_suppliers: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_routed_charge_suppliers_offer ON routed_charge_suppliers(supplier_offer_id, created_at DESC)`); err != nil {
		return fmt.Errorf("routed billing: ensure idx_routed_charge_suppliers_offer: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `CREATE TRIGGER IF NOT EXISTS routed_charge_suppliers_no_update BEFORE UPDATE ON routed_charge_suppliers BEGIN SELECT RAISE(ABORT, 'routed_charge_suppliers is append-only'); END`); err != nil {
		return fmt.Errorf("routed billing: ensure routed_charge_suppliers_no_update: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `CREATE TRIGGER IF NOT EXISTS routed_charge_suppliers_no_delete BEFORE DELETE ON routed_charge_suppliers BEGIN SELECT RAISE(ABORT, 'routed_charge_suppliers is append-only'); END`); err != nil {
		return fmt.Errorf("routed billing: ensure routed_charge_suppliers_no_delete: %w", err)
	}
	// Append-only record of every offline-admitted routed charge that went
	// past the funds the account had (SPEC-005 §2.1d item 6).
	if _, err := s.db.ExecContext(ctx, routedOverdraftsSchema); err != nil {
		return fmt.Errorf("routed billing: ensure routed_overdrafts: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, routedChargeMemberDiscountsSchema); err != nil {
		return fmt.Errorf("routed billing: ensure routed_charge_member_discounts: %w", err)
	}
	if err := s.ensureFreeAccessTables(ctx); err != nil {
		return err
	}
	if err := s.ensureRoutedHoldSellersTable(ctx); err != nil {
		return err
	}
	return s.ensureSellerLedgerTables(ctx)
}

func (s *Store) migrateRoutedBillingChargesCacheSchema(ctx context.Context) error {
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		var ddl string
		err := conn.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE type = 'table' AND name = 'routed_billing_charges'`).Scan(&ddl)
		if err != nil {
			return fmt.Errorf("routed billing: inspect routed_billing_charges ddl: %w", err)
		}
		if strings.Contains(ddl, "cached_prompt_tokens >= 0 AND cached_prompt_tokens <= prompt_tokens") &&
			strings.Contains(ddl, "prompt_cache_hit_rate_per_mtok") {
			return nil
		}
		const rebuildSQL = `
DROP TABLE IF EXISTS routed_billing_charges_new;
CREATE TABLE routed_billing_charges_new (
    charge_id INTEGER PRIMARY KEY AUTOINCREMENT,
    hold_id TEXT NOT NULL UNIQUE,
    request_id TEXT NOT NULL UNIQUE,
    account_id TEXT NOT NULL,
    model TEXT NOT NULL,
    normalized_model TEXT NOT NULL,
    funding TEXT NOT NULL CHECK(funding IN ('prepaid','allowance')),
    day TEXT NOT NULL,
    prompt_tokens INTEGER NOT NULL CHECK(prompt_tokens >= 0),
    completion_tokens INTEGER NOT NULL CHECK(completion_tokens >= 0),
    cached_prompt_tokens INTEGER NOT NULL DEFAULT 0 CHECK(cached_prompt_tokens >= 0 AND cached_prompt_tokens <= prompt_tokens),
    prompt_rate_per_mtok INTEGER NOT NULL CHECK(prompt_rate_per_mtok > 0),
    prompt_cache_hit_rate_per_mtok INTEGER NOT NULL DEFAULT 0 CHECK(prompt_cache_hit_rate_per_mtok >= 0),
    completion_rate_per_mtok INTEGER NOT NULL CHECK(completion_rate_per_mtok > 0),
    global_multiplier_ppm INTEGER NOT NULL CHECK(global_multiplier_ppm > 0),
    wholesale_applied INTEGER NOT NULL DEFAULT 0 CHECK(wholesale_applied IN (0,1)),
    provider_share_bps INTEGER NOT NULL DEFAULT 0 CHECK(provider_share_bps = 0),
    gross_credits INTEGER NOT NULL CHECK(gross_credits >= 0),
    provider_credits INTEGER NOT NULL DEFAULT 0 CHECK(provider_credits = 0),
    operator_credits INTEGER NOT NULL CHECK(operator_credits = gross_credits),
    settle_reason TEXT NOT NULL,
    charged_at TEXT NOT NULL
);
INSERT INTO routed_billing_charges_new (
    charge_id, hold_id, request_id, account_id, model, normalized_model, funding, day,
    prompt_tokens, completion_tokens, cached_prompt_tokens,
    prompt_rate_per_mtok, prompt_cache_hit_rate_per_mtok, completion_rate_per_mtok, global_multiplier_ppm,
    wholesale_applied, provider_share_bps, gross_credits, provider_credits, operator_credits,
    settle_reason, charged_at
)
SELECT
    charge_id, hold_id, request_id, account_id, model, normalized_model, funding, day,
    prompt_tokens, completion_tokens, cached_prompt_tokens,
    prompt_rate_per_mtok, prompt_rate_per_mtok, completion_rate_per_mtok, global_multiplier_ppm,
    wholesale_applied, provider_share_bps, gross_credits, provider_credits, operator_credits,
    settle_reason, charged_at
FROM routed_billing_charges;
DROP TABLE routed_billing_charges;
ALTER TABLE routed_billing_charges_new RENAME TO routed_billing_charges;
CREATE INDEX IF NOT EXISTS idx_routed_charges_account ON routed_billing_charges(account_id, funding, day);
CREATE INDEX IF NOT EXISTS idx_routed_charges_charged_at ON routed_billing_charges(charged_at);
CREATE INDEX IF NOT EXISTS idx_routed_charges_account_id ON routed_billing_charges(account_id, charge_id);
CREATE TRIGGER IF NOT EXISTS routed_billing_charges_no_update
BEFORE UPDATE ON routed_billing_charges BEGIN SELECT RAISE(ABORT, 'routed_billing_charges is append-only'); END;
CREATE TRIGGER IF NOT EXISTS routed_billing_charges_no_delete
BEFORE DELETE ON routed_billing_charges BEGIN SELECT RAISE(ABORT, 'routed_billing_charges is append-only'); END;
`
		if _, err := conn.ExecContext(ctx, rebuildSQL); err != nil {
			return fmt.Errorf("routed billing: rebuild routed_billing_charges: %w", err)
		}
		// DROP TABLE took the allowance day-totals triggers with it: put
		// them back and clear the cached totals in this same transaction.
		return reinstallAllowanceDayTotalsIfPresentTx(ctx, conn)
	})
}

func effectiveRoutedCacheRate(promptRate, cacheRate int64) int64 {
	if cacheRate <= 0 || cacheRate > promptRate {
		return promptRate
	}
	return cacheRate
}

// ComputeRoutedCredits prices prompt (split into uncached and cached tokens)
// and completion tokens using ceiling rounding (matching AllowanceCreditBound)
// so positive token counts never round down to zero credits and cached tokens
// never cost more than uncached prompt tokens.
func ComputeRoutedCredits(promptTokens, cachedPromptTokens, completionTokens int64, rate RateCardEntry, multiplierPPM int64) (int64, error) {
	return ComputeRoutedCreditsWithCacheWrite(promptTokens, cachedPromptTokens, 0, completionTokens, rate, 0, multiplierPPM)
}

// maxRoutedCacheWritePPM bounds an admission's cache-write multiple (10x).
const maxRoutedCacheWritePPM int64 = 10_000_000

// RoutedCacheWriteRate is the cache-write rate of a prompt rate under a
// hold's cache-write multiple, rounded up; the prompt rate itself when the
// multiple is unset (0) or not above 1x.
func RoutedCacheWriteRate(promptRate, writePPM int64) int64 {
	if promptRate <= 0 || writePPM <= globalMultiplierDenom {
		return promptRate
	}
	n := new(big.Int).Mul(big.NewInt(promptRate), big.NewInt(writePPM))
	d := big.NewInt(globalMultiplierDenom)
	n.Add(n, new(big.Int).Sub(d, big.NewInt(1)))
	n.Quo(n, d)
	return clampBigInt64(n)
}

// routedBoundRate is the rate a hold's bound reserves at: every prompt
// token at the cache-write rate when the request may write the prompt
// cache, since any prompt token may turn out to be a write.
func routedBoundRate(rate RateCardEntry, writePPM int64) RateCardEntry {
	out := RateCardEntry{
		PromptCreditsPerMtok:     RoutedCacheWriteRate(rate.PromptCreditsPerMtok, writePPM),
		CompletionCreditsPerMtok: rate.CompletionCreditsPerMtok,
	}
	return out
}

// ComputeRoutedCreditsWithCacheWrite is ComputeRoutedCredits with a third
// prompt class: cacheWriteTokens (part of promptTokens, disjoint from the
// cached ones) priced at cacheWriteRate, which is never below the prompt
// rate (a 0 or lower rate prices them as plain prompt tokens).
func ComputeRoutedCreditsWithCacheWrite(promptTokens, cachedPromptTokens, cacheWriteTokens, completionTokens int64, rate RateCardEntry, cacheWriteRate, multiplierPPM int64) (int64, error) {
	if promptTokens < 0 || promptTokens > maxBillableTokens ||
		cachedPromptTokens < 0 || cachedPromptTokens > promptTokens ||
		cacheWriteTokens < 0 || cacheWriteTokens > promptTokens-cachedPromptTokens ||
		completionTokens < 0 || completionTokens > maxBillableTokens {
		return 0, fmt.Errorf("%w: token count out of range", ErrRoutedInvalid)
	}
	if rate.PromptCreditsPerMtok <= 0 || rate.CompletionCreditsPerMtok <= 0 || multiplierPPM <= 0 {
		return 0, fmt.Errorf("%w: non-positive rate or multiplier", ErrRoutedInvalid)
	}
	return routedCreditsUnbounded(promptTokens, cachedPromptTokens, cacheWriteTokens, completionTokens, rate, cacheWriteRate, multiplierPPM), nil
}

// routedCreditsUnbounded is the routed price formula without the per-request
// token bound, for callers that validated their inputs or price a total.
func routedCreditsUnbounded(promptTokens, cachedPromptTokens, cacheWriteTokens, completionTokens int64, rate RateCardEntry, cacheWriteRate, multiplierPPM int64) int64 {
	effectiveCacheRate := effectiveRoutedCacheRate(rate.PromptCreditsPerMtok, rate.PromptCacheHitCreditsPerMtok)
	effectiveWriteRate := max(cacheWriteRate, rate.PromptCreditsPerMtok)
	uncachedPrompt := promptTokens - cachedPromptTokens - cacheWriteTokens
	n := new(big.Int).Mul(big.NewInt(uncachedPrompt), big.NewInt(rate.PromptCreditsPerMtok))
	n.Add(n, new(big.Int).Mul(big.NewInt(cachedPromptTokens), big.NewInt(effectiveCacheRate)))
	n.Add(n, new(big.Int).Mul(big.NewInt(cacheWriteTokens), big.NewInt(effectiveWriteRate)))
	n.Add(n, new(big.Int).Mul(big.NewInt(completionTokens), big.NewInt(rate.CompletionCreditsPerMtok)))
	n.Mul(n, big.NewInt(multiplierPPM))
	d := big.NewInt(1_000_000_000_000)
	n.Add(n, new(big.Int).Sub(d, big.NewInt(1)))
	n.Quo(n, d)
	if n.Sign() < 0 {
		return 0
	}
	return clampBigInt64(n)
}

// ComputeRoutedBoundCredits prices the upper-bound token budgets at list-price
// rates with zero prompt-cache discount and zero provider share, using ceiling
// rounding (matching AllowanceCreditBound) so positive token bounds never round
// down to zero credits.
func ComputeRoutedBoundCredits(promptTokens, completionTokens int64, rate RateCardEntry, multiplierPPM int64) (int64, error) {
	if promptTokens < 0 || promptTokens > maxBillableTokens || completionTokens < 0 || completionTokens > maxBillableTokens {
		return 0, fmt.Errorf("%w: token bound out of range", ErrRoutedInvalid)
	}
	if rate.PromptCreditsPerMtok <= 0 || rate.CompletionCreditsPerMtok <= 0 || multiplierPPM <= 0 {
		return 0, fmt.Errorf("%w: non-positive rate or multiplier", ErrRoutedInvalid)
	}
	listRate := RateCardEntry{
		PromptCreditsPerMtok:         rate.PromptCreditsPerMtok,
		PromptCacheHitCreditsPerMtok: rate.PromptCreditsPerMtok,
		CompletionCreditsPerMtok:     rate.CompletionCreditsPerMtok,
	}
	bound := AllowanceCreditBound(listRate, multiplierPPM, promptTokens, completionTokens)
	if (promptTokens > 0 || completionTokens > 0) && bound <= 0 {
		return 0, fmt.Errorf("%w: computed credit bound must be positive", ErrRoutedInvalid)
	}
	return bound, nil
}

// clampRoutedOutputTokensForCredits computes the largest output token bound in
// [min(maxOutputTokens, minRoutedClampedOutputTokens), maxOutputTokens] whose
// worst-case routed hold (text + video) fits within availableCredits.
func clampRoutedOutputTokensForCredits(promptTokens, maxOutputTokens, videoBoundCredits int64, rate RateCardEntry, multiplierPPM, availableCredits int64) (int64, int64, bool) {
	if promptTokens < 0 || maxOutputTokens <= 0 || videoBoundCredits < 0 ||
		rate.PromptCreditsPerMtok <= 0 || rate.CompletionCreditsPerMtok <= 0 ||
		multiplierPPM <= 0 || availableCredits <= 0 {
		return 0, 0, false
	}
	availableText := availableCredits - videoBoundCredits
	if availableText <= 0 {
		return 0, 0, false
	}
	d := big.NewInt(1_000_000_000_000)
	rem := new(big.Int).Mul(big.NewInt(availableText), d)
	promptNum := new(big.Int).Mul(big.NewInt(promptTokens), big.NewInt(rate.PromptCreditsPerMtok))
	promptNum.Mul(promptNum, big.NewInt(multiplierPPM))
	rem.Sub(rem, promptNum)
	if rem.Sign() <= 0 {
		return 0, 0, false
	}
	denom := new(big.Int).Mul(big.NewInt(rate.CompletionCreditsPerMtok), big.NewInt(multiplierPPM))
	clampedBig := new(big.Int).Quo(rem, denom)
	if clampedBig.Sign() <= 0 {
		return 0, 0, false
	}
	clampedOut := maxOutputTokens
	if clampedBig.Cmp(big.NewInt(maxOutputTokens)) < 0 {
		clampedOut = clampedBig.Int64()
	}
	minOutput := min(maxOutputTokens, minRoutedClampedOutputTokens)
	if clampedOut < minOutput {
		return 0, 0, false
	}
	textBound, err := ComputeRoutedBoundCredits(promptTokens, clampedOut, rate, multiplierPPM)
	if err != nil {
		return 0, 0, false
	}
	totalBound, ok := checkedAdd(textBound, videoBoundCredits)
	if !ok || totalBound <= 0 || totalBound > availableCredits {
		return 0, 0, false
	}
	return clampedOut, totalBound, true
}

func scaleRateByMultiplierPPM(rate, multiplierPPM int64) int64 {
	if rate <= 0 || multiplierPPM <= 0 {
		return 0
	}
	num := new(big.Int).Mul(big.NewInt(rate), big.NewInt(multiplierPPM))
	num.Quo(num, big.NewInt(1_000_000))
	return num.Int64()
}

func newRoutedHoldID() (string, error) {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return "rh_" + hex.EncodeToString(buf[:]), nil
}

func isValidRoutedHoldID(id string) bool {
	if !strings.HasPrefix(id, "rh_") || len(id) < 19 || len(id) > 64 {
		return false
	}
	for i := 3; i < len(id); i++ {
		c := id[i]
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// AdmitRoutedHold atomically checks joint prepaid/allowance balances and creates
// an active routed hold inside one BEGIN IMMEDIATE transaction. Any reuse of a
// previously admitted request_id fails closed with ErrRoutedHoldConflict.
func (s *Store) AdmitRoutedHold(ctx context.Context, in RoutedHoldAdmission) (RoutedHold, error) {
	in.AccountID = strings.TrimSpace(in.AccountID)
	in.RequestID = strings.TrimSpace(in.RequestID)
	in.Model = strings.TrimSpace(in.Model)
	in.NormalizedModel = strings.TrimSpace(in.NormalizedModel)
	in.Funding = strings.TrimSpace(in.Funding)
	if in.Funding == "" {
		in.Funding = RoutedFundingAuto
	}
	in.KeyID = strings.TrimSpace(in.KeyID)
	in.VideoPricingMode = strings.TrimSpace(in.VideoPricingMode)
	in.VideoRateCardSHA256 = strings.TrimSpace(in.VideoRateCardSHA256)
	if in.AccountID == "" || strings.HasPrefix(in.AccountID, "*") || in.RequestID == "" || len(in.RequestID) > 256 || in.Model == "" || in.NormalizedModel == "" ||
		(in.KeyID != "" && !ValidKeyID(in.KeyID)) {
		return RoutedHold{}, ErrRoutedInvalid
	}
	if in.Now.IsZero() {
		in.Now = time.Now().UTC()
	}
	// The free model is admitted only by the free access admit, and only
	// when asked for it; a free access request never falls through to a
	// paid admit.
	if in.FreeAccess {
		if in.ChildKey {
			return RoutedHold{}, ErrChildKeyForbidden
		}
		return s.admitFreeAccessHold(ctx, in)
	}
	isChildModelForbidden := func() bool {
		return s.IsFreeAccessModel(in.Model) || s.IsFreeAccessModel(in.NormalizedModel) ||
			IsWholesaleFreeSKU(in.Model) || IsWholesaleFreeSKU(in.NormalizedModel) ||
			strings.HasSuffix(strings.ToLower(in.Model), "-free") ||
			strings.HasSuffix(strings.ToLower(in.NormalizedModel), "-free") ||
			in.VideoPricingMode != ""
	}
	if in.ChildKey {
		if isChildModelForbidden() {
			return RoutedHold{}, ErrChildKeyForbidden
		}
		in.Funding = RoutedFundingPrepaid
	}
	if s.IsFreeAccessModel(in.Model) {
		return RoutedHold{}, ErrFreeAccessUnavailable
	}
	var videoBoundCredits int64
	if in.VideoPricingMode != "" {
		if IsWholesaleFreeSKU(in.Model) {
			return RoutedHold{}, fmt.Errorf("%w: video input is not permitted on free-tier SKUs", ErrRoutedInvalid)
		}
		if in.VideoMaxUnits <= 0 || in.VideoUnitRate <= 0 {
			return RoutedHold{}, fmt.Errorf("%w: video input units and rate must be positive", ErrRoutedInvalid)
		}
		vb, err := ComputeVideoInputCredits(in.VideoPricingMode, in.VideoMaxUnits, in.VideoUnitRate)
		if err != nil {
			return RoutedHold{}, fmt.Errorf("%w: %v", ErrRoutedInvalid, err)
		}
		if vb <= 0 {
			return RoutedHold{}, fmt.Errorf("%w: computed video bound must be positive", ErrRoutedInvalid)
		}
		videoBoundCredits = vb
	} else if in.VideoMaxUnits != 0 || in.VideoUnitRate != 0 || in.VideoRateCardSHA256 != "" {
		return RoutedHold{}, fmt.Errorf("%w: video input fields require video_pricing_mode", ErrRoutedInvalid)
	}
	if in.MaxPromptTokens <= 0 && in.MaxOutputTokens <= 0 && videoBoundCredits <= 0 {
		return RoutedHold{}, fmt.Errorf("%w: token bounds must be positive", ErrRoutedInvalid)
	}
	if in.Funding != RoutedFundingAuto && in.Funding != RoutedFundingPrepaid && in.Funding != RoutedFundingAllowance {
		return RoutedHold{}, fmt.Errorf("%w: invalid funding %q", ErrRoutedInvalid, in.Funding)
	}
	if in.Now.IsZero() {
		in.Now = time.Now().UTC()
	}
	if in.PromptCacheWritePPM != 0 && (in.PromptCacheWritePPM < globalMultiplierDenom || in.PromptCacheWritePPM > maxRoutedCacheWritePPM) {
		return RoutedHold{}, fmt.Errorf("%w: prompt cache write multiple out of range", ErrRoutedInvalid)
	}
	day := admissionDay(AllowanceAdmission{Day: strings.TrimSpace(in.Day), Now: in.Now})
	// rate is the list rate the bound reserves at: with possible cache
	// writes, every prompt token at the cache-write rate.
	rate := routedBoundRate(RateCardEntry{
		PromptCreditsPerMtok:     in.PromptRatePerMtok,
		CompletionCreditsPerMtok: in.CompletionRateMtok,
	}, in.PromptCacheWritePPM)
	var textBoundCredits int64
	if in.MaxPromptTokens > 0 || in.MaxOutputTokens > 0 {
		var err error
		textBoundCredits, err = ComputeRoutedBoundCredits(in.MaxPromptTokens, in.MaxOutputTokens, rate, in.GlobalMultiplierPPM)
		if err != nil {
			return RoutedHold{}, err
		}
	} else {
		if in.MaxPromptTokens < 0 || in.MaxOutputTokens < 0 || in.PromptRatePerMtok <= 0 || in.CompletionRateMtok <= 0 || in.GlobalMultiplierPPM <= 0 {
			return RoutedHold{}, fmt.Errorf("%w: invalid rates or negative token bounds", ErrRoutedInvalid)
		}
	}
	boundCredits, ok := checkedAdd(textBoundCredits, videoBoundCredits)
	if !ok || boundCredits <= 0 {
		return RoutedHold{}, fmt.Errorf("%w: bound credits overflow", ErrRoutedInvalid)
	}
	customHoldID := strings.TrimSpace(in.HoldID)
	holdID := customHoldID
	if customHoldID != "" {
		if !isValidRoutedHoldID(customHoldID) {
			return RoutedHold{}, fmt.Errorf("%w: invalid hold_id", ErrRoutedInvalid)
		}
	} else {
		var err error
		holdID, err = newRoutedHoldID()
		if err != nil {
			return RoutedHold{}, fmt.Errorf("routed billing: generate hold id: %w", err)
		}
	}

	var out RoutedHold
	var alertEnqueued bool
	// overflowCause is the covered-request refusal (busy slots or slow-lane
	// pacing) a PAYG overflow admission replaced; set only while one runs.
	var passPaced bool // the request met a slowed Pass (SPEC-005 §2.1l)
	var overflowCause error
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		overflowCause = nil
		in := in
		var ka keyAdmission
		err := routedAdmitIDsFreeTx(ctx, conn, in.RequestID, customHoldID)
		if err != nil {
			return err
		}
		// Media jobs share the receipt lookup by request_id (SPEC-005 §2.1e).
		var mediaTaken int
		if err := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM media_holds WHERE request_id = ?)`, in.RequestID).Scan(&mediaTaken); err != nil {
			return fmt.Errorf("routed billing: request_id lookup: %w", err)
		}
		if mediaTaken == 1 {
			return fmt.Errorf("%w: request_id belongs to a media job", ErrRoutedHoldConflict)
		}

		effectivePromptRate := in.PromptRatePerMtok
		effectiveCacheRate := effectiveRoutedCacheRate(in.PromptRatePerMtok, in.PromptCacheHitRatePerMtok)
		effectiveCompletionRate := in.CompletionRateMtok
		effectiveMultiplierPPM := in.GlobalMultiplierPPM
		effectiveMaxOutputTokens := in.MaxOutputTokens
		effectiveBound := boundCredits
		wholesaleApplied := false
		var memberDiscountBps int64

		// Authoritative reseller child-key isolation: enforce PAYG-USDC-only
		// even if the caller did not pass ChildKey=true. If KeyID is omitted
		// on a reseller account or an account with any reseller child key,
		// fail closed so an unattributed request cannot bypass isolation.
		isChild := in.ChildKey
		if !isChild {
			blocked, bErr := resellerUnattributedBlockedTx(ctx, conn, in.AccountID)
			if bErr != nil {
				return bErr
			}
			if blocked {
				if in.KeyID == "" {
					return ErrChildKeyForbidden
				}
				isChild = true
			}
		}
		if isChild {
			if in.FreeAccess || isChildModelForbidden() {
				return ErrChildKeyForbidden
			}
			resellerRec, resellerFound, rErr := getResellerAccountQ(ctx, conn, in.AccountID)
			if rErr != nil {
				return rErr
			}
			if !resellerFound || resellerRec.Status != ResellerStatusActive {
				return ErrResellerNotApproved
			}
			in.Funding = RoutedFundingPrepaid
			in.UnlimitedOverflow = false
		}

		// Unlimited Plan: a covered text request from an entitled
		// account is admitted on the prepaid lane with a zero bound, so it
		// needs no balance and settles at 0 credits. An explicit allowance
		// request keeps its own lane. Child keys never inherit Unlimited.
		var unlimited UnlimitedAdmit
		var busy UnlimitedBusySettings
		paygOverflow := false
		unlimitedCfg := s.unlimitedPlanConfig()
		if !isChild && in.VideoPricingMode == "" && in.Funding != RoutedFundingAllowance {
			var uerr error
			unlimited, uerr = admitUnlimitedCheckTx(ctx, conn, unlimitedCfg, in.AccountID, in.Model, in.NormalizedModel, in.MaxPromptTokens, in.MaxOutputTokens, in.Now)
			var paceErr *UnlimitedPaceError
			slotsBusy := errors.Is(uerr, ErrUnlimitedSlotsBusy)
			if uerr != nil && !slotsBusy && !errors.As(uerr, &paceErr) {
				return uerr
			}
			if uerr != nil || unlimited.Applied {
				if busy, err = unlimitedBusySettingsTx(ctx, conn, in.AccountID); err != nil {
					return err
				}
			}
			// A pacing refusal (including the daily-boundary open-hold wait
			// inside the allowance) follows slow_lane_overflow, as before.
			// Busy slots count as slow-lane when the request is in the slow
			// lane: an admit's lane, or a ceiling refusal's lane hint.
			slowLane := unlimited.Lane == UnlimitedLaneSlow
			switch {
			case uerr != nil:
				// Busy slots or slow-lane pacing: the account's busy
				// behavior decides whether a request without
				// X-Wait-For-Slot overflows onto PAYG.
				if !in.UnlimitedOverflow || !busy.overflowFor(!slotsBusy || slowLane) {
					return &UnlimitedBusyError{Cause: uerr, BusyBehavior: busy.BusyBehavior}
				}
				overflowCause, paygOverflow = uerr, true
			case unlimited.Applied && in.UnlimitedOverflow && in.UnlimitedSlotsFull && busy.overflowFor(slowLane):
				// The gateway's slots for the account are all taken. In the
				// slow lane without slow_lane_overflow the plan admit stands
				// and the gateway waits for a slot as under wait.
				overflowCause, paygOverflow = ErrUnlimitedSlotsBusy, true
			}
			if paygOverflow {
				// An ordinary prepaid admission from here on: no Unlimited
				// hold, so nothing below counts toward the plan, and only
				// the credit balance (never stake allowance) funds it.
				unlimited = UnlimitedAdmit{}
				in.Funding = RoutedFundingPrepaid
			}
		}
		unlimitedApplied, unlimitedAgents := unlimited.Applied, unlimited.Agents

		// Malibu Pass: evaluated only when Unlimited Plan did not cover the
		// request (and never for child keys, video, allowance, or overflow holds).
		var passAdmit PassAdmit
		passFallback := false
		if !isChild && !unlimitedApplied && !paygOverflow && in.VideoPricingMode == "" && in.Funding != RoutedFundingAllowance {
			var perr error
			passAdmit, perr = admitPassCheckTx(ctx, conn, s.PassPlanConfig(), in.AccountID, in.Model, in.NormalizedModel, in.MaxPromptTokens, in.MaxOutputTokens, in.Now)
			passPaced = passAdmit.Paced
			if perr != nil {
				return perr
			}
			if passAdmit.PaygFallback {
				passFallback = true
				// Only prepaid PAYG credits (never stake allowance) fund a Pass
				// fallback, matching Unlimited's payg_overflow behavior.
				in.Funding = RoutedFundingPrepaid
			}
		}
		passApplied := passAdmit.Applied

		chosenFunding := in.Funding
		if unlimitedApplied || passApplied {
			chosenFunding = RoutedFundingPrepaid
			effectiveBound = 0
		}
		if chosenFunding == RoutedFundingAuto {
			var selErr error
			chosenFunding, selErr = selectAutoFundingTx(ctx, conn, in.AccountID, day, boundCredits, in.Now)
			// Only clamp into allowance here when overage/prepaid is unavailable;
			// when selectAutoFundingTx picked prepaid, check whether prepaid can fund
			// the full unclamped bound first before falling back to clamped allowance.
			if in.ClampOutputTokens && !unlimitedApplied && !passApplied && effectiveMaxOutputTokens > 0 &&
				errors.Is(selErr, errAutoAllowanceExhausted) {
				granted, spent, held, aErr := allowanceBalanceTx(ctx, conn, in.AccountID, day, in.Now)
				if aErr != nil {
					return aErr
				}
				if remAllow := remainingAllowance(granted, spent, held); granted > 0 && remAllow > 0 {
					if _, _, ok := clampRoutedOutputTokensForCredits(
						in.MaxPromptTokens,
						effectiveMaxOutputTokens,
						videoBoundCredits,
						rate,
						in.GlobalMultiplierPPM,
						remAllow,
					); ok {
						chosenFunding = RoutedFundingAllowance
						selErr = nil
					}
				}
			}
			switch {
			case errors.Is(selErr, errAutoAllowanceExhausted):
				return ErrRoutedAllowanceExhausted
			case errors.Is(selErr, errAutoBillingUnsupported):
				return ErrRoutedNoPrepaidAccount
			case selErr != nil:
				return selErr
			}
		}

		if chosenFunding == RoutedFundingPrepaid && !unlimitedApplied && !passApplied {
			if mp, ok, err := s.memberPricingTx(ctx, conn, in.AccountID, in.NormalizedModel, in.Now); err != nil {
				return err
			} else if ok {
				baseRate := RateCardEntry{
					PromptCreditsPerMtok:     in.PromptRatePerMtok,
					CompletionCreditsPerMtok: in.CompletionRateMtok,
				}
				baseRate.SetPromptCacheHitCreditsPerMtok(effectiveCacheRate)
				if chosenRate, chosenMult, applied, discountOnlyBps := applyMemberPricing(baseRate, in.GlobalMultiplierPPM, mp); applied {
					var wsTextBound int64
					if in.MaxPromptTokens > 0 || in.MaxOutputTokens > 0 {
						var err error
						wsTextBound, err = ComputeRoutedBoundCredits(in.MaxPromptTokens, in.MaxOutputTokens, routedBoundRate(RateCardEntry{
							PromptCreditsPerMtok:     chosenRate.PromptCreditsPerMtok,
							CompletionCreditsPerMtok: chosenRate.CompletionCreditsPerMtok,
						}, in.PromptCacheWritePPM), chosenMult)
						if err != nil {
							return err
						}
					}
					wsBound, ok := checkedAdd(wsTextBound, videoBoundCredits)
					if !ok {
						return fmt.Errorf("%w: wholesale bound credits overflow", ErrRoutedInvalid)
					}
					effectivePromptRate = chosenRate.PromptCreditsPerMtok
					effectiveCacheRate = chosenRate.EffectivePromptCacheHitCreditsPerMtok()
					effectiveCompletionRate = chosenRate.CompletionCreditsPerMtok
					effectiveMultiplierPPM = chosenMult
					effectiveBound = wsBound
					wholesaleApplied = true
					memberDiscountBps = discountOnlyBps
				}
			}
		}

		// boundPromptRate tracks the prompt rate used to size effectiveBound
		// (scaled when a long-context prefill tier applies) while
		// effectivePromptRate stays at the base rate stored on the hold.
		boundPromptRate := effectivePromptRate
		if !unlimitedApplied && !passApplied && in.MaxPromptTokens > 0 {
			if prefillTiers := s.LongContextPrefillTiers(); len(prefillTiers) > 0 {
				curRate := RateCardEntry{
					PromptCreditsPerMtok:     effectivePromptRate,
					CompletionCreditsPerMtok: effectiveCompletionRate,
				}
				curRate.SetPromptCacheHitCreditsPerMtok(effectiveCacheRate)
				scaledRate := ApplyLongContextPrefillTier(curRate, in.MaxPromptTokens, prefillTiers)
				if scaledRate.PromptCreditsPerMtok != effectivePromptRate || scaledRate.EffectivePromptCacheHitCreditsPerMtok() != effectiveCacheRate {
					var scaledTextBound int64
					if in.MaxPromptTokens > 0 || effectiveMaxOutputTokens > 0 {
						var err error
						scaledTextBound, err = ComputeRoutedBoundCredits(in.MaxPromptTokens, effectiveMaxOutputTokens, routedBoundRate(RateCardEntry{
							PromptCreditsPerMtok:     scaledRate.PromptCreditsPerMtok,
							CompletionCreditsPerMtok: scaledRate.CompletionCreditsPerMtok,
						}, in.PromptCacheWritePPM), effectiveMultiplierPPM)
						if err != nil {
							return err
						}
					}
					scaledBound, ok := checkedAdd(scaledTextBound, videoBoundCredits)
					if !ok {
						return fmt.Errorf("%w: long-context bound credits overflow", ErrRoutedInvalid)
					}
					// Reserve the worst-case bound while keeping base rates on
					// the hold so CloseRoutedHold prices actual prompt tokens.
					effectiveBound = scaledBound
					boundPromptRate = scaledRate.PromptCreditsPerMtok
				}
			}
		}

		var promoBound int64
		var stripeFunded bool
		// Offline-admission snapshot (SPEC-005 §2.1d item 6): set only on
		// the prepaid lane once the hold's bound is final.
		var prepaidBal PrepaidBalance
		var prepaidLane bool
		switch chosenFunding {
		case RoutedFundingPrepaid:
			if !unlimitedApplied && !passApplied {
				prepaidKnown, err := prepaidKnownTx(ctx, conn, in.AccountID)
				if err != nil {
					return err
				}
				if !prepaidKnown {
					return ErrRoutedNoPrepaidAccount
				}
			}
			bal, err := prepaidBalance(ctx, conn, in.AccountID)
			if err != nil {
				return err
			}
			prepaidBal, prepaidLane = bal, true
			if unlimitedApplied || passApplied {
				// No balance is needed, but an open dispute or clawback
				// still blocks the account.
				if bal.StripeBlocked() {
					return ErrRoutedNoPrepaidAccount
				}
				ka, err = s.storePrepareKeyAdmissionTx(ctx, conn, in.AccountID, in.RequestID, in.KeyID, in.Model, in.Now)
				if err != nil {
					return err
				}
			} else {
				available := bal.Available()
				var cryptoAvail int64
				if isChild {
					// Reseller child keys spend strictly from unspent, unreserved
					// non-Stripe crypto/wire headroom (never Stripe or promo funds),
					// capped by the authoritative attribution headroom.
					remaining, attr, chErr := ensureCryptoHeadroomRowTx(ctx, conn, in.AccountID, 0, 0, true)
					if chErr != nil {
						return chErr
					}
					reservedCrypto, rcErr := reservedCryptoOnlyHoldsTx(ctx, conn, in.AccountID)
					if rcErr != nil {
						return rcErr
					}
					cryptoAvail = max(min(remaining, max(attr.cryptoPaid-attr.alreadyAttribs, 0))-reservedCrypto, 0)
					available = min(bal.USDCAvailable(), cryptoAvail)
				}
				if !in.ClampOutputTokens {
					if available <= 0 {
						// Preserve the two-step ClampOutputTokens fallback into
						// remaining stake allowance for auto-funded stakers with
						// $0 available prepaid balance.
						if !isChild && in.Funding == RoutedFundingAuto && effectiveMaxOutputTokens > 0 {
							granted, spent, held, aErr := allowanceBalanceTx(ctx, conn, in.AccountID, day, in.Now)
							if aErr != nil {
								return aErr
							}
							if granted > 0 && remainingAllowance(granted, spent, held) > 0 {
								return ErrRoutedInsufficientPrepaid
							}
						}
						return ErrRoutedNoPrepaidAccount
					}
					if effectiveBound > available {
						return ErrRoutedInsufficientPrepaid
					}
					cryptoHeadroom, hasStripe, err := unspentCryptoHeadroomTx(ctx, conn, in.AccountID, bal)
					if err != nil {
						return err
					}
					stripeFunded = !isChild && hasStripe && cryptoHeadroom < effectiveBound
					ka, err = s.storePrepareKeyAdmissionTx(ctx, conn, in.AccountID, in.RequestID, in.KeyID, in.Model, in.Now)
					if err != nil {
						return err
					}
					if !isChild {
						promoBound = min(effectiveBound, bal.PromoAvailable())
						if err := upsertPromoHoldTx(ctx, conn, in.AccountID, in.RequestID, "routed", promoBound, false, in.Now); err != nil {
							return err
						}
					}
				} else {
					switchedToAllowance := false
					if !isChild && effectiveBound > available && in.Funding == RoutedFundingAuto && effectiveMaxOutputTokens > 0 {
						granted, spent, held, aErr := allowanceBalanceTx(ctx, conn, in.AccountID, day, in.Now)
						if aErr != nil {
							return aErr
						}
						// No prepaid-side state (key attribution or promo holds) has been written
						// yet, and `rate` still holds the list RateCardEntry prior to any wholesale
						// override. RoutedFundingAllowance skips prepaid key admission identically
						// to main (SPEC-052-R006).
						if remAllow := remainingAllowance(granted, spent, held); granted > 0 && remAllow > 0 {
							allowRate := rate
							if prefillTiers := s.LongContextPrefillTiers(); len(prefillTiers) > 0 && in.MaxPromptTokens > 0 {
								listRate := ApplyLongContextPrefillTier(RateCardEntry{
									PromptCreditsPerMtok:     in.PromptRatePerMtok,
									CompletionCreditsPerMtok: in.CompletionRateMtok,
								}, in.MaxPromptTokens, prefillTiers)
								allowRate = routedBoundRate(listRate, in.PromptCacheWritePPM)
							}
							if clampedOut, clampedBound, ok := clampRoutedOutputTokensForCredits(
								in.MaxPromptTokens,
								effectiveMaxOutputTokens,
								videoBoundCredits,
								allowRate,
								in.GlobalMultiplierPPM,
								remAllow,
							); ok {
								chosenFunding = RoutedFundingAllowance
								effectivePromptRate = in.PromptRatePerMtok
								effectiveCacheRate = effectiveRoutedCacheRate(in.PromptRatePerMtok, in.PromptCacheHitRatePerMtok)
								effectiveCompletionRate = in.CompletionRateMtok
								effectiveMultiplierPPM = in.GlobalMultiplierPPM
								wholesaleApplied = false
								memberDiscountBps = 0
								effectiveMaxOutputTokens = clampedOut
								effectiveBound = clampedBound
								switchedToAllowance = true
								prepaidLane = false
							}
						}
					}
					if !switchedToAllowance {
						if available <= 0 {
							return ErrRoutedInsufficientPrepaid
						}
						ka, err = s.storePrepareKeyAdmissionTx(ctx, conn, in.AccountID, in.RequestID, in.KeyID, in.Model, in.Now)
						if err != nil {
							return err
						}
						capCredits := available
						limitedByKeyBudget := false
						if ka.budget != nil {
							keyRem := *ka.budget - ka.spentBefore
							if keyRem < capCredits {
								capCredits = keyRem
								limitedByKeyBudget = true
							}
						}
						// Fail closed immediately when the key's remaining budget is exhausted
						// (including zero-bound requests) before touching promo holds or inserting
						// a routed hold.
						if limitedByKeyBudget && capCredits <= 0 {
							return errKeyBudgetReached
						}
						if effectiveBound > capCredits {
							if capCredits <= 0 || effectiveMaxOutputTokens <= 0 {
								if limitedByKeyBudget {
									return errKeyBudgetReached
								}
								return ErrRoutedInsufficientPrepaid
							}
							clampedOut, clampedBound, ok := clampRoutedOutputTokensForCredits(
								in.MaxPromptTokens,
								effectiveMaxOutputTokens,
								videoBoundCredits,
								routedBoundRate(RateCardEntry{
									PromptCreditsPerMtok:     boundPromptRate,
									CompletionCreditsPerMtok: effectiveCompletionRate,
								}, in.PromptCacheWritePPM),
								effectiveMultiplierPPM,
								capCredits,
							)
							if !ok {
								if limitedByKeyBudget {
									return errKeyBudgetReached
								}
								return ErrRoutedInsufficientPrepaid
							}
							effectiveMaxOutputTokens = clampedOut
							effectiveBound = clampedBound
						}
						cryptoHeadroom, hasStripe, err := unspentCryptoHeadroomTx(ctx, conn, in.AccountID, bal)
						if err != nil {
							return err
						}
						stripeFunded = !isChild && hasStripe && cryptoHeadroom < effectiveBound
						if !isChild {
							promoBound = min(effectiveBound, bal.PromoAvailable())
							if err := upsertPromoHoldTx(ctx, conn, in.AccountID, in.RequestID, "routed", promoBound, false, in.Now); err != nil {
								return err
							}
						}
					}
				}
			}
		case RoutedFundingAllowance:
			granted, spent, held, err := allowanceBalanceTx(ctx, conn, in.AccountID, day, in.Now)
			if err != nil {
				return err
			}
			remAllow := remainingAllowance(granted, spent, held)
			if granted <= 0 {
				return ErrRoutedAllowanceExhausted
			}
			if effectiveBound > remAllow {
				if !in.ClampOutputTokens || remAllow <= 0 || effectiveMaxOutputTokens <= 0 {
					return ErrRoutedAllowanceExhausted
				}
				clampedOut, clampedBound, ok := clampRoutedOutputTokensForCredits(
					in.MaxPromptTokens,
					effectiveMaxOutputTokens,
					videoBoundCredits,
					routedBoundRate(RateCardEntry{
						PromptCreditsPerMtok:     boundPromptRate,
						CompletionCreditsPerMtok: effectiveCompletionRate,
					}, in.PromptCacheWritePPM),
					effectiveMultiplierPPM,
					remAllow,
				)
				if !ok {
					return ErrRoutedAllowanceExhausted
				}
				effectiveMaxOutputTokens = clampedOut
				effectiveBound = clampedBound
			}
		}

		if err := recordBillingCompatFloorExec(ctx, conn, billingCompatContractRoutedBilling); err != nil {
			return fmt.Errorf("routed billing: compat floor: %w", err)
		}
		createdAt := in.Now.UTC().Format(time.RFC3339Nano)
		wholesaleAppliedInt := 0
		if wholesaleApplied {
			wholesaleAppliedInt = 1
		}
		videoVisualIncludedInt := 1
		if in.VideoPricingMode != "" && !in.VideoVisualIncludedInPrompt {
			videoVisualIncludedInt = 0
		}
		stripeFundedInt := 0
		if stripeFunded {
			stripeFundedInt = 1
		}
		unlimitedAppliedInt := 0
		var unlimitedProvisional int64
		if unlimitedApplied {
			unlimitedAppliedInt = 1
			unlimitedProvisional = max(unlimited.ProvisionalUnits, 0)
		}
		passAppliedInt := 0
		passTier := ""
		if passApplied {
			passAppliedInt = 1
			passTier = passAdmit.Tier
			if err := recordBillingCompatFloorExec(ctx, conn, billingCompatContractPassPlan); err != nil {
				return fmt.Errorf("routed billing: pass compat floor: %w", err)
			}
		}
		paygOverflowInt := 0
		billingMode := ""
		if paygOverflow {
			if unlimitedApplied || passApplied || chosenFunding != RoutedFundingPrepaid || effectiveBound <= 0 {
				// Unreachable: an overflow is a funded prepaid hold.
				return fmt.Errorf("%w: payg overflow must be a funded prepaid hold", ErrRoutedInvalid)
			}
			paygOverflowInt, billingMode = 1, RoutedBillingModePaygOverflow
		}
		cryptoOnlyInt := 0
		isChildInt := 0
		if isChild {
			cryptoOnlyInt = 1
			isChildInt = 1
		}
		if _, err := conn.ExecContext(ctx, `
INSERT INTO routed_holds (
    hold_id, account_id, request_id, model, normalized_model, funding, day,
    max_prompt_tokens, max_output_tokens, bound_credits, promo_bound_credits, stripe_funded,
    prompt_rate_per_mtok, prompt_cache_hit_rate_per_mtok, completion_rate_per_mtok, global_multiplier_ppm,
    wholesale_applied, member_discount_bps, unlimited_applied, unlimited_provisional_units, payg_overflow,
    pass_applied, pass_tier,
    video_pricing_mode, video_max_units, video_unit_rate, video_bound_credits, video_rate_card_sha256, video_visual_included_in_prompt,
    prompt_cache_write_ppm, crypto_only, is_reseller_child, status, created_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'active', ?)`,
			holdID, in.AccountID, in.RequestID, in.Model, in.NormalizedModel, chosenFunding, day,
			in.MaxPromptTokens, effectiveMaxOutputTokens, effectiveBound, promoBound, stripeFundedInt,
			effectivePromptRate, effectiveCacheRate, effectiveCompletionRate, effectiveMultiplierPPM,
			wholesaleAppliedInt, memberDiscountBps, unlimitedAppliedInt, unlimitedProvisional, paygOverflowInt,
			passAppliedInt, passTier,
			in.VideoPricingMode, in.VideoMaxUnits, in.VideoUnitRate, videoBoundCredits, in.VideoRateCardSHA256, videoVisualIncludedInt,
			in.PromptCacheWritePPM, cryptoOnlyInt, isChildInt, createdAt); err != nil {
			return fmt.Errorf("routed billing: insert hold: %w", err)
		}
		// SPEC-052-R006: a no-op unless a prepaid admission prepared a key.
		if err := finishKeyAdmissionTx(ctx, conn, &ka, in.Now); err != nil {
			return err
		}
		alertEnqueued = alertEnqueued || ka.alertEnqueued
		var prepaidAvailableAfter, unlimitedOfflineUnits, unlimitedInputWeightPPM int64
		var passOfflineUnits, passInputWeightPPM, passCachedWeightPPM int64
		var passMaxConcurrentSlots int
		offlineEligible := false
		if unlimitedApplied && s.routedLateAdmitEnabled.Load() && unlimited.Lane == UnlimitedLaneFast &&
			unlimited.OfflineUnits > 0 && !prepaidBal.StripeBlocked() {
			// Unlimited Plan (SPEC-005 §2.1d item 6): a fast-lane admit lets
			// the gateway admit covered requests offline within the
			// allowance left after every open hold's worst case.
			offlineEligible = true
			unlimitedOfflineUnits = unlimited.OfflineUnits
			unlimitedInputWeightPPM = max(unlimitedCfg.FairUseInputWeightPPM, 0)
		} else if passApplied && s.routedLateAdmitEnabled.Load() && !passFallback && !passPaced &&
			passAdmit.OfflineEligible && !prepaidBal.StripeBlocked() {
			// Malibu Pass (offline_admit_version 3): active, un-paced,
			// non-revoked, non-PAYG-fallback admits let the gateway serve
			// covered requests offline within the nearest-cap remainder and
			// max_concurrent_slots.
			offlineEligible = true
			passOfflineUnits = passAdmit.OfflineUnits
			passInputWeightPPM = passAdmit.InputWeightPPM
			passCachedWeightPPM = passAdmit.CachedWeightPPM
			passMaxConcurrentSlots = passAdmit.MaxConcurrentSlots
		} else if !isChild && prepaidLane && chosenFunding == RoutedFundingPrepaid && !paygOverflow && !passApplied && !passFallback {
			// An overflow or Pass fallback hold is never offline-eligible:
			// offline admission must not learn a covered model as a prepaid one.
			prepaidAvailableAfter = max(prepaidBal.USDCAvailable()-max(effectiveBound-promoBound, 0), 0)
			if s.routedLateAdmitEnabled.Load() && routedOfflineEligibleShape(prepaidBal, unlimitedApplied, in.Model) {
				usdcFree, err := routedOfflineUSDCFreeTx(ctx, conn, in.AccountID, prepaidBal)
				if err != nil {
					return err
				}
				// Net of this hold's own USDC reservation (prepaidBal was
				// read before it was written).
				offlineEligible = usdcFree-max(effectiveBound-promoBound, 0) > 0
			}
		}
		out = RoutedHold{
			HoldID:                      holdID,
			AccountID:                   in.AccountID,
			RequestID:                   in.RequestID,
			Model:                       in.Model,
			NormalizedModel:             in.NormalizedModel,
			Funding:                     chosenFunding,
			Day:                         day,
			MaxPromptTokens:             in.MaxPromptTokens,
			MaxOutputTokens:             effectiveMaxOutputTokens,
			BoundCredits:                effectiveBound,
			PromoBoundCredits:           promoBound,
			StripeFunded:                stripeFunded,
			PromptRatePerMtok:           effectivePromptRate,
			PromptCacheHitRatePerMtok:   effectiveCacheRate,
			CompletionRateMtok:          effectiveCompletionRate,
			GlobalMultiplierPPM:         effectiveMultiplierPPM,
			PromptCacheWritePPM:         in.PromptCacheWritePPM,
			WholesaleApplied:            wholesaleApplied,
			MemberDiscountBps:           memberDiscountBps,
			UnlimitedApplied:            unlimitedApplied,
			PassApplied:                 passApplied,
			PassTier:                    passTier,
			PassRPM:                     passAdmit.RPMLimit,
			UnlimitedAgents:             unlimitedAgents,
			UnlimitedLane:               unlimited.Lane,
			UnlimitedDailyResetMs:       unlimited.DailyResetMs,
			UnlimitedDebtPct:            unlimited.DebtPct,
			UnlimitedDebtWarning:        unlimited.DebtWarning,
			BillingMode:                 billingMode,
			VideoPricingMode:            in.VideoPricingMode,
			VideoMaxUnits:               in.VideoMaxUnits,
			VideoUnitRate:               in.VideoUnitRate,
			VideoBoundCredits:           videoBoundCredits,
			VideoRateCardSHA256:         in.VideoRateCardSHA256,
			VideoVisualIncludedInPrompt: in.VideoPricingMode != "" && in.VideoVisualIncludedInPrompt,
			CryptoOnly:                  isChild,
			IsResellerChild:             isChild,
			OfflineEligible:             offlineEligible,
			PrepaidAvailableCredits:     prepaidAvailableAfter,
			KeyRemainingCredits:         ka.remainingAfter(),
			UnlimitedOfflineUnits:       unlimitedOfflineUnits,
			UnlimitedInputWeightPPM:     unlimitedInputWeightPPM,
			PassOfflineUnits:            passOfflineUnits,
			PassInputWeightPPM:          passInputWeightPPM,
			PassCachedWeightPPM:         passCachedWeightPPM,
			PassMaxConcurrentSlots:      passMaxConcurrentSlots,
			Status:                      "active",
			CreatedAt:                   createdAt,
		}
		if unlimitedApplied || paygOverflow {
			out.UnlimitedBusyBehavior = busy.BusyBehavior
		}
		return nil
	})
	if err == nil && alertEnqueued {
		s.notifyKeySpendAlert()
	}
	s.alertOnKeyBudgetReached(ctx, err, in.AccountID, in.KeyID, in.Now)
	if passPaced && (err != nil || !out.PassApplied) {
		s.notePassPacedRefusal(in.AccountID, in.Now)
	}
	if err != nil && overflowCause != nil && isUnlimitedOverflowFundingRefusal(err) {
		// The overflow could not be funded: refuse as the covered request
		// would have been refused (429), never with a billing error.
		err = &UnlimitedBusyError{Cause: overflowCause, BusyBehavior: UnlimitedBusyPaygOverflow, OverflowDeclined: true}
	}
	return out, err
}

// routedOfflineEligibleShape is the part of prepaid offline eligibility
// (SPEC-005 §2.1d item 6) that needs no query: a prepaid-lane admission
// (list or member/wholesale rates, which the admit answer carries and late
// admit applies again) that is not Unlimited Plan or a free-tier SKU, on an
// account that is not Stripe-blocked. Allowance and seller-offer lanes never
// reach here. The account must also have USDC left (routedOfflineUSDCFreeTx
// > 0), so a promo-only or spent-out account is never eligible. Admit applies
// it only while routed_billing.late_admit.enabled is on, net of the hold's
// own USDC.
func routedOfflineEligibleShape(bal PrepaidBalance, unlimitedApplied bool, model string) bool {
	return !unlimitedApplied && !bal.StripeBlocked() && !IsWholesaleFreeSKU(model)
}

// routedOfflineUSDCHeldTx is the USDC part of the account's active offline
// routed holds (bound less promo held), as prepaidBalance counts it in
// HeldCredits.
func routedOfflineUSDCHeldTx(ctx context.Context, q allowanceDB, accountID string) (int64, error) {
	var held int64
	err := q.QueryRowContext(ctx, `
SELECT COALESCE(SUM(MAX(rh.bound_credits - COALESCE(pch.bound_credits, 0), 0)), 0)
  FROM routed_holds rh
  LEFT JOIN promo_credit_holds pch
    ON pch.account_id = rh.account_id
   AND pch.request_id = rh.request_id
   AND pch.source_type = 'routed'
   AND pch.status <> 'charged'
 WHERE rh.account_id = ? AND rh.funding = 'prepaid' AND rh.status = 'active' AND rh.offline = 1`, accountID).Scan(&held)
	if err != nil {
		return 0, fmt.Errorf("routed billing: offline held lookup: %w", err)
	}
	return held, nil
}

// routedOfflineUSDCFreeTx is the account's paid USDC not spent and not held
// by a funded (non-offline) hold: paid - spent - held(non-offline). It may
// be negative (a deficit). Offline holds are left out because they are not
// funded reservations; each records its own overdraft when it closes.
// Stripe blocks do not change it.
func routedOfflineUSDCFreeTx(ctx context.Context, q allowanceDB, accountID string, bal PrepaidBalance) (int64, error) {
	offlineHeld, err := routedOfflineUSDCHeldTx(ctx, q, accountID)
	if err != nil {
		return 0, err
	}
	return bal.PaidCredits - bal.SpentCredits - (bal.HeldCredits - offlineHeld), nil
}

// RoutedLateAdmission is a gateway's replay of a routed request it admitted
// locally while the coordinator was unreachable (SPEC-005 §2.1d item 6).
// Rates and token bounds come from the embedded admission exactly as for
// AdmitRoutedHold (the coordinator's current rate card, resolved by the
// caller); HoldID is the gateway-issued id and is required.
type RoutedLateAdmission struct {
	RoutedHoldAdmission
	// OfflineBoundCredits is the bound the gateway reserved locally.
	OfflineBoundCredits int64
	// OfflineAdmittedAt is the gateway's local admit time; its UTC day is
	// the hold's day.
	OfflineAdmittedAt time.Time
	// CapCredits is routed_billing.late_admit.max_credits: the hold's bound
	// is min(OfflineBoundCredits, CapCredits).
	CapCredits int64
	// OfflineClass is the class the gateway admitted the request under:
	// "" (prepaid), RoutedOfflineClassUnlimited or
	// RoutedOfflineClassFreeAccess. The zero-bound classes are recorded as
	// zero-bound holds of that class, or refused late_admit_not_eligible
	// (sealed without any charge) when the plan or perk no longer covers the
	// request: the gateway counted no credit exposure for them.
	OfflineClass string
}

// Offline late-admit classes (SPEC-005 §2.1d item 6, offline_admit_version 2/3).
const (
	RoutedOfflineClassUnlimited  = "unlimited"
	RoutedOfflineClassFreeAccess = "free_access"
	RoutedOfflineClassPass       = "pass"
)

// RoutedOfflineAdmitVersion is the offline admission protocol the admit
// answer advertises: 2 adds Unlimited, free access, wholesale and
// long-context classes; 3 adds Malibu Pass (offline_class "pass").
const RoutedOfflineAdmitVersion = 3

// RoutedBillingObserver receives routed late-admit and overdraft events
// after their transaction commits (metrics). Methods must not block.
type RoutedBillingObserver interface {
	RoutedLateAdmit(outcome string)
	// RoutedLateAdmitClockSkew counts late admits whose offline_admitted_at
	// fell outside the trusted window, so the hold's day came from the
	// coordinator's clock.
	RoutedLateAdmitClockSkew()
	RoutedOverdraft(credits int64)
}

type routedObserverBox struct{ o RoutedBillingObserver }

// SetRoutedLateAdmitEnabled mirrors routed_billing.late_admit.enabled into
// the store (SPEC-005 §2.1d item 6).
func (s *Store) SetRoutedLateAdmitEnabled(enabled bool) {
	s.routedLateAdmitEnabled.Store(enabled)
}

// SetRoutedBillingObserver installs the routed late-admit/overdraft observer.
func (s *Store) SetRoutedBillingObserver(o RoutedBillingObserver) {
	if o == nil {
		s.routedObserver.Store(nil)
		return
	}
	s.routedObserver.Store(&routedObserverBox{o: o})
}

func (s *Store) routedBillingObserver() RoutedBillingObserver {
	if b := s.routedObserver.Load(); b != nil {
		return b.o
	}
	return nil
}

// Late-admit outcomes reported to RoutedBillingObserver.RoutedLateAdmit.
const (
	RoutedLateAdmitOutcomeAdmitted = "admitted"
	// RoutedLateAdmitOutcomeAdmittedIneligible is an admitted late admit for
	// an account that would not be offline-eligible now (Stripe-blocked, or
	// no USDC left): the request was served, so it is still recorded.
	RoutedLateAdmitOutcomeAdmittedIneligible = "admitted_ineligible"
	RoutedLateAdmitOutcomeReplayed           = "replayed"
	RoutedLateAdmitOutcomeConflict           = "conflict"
	RoutedLateAdmitOutcomeOpenHold           = "open_hold"
	RoutedLateAdmitOutcomeNotEligible        = "not_eligible"
	RoutedLateAdmitOutcomeSettled            = "already_settled"
	RoutedLateAdmitOutcomeNoAccount          = "account_not_found"
	RoutedLateAdmitOutcomeInvalid            = "invalid"
	RoutedLateAdmitOutcomeError              = "error"
)

// isGatewayRoutedHoldID reports the gateway-issued hold id shape: "rh_" and
// 32 lowercase hex characters.
func isGatewayRoutedHoldID(id string) bool {
	if len(id) != 35 || !strings.HasPrefix(id, "rh_") {
		return false
	}
	for i := 3; i < len(id); i++ {
		c := id[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// LateAdmitRoutedHold records, in one BEGIN IMMEDIATE transaction, a routed
// hold the gateway admitted offline (SPEC-005 §2.1d item 6). It is always a
// prepaid-lane hold (list rates, or the member's wholesale rates), bound
// min(OfflineBoundCredits, CapCredits), marked offline, and it skips the
// balance check and every key refusal: the request has already been served.
// A repeat of the same hold_id for the same account and request returns the
// stored hold. Any open hold of the same request under another hold_id fails
// with *RoutedOpenHoldError (checked before anything else, and before any
// write); a request already charged fails with
// ErrRoutedRequestAlreadySettled; a request the account's Unlimited Plan
// covers now fails with ErrRoutedLateAdmitNotEligible.
func (s *Store) LateAdmitRoutedHold(ctx context.Context, in RoutedLateAdmission) (RoutedHold, error) {
	out, outcome, err := s.lateAdmitRoutedHold(ctx, in)
	if err != nil {
		// An outcome set inside the transaction only stands if it
		// committed; a failed commit is an error.
		switch outcome {
		case RoutedLateAdmitOutcomeAdmitted, RoutedLateAdmitOutcomeAdmittedIneligible, RoutedLateAdmitOutcomeReplayed:
			outcome = RoutedLateAdmitOutcomeError
		}
	}
	if obs := s.routedBillingObserver(); obs != nil {
		obs.RoutedLateAdmit(outcome)
		if err == nil && out.offlineClockSkew {
			obs.RoutedLateAdmitClockSkew()
		}
	}
	return out, err
}

func (s *Store) lateAdmitRoutedHold(ctx context.Context, in RoutedLateAdmission) (RoutedHold, string, error) {
	in.AccountID = strings.TrimSpace(in.AccountID)
	in.RequestID = strings.TrimSpace(in.RequestID)
	in.Model = strings.TrimSpace(in.Model)
	in.NormalizedModel = strings.TrimSpace(in.NormalizedModel)
	in.Funding = strings.TrimSpace(in.Funding)
	in.KeyID = strings.TrimSpace(in.KeyID)
	in.HoldID = strings.TrimSpace(in.HoldID)
	in.VideoPricingMode = strings.TrimSpace(in.VideoPricingMode)
	in.VideoRateCardSHA256 = strings.TrimSpace(in.VideoRateCardSHA256)
	invalid := func(msg string) (RoutedHold, string, error) {
		return RoutedHold{}, RoutedLateAdmitOutcomeInvalid, fmt.Errorf("%w: %s", ErrRoutedInvalid, msg)
	}
	// An offline admit never forwards prompt-cache breakpoints (the gateway
	// drops them before an offline admit), so its bound has no cache-write room.
	if in.PromptCacheWritePPM != 0 {
		return invalid("cache_write is not accepted on late admit")
	}
	if in.AccountID == "" || strings.HasPrefix(in.AccountID, "*") || in.RequestID == "" || len(in.RequestID) > 256 || in.Model == "" || in.NormalizedModel == "" ||
		(in.KeyID != "" && !ValidKeyID(in.KeyID)) {
		return invalid("account_id, request_id and model are required")
	}
	if in.ChildKey {
		return RoutedHold{}, RoutedLateAdmitOutcomeInvalid, ErrChildKeyForbidden
	}
	if !isGatewayRoutedHoldID(in.HoldID) {
		return invalid("hold_id must be rh_ and 32 lowercase hex characters")
	}
	in.OfflineClass = strings.TrimSpace(in.OfflineClass)
	zeroBoundClass := false
	switch in.OfflineClass {
	case "":
		if in.FreeAccess {
			return invalid("free_access requires offline_class free_access")
		}
	case RoutedOfflineClassUnlimited:
		if in.FreeAccess || in.VideoPricingMode != "" {
			return invalid("offline_class unlimited is a text request without free_access")
		}
		zeroBoundClass = true
	case RoutedOfflineClassFreeAccess:
		if !in.FreeAccess || in.VideoPricingMode != "" {
			return invalid("offline_class free_access requires free_access and no video input")
		}
		zeroBoundClass = true
	case RoutedOfflineClassPass:
		if in.FreeAccess || in.VideoPricingMode != "" {
			return invalid("offline_class pass is a text request without free_access")
		}
		if in.OfflineBoundCredits != 0 {
			return invalid("offline_class pass requires offline_bound_credits == 0")
		}
		zeroBoundClass = true
	default:
		return invalid("unknown offline_class")
	}
	if zeroBoundClass {
		if in.OfflineBoundCredits < 0 {
			return invalid("offline_bound_credits must not be negative")
		}
	} else if in.OfflineBoundCredits <= 0 {
		return invalid("offline_bound_credits must be positive")
	}
	if in.CapCredits <= 0 {
		return invalid("late admit cap must be positive")
	}
	if in.OfflineAdmittedAt.IsZero() {
		return invalid("offline_admitted_at is required")
	}
	if in.Funding != "" && in.Funding != RoutedFundingAuto && in.Funding != RoutedFundingPrepaid {
		return invalid("late admit is prepaid-only")
	}
	if IsWholesaleFreeSKU(in.Model) {
		return invalid("free-tier SKUs are never admitted offline")
	}
	if in.OfflineClass == "" && s.IsFreeAccessModel(in.Model) {
		return invalid("the free access model is late-admitted only as offline_class free_access")
	}
	if in.MaxPromptTokens < 0 || in.MaxOutputTokens < 0 || in.MaxPromptTokens > maxBillableTokens || in.MaxOutputTokens > maxBillableTokens {
		return invalid("token bounds out of range")
	}
	if in.PromptRatePerMtok <= 0 || in.CompletionRateMtok <= 0 || in.GlobalMultiplierPPM <= 0 {
		return invalid("non-positive rate or multiplier")
	}
	var videoBoundCredits int64
	if in.VideoPricingMode != "" {
		if in.VideoMaxUnits <= 0 || in.VideoUnitRate <= 0 {
			return invalid("video input units and rate must be positive")
		}
		vb, err := ComputeVideoInputCredits(in.VideoPricingMode, in.VideoMaxUnits, in.VideoUnitRate)
		if err != nil || vb <= 0 {
			return invalid("invalid video input bound")
		}
		videoBoundCredits = vb
	} else if in.VideoMaxUnits != 0 || in.VideoUnitRate != 0 || in.VideoRateCardSHA256 != "" {
		return invalid("video input fields require video_pricing_mode")
	}
	if in.MaxPromptTokens <= 0 && in.MaxOutputTokens <= 0 && videoBoundCredits <= 0 {
		return invalid("token bounds must be positive")
	}
	if in.Now.IsZero() {
		in.Now = time.Now().UTC()
	}
	bound := min(in.OfflineBoundCredits, in.CapCredits)
	// The hold's day is the UTC day of the gateway's offline admit, unless
	// that time is outside the trusted window around the coordinator's
	// clock; then it is today. The given time is stored as-is.
	day := allowanceDay(in.OfflineAdmittedAt)
	clockSkew := in.OfflineAdmittedAt.Before(in.Now.Add(-routedLateAdmitClockPast)) || in.OfflineAdmittedAt.After(in.Now.Add(routedLateAdmitClockFuture))
	// servedAt is the trusted time the request was served: the plan or perk
	// coverage of a zero-bound class is judged at it.
	servedAt := in.OfflineAdmittedAt.UTC()
	if clockSkew {
		day = allowanceDay(in.Now)
		servedAt = in.Now.UTC()
	}
	offlineAdmittedAt := in.OfflineAdmittedAt.UTC().Format(time.RFC3339Nano)

	var out RoutedHold
	outcome := RoutedLateAdmitOutcomeError
	var alertEnqueued bool
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if blocked, bErr := resellerUnattributedBlockedTx(ctx, conn, in.AccountID); bErr != nil {
			return bErr
		} else if blocked {
			outcome = RoutedLateAdmitOutcomeInvalid
			return ErrChildKeyForbidden
		}
		if existing, found, err := scanRoutedHoldByID(ctx, conn, in.HoldID); err != nil {
			return err
		} else if found {
			if existing.AccountID != in.AccountID || existing.RequestID != in.RequestID {
				outcome = RoutedLateAdmitOutcomeConflict
				return fmt.Errorf("%w: hold_id belongs to another request", ErrRoutedHoldConflict)
			}
			out, outcome = existing, RoutedLateAdmitOutcomeReplayed
			return nil
		}
		// A charge whose hold routed hold retention deleted answers as its
		// closed hold would: another request's hold_id or another account's
		// request_id is a conflict, otherwise the request is settled.
		for _, lookup := range []struct {
			sql, arg string
			byHold   bool
		}{{routedChargeOwnerByHoldIDSQL, in.HoldID, true}, {routedChargeOwnerByRequestIDSQL, in.RequestID, false}} {
			charged, found, err := routedChargeOwnerTx(ctx, conn, lookup.sql, lookup.arg)
			if err != nil {
				return err
			}
			if !found {
				continue
			}
			if charged.AccountID != in.AccountID || (lookup.byHold && charged.RequestID != in.RequestID) {
				outcome = RoutedLateAdmitOutcomeConflict
				if lookup.byHold {
					return fmt.Errorf("%w: hold_id belongs to another request", ErrRoutedHoldConflict)
				}
				return fmt.Errorf("%w: request_id belongs to another account", ErrRoutedHoldConflict)
			}
			outcome = RoutedLateAdmitOutcomeSettled
			return ErrRoutedRequestAlreadySettled
		}
		if other, found, err := scanRoutedHoldByRequestID(ctx, conn, in.RequestID); err != nil {
			return err
		} else if found {
			if other.AccountID != in.AccountID {
				outcome = RoutedLateAdmitOutcomeConflict
				return fmt.Errorf("%w: request_id belongs to another account", ErrRoutedHoldConflict)
			}
			if other.Status != "active" {
				outcome = RoutedLateAdmitOutcomeSettled
				return ErrRoutedRequestAlreadySettled
			}
			// Any open hold of the request, before any re-check or write:
			// the gateway seals its offline record without closing that hold
			// (SPEC-005 v0.6.58); the hold's owner closes it, or the reaper at
			// its bound (an online hold was balance-checked).
			outcome = RoutedLateAdmitOutcomeOpenHold
			return &RoutedOpenHoldError{HoldID: other.HoldID}
		}
		var mediaTaken int
		if err := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM media_holds WHERE request_id = ?)`, in.RequestID).Scan(&mediaTaken); err != nil {
			return fmt.Errorf("routed billing: request_id lookup: %w", err)
		}
		if mediaTaken == 1 {
			outcome = RoutedLateAdmitOutcomeConflict
			return fmt.Errorf("%w: request_id belongs to a media job", ErrRoutedHoldConflict)
		}
		// Card-only Pass subscribers may have no prepaid balance, promo row,
		// or linked wallet (AdmitRoutedHold skips prepaidKnownTx for Pass);
		// passCoversAtTx verifies their active Pass subscription directly.
		if in.OfflineClass == RoutedOfflineClassPass {
			var zerr error
			out, outcome, alertEnqueued, zerr = s.lateAdmitZeroBoundTx(ctx, conn, in, day, servedAt, offlineAdmittedAt, clockSkew)
			return zerr
		}
		known, err := prepaidKnownTx(ctx, conn, in.AccountID)
		if err != nil {
			return err
		}
		if !known {
			outcome = RoutedLateAdmitOutcomeNoAccount
			return ErrRoutedAccountNotFound
		}
		if zeroBoundClass {
			var zerr error
			out, outcome, alertEnqueued, zerr = s.lateAdmitZeroBoundTx(ctx, conn, in, day, servedAt, offlineAdmittedAt, clockSkew)
			return zerr
		}
		// Re-check, now, what admit would have decided: a request the
		// account's Unlimited Plan covers is free under the plan (busy slots
		// or slow-lane pacing included), and a wholesale member pays its
		// wholesale rates.
		if in.VideoPricingMode == "" {
			unlimited, uerr := admitUnlimitedCheckTx(ctx, conn, s.unlimitedPlanConfig(), in.AccountID, in.Model, in.NormalizedModel, in.MaxPromptTokens, in.MaxOutputTokens, in.Now)
			var paceErr *UnlimitedPaceError
			switch {
			case errors.Is(uerr, ErrUnlimitedSlotsBusy), errors.As(uerr, &paceErr):
				outcome = RoutedLateAdmitOutcomeNotEligible
				return ErrRoutedLateAdmitNotEligible
			case uerr != nil:
				return uerr
			case unlimited.Applied:
				outcome = RoutedLateAdmitOutcomeNotEligible
				return ErrRoutedLateAdmitNotEligible
			}
			passAdmit, perr := admitPassCheckTx(ctx, conn, s.PassPlanConfig(), in.AccountID, in.Model, in.NormalizedModel, in.MaxPromptTokens, in.MaxOutputTokens, in.Now)
			var passCapErr *PassCapError
			var passPaceErr *PassPaceError
			switch {
			case errors.Is(perr, ErrPassSlotsBusy), errors.Is(perr, ErrPassPeriodCapReached), errors.As(perr, &passCapErr), errors.As(perr, &passPaceErr):
				outcome = RoutedLateAdmitOutcomeNotEligible
				return ErrRoutedLateAdmitNotEligible
			case perr != nil:
				return perr
			case passAdmit.Applied, passAdmit.PaygFallback:
				outcome = RoutedLateAdmitOutcomeNotEligible
				return ErrRoutedLateAdmitNotEligible
			}
		}
		promptRate, cacheRate := in.PromptRatePerMtok, effectiveRoutedCacheRate(in.PromptRatePerMtok, in.PromptCacheHitRatePerMtok)
		completionRate, multiplierPPM := in.CompletionRateMtok, in.GlobalMultiplierPPM
		wholesaleApplied := false
		var memberDiscountBps int64
		if mp, ok, err := s.memberPricingTx(ctx, conn, in.AccountID, in.NormalizedModel, in.Now); err != nil {
			return err
		} else if ok {
			baseRate := RateCardEntry{PromptCreditsPerMtok: promptRate, CompletionCreditsPerMtok: completionRate}
			baseRate.SetPromptCacheHitCreditsPerMtok(cacheRate)
			if chosenRate, chosenMult, applied, discountOnlyBps := applyMemberPricing(baseRate, multiplierPPM, mp); applied {
				// The bound stays min(offline bound, cap): wholesale rates
				// are lower, so close charges within it.
				promptRate = chosenRate.PromptCreditsPerMtok
				cacheRate = chosenRate.EffectivePromptCacheHitCreditsPerMtok()
				completionRate = chosenRate.CompletionCreditsPerMtok
				multiplierPPM = chosenMult
				wholesaleApplied = true
				memberDiscountBps = discountOnlyBps
			}
		}
		bal, err := prepaidBalance(ctx, conn, in.AccountID)
		if err != nil {
			return err
		}
		usdcFree, err := routedOfflineUSDCFreeTx(ctx, conn, in.AccountID, bal)
		if err != nil {
			return err
		}
		// Key attribution without any refusal: the request was already
		// served, so its cost counts toward its key even past the key's
		// budget or allowlist (an attribution clash keeps the earlier key).
		ka, err := s.storePrepareKeyAdmissionNoRefuseTx(ctx, conn, in.AccountID, in.RequestID, in.KeyID, in.Model, in.Now)
		if err != nil {
			return err
		}
		cryptoHeadroom, hasStripe, err := unspentCryptoHeadroomTx(ctx, conn, in.AccountID, bal)
		if err != nil {
			return err
		}
		stripeFunded := hasStripe && cryptoHeadroom < bound
		// Promo credits are spent before USDC, as for any prepaid hold.
		promoBound := min(bound, bal.PromoAvailable())
		if err := upsertPromoHoldTx(ctx, conn, in.AccountID, in.RequestID, "routed", promoBound, true, in.Now); err != nil {
			return err
		}
		// Contract 14: a contract-13 binary would close an offline hold as
		// an ordinary prepaid hold.
		if err := recordBillingCompatFloorExec(ctx, conn, billingCompatContractRoutedOffline); err != nil {
			return fmt.Errorf("routed billing: compat floor: %w", err)
		}
		createdAt := in.Now.UTC().Format(time.RFC3339Nano)
		videoVisualIncludedInt := 1
		if in.VideoPricingMode != "" && !in.VideoVisualIncludedInPrompt {
			videoVisualIncludedInt = 0
		}
		stripeFundedInt := 0
		if stripeFunded {
			stripeFundedInt = 1
		}
		wholesaleAppliedInt := 0
		if wholesaleApplied {
			wholesaleAppliedInt = 1
		}
		// created_at is the coordinator's insert time, so the stale-hold
		// reaper gives an offline hold the same 3 hours as any other hold
		// to receive its close.
		if _, err := conn.ExecContext(ctx, `
INSERT INTO routed_holds (
    hold_id, account_id, request_id, model, normalized_model, funding, day,
    max_prompt_tokens, max_output_tokens, bound_credits, promo_bound_credits, stripe_funded,
    prompt_rate_per_mtok, prompt_cache_hit_rate_per_mtok, completion_rate_per_mtok, global_multiplier_ppm,
    wholesale_applied, member_discount_bps, unlimited_applied,
    video_pricing_mode, video_max_units, video_unit_rate, video_bound_credits, video_rate_card_sha256, video_visual_included_in_prompt,
    offline, offline_admitted_at, status, created_at
) VALUES (?, ?, ?, ?, ?, 'prepaid', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?, ?, ?, ?, ?, 1, ?, 'active', ?)`,
			in.HoldID, in.AccountID, in.RequestID, in.Model, in.NormalizedModel, day,
			in.MaxPromptTokens, in.MaxOutputTokens, bound, promoBound, stripeFundedInt,
			promptRate, cacheRate, completionRate, multiplierPPM,
			wholesaleAppliedInt, memberDiscountBps,
			in.VideoPricingMode, in.VideoMaxUnits, in.VideoUnitRate, videoBoundCredits, in.VideoRateCardSHA256, videoVisualIncludedInt,
			offlineAdmittedAt, createdAt); err != nil {
			return fmt.Errorf("routed billing: insert offline hold: %w", err)
		}
		if ka.keyID != "" {
			// Count the hold toward the key without refusing past budget.
			_, enqueued, err := syncRequestKeyTx(ctx, conn, in.AccountID, in.RequestID, in.Now)
			if err != nil {
				return err
			}
			alertEnqueued = enqueued
		}
		out = RoutedHold{
			HoldID:                      in.HoldID,
			AccountID:                   in.AccountID,
			RequestID:                   in.RequestID,
			Model:                       in.Model,
			NormalizedModel:             in.NormalizedModel,
			Funding:                     RoutedFundingPrepaid,
			Day:                         day,
			MaxPromptTokens:             in.MaxPromptTokens,
			MaxOutputTokens:             in.MaxOutputTokens,
			BoundCredits:                bound,
			PromoBoundCredits:           promoBound,
			StripeFunded:                stripeFunded,
			PromptRatePerMtok:           promptRate,
			PromptCacheHitRatePerMtok:   cacheRate,
			CompletionRateMtok:          completionRate,
			GlobalMultiplierPPM:         multiplierPPM,
			WholesaleApplied:            wholesaleApplied,
			MemberDiscountBps:           memberDiscountBps,
			VideoPricingMode:            in.VideoPricingMode,
			VideoMaxUnits:               in.VideoMaxUnits,
			VideoUnitRate:               in.VideoUnitRate,
			VideoBoundCredits:           videoBoundCredits,
			VideoRateCardSHA256:         in.VideoRateCardSHA256,
			VideoVisualIncludedInPrompt: in.VideoPricingMode != "" && in.VideoVisualIncludedInPrompt,
			Offline:                     true,
			OfflineAdmittedAt:           offlineAdmittedAt,
			offlineClockSkew:            clockSkew,
			Status:                      "active",
			CreatedAt:                   createdAt,
		}
		outcome = RoutedLateAdmitOutcomeAdmitted
		if bal.StripeBlocked() || usdcFree <= 0 {
			outcome = RoutedLateAdmitOutcomeAdmittedIneligible
		}
		return nil
	})
	if err != nil {
		return RoutedHold{}, outcome, err
	}
	if alertEnqueued {
		s.notifyKeySpendAlert()
	}
	return out, outcome, nil
}

// isPrepaidObservedDisconnectReason reports whether a UseBound close reason is
// eligible for observed-estimate settlement on prepaid holds.
func isPrepaidObservedDisconnectReason(settleReason string) bool {
	switch strings.ToLower(strings.TrimSpace(settleReason)) {
	case "client_disconnect_without_usage", "client_disconnect_after_dispatch":
		return true
	default:
		return false
	}
}

// CloseRoutedHold closes an active routed hold and records an append-only
// routed_billing_charges row in one BEGIN IMMEDIATE transaction. Repeated close
// calls for the same hold_id return the persisted charge idempotently.
func (s *Store) CloseRoutedHold(ctx context.Context, in RoutedCloseInput) (RoutedCharge, error) {
	in.HoldID = strings.TrimSpace(in.HoldID)
	in.SettleReason = strings.TrimSpace(in.SettleReason)
	if in.HoldID == "" {
		return RoutedCharge{}, ErrRoutedInvalid
	}
	if in.SettleReason == "" {
		in.SettleReason = "completed"
	}
	if in.Now.IsZero() {
		in.Now = time.Now().UTC()
	}

	var out RoutedCharge
	var alertEnqueued bool
	var newOverdraft int64
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		// The charge first: a repeated close returns it even after routed
		// hold retention deleted the closed hold (SPEC-005 §2.1d).
		if existing, hasCharge, err := scanRoutedChargeByHoldID(ctx, conn, in.HoldID); err != nil {
			return err
		} else if hasCharge {
			out = existing
			return nil
		}
		hold, found, err := scanRoutedHoldByID(ctx, conn, in.HoldID)
		if err != nil {
			return err
		}
		if !found {
			return ErrRoutedHoldNotFound
		}
		if hold.Status != "active" {
			return fmt.Errorf("%w: hold %q is %q without charge", ErrRoutedHoldConflict, in.HoldID, hold.Status)
		}
		// Who is paid comes from the seller recorded on the hold, never
		// from the close alone (SPEC-005 Appendix H.3). A free access hold
		// pays no seller: its seller fields are dropped below.
		var sellerBinding string
		if !hold.FreeAccessApplied {
			var err error
			if sellerBinding, err = checkRoutedCloseSellerTx(ctx, conn, hold.HoldID, in); err != nil {
				return err
			}
		}

		promptTok := in.PromptTokens
		cachedTok := in.CachedPromptTokens
		writeTok := in.CacheWritePromptTokens
		compTok := in.CompletionTokens
		effectiveCacheRate := effectiveRoutedCacheRate(hold.PromptRatePerMtok, hold.PromptCacheHitRatePerMtok)
		closePromptRate := hold.PromptRatePerMtok
		closeCacheRate := effectiveCacheRate
		var (
			grossCredits   int64
			videoUnits     int64
			videoCredits   int64
			visualDeducted int64
			closeWriteRate int64
		)
		if hold.VideoPricingMode == "" && in.VideoInput != nil {
			return fmt.Errorf("%w: video_input supplied for non-video hold", ErrRoutedInvalid)
		}
		if in.VideoInput != nil && (in.VideoInput.DurationSeconds < 0 || in.VideoInput.Frames < 0 || in.VideoInput.VisualTokens < 0) {
			return fmt.Errorf("%w: negative video_input dimension", ErrRoutedInvalid)
		}
		if in.UseBound {
			obsPrompt, obsComp := promptTok, compTok
			clampedPrompt := min(max(obsPrompt, 0), max(hold.MaxPromptTokens, 0))
			clampedComp := min(max(obsComp, 0), max(hold.MaxOutputTokens, 0))
			validObserved := obsPrompt >= 0 && obsComp >= 0 &&
				(clampedPrompt > 0 || (hold.MaxPromptTokens <= 0 && clampedComp > 0))
			if hold.UnlimitedApplied || hold.PassApplied {
				promptTok, cachedTok, compTok = unlimitedUseBoundTokensForClose(in.SettleReason, obsPrompt, obsComp, hold.MaxPromptTokens, hold.MaxOutputTokens, in.UseBoundObserved)
				writeTok = 0
				videoUnits = hold.VideoMaxUnits
				videoCredits = hold.VideoBoundCredits
				grossCredits = hold.BoundCredits
			} else if hold.Funding == RoutedFundingPrepaid && !hold.FreeAccessApplied && isUpstreamFaultSettleReason(in.SettleReason) {
				// Canonical upstream-fault UseBound closes return an error to
				// the buyer and settle at zero tokens/video/credits, matching
				// Unlimited Plan handling (SPEC-005 §2.1d item 3 / Appendix I.15).
				promptTok = 0
				cachedTok = 0
				compTok = 0
				writeTok = 0
				videoUnits = 0
				videoCredits = 0
				visualDeducted = 0
				grossCredits = 0
			} else if hold.Funding == RoutedFundingPrepaid && !hold.FreeAccessApplied && in.UseBoundObserved && isPrepaidObservedDisconnectReason(in.SettleReason) && validObserved {
				promptTok = clampedPrompt
				cachedTok = 0
				compTok = clampedComp
				writeTok = 0
				videoUnits = hold.VideoMaxUnits
				videoCredits = hold.VideoBoundCredits
				visualDeducted = 0
				closeRate := RateCardEntry{
					PromptCreditsPerMtok:     closePromptRate,
					CompletionCreditsPerMtok: hold.CompletionRateMtok,
				}
				closeRate.SetPromptCacheHitCreditsPerMtok(closeCacheRate)
				if promptTok > 0 {
					if prefillTiers := s.LongContextPrefillTiers(); len(prefillTiers) > 0 {
						closeRate = ApplyLongContextPrefillTier(closeRate, promptTok, prefillTiers)
						closePromptRate = closeRate.PromptCreditsPerMtok
						closeCacheRate = closeRate.EffectivePromptCacheHitCreditsPerMtok()
					}
				}
				closeWriteRate = 0
				if hold.PromptCacheWritePPM > globalMultiplierDenom && promptTok > 0 {
					closeWriteRate = RoutedCacheWriteRate(closePromptRate, hold.PromptCacheWritePPM)
					writeTok = promptTok
				}
				computedText, err := ComputeRoutedCreditsWithCacheWrite(promptTok, 0, writeTok, compTok, closeRate, closeWriteRate, hold.GlobalMultiplierPPM)
				if err != nil {
					return err
				}
				total, ok := checkedAdd(computedText, videoCredits)
				if !ok || total > hold.BoundCredits {
					grossCredits = hold.BoundCredits
				} else {
					grossCredits = total
				}
			} else {
				promptTok = hold.MaxPromptTokens
				cachedTok = 0
				compTok = hold.MaxOutputTokens
				writeTok = 0
				videoUnits = hold.VideoMaxUnits
				videoCredits = hold.VideoBoundCredits
				grossCredits = hold.BoundCredits
			}
		} else {
			if promptTok < 0 {
				promptTok = 0
			} else if promptTok > hold.MaxPromptTokens {
				promptTok = hold.MaxPromptTokens
			}
			if cachedTok < 0 {
				cachedTok = 0
			} else if cachedTok > promptTok {
				cachedTok = promptTok
			}
			if compTok < 0 {
				compTok = 0
			} else if compTok > hold.MaxOutputTokens {
				compTok = hold.MaxOutputTokens
			}
			if hold.VideoPricingMode != "" {
				rawUnits := videoInputUnitsForMode(hold.VideoPricingMode, in.VideoInput)
				if rawUnits == 0 && ((in.VideoInput != nil && in.VideoInput.HasAny()) || promptTok > 0 || compTok > 0) {
					// When a request was served (or closed with an estimated
					// dimension such as duration_seconds on a per_frame model)
					// and the direct billing unit was not reported at close,
					// settle against the frozen admitted unit estimate rather
					// than billing zero video credits.
					rawUnits = hold.VideoMaxUnits
				}
				if rawUnits < 0 {
					rawUnits = 0
				} else if rawUnits > hold.VideoMaxUnits {
					rawUnits = hold.VideoMaxUnits
				}
				videoUnits = rawUnits
				vc, err := ComputeVideoInputCredits(hold.VideoPricingMode, videoUnits, hold.VideoUnitRate)
				if err != nil {
					return fmt.Errorf("%w: %v", ErrRoutedInvalid, err)
				}
				if vc > hold.VideoBoundCredits {
					vc = hold.VideoBoundCredits
				}
				videoCredits = vc

				// Always honor the frozen per-model hold contract for prompt
				// visual-token deduction; close-time callers cannot override it.
				includedInPrompt := hold.VideoVisualIncludedInPrompt
				var reportedVisual int64
				if in.VideoInput != nil {
					reportedVisual = in.VideoInput.VisualTokens
				}
				promptTok, cachedTok, visualDeducted = DeductVisualTokensFromPrompt(promptTok, cachedTok, reportedVisual, includedInPrompt)
			}
			// Cache-write tokens are part of the prompt and disjoint from
			// the cached ones.
			writeTok = min(max(writeTok, 0), promptTok-cachedTok)
			closeRate := RateCardEntry{
				PromptCreditsPerMtok:     closePromptRate,
				CompletionCreditsPerMtok: hold.CompletionRateMtok,
			}
			closeRate.SetPromptCacheHitCreditsPerMtok(closeCacheRate)
			if !hold.UnlimitedApplied && !hold.PassApplied && promptTok > 0 {
				if prefillTiers := s.LongContextPrefillTiers(); len(prefillTiers) > 0 {
					closeRate = ApplyLongContextPrefillTier(closeRate, promptTok, prefillTiers)
					closePromptRate = closeRate.PromptCreditsPerMtok
					closeCacheRate = closeRate.EffectivePromptCacheHitCreditsPerMtok()
				}
			}
			// The hold's cache-write multiple applies to the prompt rate
			// in force (wholesale or long-context tier included); without
			// one, cache writes price as plain prompt tokens.
			closeWriteRate = RoutedCacheWriteRate(closePromptRate, hold.PromptCacheWritePPM)
			computedText, err := ComputeRoutedCreditsWithCacheWrite(promptTok, cachedTok, writeTok, compTok, closeRate, closeWriteRate, hold.GlobalMultiplierPPM)
			if err != nil {
				return err
			}
			total, ok := checkedAdd(computedText, videoCredits)
			if !ok || total > hold.BoundCredits {
				grossCredits = hold.BoundCredits
			} else {
				grossCredits = total
			}
		}

		chargedAt := in.Now.UTC().Format(time.RFC3339Nano)
		// An offline hold skipped the balance check at late admit, so its
		// charge may exceed what the account had. Measure, before charging,
		// the paid USDC left after settled spend and funded (non-offline)
		// holds (SPEC-005 §2.1d item 6).
		var offlineUSDCAvailable int64
		if hold.Offline && hold.Funding == RoutedFundingPrepaid {
			bal, err := prepaidBalance(ctx, conn, hold.AccountID)
			if err != nil {
				return err
			}
			free, err := routedOfflineUSDCFreeTx(ctx, conn, hold.AccountID, bal)
			if err != nil {
				return err
			}
			offlineUSDCAvailable = max(free, 0)
		}
		wholesaleAppliedInt := 0
		if hold.WholesaleApplied {
			wholesaleAppliedInt = 1
		}
		unlimitedAppliedInt := 0
		if hold.UnlimitedApplied {
			// The zero bound already caps grossCredits at 0; keep it explicit.
			grossCredits = 0
			unlimitedAppliedInt = 1
		}
		passAppliedInt := 0
		if hold.PassApplied {
			grossCredits = 0
			passAppliedInt = 1
			in.SupplierOfferID, in.SellerAccountID, in.SellerPayoutAddress, in.SellerEarnedCredits = "", "", "", 0
		}
		if hold.FreeAccessApplied {
			// Free access: never charged, never a seller's earnings. A close
			// that served no tokens gives the daily free request back.
			grossCredits = 0
			in.SupplierOfferID, in.SellerAccountID, in.SellerPayoutAddress, in.SellerEarnedCredits = "", "", "", 0
			if promptTok <= 0 && cachedTok <= 0 && compTok <= 0 {
				if err := freeAccessReleaseTx(ctx, conn, hold); err != nil {
					return err
				}
			}
		}
		freeAccessAppliedInt := 0
		if hold.FreeAccessApplied {
			freeAccessAppliedInt = 1
		}
		// The cache-write rate is recorded only with the tokens it priced.
		storedWriteRate := closeWriteRate
		if writeTok <= 0 {
			writeTok, storedWriteRate = 0, 0
		}
		res, err := conn.ExecContext(ctx, `
INSERT INTO routed_billing_charges (
    hold_id, request_id, account_id, model, normalized_model, funding, day,
    prompt_tokens, completion_tokens, cached_prompt_tokens,
    prompt_rate_per_mtok, prompt_cache_hit_rate_per_mtok, completion_rate_per_mtok, global_multiplier_ppm,
    wholesale_applied, unlimited_applied, pass_applied, free_access_applied,
    video_pricing_mode, video_billed_units, video_unit_rate, video_credits, video_visual_tokens_deducted,
    cache_write_prompt_tokens, prompt_cache_write_rate_per_mtok,
    provider_share_bps, gross_credits, provider_credits, operator_credits,
    settle_reason, charged_at, member_discount_bps
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, 0, ?, ?, ?, ?)`,
			hold.HoldID, hold.RequestID, hold.AccountID, hold.Model, hold.NormalizedModel, hold.Funding, hold.Day,
			promptTok, compTok, cachedTok,
			closePromptRate, closeCacheRate, hold.CompletionRateMtok, hold.GlobalMultiplierPPM,
			wholesaleAppliedInt, unlimitedAppliedInt, passAppliedInt, freeAccessAppliedInt,
			hold.VideoPricingMode, videoUnits, hold.VideoUnitRate, videoCredits, visualDeducted,
			writeTok, storedWriteRate,
			grossCredits, grossCredits, in.SettleReason, chargedAt, hold.MemberDiscountBps)
		if err != nil {
			return fmt.Errorf("routed billing: insert charge: %w", err)
		}
		chargeID, err := res.LastInsertId()
		if err != nil {
			return fmt.Errorf("routed billing: charge id: %w", err)
		}
		if _, err := conn.ExecContext(ctx, `UPDATE routed_holds SET status = 'closed', closed_at = ? WHERE hold_id = ?`, chargedAt, hold.HoldID); err != nil {
			return fmt.Errorf("routed billing: close hold: %w", err)
		}
		if hold.UnlimitedApplied {
			admittedAt := routedHoldUsageAt(hold, in.Now)
			// Runs inside CloseRoutedHold's BEGIN IMMEDIATE tx, shared with ReapStaleRoutedHolds.
			if err := recordUnlimitedUsageWithOptionsTx(ctx, conn, s.unlimitedPlanConfig(), hold.AccountID, admittedAt, in.Now, promptTok, cachedTok, compTok, !in.UseBound); err != nil {
				return err
			}
		}
		if hold.PassApplied {
			// Always bucket usage at admittedAt (never closedAt) so long
			// streams cannot shift usage across rolling windows.
			admittedAt := routedHoldUsageAt(hold, in.Now)
			if err := recordPassUsageTx(ctx, conn, s.PassPlanConfig(), hold.AccountID, hold.PassTier, admittedAt, promptTok, cachedTok, compTok); err != nil {
				return err
			}
		}
		supplierOfferID := strings.TrimSpace(in.SupplierOfferID)
		sellerAccountID := strings.TrimSpace(in.SellerAccountID)
		sellerPayoutAddr := ""
		if rawAddr := strings.TrimSpace(in.SellerPayoutAddress); rawAddr != "" {
			if canonicalAddr, eipErr := eip55.ParseAndCanonicalize(rawAddr); eipErr == nil && !strings.EqualFold(canonicalAddr, zeroEVMAddress) {
				sellerPayoutAddr = canonicalAddr
			}
		}
		sellerEarnedCredits := in.SellerEarnedCredits
		if sellerEarnedCredits < 0 {
			sellerEarnedCredits = 0
		}
		var usdcCharge int64
		var eligibleUSDC, cardUSDC int64
		var overdraftCredits int64
		if hold.Funding == RoutedFundingPrepaid {
			var promoCharge, promoID int64
			var promoPreexisted bool
			promoCharge, usdcCharge, promoID, promoPreexisted, err = settlePromoHoldWithIDTx(ctx, conn, hold.AccountID, hold.RequestID, "routed", grossCredits, in.Now)
			if err != nil {
				return err
			}
			if promoCharge > 0 {
				if err := applyRoutedChargePromoRollupTx(ctx, conn, chargedAt, hold.AccountID, hold.NormalizedModel, hold.Model, hold.Funding, unlimitedAppliedInt, promoID, promoPreexisted, grossCredits, promoCharge); err != nil {
					return err
				}
			}
			if hold.Offline {
				// The increase in the account's USDC deficit this charge
				// causes: deficit = max(0, spent + funded held - paid), so
				// overdraft = max(usdc_charge - available, 0). Other offline
				// holds are not counted; each records its own on close.
				overdraftCredits = max(usdcCharge-offlineUSDCAvailable, 0)
				if overdraftCredits > 0 {
					if _, err := conn.ExecContext(ctx, `
INSERT INTO routed_overdrafts (hold_id, account_id, request_id, overdraft_credits, available_before_credits, gross_credits, cap_credits, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
						hold.HoldID, hold.AccountID, hold.RequestID, overdraftCredits, offlineUSDCAvailable+promoCharge, grossCredits, hold.BoundCredits, chargedAt); err != nil {
						return fmt.Errorf("routed billing: insert overdraft: %w", err)
					}
				}
			}
			_, enqueued, err := syncRequestKeyTx(ctx, conn, hold.AccountID, hold.RequestID, in.Now)
			if err != nil {
				return err
			}
			alertEnqueued = alertEnqueued || enqueued
			// Consume up to usdcCharge from the persisted unspent crypto headroom pool
			// once per settled USDC charge so Stripe spend before a later crypto deposit
			// never drains the future crypto pool.
			if usdcCharge > 0 {
				var cryptoUSDC int64
				cryptoUSDC, eligibleUSDC, err = debitCryptoHeadroomSplitTx(ctx, conn, hold.AccountID, usdcCharge)
				if err != nil {
					return err
				}
				cardUSDC = usdcCharge - cryptoUSDC
			}
			// An offline charge pays no affiliate commission and no seller
			// share: part of it may be unfunded overdraft (SPEC-005 §2.1d
			// item 6).
			if hold.Offline {
				eligibleUSDC, cardUSDC = 0, 0
			}
			// Never pay affiliate commission on offline holds or on top of seller-served
			// payouts so total treasury outflow stays bounded below 100% of collected
			// USDC. Legacy flat wholesale rates still skip affiliate commission; pure
			// member-tier percentage discounts remain eligible with a post-discount margin cap.
			if eligibleUSDC+cardUSDC > 0 && !hold.Offline && !hold.IsResellerChild && supplierOfferID == "" && (!hold.WholesaleApplied || hold.MemberDiscountBps > 0) {
				refID := fmt.Sprintf("routed:%d:%s", chargeID, hold.RequestID)
				if err := s.accrueAffiliateCommissionEligibleTx(ctx, conn, hold.AccountID, "routed", refID, hold.Model, hold.NormalizedModel, eligibleUSDC, cardUSDC, grossCredits, 0, hold.MemberDiscountBps, in.Now); err != nil {
					return err
				}
			}
		}
		if supplierOfferID != "" && sellerEarnedCredits > 0 {
			if sellerAccountID == "" || sellerPayoutAddr == "" {
				// Fail closed: require both seller account ID and non-zero canonical EVM payout address.
				sellerEarnedCredits = 0
			} else {
				selfDealing, sdErr := isSelfDealingSupplierTx(ctx, conn, hold.AccountID, sellerAccountID, sellerPayoutAddr)
				if sdErr != nil {
					return sdErr
				}
				if selfDealing {
					sellerEarnedCredits = 0
				}
			}
		}
		// Authoritative Coordinator settlement boundary: the caller supplies only its
		// provisional per-offer quote SellerEarnedCredits over the GatewayServiceToken
		// S2S interface. Coordinator treats that input strictly as an upper hint and
		// enforces ledger-level conservation invariants inside this transaction: seller
		// payouts require settled non-Stripe crypto USDC charges (never
		// promo/allowance/Stripe), block cross-namespace self-dealing across linked
		// buyer wallets, and are strictly clamped to <= 95% (maxSellerShareBps) of
		// crypto-eligible buyer USDC. payout_address is used here solely for
		// H4 self-dealing detection and audit logging; downstream Coordinator
		// seller payouts key off seller_account_id's Coordinator-bound wallet.
		// Downstream Coordinator seller-ledger accrual and
		// callers MUST consume only the clamped SellerEarnedCredits returned here.
		if supplierOfferID == "" || hold.Funding != RoutedFundingPrepaid || eligibleUSDC <= 0 {
			sellerEarnedCredits = 0
		} else {
			maxSellerCredits := mulDivInt64(eligibleUSDC, maxSellerShareBps, 10_000)
			if sellerEarnedCredits > maxSellerCredits {
				sellerEarnedCredits = maxSellerCredits
			}
		}
		if supplierOfferID != "" {
			if _, err := conn.ExecContext(ctx, `
INSERT INTO routed_charge_suppliers (
	charge_id, hold_id, request_id, supplier_offer_id, seller_account_id, payout_address, seller_earned_credits, usdc_charge_credits, eligible_usdc_credits, created_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				chargeID, hold.HoldID, hold.RequestID, supplierOfferID, sellerAccountID, sellerPayoutAddr, sellerEarnedCredits, usdcCharge, eligibleUSDC, chargedAt); err != nil {
				return fmt.Errorf("routed billing: insert charge supplier attribution: %w", err)
			}
			// cryptoAttributionTx reads this running total (SPEC-005 §2.1d item 2).
			if err := addSupplierAttributedTx(ctx, conn, hold.AccountID, chargeID, eligibleUSDC); err != nil {
				return err
			}
			// Preconditions above enforce RoutedFundingPrepaid + irreversible crypto headroom + non-self-dealing.
			if sellerAccountID != "" && sellerEarnedCredits > 0 {
				if err := accrueSellerEarningTx(ctx, conn, chargeID, hold.HoldID, supplierOfferID, hold.RequestID, sellerAccountID, sellerEarnedCredits, in.Now); err != nil {
					return err
				}
			}
		}
		out = RoutedCharge{
			ChargeID:                    chargeID,
			HoldID:                      hold.HoldID,
			RequestID:                   hold.RequestID,
			AccountID:                   hold.AccountID,
			Model:                       hold.Model,
			NormalizedModel:             hold.NormalizedModel,
			Funding:                     hold.Funding,
			Day:                         hold.Day,
			PromptTokens:                promptTok,
			CompletionTokens:            compTok,
			CachedPromptTokens:          cachedTok,
			PromptRatePerMtok:           closePromptRate,
			PromptCacheHitRatePerMtok:   closeCacheRate,
			CompletionRateMtok:          hold.CompletionRateMtok,
			GlobalMultiplierPPM:         hold.GlobalMultiplierPPM,
			CacheWritePromptTokens:      writeTok,
			PromptCacheWriteRatePerMtok: storedWriteRate,
			WholesaleApplied:            hold.WholesaleApplied,
			UnlimitedApplied:            hold.UnlimitedApplied,
			PassApplied:                 hold.PassApplied,
			FreeAccessApplied:           hold.FreeAccessApplied,
			VideoPricingMode:            hold.VideoPricingMode,
			VideoBilledUnits:            videoUnits,
			VideoUnitRate:               hold.VideoUnitRate,
			VideoCredits:                videoCredits,
			VideoVisualTokensDeducted:   visualDeducted,
			ProviderShareBps:            0,
			GrossCredits:                grossCredits,
			USDCChargeCredits:           usdcCharge,
			ProviderCredits:             0,
			OperatorCredits:             grossCredits,
			SupplierOfferID:             supplierOfferID,
			SellerEarnedCredits:         sellerEarnedCredits,
			OverdraftCredits:            overdraftCredits,
			SettleReason:                in.SettleReason,
			ChargedAt:                   chargedAt,
			SellerBinding:               sellerBinding,
		}
		newOverdraft = overdraftCredits
		return nil
	})
	if err == nil && alertEnqueued {
		s.notifyKeySpendAlert()
	}
	if err == nil && newOverdraft > 0 {
		if obs := s.routedBillingObserver(); obs != nil {
			obs.RoutedOverdraft(newOverdraft)
		}
	}
	return out, err
}

// Stale-hold reads seek the partial index idx_routed_holds_active_created
// (active holds only, by created_at), so the reaper reads only active holds
// past the cutoff in created_at order instead of scanning every hold the
// table has ever recorded. All statements must keep the literal
// status = 'active' predicate for the planner to use the partial index.
const (
	countStaleRoutedHoldsSQL         = `SELECT COUNT(*) FROM routed_holds WHERE status = 'active' AND created_at < ?`
	listStaleRoutedHoldsSQL          = `SELECT hold_id FROM routed_holds WHERE status = 'active' AND created_at < ? ORDER BY created_at ASC LIMIT ?`
	listStaleUnlimitedRoutedHoldsSQL = `SELECT hold_id FROM routed_holds WHERE status = 'active' AND (unlimited_applied = 1 OR pass_applied = 1) AND offline = 0 AND created_at < ? ORDER BY created_at ASC LIMIT ?`
)

// CountStaleRoutedHolds returns the number of active routed holds older than olderThan.
func (s *Store) CountStaleRoutedHolds(ctx context.Context, olderThan time.Duration, now time.Time) (int, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	cutoff := now.UTC().Add(-olderThan).Format(time.RFC3339Nano)
	var count int
	if err := s.db.QueryRowContext(ctx, countStaleRoutedHoldsSQL, cutoff).Scan(&count); err != nil {
		return 0, fmt.Errorf("routed billing: count stale holds: %w", err)
	}
	return count, nil
}

// ReapStaleRoutedHolds closes up to limit active routed holds older than
// olderThan at their bound credits so abandoned requests never strand funds.
func (s *Store) ReapStaleRoutedHolds(ctx context.Context, olderThan time.Duration, limit int, now time.Time) (int, error) {
	return s.reapStaleRoutedHoldsQuery(ctx, listStaleRoutedHoldsSQL, olderThan, limit, now)
}

// ReapStaleUnlimitedRoutedHolds closes up to limit active non-offline
// Unlimited routed holds older than olderThan at their bound credits so
// orphaned holds from interrupted gateways cannot pin accounts at the daily
// fast/slow boundary for hours. Offline holds and paid/prepaid holds stay on
// ReapStaleRoutedHolds's longer safety window.
func (s *Store) ReapStaleUnlimitedRoutedHolds(ctx context.Context, olderThan time.Duration, limit int, now time.Time) (int, error) {
	return s.reapStaleRoutedHoldsQuery(ctx, listStaleUnlimitedRoutedHoldsSQL, olderThan, limit, now)
}

func (s *Store) reapStaleRoutedHoldsQuery(ctx context.Context, query string, olderThan time.Duration, limit int, now time.Time) (int, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if limit <= 0 {
		limit = 100
	}
	cutoff := now.UTC().Add(-olderThan).Format(time.RFC3339Nano)
	rows, err := s.db.QueryContext(ctx, query, cutoff, limit)
	if err != nil {
		return 0, fmt.Errorf("routed billing: list stale holds: %w", err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return 0, fmt.Errorf("routed billing: scan stale hold: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, fmt.Errorf("routed billing: stale hold rows: %w", err)
	}
	_ = rows.Close()

	closed := 0
	for _, id := range ids {
		if ctx.Err() != nil {
			return closed, ctx.Err()
		}
		_, closeErr := s.CloseRoutedHold(ctx, RoutedCloseInput{
			HoldID:       id,
			UseBound:     true,
			SettleReason: "stale_hold_reaped",
			Now:          now,
		})
		if closeErr != nil {
			if errors.Is(closeErr, ErrRoutedHoldNotFound) || errors.Is(closeErr, ErrRoutedHoldConflict) {
				continue
			}
			return closed, closeErr
		}
		closed++
	}
	return closed, nil
}

// LookupRoutedHold fetches a routed hold snapshot by hold_id.
func (s *Store) LookupRoutedHold(ctx context.Context, holdID string) (RoutedHold, bool, error) {
	holdID = strings.TrimSpace(holdID)
	if holdID == "" {
		return RoutedHold{}, false, nil
	}
	return scanRoutedHoldByID(ctx, s.db, holdID)
}

// LookupRoutedBillingCharge fetches a closed routed charge by buyer request_id.
func (s *Store) LookupRoutedBillingCharge(ctx context.Context, requestID string) (RoutedCharge, bool, error) {
	requestID = strings.TrimSpace(requestID)
	if requestID == "" {
		return RoutedCharge{}, false, nil
	}
	return scanRoutedChargeByRequestID(ctx, s.db, requestID)
}

func (s *Store) lookupRoutedBuyerReceipt(ctx context.Context, accountID, requestID string, operator bool) (BuyerReceiptView, int, error) {
	charge, found, err := s.LookupRoutedBillingCharge(ctx, requestID)
	if err != nil {
		return BuyerReceiptView{}, 0, err
	}
	if !found {
		return BuyerReceiptView{}, http.StatusNotFound, nil
	}
	if !operator && charge.AccountID != accountID {
		return BuyerReceiptView{}, http.StatusForbidden, nil
	}
	return BuyerReceiptView{
		SchemaVersion:             buyerReceiptViewSchema,
		RequestID:                 requestID,
		Surface:                   "metadata",
		Receipt:                   "none",
		PendingQuarantinedVisible: true,
		Attempts: []BuyerReceiptAttemptView{
			{
				AttemptN:          0,
				SettlementOutcome: "gateway_metered",
				ReceiptResult:     "none",
				SettlementSource:  "gateway_metered",
				Closed:            true,
				TerminalState:     charge.SettleReason,
				ModelID:           charge.Model,
			},
		},
	}, http.StatusOK, nil
}

func scanRoutedHoldByID(ctx context.Context, q allowanceDB, holdID string) (RoutedHold, bool, error) {
	return scanRoutedHoldWhere(ctx, q, `hold_id = ?`, holdID)
}

func scanRoutedHoldByRequestID(ctx context.Context, q allowanceDB, requestID string) (RoutedHold, bool, error) {
	return scanRoutedHoldWhere(ctx, q, `request_id = ?`, requestID)
}

func scanRoutedHoldWhere(ctx context.Context, q allowanceDB, clause, arg string) (RoutedHold, bool, error) {
	var h RoutedHold
	var stripeFundedInt int
	var wholesaleAppliedInt int
	var unlimitedAppliedInt int
	var passAppliedInt int
	var videoVisualIncludedInt int
	var offlineInt int
	var freeAccessInt int
	var freeAccessModelCountedInt int
	var cryptoOnlyInt int
	var isChildInt int
	var closed sql.NullString
	err := q.QueryRowContext(ctx, `
SELECT hold_id, account_id, request_id, model, normalized_model, funding, day,
       max_prompt_tokens, max_output_tokens, bound_credits, promo_bound_credits, stripe_funded,
       prompt_rate_per_mtok, prompt_cache_hit_rate_per_mtok, completion_rate_per_mtok, global_multiplier_ppm,
       wholesale_applied, member_discount_bps, unlimited_applied, pass_applied, pass_tier,
       video_pricing_mode, video_max_units, video_unit_rate, video_bound_credits, video_rate_card_sha256, video_visual_included_in_prompt,
       status, created_at, closed_at, offline, offline_admitted_at, free_access_applied, free_access_tier, free_access_model_counted, prompt_cache_write_ppm,
       crypto_only, is_reseller_child
  FROM routed_holds
 WHERE `+clause, arg).Scan(
		&h.HoldID, &h.AccountID, &h.RequestID, &h.Model, &h.NormalizedModel, &h.Funding, &h.Day,
		&h.MaxPromptTokens, &h.MaxOutputTokens, &h.BoundCredits, &h.PromoBoundCredits, &stripeFundedInt,
		&h.PromptRatePerMtok, &h.PromptCacheHitRatePerMtok, &h.CompletionRateMtok, &h.GlobalMultiplierPPM,
		&wholesaleAppliedInt, &h.MemberDiscountBps, &unlimitedAppliedInt, &passAppliedInt, &h.PassTier,
		&h.VideoPricingMode, &h.VideoMaxUnits, &h.VideoUnitRate, &h.VideoBoundCredits, &h.VideoRateCardSHA256, &videoVisualIncludedInt,
		&h.Status, &h.CreatedAt, &closed, &offlineInt, &h.OfflineAdmittedAt, &freeAccessInt, &h.FreeAccessTier, &freeAccessModelCountedInt, &h.PromptCacheWritePPM,
		&cryptoOnlyInt, &isChildInt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return RoutedHold{}, false, nil
	}
	if err != nil {
		return RoutedHold{}, false, fmt.Errorf("routed billing: scan hold: %w", err)
	}
	h.StripeFunded = stripeFundedInt == 1
	h.WholesaleApplied = wholesaleAppliedInt == 1
	h.UnlimitedApplied = unlimitedAppliedInt == 1
	h.PassApplied = passAppliedInt == 1
	h.VideoVisualIncludedInPrompt = h.VideoPricingMode != "" && videoVisualIncludedInt == 1
	h.ClosedAt = closed.String
	h.Offline = offlineInt == 1
	h.FreeAccessApplied = freeAccessInt == 1
	h.freeAccessModelCounted = freeAccessModelCountedInt == 1
	h.CryptoOnly = cryptoOnlyInt == 1
	h.IsResellerChild = isChildInt == 1
	return h, true, nil
}

func scanRoutedChargeByHoldID(ctx context.Context, q allowanceDB, holdID string) (RoutedCharge, bool, error) {
	return scanRoutedChargeWhere(ctx, q, `c.hold_id = ?`, holdID)
}

func scanRoutedChargeByRequestID(ctx context.Context, q allowanceDB, requestID string) (RoutedCharge, bool, error) {
	return scanRoutedChargeWhere(ctx, q, `c.request_id = ?`, requestID)
}

// Routed hold retention deletes closed holds whose charge exists
// (routed_retention.go), so every request_id or hold_id admission guard that
// reads routed_holds also reads routed_billing_charges, where both ids are
// UNIQUE: an id is taken while its hold or its charge exists.
const (
	routedChargeOwnerByHoldIDSQL    = `SELECT hold_id, account_id, request_id FROM routed_billing_charges WHERE hold_id = ?`
	routedChargeOwnerByRequestIDSQL = `SELECT hold_id, account_id, request_id FROM routed_billing_charges WHERE request_id = ?`
)

// routedChargeOwner names the hold, account and request of a routed charge.
type routedChargeOwner struct {
	HoldID, AccountID, RequestID string
}

// routedChargeOwnerTx runs one of the routedChargeOwnerBy* lookups.
func routedChargeOwnerTx(ctx context.Context, q allowanceDB, query, arg string) (routedChargeOwner, bool, error) {
	var o routedChargeOwner
	err := q.QueryRowContext(ctx, query, arg).Scan(&o.HoldID, &o.AccountID, &o.RequestID)
	if errors.Is(err, sql.ErrNoRows) {
		return routedChargeOwner{}, false, nil
	}
	if err != nil {
		return routedChargeOwner{}, false, fmt.Errorf("routed billing: charge id lookup: %w", err)
	}
	return o, true, nil
}

// routedAdmitIDsFreeTx is the admission guard of an online routed admit
// (plain and free access): ErrRoutedHoldConflict when requestID, or
// customHoldID when set, already names a routed hold or charge.
func routedAdmitIDsFreeTx(ctx context.Context, q allowanceDB, requestID, customHoldID string) error {
	if _, found, err := scanRoutedHoldByRequestID(ctx, q, requestID); err != nil {
		return err
	} else if found {
		return fmt.Errorf("%w: request_id already admitted", ErrRoutedHoldConflict)
	}
	if _, found, err := routedChargeOwnerTx(ctx, q, routedChargeOwnerByRequestIDSQL, requestID); err != nil {
		return err
	} else if found {
		return fmt.Errorf("%w: request_id already admitted", ErrRoutedHoldConflict)
	}
	if customHoldID == "" {
		return nil
	}
	if _, found, err := scanRoutedHoldByID(ctx, q, customHoldID); err != nil {
		return err
	} else if found {
		return fmt.Errorf("%w: hold_id already admitted", ErrRoutedHoldConflict)
	}
	if _, found, err := routedChargeOwnerTx(ctx, q, routedChargeOwnerByHoldIDSQL, customHoldID); err != nil {
		return err
	} else if found {
		return fmt.Errorf("%w: hold_id already admitted", ErrRoutedHoldConflict)
	}
	return nil
}

func scanRoutedChargeWhere(ctx context.Context, q allowanceDB, clause, arg string) (RoutedCharge, bool, error) {
	var c RoutedCharge
	var wholesaleAppliedInt int
	var unlimitedAppliedInt int
	var passAppliedInt int
	var freeAccessAppliedInt int
	err := q.QueryRowContext(ctx, `
SELECT c.charge_id, c.hold_id, c.request_id, c.account_id, c.model, c.normalized_model, c.funding, c.day,
       c.prompt_tokens, c.completion_tokens, c.cached_prompt_tokens,
       c.prompt_rate_per_mtok, c.prompt_cache_hit_rate_per_mtok, c.completion_rate_per_mtok, c.global_multiplier_ppm,
       c.wholesale_applied, c.unlimited_applied, c.pass_applied, c.free_access_applied,
       c.video_pricing_mode, c.video_billed_units, c.video_unit_rate, c.video_credits, c.video_visual_tokens_deducted,
       c.cache_write_prompt_tokens, c.prompt_cache_write_rate_per_mtok,
       c.provider_share_bps, c.gross_credits,
       CASE WHEN c.funding = 'prepaid' THEN COALESCE(
           s.usdc_charge_credits,
           (SELECT SUM(pcc.usdc_credits)
              FROM promo_credit_charges pcc
             WHERE pcc.account_id = c.account_id
               AND pcc.request_id = c.request_id
               AND pcc.source_type = 'routed'),
           c.gross_credits
       ) ELSE 0 END,
       c.provider_credits, c.operator_credits,
       COALESCE(s.supplier_offer_id, ''), COALESCE(s.seller_earned_credits, 0),
       COALESCE(o.overdraft_credits, 0),
       c.settle_reason, c.charged_at
  FROM routed_billing_charges c
  LEFT JOIN routed_charge_suppliers s ON s.charge_id = c.charge_id
  LEFT JOIN routed_overdrafts o ON o.hold_id = c.hold_id
 WHERE `+clause, arg).Scan(
		&c.ChargeID, &c.HoldID, &c.RequestID, &c.AccountID, &c.Model, &c.NormalizedModel, &c.Funding, &c.Day,
		&c.PromptTokens, &c.CompletionTokens, &c.CachedPromptTokens,
		&c.PromptRatePerMtok, &c.PromptCacheHitRatePerMtok, &c.CompletionRateMtok, &c.GlobalMultiplierPPM,
		&wholesaleAppliedInt, &unlimitedAppliedInt, &passAppliedInt, &freeAccessAppliedInt,
		&c.VideoPricingMode, &c.VideoBilledUnits, &c.VideoUnitRate, &c.VideoCredits, &c.VideoVisualTokensDeducted,
		&c.CacheWritePromptTokens, &c.PromptCacheWriteRatePerMtok,
		&c.ProviderShareBps, &c.GrossCredits, &c.USDCChargeCredits, &c.ProviderCredits, &c.OperatorCredits,
		&c.SupplierOfferID, &c.SellerEarnedCredits,
		&c.OverdraftCredits,
		&c.SettleReason, &c.ChargedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return RoutedCharge{}, false, nil
	}
	if err != nil {
		return RoutedCharge{}, false, fmt.Errorf("routed billing: scan charge: %w", err)
	}
	c.WholesaleApplied = wholesaleAppliedInt == 1
	c.UnlimitedApplied = unlimitedAppliedInt == 1
	c.PassApplied = passAppliedInt == 1
	c.FreeAccessApplied = freeAccessAppliedInt == 1
	return c, true, nil
}

func cryptoHeadroomQueryTx(ctx context.Context, conn *sql.Conn, accountID string) (hasStripe bool, bal PrepaidBalance, cryptoPaid int64, alreadyConsumed int64, err error) {
	var hasStripeInt int
	if err = conn.QueryRowContext(ctx, `
SELECT EXISTS(SELECT 1 FROM prepaid_stripe_payments WHERE account_id = ?)`, accountID).Scan(&hasStripeInt); err != nil {
		return false, PrepaidBalance{}, 0, 0, fmt.Errorf("billing: lookup stripe deposits: %w", err)
	}
	hasStripe = hasStripeInt == 1
	bal, err = prepaidBalance(ctx, conn, accountID)
	if err != nil {
		return hasStripe, PrepaidBalance{}, 0, 0, fmt.Errorf("billing: lookup prepaid balance for crypto headroom: %w", err)
	}
	attr, err := cryptoAttributionTx(ctx, conn, accountID)
	if err != nil {
		return hasStripe, PrepaidBalance{}, 0, 0, err
	}
	return hasStripe, bal, attr.cryptoPaid, attr.alreadyAttribs, nil
}

// cryptoAttributionTx sums credited non-Stripe deposits and spend already
// attributed to affiliates or suppliers for accountID.
func cryptoAttributionTx(ctx context.Context, conn *sql.Conn, accountID string) (cryptoAttribution, error) {
	var cryptoPaid, alreadyCommissioned, alreadySupplierSpend int64
	// One primary-key read of the trigger-kept totals (SPEC-005 §2.1d item 2):
	// credited non-Stripe deposits, non-void affiliate paid spend, and
	// supplier-eligible USDC of the account's routed charges.
	if err := conn.QueryRowContext(ctx, `
SELECT COALESCE((SELECT crypto_paid_credits FROM prepaid_ledger_totals WHERE account_id = ?1), 0),
       COALESCE((SELECT affiliate_attributed_credits FROM prepaid_ledger_totals WHERE account_id = ?1), 0),
       COALESCE((SELECT supplier_attributed_credits FROM prepaid_ledger_totals WHERE account_id = ?1), 0)`,
		accountID).Scan(&cryptoPaid, &alreadyCommissioned, &alreadySupplierSpend); err != nil {
		return cryptoAttribution{}, fmt.Errorf("billing: lookup crypto eligible spend: %w", err)
	}
	return cryptoAttribution{cryptoPaid: cryptoPaid, alreadyAttribs: alreadyCommissioned + alreadySupplierSpend}, nil
}

// unspentCryptoHeadroomTx computes remaining unspent crypto USDC deposit headroom
// at admit time so accounts with older Stripe deposits (even after spending Stripe
// before a fresh crypto deposit) can still route on fresh crypto.
//
// bal is the caller's prepaidBalance read earlier in the same transaction,
// with no balance write in between, so it is not read a second time.
func unspentCryptoHeadroomTx(ctx context.Context, conn *sql.Conn, accountID string, bal PrepaidBalance) (int64, bool, error) {
	var hasStripeInt int
	if err := conn.QueryRowContext(ctx, `
SELECT EXISTS(SELECT 1 FROM prepaid_stripe_payments WHERE account_id = ?)`, accountID).Scan(&hasStripeInt); err != nil {
		return 0, false, fmt.Errorf("billing: lookup stripe deposits: %w", err)
	}
	if hasStripeInt == 0 {
		return 0, false, nil
	}
	headroom, err := readCryptoHeadroomTx(ctx, conn, accountID, bal)
	return headroom, true, err
}

// readCryptoHeadroomTx is the unspent crypto headroom net of active holds. It
// writes nothing: an unseeded pool is computed, not stored.
func readCryptoHeadroomTx(ctx context.Context, conn *sql.Conn, accountID string, bal PrepaidBalance) (int64, error) {
	attr, err := cryptoAttributionTx(ctx, conn, accountID)
	if err != nil {
		return 0, err
	}
	var remaining int64
	err = conn.QueryRowContext(ctx, `SELECT remaining_credits FROM prepaid_crypto_headroom WHERE account_id = ?`, accountID).Scan(&remaining)
	if errors.Is(err, sql.ErrNoRows) {
		remaining = cryptoHeadroomSeed(attr.cryptoPaid, bal.SpentCredits, attr.alreadyAttribs, 0, 0)
	} else if err != nil {
		return 0, fmt.Errorf("billing: lookup persisted crypto headroom: %w", err)
	}
	attribCap := max(attr.cryptoPaid-attr.alreadyAttribs, 0)
	return max(min(remaining, attribCap)-bal.HeldCredits, 0), nil
}

// isSelfDealingSupplierTx prevents cross-namespace buyer/seller self-dealing across
// matching accounts, shared GitHub identities, shared wallets (including provider
// payout wallets and deposit intents), and accounts owning sellerPayoutAddress.
func isSelfDealingSupplierTx(ctx context.Context, conn *sql.Conn, buyerAccountID, sellerAccountID, sellerPayoutAddress string) (bool, error) {
	buyer := strings.TrimSpace(buyerAccountID)
	seller := strings.TrimSpace(sellerAccountID)
	addr := strings.ToLower(strings.TrimSpace(sellerPayoutAddress))
	if seller == "" || addr == "" {
		return true, nil
	}
	if strings.EqualFold(buyer, seller) {
		return true, nil
	}
	if reason, err := checkSelfReferralTx(ctx, conn, seller, buyer); err != nil {
		return false, err
	} else if reason != "" {
		return true, nil
	}
	buyerVerified, err := accountVerifiedWalletsTx(ctx, conn, buyer)
	if err != nil {
		return false, err
	}
	buyerBaseHD, err := accountBaseHDPayersTx(ctx, conn, buyer)
	if err != nil {
		return false, err
	}
	if buyerVerified[addr] || buyerBaseHD[addr] {
		return true, nil
	}
	var directOrAddrMatch int
	if err := conn.QueryRowContext(ctx, `
WITH sw(a) AS (
    SELECT ?2
    UNION SELECT lower(payout_address) FROM seller_payout_wallets WHERE seller_account_id = ?3
    UNION SELECT payout_address_lower FROM seller_payout_wallet_history WHERE seller_account_id = ?3
)
SELECT EXISTS(
    SELECT 1 FROM account_wallet_links WHERE account_id = ?1 AND (lower(wallet_key) IN sw OR lower(wallet_address) IN sw)
    UNION ALL SELECT 1 FROM account_payout_wallets WHERE account_id = ?1 AND lower(wallet_address) IN sw
    UNION ALL SELECT 1 FROM seller_payout_wallets WHERE seller_account_id = ?1 AND lower(payout_address) IN sw
    UNION ALL SELECT 1 FROM seller_payout_wallet_history WHERE seller_account_id = ?1 AND payout_address_lower IN sw
    UNION ALL SELECT 1 FROM prepaid_payments WHERE account_id = ?1 AND lower(payer) IN sw
    UNION ALL SELECT 1 FROM prepaid_deposit_intents WHERE account_id = ?1 AND lower(sender_address) IN sw
)`, buyer, addr, seller).Scan(&directOrAddrMatch); err != nil {
		return false, fmt.Errorf("billing: check supplier self-dealing wallet: %w", err)
	}
	if directOrAddrMatch == 1 {
		return true, nil
	}
	rows, err := conn.QueryContext(ctx, `
SELECT DISTINCT account_id FROM account_wallet_links WHERE lower(wallet_key) = ?1 OR lower(wallet_address) = ?1
UNION
SELECT DISTINCT account_id FROM account_payout_wallets WHERE lower(wallet_address) = ?1
UNION
SELECT DISTINCT seller_account_id AS account_id FROM seller_payout_wallets WHERE lower(payout_address) = ?1
UNION
SELECT DISTINCT seller_account_id AS account_id FROM seller_payout_wallet_history WHERE payout_address_lower = ?1
UNION
SELECT DISTINCT account_id FROM prepaid_payments WHERE lower(payer) = ?1
UNION
SELECT DISTINCT account_id FROM prepaid_deposit_intents WHERE lower(sender_address) = ?1`, addr)
	if err != nil {
		return false, fmt.Errorf("billing: lookup seller address owners: %w", err)
	}
	var owners []string
	for rows.Next() {
		var acct string
		if err := rows.Scan(&acct); err != nil {
			_ = rows.Close()
			return false, err
		}
		if strings.TrimSpace(acct) != "" {
			owners = append(owners, acct)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return false, err
	}
	_ = rows.Close()
	for _, owner := range owners {
		if strings.EqualFold(owner, buyer) {
			return true, nil
		}
		if reason, err := checkSelfReferralTx(ctx, conn, owner, buyer); err != nil {
			return false, err
		} else if reason != "" {
			return true, nil
		}
	}
	return false, nil
}
