package routedbilling

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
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

type videoInputRateCardReader interface {
	VideoInputRateCard() config.VideoInputRateCard
}

type Config struct {
	GatewayServiceToken    string
	RewardsConfig          func() config.RewardsConfig
	SellerTransferVerifier billing.BaseTransferVerifier
	SellerTreasuryAddress  string
	SellerPayoutLimits     billing.SellerPayoutLimits
	Logger                 zerolog.Logger
}

type Service struct {
	cfg   Config
	store Store
	now   func() time.Time
}

func New(cfg Config, store Store) *Service {
	return &Service{
		cfg:   cfg,
		store: store,
		now:   func() time.Time { return time.Now().UTC() },
	}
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
	WholesaleApplied          bool   `json:"wholesale_applied,omitempty"`
	// UnlimitedApplied tells the gateway the request is billed under the
	// Unlimited Plan, for its slot limit and traffic-class header.
	UnlimitedApplied bool `json:"unlimited_applied,omitempty"`
	// UnlimitedAgents is the subscription's seat count when UnlimitedApplied
	// (gateway runs UnlimitedAgents * UnlimitedSlotsPerSeat slots).
	UnlimitedAgents int `json:"unlimited_agents,omitempty"`
	// UnlimitedLane and UnlimitedDailyResetMs feed the gateway's
	// X-Malibu-Priority and X-Malibu-Daily-Reset-At headers.
	UnlimitedLane               string `json:"unlimited_lane,omitempty"`
	UnlimitedDailyResetMs       int64  `json:"unlimited_daily_reset_ms,omitempty"`
	VideoPricingMode            string `json:"video_pricing_mode,omitempty"`
	VideoMaxUnits               int64  `json:"video_max_units,omitempty"`
	VideoUnitRate               int64  `json:"video_unit_rate,omitempty"`
	VideoBoundCredits           int64  `json:"video_bound_credits,omitempty"`
	VideoRateCardSHA256         string `json:"video_rate_card_sha256,omitempty"`
	VideoVisualIncludedInPrompt bool   `json:"video_visual_included_in_prompt,omitempty"`
}

type closeRequest struct {
	HoldID              string                   `json:"hold_id"`
	PromptTokens        int64                    `json:"prompt_tokens"`
	CachedPromptTokens  int64                    `json:"cached_prompt_tokens"`
	CompletionTokens    int64                    `json:"completion_tokens"`
	VideoInput          *billing.VideoInputUsage `json:"video_input,omitempty"`
	UseBound            bool                     `json:"use_bound"`
	SettleReason        string                   `json:"settle_reason"`
	SupplierOfferID     string                   `json:"supplier_offer_id,omitempty"`
	SellerAccountID     string                   `json:"seller_account_id,omitempty"`
	SellerPayoutAddress string                   `json:"seller_payout_address,omitempty"`
	SellerEarnedCredits int64                    `json:"seller_earned_credits,omitempty"`
}

type closeResponse struct {
	ChargeID                  int64  `json:"charge_id"`
	HoldID                    string `json:"hold_id"`
	RequestID                 string `json:"request_id"`
	Funding                   string `json:"funding"`
	PromptTokens              int64  `json:"prompt_tokens"`
	CachedPromptTokens        int64  `json:"cached_prompt_tokens"`
	CompletionTokens          int64  `json:"completion_tokens"`
	VideoPricingMode          string `json:"video_pricing_mode,omitempty"`
	VideoBilledUnits          int64  `json:"video_billed_units,omitempty"`
	VideoCredits              int64  `json:"video_credits,omitempty"`
	VideoVisualTokensDeducted int64  `json:"video_visual_tokens_deducted,omitempty"`
	GrossCredits              int64  `json:"gross_credits"`
	USDCChargeCredits         int64  `json:"usdc_charge_credits,omitempty"`
	ProviderCredits           int64  `json:"provider_credits"`
	OperatorCredits           int64  `json:"operator_credits"`
	SupplierOfferID           string `json:"supplier_offer_id,omitempty"`
	SellerEarnedCredits       int64  `json:"seller_earned_credits,omitempty"`
	SettleReason              string `json:"settle_reason"`
}

