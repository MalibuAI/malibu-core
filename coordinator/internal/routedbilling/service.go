package routedbilling

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/auth"
	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/rs/zerolog"
)

const (
	// Prefix is the internal coordinator route prefix for Phase A routed billing.
	Prefix = "/internal/routed-billing/"

	maxRequestBodyBytes = 64 << 10
)

type Store interface {
	AdmitRoutedHold(ctx context.Context, in billing.RoutedHoldAdmission) (billing.RoutedHold, error)
	CloseRoutedHold(ctx context.Context, in billing.RoutedCloseInput) (billing.RoutedCharge, error)
}

// LateAdmitStore is implemented by *billing.Store (SPEC-005 §2.1d item 6).
type LateAdmitStore interface {
	LateAdmitRoutedHold(ctx context.Context, in billing.RoutedLateAdmission) (billing.RoutedHold, error)
}

// longContextTierReader is implemented by *billing.Store: the offline
// snapshot carries the coordinator's long-context prefill tiers so the
// gateway prices an offline bound as admit does.
type longContextTierReader interface {
	LongContextPrefillTiers() []config.LongContextPrefillTier
}

type videoInputRateCardReader interface {
	VideoInputRateCard() config.VideoInputRateCard
}

type freeAccessModelReader interface {
	LookupFreeAccessModel(model string) (config.FreeAccessModelConfig, bool)
}

type Config struct {
	GatewayServiceToken string
	// SellerLedgerCredentials are the gateway credentials the seller-ledger
	// routes accept (config.GatewayPayoutRouteTokens). Unset means
	// GatewayServiceToken, as before.
	SellerLedgerCredentials auth.GatewayRouteCredentials
	RewardsConfig           func() config.RewardsConfig
	PublicModelIDsOverlay   func() map[string]string
	SellerTransferVerifier  billing.BaseTransferVerifier
	SellerTreasuryAddress   string
	SellerPayoutLimits      billing.SellerPayoutLimits
	// LateAdmit is routed_billing.late_admit (SPEC-005 §2.1d item 6).
	LateAdmit config.RoutedLateAdmitConfig
	// RequireSellerBinding is routed_billing.require_seller_binding: a close
	// that names a seller on a hold with no recorded seller is refused.
	RequireSellerBinding bool
	// OnSellerBinding, when set, counts each hold-seller record and each
	// close that names a seller, by outcome ("recorded", "matched",
	// "legacy_unbound", "mismatch").
	OnSellerBinding func(outcome string)
	// OnUnlimitedPaced, when set, counts each Unlimited paced refusal by
	// closed-vocabulary internal reason.
	OnUnlimitedPaced func(reason string)
	Logger           zerolog.Logger
}

// Seller binding outcomes counted through Config.OnSellerBinding.
const (
	SellerBindingRecorded = "recorded"
	SellerBindingMismatch = "mismatch"
)

func (s *Service) countSellerBinding(outcome string) {
	if outcome != "" && s.cfg.OnSellerBinding != nil {
		s.cfg.OnSellerBinding(outcome)
	}
}

// cutLogValue cuts a logged id at 256 bytes: a close does not bound them.
func cutLogValue(v string) string {
	if len(v) > 256 {
		return v[:256]
	}
	return v
}

// logSellerMismatch records a refused seller: the hold, what differed and
// both sides. Seller and offer ids are not secrets; no credential is logged.
func (s *Service) logSellerMismatch(err error, route string) {
	var me *billing.RoutedSellerMismatchError
	if !errors.As(err, &me) {
		return
	}
	c := cutLogValue
	s.cfg.Logger.Warn().
		Str("event", "routed_seller_mismatch").
		Str("route", route).
		Str("hold_id", c(me.HoldID)).
		Str("reason", me.Reason).
		Str("bound_offer_id", c(me.Bound.SupplierOfferID)).
		Str("bound_seller_account_id", c(me.Bound.SellerAccountID)).
		Str("bound_payout_address", c(me.Bound.PayoutAddress)).
		Str("requested_offer_id", c(me.Requested.SupplierOfferID)).
		Str("requested_seller_account_id", c(me.Requested.SellerAccountID)).
		Str("requested_payout_address", c(me.Requested.PayoutAddress)).
		Msg("routed hold seller refused: it does not match the seller recorded on the hold")
}

const (
	maxPacedBufferKeys         = 4096
	pacedHourMs          int64 = 3_600_000
	pacedLongThresholdMs int64 = 210_000
)

type pacedBucketKey struct {
	accountID    string
	hourBucketMs int64
}

type Service struct {
	cfg   Config
	store Store
	now   func() time.Time

	pacedMu      sync.Mutex
	pacedBuf     map[pacedBucketKey]*billing.UnlimitedPacedBatchEntry
	pacedDropped int64
}

func New(cfg Config, store Store) *Service {
	return &Service{
		cfg:   cfg,
		store: store,
		now:   func() time.Time { return time.Now().UTC() },
	}
}

func pacedHourBucketMs(tsMs int64) int64 {
	if tsMs >= 0 {
		return (tsMs / pacedHourMs) * pacedHourMs
	}
	return ((tsMs - pacedHourMs + 1) / pacedHourMs) * pacedHourMs
}

func (s *Service) enqueuePacedRefusal(accountID string, retryAfterMs int64, now time.Time) {
	if accountID == "" {
		return
	}
	if retryAfterMs < 0 {
		retryAfterMs = 0
	}
	nowMs := now.UTC().UnixMilli()
	key := pacedBucketKey{accountID: accountID, hourBucketMs: pacedHourBucketMs(nowMs)}
	var longWait int64
	if retryAfterMs > pacedLongThresholdMs {
		longWait = 1
	}
	s.pacedMu.Lock()
	defer s.pacedMu.Unlock()
	if s.pacedBuf == nil {
		s.pacedBuf = make(map[pacedBucketKey]*billing.UnlimitedPacedBatchEntry)
	}
	entry, exists := s.pacedBuf[key]
	if !exists {
		if len(s.pacedBuf) >= maxPacedBufferKeys {
			s.pacedDropped++
			return
		}
		s.pacedBuf[key] = &billing.UnlimitedPacedBatchEntry{
			AccountID:       accountID,
			HourBucketMs:    key.hourBucketMs,
			PacedCount:      1,
			LongWaitCount:   longWait,
			MaxRetryAfterMs: retryAfterMs,
			LastPacedAtMs:   nowMs,
		}
		return
	}
	entry.PacedCount++
	entry.LongWaitCount += longWait
	if retryAfterMs > entry.MaxRetryAfterMs {
		entry.MaxRetryAfterMs = retryAfterMs
	}
	if nowMs > entry.LastPacedAtMs {
		entry.LastPacedAtMs = nowMs
	}
}