func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if s.cfg.GatewayServiceToken == "" || auth.GatewayInternalBearerMatches(r.Header, s.cfg.GatewayServiceToken) == auth.BearerKindNone {
		writeError(w, http.StatusUnauthorized, "authentication_error", "unauthorized", "Unauthorized")
		return
	}
	if s.store == nil {
		writeError(w, http.StatusServiceUnavailable, "server_error", "routed_billing_unavailable", "Routed billing store unavailable")
		return
	}
	if r.Method != http.MethodPost {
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
	req.Model = strings.TrimSpace(req.Model)
	if req.AccountID == "" || req.RequestID == "" || req.Model == "" {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "account_id, request_id, and model are required")
		return
	}
	if s.cfg.RewardsConfig == nil {
		writeError(w, http.StatusServiceUnavailable, "server_error", "routed_billing_unavailable", "Rate card unavailable")
		return
	}
	rewards := s.cfg.RewardsConfig()
	matchedKey, entry := billing.RateKeyFor(rewards.RateCard, req.Model)
	if matchedKey == "" || matchedKey == "default" || entry.PromptCreditsPerMtok <= 0 || entry.CompletionCreditsPerMtok <= 0 {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "routed_model_unpriced", "Routed model has no active positive rate-card row")
		return
	}
	multiplierPPM := billing.ParseMultiplierPPM(rewards.GlobalMultiplier)
	if multiplierPPM <= 0 {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "routed_model_unpriced", "Rate multiplier must be positive")
		return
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
		Now:                       s.now(),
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
			return
		}
		admission.VideoPricingMode = videoPrice.PricingMode
		admission.VideoMaxUnits = videoPrice.MaxUnits
		admission.VideoUnitRate = videoPrice.UnitRate
		admission.VideoRateCardSHA256 = videoPrice.RateCardSHA256
		admission.VideoVisualIncludedInPrompt = videoPrice.VisualTokensIncludedInPrompt
	}
	hold, err := s.store.AdmitRoutedHold(r.Context(), admission)
	if err != nil {
		switch {
		case errors.Is(err, billing.ErrRoutedInsufficientPrepaid):
			writeError(w, http.StatusPaymentRequired, "insufficient_balance", "insufficient_balance", "Insufficient prepaid balance")
		case errors.Is(err, billing.ErrKeyModelNotAllowed):
			writeError(w, http.StatusForbidden, "permission_error", "model_not_allowed_for_key", billing.KeyModelNotAllowedMessage)
		case errors.Is(err, billing.ErrKeyBudgetExceeded):
			writeError(w, http.StatusPaymentRequired, "insufficient_quota", "key_budget_exceeded", billing.KeyBudgetExceededMessage)
		case errors.Is(err, billing.ErrUnlimitedPaced):
			// Slow lane: the request is free but must wait. The gateway
			// holds it for retry_after_ms (bounded) and admits again.
			wait := time.Second
			var pe *billing.UnlimitedPaceError
			if errors.As(err, &pe) && pe.RetryAfter > 0 {
				wait = pe.RetryAfter
			}
			if wait > billing.UnlimitedMaxPaceDebt {
				wait = billing.UnlimitedMaxPaceDebt
			}
			secs := int64((wait + time.Second - 1) / time.Second)
			w.Header().Set("Retry-After", strconv.FormatInt(secs, 10))
			writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": map[string]any{
				"type":           "rate_limit_exceeded",
				"code":           "plan_slow_lane_paced",
				"message":        "Unlimited plan daily full-speed allowance used; slow lane is pacing requests",
				"retry_after_ms": wait.Milliseconds(),
			}})
		case errors.Is(err, billing.ErrUnlimitedSlotsBusy):
			w.Header().Set("Retry-After", "1")
			writeError(w, http.StatusTooManyRequests, "rate_limit_exceeded", "plan_slots_busy", "Unlimited plan concurrent slot limit reached")
		case errors.Is(err, billing.ErrRoutedAllowanceExhausted):
			writeError(w, http.StatusTooManyRequests, "insufficient_quota", "allowance_exhausted", "Daily stake allowance exhausted")
		case errors.Is(err, billing.ErrRoutedBillingUnsupported):
			writeError(w, http.StatusForbidden, "permission_error", "routed_model_billing_unsupported", "Account billing mode is unsupported on routed models")
		case errors.Is(err, billing.ErrRoutedHoldConflict):
			writeError(w, http.StatusConflict, "invalid_request_error", "routed_hold_conflict", err.Error())
		case errors.Is(err, billing.ErrRoutedInvalid):
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", err.Error())
		default:
			s.cfg.Logger.Warn().Err(err).Str("account_id", req.AccountID).Str("request_id", req.RequestID).Msg("routed billing admit failed")
			writeError(w, http.StatusServiceUnavailable, "server_error", "routed_billing_unavailable", "Routed billing unavailable")
		}
		return
	}
	writeJSON(w, http.StatusOK, admitResponse{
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
		WholesaleApplied:            hold.WholesaleApplied,
		UnlimitedApplied:            hold.UnlimitedApplied,
		UnlimitedAgents:             hold.UnlimitedAgents,
		UnlimitedLane:               hold.UnlimitedLane,
		UnlimitedDailyResetMs:       hold.UnlimitedDailyResetMs,
		VideoPricingMode:            hold.VideoPricingMode,
		VideoMaxUnits:               hold.VideoMaxUnits,
		VideoUnitRate:               hold.VideoUnitRate,
		VideoBoundCredits:           hold.VideoBoundCredits,
		VideoRateCardSHA256:         hold.VideoRateCardSHA256,
		VideoVisualIncludedInPrompt: hold.VideoVisualIncludedInPrompt,
	})
}