// FlushPacedRefusals swaps the in-memory paced refusal buffer and persists it
// in a single batch transaction if the store implements unlimitedPacedFlusher.
// On a transient flush error, entries are re-merged into the buffer (bounded by
// maxPacedBufferKeys) so the next tick retries them.
func (s *Service) FlushPacedRefusals(ctx context.Context) error {
	s.pacedMu.Lock()
	buf := s.pacedBuf
	dropped := s.pacedDropped
	s.pacedBuf = nil
	s.pacedDropped = 0
	s.pacedMu.Unlock()
	if dropped > 0 {
		s.cfg.Logger.Warn().Int64("dropped_keys", dropped).Msg("unlimited paced refusal buffer saturated; dropped new bucket keys")
	}
	if len(buf) == 0 || s.store == nil {
		return nil
	}
	flusher, ok := s.store.(unlimitedPacedFlusher)
	if !ok {
		s.cfg.Logger.Warn().Int("buckets", len(buf)).Msg("unlimited paced refusal store does not implement FlushUnlimitedPacedRefusals; telemetry dropped")
		return nil
	}
	const flushChunkSize = 256
	entries := make([]billing.UnlimitedPacedBatchEntry, 0, len(buf))
	keys := make([]pacedBucketKey, 0, len(buf))
	var totalRefusals int64
	for k, e := range buf {
		keys = append(keys, k)
		entries = append(entries, *e)
		totalRefusals += e.PacedCount
	}
	now := time.Now().UTC()
	if s.now != nil {
		now = s.now()
	}
	var firstErr error
	var failed map[pacedBucketKey]*billing.UnlimitedPacedBatchEntry
	for start := 0; start < len(entries); start += flushChunkSize {
		end := min(start+flushChunkSize, len(entries))
		if ctx.Err() != nil {
			if firstErr == nil {
				firstErr = ctx.Err()
			}
			if failed == nil {
				failed = make(map[pacedBucketKey]*billing.UnlimitedPacedBatchEntry, len(entries)-start)
			}
			for _, k := range keys[start:] {
				failed[k] = buf[k]
			}
			break
		}
		if err := flusher.FlushUnlimitedPacedRefusals(ctx, entries[start:end], now); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			if failed == nil {
				failed = make(map[pacedBucketKey]*billing.UnlimitedPacedBatchEntry, len(entries)-start)
			}
			for _, k := range keys[start:end] {
				failed[k] = buf[k]
			}
		}
	}
	if firstErr != nil {
		s.remergePacedRefusals(failed)
		s.cfg.Logger.Warn().Err(firstErr).Int("buckets", len(failed)).Msg("flush unlimited paced refusals failed; re-queued")
		return firstErr
	}
	s.cfg.Logger.Info().Int("buckets", len(entries)).Int64("total_refusals", totalRefusals).Msg("flushed unlimited paced refusals")
	return nil
}

func (s *Service) remergePacedRefusals(buf map[pacedBucketKey]*billing.UnlimitedPacedBatchEntry) {
	s.pacedMu.Lock()
	defer s.pacedMu.Unlock()
	if s.pacedBuf == nil {
		s.pacedBuf = make(map[pacedBucketKey]*billing.UnlimitedPacedBatchEntry, min(len(buf), maxPacedBufferKeys))
	}
	for k, old := range buf {
		if cur, ok := s.pacedBuf[k]; ok {
			cur.PacedCount += old.PacedCount
			cur.LongWaitCount += old.LongWaitCount
			if old.MaxRetryAfterMs > cur.MaxRetryAfterMs {
				cur.MaxRetryAfterMs = old.MaxRetryAfterMs
			}
			if old.LastPacedAtMs > cur.LastPacedAtMs {
				cur.LastPacedAtMs = old.LastPacedAtMs
			}
			continue
		}
		if len(s.pacedBuf) >= maxPacedBufferKeys {
			s.pacedDropped++
			continue
		}
		s.pacedBuf[k] = old
	}
}

// StartPacedRefusalFlusher periodically flushes buffered paced refusals until
// ctx is canceled, then performs one bounded final flush before closing done.
func (s *Service) StartPacedRefusalFlusher(ctx context.Context, interval time.Duration) <-chan struct{} {
	done := make(chan struct{})
	if interval <= 0 {
		interval = 10 * time.Second
	}
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		finalFlush := func() {
			fCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = s.FlushPacedRefusals(fCtx)
			cancel()
		}
		for {
			select {
			case <-ticker.C:
				if ctx.Err() != nil {
					finalFlush()
					return
				}
				fCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
				_ = s.FlushPacedRefusals(fCtx)
				cancel()
			case <-ctx.Done():
				finalFlush()
				return
			}
		}
	}()
	return done
}

type admitRequest struct {
	HoldID               string `json:"hold_id,omitempty"`
	AccountID            string `json:"account_id"`
	RequestID            string `json:"request_id"`
	Model                string `json:"model"`
	Funding              string `json:"funding"`
	Day                  string `json:"day"`
	MaxPromptTokensBound int64  `json:"max_prompt_tokens_bound"`
	MaxOutputTokensBound int64  `json:"max_output_tokens_bound"`
	// ClampOutputTokens asks prepaid admission to clamp MaxOutputTokensBound
	// down to fit available balance when the worst-case bound exceeds it.
	ClampOutputTokens bool `json:"clamp_output_tokens,omitempty"`
	// KeyID is the API key that started the request (SPEC-052-R006).
	KeyID string `json:"key_id,omitempty"`
	// VideoInput carries optional video input bounds for multimodal requests (#64).
	VideoInput *billing.VideoInputUsage `json:"video_input,omitempty"`
	// FreeAccess asks for the free access admit (free_access.*); model must
	// be a configured free model. Refused, never billed, otherwise.
	FreeAccess bool `json:"free_access,omitempty"`
	// AccountVerified reports whether the gateway verified an OAuth identity
	// (github or google) for account_id (defaults false, fail-closed).
	AccountVerified bool `json:"account_verified,omitempty"`
	// CacheWrite says the gateway forwards prompt-cache breakpoints, so the
	// upstream may write its prompt cache: the hold reserves every prompt token
	// at the model's cache-write rate and the close prices reported
	// cache-write tokens at it. Refused on late admit.
	CacheWrite bool `json:"cache_write,omitempty"`
	// UnlimitedOverflow says the request has no X-Wait-For-Slot header, so
	// the account's Unlimited busy behavior applies to it: with
	// payg_overflow, a covered request refused for busy slots outside the
	// slow lane (or, with slow_lane_overflow, slow-lane pacing or busy slots
	// in the slow lane) is admitted as an ordinary prepaid
	// hold (billing_mode payg_overflow). Ignored on late admit.
	UnlimitedOverflow bool `json:"unlimited_overflow,omitempty"`
	// UnlimitedSlotsFull says the gateway's Unlimited slots for the account
	// are all taken (meaningful only with unlimited_overflow). Ignored on
	// late admit.
	UnlimitedSlotsFull bool `json:"unlimited_slots_full,omitempty"`
	// ChildKey marks a request authenticated by a reseller child key
	// (mp_subkey1...). Coordinator also checks prepaid_key_budgets.is_reseller_child.
	ChildKey bool `json:"child_key,omitempty"`
}

type admitResponse struct {
	HoldID                    string `json:"hold_id"`
	AccountID                 string `json:"account_id"`
	RequestID                 string `json:"request_id"`
	Model                     string `json:"model"`
	NormalizedModel           string `json:"normalized_model"`
	Funding                   string `json:"funding"`
	Day                       string `json:"day"`
	MaxOutputTokens           int64  `json:"max_output_tokens,omitempty"`
	BoundCredits              int64  `json:"bound_credits"`
	PromoBoundCredits         int64  `json:"promo_bound_credits,omitempty"`
	StripeFunded              bool   `json:"stripe_funded,omitempty"`
	PromptRatePerMtok         int64  `json:"prompt_rate_per_mtok"`
	PromptCacheHitRatePerMtok int64  `json:"prompt_cache_hit_rate_per_mtok"`
	CompletionRateMtok        int64  `json:"completion_rate_per_mtok"`
	GlobalMultiplierPPM       int64  `json:"global_multiplier_ppm"`
	// PromptCacheWritePPM is the hold's cache-write multiple of the prompt
	// rate (only with cache_write); the gateway sends
	// cache_write_prompt_tokens at close only when it is set.
	PromptCacheWritePPM int64 `json:"prompt_cache_write_ppm,omitempty"`
	WholesaleApplied    bool  `json:"wholesale_applied,omitempty"`
	// UnlimitedApplied tells the gateway the request is billed under the
	// Unlimited Plan, for its slot limit and traffic-class header.
	UnlimitedApplied bool `json:"unlimited_applied,omitempty"`
	// PassApplied tells the gateway the request is billed under Malibu Pass
	// (bound 0, X-Malibu-Traffic-Class: pass).
	PassApplied bool   `json:"pass_applied,omitempty"`
	PassTier    string `json:"pass_tier,omitempty"`
	PassRPM     int    `json:"pass_rpm_limit,omitempty"`
	// UnlimitedAgents is the subscription's seat count when UnlimitedApplied
	// (gateway runs UnlimitedAgents * UnlimitedSlotsPerSeat slots).
	UnlimitedAgents int `json:"unlimited_agents,omitempty"`
	// UnlimitedLane and UnlimitedDailyResetMs feed the gateway's
	// X-Malibu-Priority and X-Malibu-Daily-Reset-At headers.
	UnlimitedLane         string `json:"unlimited_lane,omitempty"`
	UnlimitedDailyResetMs int64  `json:"unlimited_daily_reset_ms,omitempty"`
	// UnlimitedDebtPct and UnlimitedDebtWarning feed the gateway's
	// X-Malibu-Slow-Lane-Debt early-warning header (SPEC-005 I.13a).
	UnlimitedDebtPct     int  `json:"unlimited_debt_pct,omitempty"`
	UnlimitedDebtWarning bool `json:"unlimited_debt_warning,omitempty"`
	// BillingMode is "payg_overflow" on a prepaid hold an Unlimited
	// subscriber's busy slots or slow lane overflowed onto PAYG credits
	// (never with unlimited_applied); the gateway labels the response.
	BillingMode string `json:"billing_mode,omitempty"`
	// BusyBehavior is the account's Unlimited busy behavior ("wait",
	// "fail_fast" or "payg_overflow") on an Unlimited or overflow admit;
	// internal coordinator->gateway wire only.
	BusyBehavior string `json:"busy_behavior,omitempty"`
	// FreeAccessApplied confirms a free access admit: bound 0, settled at 0.
	// The gateway refuses to serve a free request without it.
	FreeAccessApplied           bool   `json:"free_access_applied,omitempty"`
	FreeAccessTier              string `json:"free_access_tier,omitempty"`
	VideoPricingMode            string `json:"video_pricing_mode,omitempty"`
	VideoMaxUnits               int64  `json:"video_max_units,omitempty"`
	VideoUnitRate               int64  `json:"video_unit_rate,omitempty"`
	VideoBoundCredits           int64  `json:"video_bound_credits,omitempty"`
	VideoRateCardSHA256         string `json:"video_rate_card_sha256,omitempty"`
	VideoVisualIncludedInPrompt bool   `json:"video_visual_included_in_prompt,omitempty"`
	// OfflineEligible, PrepaidAvailableCredits and KeyRemainingCredits are
	// the gateway's offline-admission snapshot (SPEC-005 §2.1d item 6).
	OfflineEligible         bool   `json:"offline_eligible,omitempty"`
	PrepaidAvailableCredits int64  `json:"prepaid_available_credits,omitempty"`
	KeyRemainingCredits     *int64 `json:"key_remaining_credits,omitempty"`
	// The rest of the offline snapshot (offline_admit_version 2), sent only
	// with offline_eligible: the protocol version, the per-hold late-admit
	// cap, the long-context prefill tiers ([] when none; absent when the
	// coordinator cannot report them), the Unlimited headroom and prompt
	// weight, and the free access requests left.
	OfflineAdmitVersion         int                `json:"offline_admit_version,omitempty"`
	LateAdmitMaxCredits         int64              `json:"late_admit_max_credits,omitempty"`
	LongContextPrefillTiers     *[]longContextTier `json:"long_context_prefill_tiers,omitempty"`
	UnlimitedOfflineUnits       int64              `json:"unlimited_offline_units,omitempty"`
	UnlimitedInputWeightPPM     int64              `json:"unlimited_input_weight_ppm,omitempty"`
	PassOfflineUnits            int64              `json:"pass_offline_units,omitempty"`
	PassInputWeightPPM          int64              `json:"pass_input_weight_ppm,omitempty"`
	PassCachedWeightPPM         int64              `json:"pass_cached_weight_ppm,omitempty"`
	PassMaxConcurrentSlots      int                `json:"pass_max_concurrent_slots,omitempty"`
	FreeAccessRemainingRequests int64              `json:"free_access_remaining_requests,omitempty"`
	FreeAccessGlobalRemaining   int64              `json:"free_access_global_remaining,omitempty"`
	// Offline marks a hold recorded by late admit.
	Offline bool `json:"offline,omitempty"`
	// OfflineClass is the late-admit class of an offline hold
	// ("unlimited", "free_access", "pass"; absent for prepaid).
	OfflineClass string `json:"offline_class,omitempty"`
}