func (s *Service) handleClose(w http.ResponseWriter, r *http.Request) {
	var req closeRequest
	if err := decodeStrictJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Invalid JSON request body")
		return
	}
	charge, err := s.store.CloseRoutedHold(r.Context(), billing.RoutedCloseInput{
		HoldID:              req.HoldID,
		PromptTokens:        req.PromptTokens,
		CachedPromptTokens:  req.CachedPromptTokens,
		CompletionTokens:    req.CompletionTokens,
		VideoInput:          req.VideoInput,
		UseBound:            req.UseBound,
		SettleReason:        req.SettleReason,
		SupplierOfferID:     req.SupplierOfferID,
		SellerAccountID:     req.SellerAccountID,
		SellerPayoutAddress: req.SellerPayoutAddress,
		SellerEarnedCredits: req.SellerEarnedCredits,
		Now:                 s.now(),
	})
	if err != nil {
		switch {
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
	writeJSON(w, http.StatusOK, closeResponse{
		ChargeID:                  charge.ChargeID,
		HoldID:                    charge.HoldID,
		RequestID:                 charge.RequestID,
		Funding:                   charge.Funding,
		PromptTokens:              charge.PromptTokens,
		CachedPromptTokens:        charge.CachedPromptTokens,
		CompletionTokens:          charge.CompletionTokens,
		VideoPricingMode:          charge.VideoPricingMode,
		VideoBilledUnits:          charge.VideoBilledUnits,
		VideoCredits:              charge.VideoCredits,
		VideoVisualTokensDeducted: charge.VideoVisualTokensDeducted,
		GrossCredits:              charge.GrossCredits,
		USDCChargeCredits:         charge.USDCChargeCredits,
		ProviderCredits:           charge.ProviderCredits,
		OperatorCredits:           charge.OperatorCredits,
		SupplierOfferID:           charge.SupplierOfferID,
		SellerEarnedCredits:       charge.SellerEarnedCredits,
		SettleReason:              charge.SettleReason,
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