type longContextTier struct {
	MinPromptTokens     int64 `json:"min_prompt_tokens"`
	PromptMultiplierPPM int64 `json:"prompt_multiplier_ppm"`
}

// lateAdmitRequest is the admit request plus the gateway's offline record
// (SPEC-005 §2.1d item 6). hold_id is required.
type lateAdmitRequest struct {
	admitRequest
	OfflineBoundCredits int64  `json:"offline_bound_credits"`
	OfflineAdmittedAt   string `json:"offline_admitted_at"`
	// OfflineClass is "" (prepaid), "unlimited", "free_access", or "pass"
	// (offline_admit_version 2/3); the zero-bound classes send
	// offline_bound_credits 0.
	OfflineClass string `json:"offline_class,omitempty"`
}

type closeRequest struct {
	HoldID             string `json:"hold_id"`
	PromptTokens       int64  `json:"prompt_tokens"`
	CachedPromptTokens int64  `json:"cached_prompt_tokens"`
	// CacheWritePromptTokens: prompt tokens the upstream wrote to its prompt
	// cache, priced at the hold's cache-write rate.
	CacheWritePromptTokens int64                    `json:"cache_write_prompt_tokens,omitempty"`
	CompletionTokens       int64                    `json:"completion_tokens"`
	VideoInput             *billing.VideoInputUsage `json:"video_input,omitempty"`
	UseBound               bool                     `json:"use_bound"`
	UseBoundObserved       bool                     `json:"use_bound_observed,omitempty"`
	SettleReason           string                   `json:"settle_reason"`
	SupplierOfferID        string                   `json:"supplier_offer_id,omitempty"`
	SellerAccountID        string                   `json:"seller_account_id,omitempty"`
	SellerPayoutAddress    string                   `json:"seller_payout_address,omitempty"`
	SellerEarnedCredits    int64                    `json:"seller_earned_credits,omitempty"`
}

type closeResponse struct {
	ChargeID                    int64  `json:"charge_id"`
	HoldID                      string `json:"hold_id"`
	RequestID                   string `json:"request_id"`
	Funding                     string `json:"funding"`
	PromptTokens                int64  `json:"prompt_tokens"`
	CachedPromptTokens          int64  `json:"cached_prompt_tokens"`
	CompletionTokens            int64  `json:"completion_tokens"`
	CacheWritePromptTokens      int64  `json:"cache_write_prompt_tokens,omitempty"`
	PromptCacheWriteRatePerMtok int64  `json:"prompt_cache_write_rate_per_mtok,omitempty"`
	VideoPricingMode            string `json:"video_pricing_mode,omitempty"`
	VideoBilledUnits            int64  `json:"video_billed_units,omitempty"`
	VideoCredits                int64  `json:"video_credits,omitempty"`
	VideoVisualTokensDeducted   int64  `json:"video_visual_tokens_deducted,omitempty"`
	GrossCredits                int64  `json:"gross_credits"`
	USDCChargeCredits           int64  `json:"usdc_charge_credits,omitempty"`
	ProviderCredits             int64  `json:"provider_credits"`
	OperatorCredits             int64  `json:"operator_credits"`
	SupplierOfferID             string `json:"supplier_offer_id,omitempty"`
	SellerEarnedCredits         int64  `json:"seller_earned_credits,omitempty"`
	OverdraftCredits            int64  `json:"overdraft_credits,omitempty"`
	SettleReason                string `json:"settle_reason"`
}

// sellerLedgerCredentials returns the credentials the seller-ledger routes
// accept.
func (s *Service) sellerLedgerCredentials() auth.GatewayRouteCredentials {
	if s.cfg.SellerLedgerCredentials.IsZero() {
		return auth.GatewayRouteCredentials{Tokens: []string{s.cfg.GatewayServiceToken}}
	}
	return s.cfg.SellerLedgerCredentials
}

// gatewayAuthorized checks the gateway bearer: the seller-ledger routes take
// their own credential set, every other route the general service token.
func (s *Service) gatewayAuthorized(r *http.Request) bool {
	if strings.HasPrefix(r.URL.Path, SellerLedgerPrefix) {
		return s.sellerLedgerCredentials().Authorized(r.Header)
	}
	return s.cfg.GatewayServiceToken != "" && auth.GatewayInternalBearerMatches(r.Header, s.cfg.GatewayServiceToken) != auth.BearerKindNone
}

func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !s.gatewayAuthorized(r) {
		writeError(w, http.StatusUnauthorized, "authentication_error", "unauthorized", "Unauthorized")
		return
	}
	if s.store == nil {
		writeError(w, http.StatusServiceUnavailable, "server_error", "routed_billing_unavailable", "Routed billing store unavailable")
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if strings.HasPrefix(r.URL.Path, SellerLedgerPrefix) {
		s.serveSellerLedger(w, r)
		return
	}
	switch strings.TrimPrefix(r.URL.Path, Prefix) {
	case "admit":
		s.handleAdmit(w, r)
	case "close":
		s.handleClose(w, r)
	case "late-admit":
		s.handleLateAdmit(w, r)
	default:
		writeError(w, http.StatusNotFound, "invalid_request_error", "not_found", "Not found")
	}
}

func (s *Service) handleAdmit(w http.ResponseWriter, r *http.Request) {
	var req admitRequest
	if err := decodeStrictJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Invalid JSON request body")
		return
	}
	admission, ok := s.buildAdmission(w, &req)
	if !ok {
		return
	}
	hold, err := s.store.AdmitRoutedHold(r.Context(), admission)
	if err != nil {
		s.writeAdmitError(w, err, req.AccountID, req.RequestID)
		return
	}
	resp := admitResponseFor(hold)
	// routed_billing.late_admit.enabled is the single switch for offline
	// admission: with it off no gateway is told an account is eligible.
	resp.OfflineEligible = resp.OfflineEligible && s.cfg.LateAdmit.Enabled
	if resp.OfflineEligible {
		resp.OfflineAdmitVersion = billing.RoutedOfflineAdmitVersion
		resp.LateAdmitMaxCredits = s.cfg.LateAdmit.MaxCredits
		if tr, ok := s.store.(longContextTierReader); ok {
			tiers := make([]longContextTier, 0, 4)
			for _, t := range tr.LongContextPrefillTiers() {
				tiers = append(tiers, longContextTier{MinPromptTokens: t.MinPromptTokens, PromptMultiplierPPM: t.PromptMultiplierPPM})
			}
			resp.LongContextPrefillTiers = &tiers
		}
	} else {
		resp.UnlimitedOfflineUnits, resp.UnlimitedInputWeightPPM = 0, 0
		resp.PassOfflineUnits, resp.PassInputWeightPPM, resp.PassCachedWeightPPM, resp.PassMaxConcurrentSlots = 0, 0, 0, 0
		resp.FreeAccessRemainingRequests, resp.FreeAccessGlobalRemaining = 0, 0
	}
	writeJSON(w, http.StatusOK, resp)
}

// buildAdmission validates an admit request and prices it against the
// current rate card; on failure it has written the error response.
func (s *Service) buildAdmission(w http.ResponseWriter, req *admitRequest) (billing.RoutedHoldAdmission, bool) {
	req.Model = strings.TrimSpace(req.Model)
	if req.AccountID == "" || req.RequestID == "" || req.Model == "" {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "account_id, request_id, and model are required")
		return billing.RoutedHoldAdmission{}, false
	}
	if s.cfg.RewardsConfig == nil {
		writeError(w, http.StatusServiceUnavailable, "server_error", "routed_billing_unavailable", "Rate card unavailable")
		return billing.RoutedHoldAdmission{}, false
	}
	var overlay map[string]string
	if s.cfg.PublicModelIDsOverlay != nil {
		overlay = s.cfg.PublicModelIDsOverlay()
	}
	rewards := s.cfg.RewardsConfig()
	validRate := func(k string, e config.RateCardEntry) bool {
		return k != "" && k != "default" && e.PromptCreditsPerMtok > 0 && e.CompletionCreditsPerMtok > 0
	}
	matchedKey, entry := billing.RateKeyForWithOverlay(rewards.RateCard, req.Model, overlay)
	if req.FreeAccess && !validRate(matchedKey, entry) {
		if reader, ok := s.store.(freeAccessModelReader); ok {
			if modelCfg, found := reader.LookupFreeAccessModel(req.Model); found {
				if paid := strings.TrimSpace(modelCfg.PaidModel); paid != "" {
					matchedKey, entry = billing.RateKeyForWithOverlay(rewards.RateCard, paid, overlay)
				}
				if !validRate(matchedKey, entry) {
					lowerModel := strings.ToLower(strings.TrimSpace(req.Model))
					if rest, ok := strings.CutPrefix(lowerModel, "malibu/"); ok && !strings.HasPrefix(rest, "pool/") {
						lowerModel = rest
					}
					if base, isFree := strings.CutSuffix(lowerModel, "-free"); isFree && base != "" {
						matchedKey, entry = billing.RateKeyForWithOverlay(rewards.RateCard, base, overlay)
					}
				}
			}
		}
	}
	if !validRate(matchedKey, entry) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "routed_model_unpriced", "Routed model has no active positive rate-card row")
		return billing.RoutedHoldAdmission{}, false
	}
	multiplierPPM := billing.ParseMultiplierPPM(rewards.GlobalMultiplier)
	if multiplierPPM <= 0 {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "routed_model_unpriced", "Rate multiplier must be positive")
		return billing.RoutedHoldAdmission{}, false
	}
	admission := billing.RoutedHoldAdmission{
		HoldID:                    strings.TrimSpace(req.HoldID),
		AccountID:                 req.AccountID,
		RequestID:                 req.RequestID,
		Model:                     req.Model,
		NormalizedModel:           matchedKey,
		Funding:                   req.Funding,
		Day:                       req.Day,
		MaxPromptTokens:           req.MaxPromptTokensBound,
		MaxOutputTokens:           req.MaxOutputTokensBound,
		ClampOutputTokens:         req.ClampOutputTokens,
		PromptRatePerMtok:         entry.PromptCreditsPerMtok,
		PromptCacheHitRatePerMtok: entry.EffectivePromptCacheHitCreditsPerMtok(),
		CompletionRateMtok:        entry.CompletionCreditsPerMtok,
		GlobalMultiplierPPM:       multiplierPPM,
		KeyID:                     req.KeyID,
		FreeAccess:                req.FreeAccess,
		AccountVerified:           req.AccountVerified,
		UnlimitedOverflow:         req.UnlimitedOverflow,
		UnlimitedSlotsFull:        req.UnlimitedOverflow && req.UnlimitedSlotsFull,
		ChildKey:                  req.ChildKey,
		Now:                       s.now(),
	}
	if req.CacheWrite {
		admission.PromptCacheWritePPM = entry.PromptCacheWriteMultiplierPPM()
	}
	if req.VideoInput != nil {
		var card config.VideoInputRateCard
		if reader, ok := s.store.(videoInputRateCardReader); ok {
			card = reader.VideoInputRateCard()
		}
		videoPrice, err := billing.ResolveVideoInputPrice(card, req.Model, *req.VideoInput)
		if errors.Is(err, billing.ErrVideoInputUnpriced) && matchedKey != req.Model {
			videoPrice, err = billing.ResolveVideoInputPrice(card, matchedKey, *req.VideoInput)
		}
		if err != nil {
			switch {
			case errors.Is(err, billing.ErrVideoInputUnpriced):
				writeError(w, http.StatusBadRequest, "invalid_request_error", "video_input_unpriced", "Model has no active video input pricing")
			default:
				s.cfg.Logger.Warn().Err(err).Str("account_id", req.AccountID).Str("request_id", req.RequestID).Msg("routed billing invalid video_input")
				writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_video_input", "Invalid video input parameters")
			}
			return billing.RoutedHoldAdmission{}, false
		}
		admission.VideoPricingMode = videoPrice.PricingMode
		admission.VideoMaxUnits = videoPrice.MaxUnits
		admission.VideoUnitRate = videoPrice.UnitRate
		admission.VideoRateCardSHA256 = videoPrice.RateCardSHA256
		admission.VideoVisualIncludedInPrompt = videoPrice.VisualTokensIncludedInPrompt
	}
	return admission, true
}

type unlimitedPacedFlusher interface {
	FlushUnlimitedPacedRefusals(ctx context.Context, entries []billing.UnlimitedPacedBatchEntry, now time.Time) error
}

func (s *Service) writeAdmitError(w http.ResponseWriter, err error, accountID, requestID string) {
	switch {
	case errors.Is(err, billing.ErrRoutedInsufficientPrepaid):
		errObj := map[string]any{
			"type":    "insufficient_balance",
			"code":    "insufficient_balance",
			"message": "Insufficient prepaid balance",
		}
		if errors.Is(err, billing.ErrRoutedNoPrepaidAccount) {
			// Internal coordinator->gateway wire hint so the gateway skips a
			// doomed ClampOutputTokens retry; never emitted to buyers.
			errObj["unclampable"] = true
		}
		writeJSON(w, http.StatusPaymentRequired, map[string]any{"error": errObj})
	case errors.Is(err, billing.ErrChildKeyForbidden):
		writeError(w, http.StatusForbidden, "permission_error", "child_key_forbidden", "This operation is not allowed for reseller child keys")
	case errors.Is(err, billing.ErrResellerNotApproved):
		writeError(w, http.StatusForbidden, "permission_error", "reseller_suspended", "This reseller account is not active")
	case errors.Is(err, billing.ErrKeyModelNotAllowed):
		writeError(w, http.StatusForbidden, "permission_error", "model_not_allowed_for_key", billing.KeyModelNotAllowedMessage)
	case errors.Is(err, billing.ErrKeyBudgetExceeded):
		writeError(w, http.StatusPaymentRequired, "insufficient_quota", "key_budget_exceeded", billing.KeyBudgetExceededMessage)
	case errors.Is(err, billing.ErrUnlimitedPaced):
		// Slow lane: the request is free but must wait. The gateway
		// holds it for retry_after_ms (bounded) and admits again.
		wait := time.Second
		rawReason := ""
		var pe *billing.UnlimitedPaceError
		if errors.As(err, &pe) {
			if pe.RetryAfter > 0 {
				wait = pe.RetryAfter
			}
			rawReason = pe.Reason
		}
		reason := billing.NormalizeUnlimitedPaceReason(rawReason)
		if s.cfg.OnUnlimitedPaced != nil {
			s.cfg.OnUnlimitedPaced(reason)
		}
		if wait > billing.UnlimitedMaxReportedWait {
			wait = billing.UnlimitedMaxReportedWait
		}
		waitMs := wait.Milliseconds()
		s.cfg.Logger.Debug().
			Str("account_id", accountID).
			Str("request_id", requestID).
			Int64("retry_after_ms", waitMs).
			Str("pace_reason", reason).
			Msg("unlimited slow lane paced refusal")
		now := time.Now().UTC()
		if s.now != nil {
			now = s.now()
		}
		s.enqueuePacedRefusal(accountID, waitMs, now)
		secs := int64((wait + time.Second - 1) / time.Second)
		w.Header().Set("Retry-After", strconv.FormatInt(secs, 10))
		errObj := map[string]any{
			"type":           "rate_limit_exceeded",
			"code":           "plan_slow_lane_paced",
			"message":        "Unlimited plan daily full-speed allowance used; slow lane is pacing requests",
			"retry_after_ms": waitMs,
		}
		if rawReason != "" {
			// Internal coordinator->gateway wire only; gateway strips this
			// before writing any buyer-facing HTTP or SSE response.
			errObj["pace_reason"] = reason
		}
		addUnlimitedBusyFields(errObj, err)
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": errObj})
	case errors.Is(err, billing.ErrFreeAccessUnavailable):
		writeError(w, http.StatusForbidden, "permission_error", "free_access_unavailable", "The free model is not available")
	case errors.Is(err, billing.ErrFreeAccessNotEntitled):
		writeError(w, http.StatusForbidden, "permission_error", "free_access_requires_subscription", "The free model requires an active paid subscription")
	case errors.Is(err, billing.ErrFreeAccessAccountLimit), errors.Is(err, billing.ErrFreeAccessGlobalLimit):
		code := "free_access_daily_limit"
		msg := "Daily free request limit reached"
		if errors.Is(err, billing.ErrFreeAccessGlobalLimit) {
			code = "free_access_global_limit"
			msg = "Free capacity for today is used up"
		}
		now := s.now().UTC()
		reset := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, time.UTC)
		w.Header().Set("Retry-After", strconv.FormatInt(int64((reset.Sub(now)+time.Second-1)/time.Second), 10))
		writeError(w, http.StatusTooManyRequests, "rate_limit_exceeded", code, msg)
	case errors.Is(err, billing.ErrPassPeriodCapReached):
		w.Header().Set("Retry-After", "3600")
		writeError(w, http.StatusTooManyRequests, "rate_limit_exceeded", "pass_period_cap_reached",
			"Monthly Pass usage limit reached. Enable PAYG fallback or upgrade in Malibu Console.")
	case errors.Is(err, billing.ErrPassRollingCapReached):
		retryAfter := int64(60)
		window := "rolling"
		var pe *billing.PassCapError
		if errors.As(err, &pe) {
			if pe.RetryAfter > 0 {
				retryAfter = max(int64((pe.RetryAfter+time.Second-1)/time.Second), 1)
			}
			window = pe.Window
		}
		w.Header().Set("Retry-After", strconv.FormatInt(retryAfter, 10))
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": map[string]any{
			"type":           "rate_limit_exceeded",
			"code":           "pass_rolling_cap_reached",
			"message":        "Pass " + window + " usage limit reached; retry after Retry-After.",
			"window":         window,
			"retry_after_ms": retryAfter * 1000,
		}})
	case errors.Is(err, billing.ErrPassSlowLanePaced):
		retryAfter := int64(60)
		var pe *billing.PassPaceError
		if errors.As(err, &pe) && pe.RetryAfter > 0 {
			retryAfter = max(int64((pe.RetryAfter+time.Second-1)/time.Second), 1)
			if retryAfter > 3600 {
				retryAfter = 3600
			}
		}
		w.Header().Set("Retry-After", strconv.FormatInt(retryAfter, 10))
		w.Header().Set("X-Should-Retry", "true")
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": map[string]any{
			"type":           "rate_limit_exceeded",
			"code":           "pass_slow_lane_paced",
			"message":        "Request pacing is active; retry after Retry-After.",
			"retry_after_ms": retryAfter * 1000,
		}})
	case errors.Is(err, billing.ErrPassSlotsBusy):
		w.Header().Set("Retry-After", "1")
		writeError(w, http.StatusTooManyRequests, "rate_limit_exceeded", "pass_slots_busy", "Pass concurrent request limit reached; retry shortly.")
	case errors.Is(err, billing.ErrUnlimitedSlotsBusy):
		w.Header().Set("Retry-After", "1")
		errObj := map[string]any{
			"type":    "rate_limit_exceeded",
			"code":    "plan_slots_busy",
			"message": "Unlimited plan concurrent slot limit reached",
		}
		addUnlimitedBusyFields(errObj, err)
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": errObj})
	case errors.Is(err, billing.ErrRoutedAllowanceExhausted):
		writeError(w, http.StatusTooManyRequests, "insufficient_quota", "allowance_exhausted", "Daily stake allowance exhausted")
	case errors.Is(err, billing.ErrRoutedBillingUnsupported):
		writeError(w, http.StatusForbidden, "permission_error", "routed_model_billing_unsupported", "Account billing mode is unsupported on routed models")
	case errors.Is(err, billing.ErrRoutedHoldConflict):
		writeError(w, http.StatusConflict, "invalid_request_error", "routed_hold_conflict", err.Error())
	case errors.Is(err, billing.ErrRoutedInvalid):
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", err.Error())
	default:
		s.cfg.Logger.Warn().Err(err).Str("account_id", accountID).Str("request_id", requestID).Msg("routed billing admit failed")
		writeError(w, http.StatusServiceUnavailable, "server_error", "routed_billing_unavailable", "Routed billing unavailable")
	}
}

// addUnlimitedBusyFields adds the account's busy behavior, and whether a PAYG
// overflow was tried and could not be funded, to a busy-slots or slow-lane
// refusal (internal coordinator->gateway wire only; the gateway writes its
// own buyer-facing error body).
func addUnlimitedBusyFields(errObj map[string]any, err error) {
	var be *billing.UnlimitedBusyError
	if !errors.As(err, &be) {
		return
	}
	if billing.ValidUnlimitedBusyBehavior(be.BusyBehavior) {
		errObj["busy_behavior"] = be.BusyBehavior
	}
	if be.OverflowDeclined {
		errObj["overflow_declined"] = true
	}
}

func admitResponseFor(hold billing.RoutedHold) admitResponse {
	return admitResponse{
		HoldID:                      hold.HoldID,
		AccountID:                   hold.AccountID,
		RequestID:                   hold.RequestID,
		Model:                       hold.Model,
		NormalizedModel:             hold.NormalizedModel,
		Funding:                     hold.Funding,
		Day:                         hold.Day,
		MaxOutputTokens:             hold.MaxOutputTokens,
		BoundCredits:                hold.BoundCredits,
		PromoBoundCredits:           hold.PromoBoundCredits,
		StripeFunded:                hold.StripeFunded,
		PromptRatePerMtok:           hold.PromptRatePerMtok,
		PromptCacheHitRatePerMtok:   hold.PromptCacheHitRatePerMtok,
		CompletionRateMtok:          hold.CompletionRateMtok,
		GlobalMultiplierPPM:         hold.GlobalMultiplierPPM,
		PromptCacheWritePPM:         hold.PromptCacheWritePPM,
		WholesaleApplied:            hold.WholesaleApplied,
		UnlimitedApplied:            hold.UnlimitedApplied,
		PassApplied:                 hold.PassApplied,
		PassTier:                    hold.PassTier,
		PassRPM:                     hold.PassRPM,
		UnlimitedAgents:             hold.UnlimitedAgents,
		UnlimitedLane:               hold.UnlimitedLane,
		UnlimitedDailyResetMs:       hold.UnlimitedDailyResetMs,
		UnlimitedDebtPct:            hold.UnlimitedDebtPct,
		UnlimitedDebtWarning:        hold.UnlimitedDebtWarning,
		BillingMode:                 hold.BillingMode,
		BusyBehavior:                hold.UnlimitedBusyBehavior,
		FreeAccessApplied:           hold.FreeAccessApplied,
		FreeAccessTier:              hold.FreeAccessTier,
		VideoPricingMode:            hold.VideoPricingMode,
		VideoMaxUnits:               hold.VideoMaxUnits,
		VideoUnitRate:               hold.VideoUnitRate,
		VideoBoundCredits:           hold.VideoBoundCredits,
		VideoRateCardSHA256:         hold.VideoRateCardSHA256,
		VideoVisualIncludedInPrompt: hold.VideoVisualIncludedInPrompt,
		OfflineEligible:             hold.OfflineEligible,
		PrepaidAvailableCredits:     hold.PrepaidAvailableCredits,
		KeyRemainingCredits:         hold.KeyRemainingCredits,
		UnlimitedOfflineUnits:       hold.UnlimitedOfflineUnits,
		UnlimitedInputWeightPPM:     hold.UnlimitedInputWeightPPM,
		PassOfflineUnits:            hold.PassOfflineUnits,
		PassInputWeightPPM:          hold.PassInputWeightPPM,
		PassCachedWeightPPM:         hold.PassCachedWeightPPM,
		PassMaxConcurrentSlots:      hold.PassMaxConcurrentSlots,
		FreeAccessRemainingRequests: hold.FreeAccessRemainingRequests,
		FreeAccessGlobalRemaining:   hold.FreeAccessGlobalRemaining,
		Offline:                     hold.Offline,
		OfflineClass:                hold.OfflineClass,
	}
}

// handleLateAdmit records a routed request the gateway admitted offline
// (SPEC-005 §2.1d item 6). 404 late_admit_disabled while the route is off;
// the gateway keeps its journal record and retries later.
func (s *Service) handleLateAdmit(w http.ResponseWriter, r *http.Request) {
	if !s.cfg.LateAdmit.Enabled {
		writeError(w, http.StatusNotFound, "invalid_request_error", "late_admit_disabled", "Routed late admit is disabled")
		return
	}
	store, ok := s.store.(LateAdmitStore)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "server_error", "routed_billing_unavailable", "Routed late admit unavailable")
		return
	}
	var req lateAdmitRequest
	if err := decodeStrictJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Invalid JSON request body")
		return
	}
	offlineClass := strings.TrimSpace(req.OfflineClass)
	zeroBoundClass := offlineClass == billing.RoutedOfflineClassUnlimited || offlineClass == billing.RoutedOfflineClassFreeAccess || offlineClass == billing.RoutedOfflineClassPass
	if strings.TrimSpace(req.HoldID) == "" || req.OfflineBoundCredits < 0 || strings.TrimSpace(req.OfflineAdmittedAt) == "" {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "hold_id, offline_bound_credits, and offline_admitted_at are required")
		return
	}
	if offlineClass != "" && !zeroBoundClass {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "offline_class must be unlimited, free_access, or pass")
		return
	}
	if offlineClass == billing.RoutedOfflineClassPass && req.OfflineBoundCredits != 0 {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "offline_class pass requires offline_bound_credits == 0")
		return
	}
	if req.OfflineBoundCredits == 0 && !zeroBoundClass {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "offline_bound_credits must be > 0 without a zero-bound offline_class")
		return
	}
	admittedAt, err := time.Parse(time.RFC3339, strings.TrimSpace(req.OfflineAdmittedAt))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "offline_admitted_at must be RFC3339")
		return
	}
	admission, ok := s.buildAdmission(w, &req.admitRequest)
	if !ok {
		return
	}
	// PAYG overflow is an online decision only: late admit re-checks the
	// plan itself and never overflows a covered request.
	admission.UnlimitedOverflow, admission.UnlimitedSlotsFull = false, false
	hold, err := store.LateAdmitRoutedHold(r.Context(), billing.RoutedLateAdmission{
		RoutedHoldAdmission: admission,
		OfflineBoundCredits: req.OfflineBoundCredits,
		OfflineAdmittedAt:   admittedAt.UTC(),
		CapCredits:          s.cfg.LateAdmit.MaxCredits,
		OfflineClass:        offlineClass,
	})
	if err != nil {
		switch {
		case errors.Is(err, billing.ErrRoutedAccountNotFound):
			writeError(w, http.StatusNotFound, "invalid_request_error", "account_not_found", "Account not found")
		case errors.Is(err, billing.ErrRoutedRequestAlreadySettled):
			writeError(w, http.StatusConflict, "invalid_request_error", "routed_request_already_settled", "Routed request already settled under another hold")
		case errors.Is(err, billing.ErrRoutedRequestOpenHold):
			var open *billing.RoutedOpenHoldError
			if !errors.As(err, &open) || strings.TrimSpace(open.HoldID) == "" {
				// Never send routed_request_open_hold without naming the open hold.
				s.cfg.Logger.Warn().Err(err).Str("request_id", req.RequestID).Msg("routed late admit open hold without id")
				writeError(w, http.StatusServiceUnavailable, "server_error", "routed_billing_unavailable", "Routed billing unavailable")
				return
			}
			holdID := open.HoldID
			writeJSON(w, http.StatusConflict, map[string]any{
				"error": map[string]string{
					"type":    "invalid_request_error",
					"code":    "routed_request_open_hold",
					"message": "Routed request has an open hold; seal the offline record without closing it (its owner or the reaper closes that hold)",
				},
				"hold_id": holdID,
			})
		case errors.Is(err, billing.ErrRoutedLateAdmitNotEligible):
			writeError(w, http.StatusConflict, "invalid_request_error", "late_admit_not_eligible", "Routed request is not late-admitted under its class (covered by the Unlimited Plan, or the plan or free access no longer covers it); seal it without a charge")
		case errors.Is(err, billing.ErrRoutedHoldConflict):
			writeError(w, http.StatusConflict, "invalid_request_error", "routed_hold_conflict", err.Error())
		case errors.Is(err, billing.ErrRoutedInvalid):
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", err.Error())
		default:
			s.cfg.Logger.Warn().Err(err).Str("account_id", req.AccountID).Str("request_id", req.RequestID).Msg("routed billing late admit failed")
			writeError(w, http.StatusServiceUnavailable, "server_error", "routed_billing_unavailable", "Routed billing unavailable")
		}
		return
	}
	writeJSON(w, http.StatusOK, admitResponseFor(hold))
}

func (s *Service) handleClose(w http.ResponseWriter, r *http.Request) {
	var req closeRequest
	if err := decodeStrictJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Invalid JSON request body")
		return
	}
	charge, err := s.store.CloseRoutedHold(r.Context(), billing.RoutedCloseInput{
		HoldID:                 req.HoldID,
		PromptTokens:           req.PromptTokens,
		CachedPromptTokens:     req.CachedPromptTokens,
		CacheWritePromptTokens: req.CacheWritePromptTokens,
		CompletionTokens:       req.CompletionTokens,
		VideoInput:             req.VideoInput,
		UseBound:               req.UseBound,
		UseBoundObserved:       req.UseBoundObserved,
		SettleReason:           req.SettleReason,
		SupplierOfferID:        req.SupplierOfferID,
		SellerAccountID:        req.SellerAccountID,
		SellerPayoutAddress:    req.SellerPayoutAddress,
		SellerEarnedCredits:    req.SellerEarnedCredits,
		RequireSellerBinding:   s.cfg.RequireSellerBinding,
		Now:                    s.now(),
	})
	if err != nil {
		switch {
		case errors.Is(err, billing.ErrRoutedSellerMismatch):
			s.logSellerMismatch(err, "close")
			s.countSellerBinding(SellerBindingMismatch)
			writeError(w, http.StatusConflict, "invalid_request_error", "routed_hold_seller_mismatch", "Seller does not match the seller recorded on the hold")
		case errors.Is(err, billing.ErrRoutedHoldNotFound):
			writeError(w, http.StatusNotFound, "invalid_request_error", "routed_hold_not_found", "Routed hold not found")
		case errors.Is(err, billing.ErrRoutedHoldConflict):
			writeError(w, http.StatusConflict, "invalid_request_error", "routed_hold_conflict", err.Error())
		case errors.Is(err, billing.ErrRoutedInvalid):
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", err.Error())
		default:
			s.cfg.Logger.Warn().Err(err).Str("hold_id", req.HoldID).Msg("routed billing close failed")
			writeError(w, http.StatusServiceUnavailable, "server_error", "routed_billing_unavailable", "Routed billing unavailable")
		}
		return
	}
	s.countSellerBinding(charge.SellerBinding)
	if charge.SellerBinding == billing.RoutedSellerBindingLegacy {
		s.cfg.Logger.Info().
			Str("event", "routed_seller_legacy_close").
			Str("hold_id", cutLogValue(charge.HoldID)).
			Str("supplier_offer_id", cutLogValue(charge.SupplierOfferID)).
			Msg("routed close named a seller on a hold with no recorded seller (accepted: routed_billing.require_seller_binding is off)")
	}
	writeJSON(w, http.StatusOK, closeResponse{
		ChargeID:                    charge.ChargeID,
		HoldID:                      charge.HoldID,
		RequestID:                   charge.RequestID,
		Funding:                     charge.Funding,
		PromptTokens:                charge.PromptTokens,
		CachedPromptTokens:          charge.CachedPromptTokens,
		CompletionTokens:            charge.CompletionTokens,
		CacheWritePromptTokens:      charge.CacheWritePromptTokens,
		PromptCacheWriteRatePerMtok: charge.PromptCacheWriteRatePerMtok,
		VideoPricingMode:            charge.VideoPricingMode,
		VideoBilledUnits:            charge.VideoBilledUnits,
		VideoCredits:                charge.VideoCredits,
		VideoVisualTokensDeducted:   charge.VideoVisualTokensDeducted,
		GrossCredits:                charge.GrossCredits,
		USDCChargeCredits:           charge.USDCChargeCredits,
		ProviderCredits:             charge.ProviderCredits,
		OperatorCredits:             charge.OperatorCredits,
		SupplierOfferID:             charge.SupplierOfferID,
		SellerEarnedCredits:         charge.SellerEarnedCredits,
		OverdraftCredits:            charge.OverdraftCredits,
		SettleReason:                charge.SettleReason,
	})
}

func decodeStrictJSON(r *http.Request, dst any) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, maxRequestBodyBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return errors.New("trailing JSON content")
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeError(w http.ResponseWriter, status int, typ, code, message string) {
	writeJSON(w, status, map[string]any{"error": map[string]string{"type": typ, "code": code, "message": message}})
}
