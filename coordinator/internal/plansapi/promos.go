package plansapi

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/auth"
	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/rs/zerolog"
)

const (
	// PromosInternalPrefix mounts buyer-facing internal promo endpoints called by gateway.
	PromosInternalPrefix = "/internal/promos/"

	// AdminPromosPath mounts operator-only promo management and reporting endpoints.
	//	GET  /admin/promos                  list promo codes
	//	POST /admin/promos                  create promo code
	//	GET  /admin/promos/report           per-code redemption & discount report
	//	POST /admin/promos/{code}/disable   disable promo code
	//	POST /admin/promos/{code}/enable    enable promo code
	AdminPromosPath = "/admin/promos"
)

// PromoCouponVerifier checks that a Stripe coupon matches a promo code before persistence.
type PromoCouponVerifier interface {
	VerifyUnlimitedPromoCoupon(ctx context.Context, p billing.PromoCode) error
}

// CryptoAnchorProvider supplies verified chain anchors for crypto promo claims
// so retroactive transfers cannot claim bonuses.
type CryptoAnchorProvider interface {
	CurrentBaseBlockNumber(ctx context.Context) (uint64, error)
	CurrentTronBlockTimestampMs(ctx context.Context) (int64, error)
}

func isSafePromoClaimID(id string) bool {
	if len(id) == 0 || len(id) > 64 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

// PromosInternalDeps injects dependencies for /internal/promos/*.
type PromosInternalDeps struct {
	GatewayServiceToken string
	Store               *billing.Store
	CryptoAnchor        CryptoAnchorProvider
	Logger              zerolog.Logger
	Now                 func() time.Time
}

// PromosInternalHandler serves /internal/promos/*.
type PromosInternalHandler struct {
	deps PromosInternalDeps
}

// NewPromosInternalHandler constructs the internal promo handler.
func NewPromosInternalHandler(deps PromosInternalDeps) *PromosInternalHandler {
	if deps.Now == nil {
		deps.Now = func() time.Time { return time.Now().UTC() }
	}
	return &PromosInternalHandler{deps: deps}
}

func writePromoError(w http.ResponseWriter, err error) bool {
	switch {
	case errors.Is(err, billing.ErrPromoInvalid):
		writeError(w, http.StatusBadRequest, "invalid_request_error", "promo_invalid", "Promo code is invalid or inactive")
	case errors.Is(err, billing.ErrPromoNotStarted):
		writeError(w, http.StatusConflict, "invalid_request_error", "promo_not_started", "Promo code is not active yet")
	case errors.Is(err, billing.ErrPromoExpired):
		writeError(w, http.StatusConflict, "invalid_request_error", "promo_expired", "Promo code has expired")
	case errors.Is(err, billing.ErrPromoUsedUp):
		writeError(w, http.StatusConflict, "invalid_request_error", "promo_used_up", "Promo code redemption limit has been reached")
	case errors.Is(err, billing.ErrPromoTrialUnsupported):
		writeError(w, http.StatusBadRequest, "invalid_request_error", "promo_trial_unsupported", "Promo codes cannot be used with the 24-hour trial")
	case errors.Is(err, billing.ErrPromoFirstPurchaseOnly):
		writeError(w, http.StatusConflict, "invalid_request_error", "promo_first_purchase_only", "Promo code is only valid on a first purchase")
	case errors.Is(err, billing.ErrPromoIneligible):
		writeError(w, http.StatusBadRequest, "invalid_request_error", "promo_ineligible", "Promo code is not eligible for this product or payment method")
	case errors.Is(err, billing.ErrPromoSelfRedeem):
		writeError(w, http.StatusForbidden, "permission_error", "promo_self_redeem", "This promo code cannot be redeemed by its partner account")
	case errors.Is(err, billing.ErrPromoDiscountOutOfBounds):
		writeError(w, http.StatusBadRequest, "invalid_request_error", "promo_discount_out_of_bounds", "Promo discount exceeds allowed bounds")
	case errors.Is(err, billing.ErrPromoDuplicate):
		writeError(w, http.StatusConflict, "invalid_request_error", "promo_duplicate", "Promo code already exists")
	case errors.Is(err, billing.ErrPromoMinDepositNotMet):
		writeError(w, http.StatusBadRequest, "invalid_request_error", "promo_min_deposit_not_met", "Deposit is below the minimum required for this promo code")
	case errors.Is(err, billing.ErrPromoClaimNotFound):
		writeError(w, http.StatusNotFound, "invalid_request_error", "promo_claim_not_found", "Pending promo claim not found")
	default:
		return false
	}
	return true
}

func (h *PromosInternalHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h.deps.GatewayServiceToken == "" || auth.GatewayInternalBearerMatches(r.Header, h.deps.GatewayServiceToken) == auth.BearerKindNone {
		writeError(w, http.StatusUnauthorized, "authentication_error", "unauthorized", "Unauthorized")
		return
	}
	if h.deps.Store == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "promos_unavailable", "Promo service unavailable")
		return
	}
	route := strings.TrimPrefix(r.URL.Path, PromosInternalPrefix)
	switch {
	case route == "validate":
		h.validate(w, r)
	case route == "claim":
		h.claim(w, r)
	case route == "active":
		h.active(w, r)
	case strings.HasPrefix(route, "claim/"):
		claimID := strings.TrimPrefix(route, "claim/")
		if !isSafePromoClaimID(claimID) {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "Invalid promo claim ID")
			return
		}
		h.cancelClaim(w, r, claimID)
	default:
		writeError(w, http.StatusNotFound, "invalid_request_error", "not_found", "Not found")
	}
}

func (h *PromosInternalHandler) validate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	accountID, ok := parseAccountIDHeader(w, r)
	if !ok {
		return
	}
	var req struct {
		Code          string `json:"code"`
		AppliesTo     string `json:"applies_to,omitempty"`
		Mode          string `json:"mode,omitempty"`
		Seats         *int   `json:"seats,omitempty"`
		Rail          string `json:"rail,omitempty"`
		AmountCredits *int64 `json:"amount_credits,omitempty"`
		AmountUSD     string `json:"amount_usd,omitempty"`
	}
	if !decodeUnlimitedBody(w, r, &req) {
		return
	}
	appliesTo := strings.ToLower(strings.TrimSpace(req.AppliesTo))
	if appliesTo == "" {
		appliesTo = billing.PromoAppliesToUnlimited
	}
	switch appliesTo {
	case billing.PromoAppliesToUnlimited:
		seats := 1
		if req.Seats != nil {
			seats = *req.Seats
		}
		res, err := h.deps.Store.ValidateUnlimitedPromo(r.Context(), accountID, req.Code, req.Mode, seats, h.deps.Now())
		if err != nil {
			if writePromoError(w, err) {
				return
			}
			if errors.Is(err, billing.ErrPlanInvalidInput) {
				writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "Invalid request")
				return
			}
			h.deps.Logger.Warn().Err(err).Str("account_id", accountID).Msg("promo validate failed")
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "promos_unavailable", "Could not validate promo code")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"valid":          true,
			"code":           res.Code,
			"kind":           res.Kind,
			"applies_to":     res.AppliesTo,
			"mode":           res.Mode,
			"seats":          res.Seats,
			"subtotal_cents": res.SubtotalCents,
			"discount_cents": res.DiscountCents,
			"net_cents":      res.NetCents,
		})
	case billing.PromoAppliesToPaygTopUp:
		depositCredits, err := parsePromoDepositCredits(req.AmountCredits, req.AmountUSD)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "Invalid deposit amount")
			return
		}
		res, err := h.deps.Store.ValidatePaygPromo(r.Context(), accountID, req.Code, req.Rail, depositCredits, h.deps.Now())
		if err != nil {
			if writePromoError(w, err) {
				return
			}
			if errors.Is(err, billing.ErrPlanInvalidInput) {
				writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "Invalid request")
				return
			}
			h.deps.Logger.Warn().Err(err).Str("account_id", accountID).Msg("promo payg validate failed")
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "promos_unavailable", "Could not validate promo code")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"valid":               true,
			"code":                res.Code,
			"kind":                res.Kind,
			"applies_to":          res.AppliesTo,
			"rail":                res.Rail,
			"deposit_credits":     res.DepositCredits,
			"bonus_credits":       res.BonusCredits,
			"bonus_bps":           res.BonusBps,
			"min_deposit_credits": res.MinDepositCredits,
			"max_bonus_credits":   res.MaxBonusCredits,
		})
	default:
		writePromoError(w, billing.ErrPromoIneligible)
	}
}

func parsePromoDepositCredits(amountCredits *int64, amountUSD string) (int64, error) {
	usd := strings.TrimSpace(amountUSD)
	if amountCredits != nil && *amountCredits < 0 {
		return 0, billing.ErrPlanInvalidInput
	}
	var parsedUSD int64
	if usd != "" {
		var err error
		parsedUSD, err = billing.ParseUSDC(usd)
		if err != nil || parsedUSD < 0 {
			return 0, billing.ErrPlanInvalidInput
		}
	}
	if amountCredits != nil && usd != "" {
		if *amountCredits != parsedUSD {
			return 0, billing.ErrPlanInvalidInput
		}
		return *amountCredits, nil
	}
	if amountCredits != nil {
		return *amountCredits, nil
	}
	if usd != "" {
		return parsedUSD, nil
	}
	return 0, nil
}

func (h *PromosInternalHandler) claim(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	accountID, ok := parseAccountIDHeader(w, r)
	if !ok {
		return
	}
	var req struct {
		Code string `json:"code"`
		Rail string `json:"rail"`
	}
	if !decodeUnlimitedBody(w, r, &req) {
		return
	}
	rail := strings.ToLower(strings.TrimSpace(req.Rail))
	if rail != billing.PromoRailBaseUSDC && rail != billing.PromoRailTronTRC20 {
		writePromoError(w, billing.ErrPromoIneligible)
		return
	}
	now := h.deps.Now().UTC()
	// Pre-validate eligibility and check idempotent claim reuse in SQLite before
	// fanning out to external Base/Tron RPCs.
	validated, err := h.deps.Store.ValidatePaygPromo(r.Context(), accountID, req.Code, rail, 0, now)
	if err != nil {
		if writePromoError(w, err) {
			return
		}
		if errors.Is(err, billing.ErrPlanInvalidInput) {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "Invalid request")
			return
		}
		h.deps.Logger.Warn().Err(err).Str("account_id", accountID).Msg("promo claim pre-check failed")
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "promos_unavailable", "Could not validate promo code")
		return
	}
	if active, aErr := h.deps.Store.ListActiveCryptoPromoClaims(r.Context(), accountID, now); aErr == nil {
		for _, c := range active {
			if c.Rail == rail && c.PromoCode == validated.Code {
				writeJSON(w, http.StatusCreated, c)
				return
			}
		}
	}
	if h.deps.CryptoAnchor == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "promos_unavailable", "Crypto chain anchor unavailable")
		return
	}
	var baseFromBlock uint64
	var tronCreatedAtMs int64
	switch rail {
	case billing.PromoRailBaseUSDC:
		blk, err := h.deps.CryptoAnchor.CurrentBaseBlockNumber(r.Context())
		if err != nil || blk == 0 {
			h.deps.Logger.Warn().Err(err).Str("account_id", accountID).Msg("promo claim base anchor failed")
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "promos_unavailable", "Could not anchor promo claim to Base chain")
			return
		}
		baseFromBlock = blk
	case billing.PromoRailTronTRC20:
		headTS, err := h.deps.CryptoAnchor.CurrentTronBlockTimestampMs(r.Context())
		if err != nil || headTS <= 0 {
			h.deps.Logger.Warn().Err(err).Str("account_id", accountID).Msg("promo claim tron anchor failed")
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "promos_unavailable", "Could not anchor promo claim to Tron chain")
			return
		}
		tronCreatedAtMs = max(now.UnixMilli(), headTS)
	}
	claim, err := h.deps.Store.CreateCryptoPromoClaim(r.Context(), accountID, validated.Code, rail, baseFromBlock, tronCreatedAtMs, billing.DefaultCryptoPromoClaimTTL, now)
	if err != nil {
		if writePromoError(w, err) {
			return
		}
		if errors.Is(err, billing.ErrPlanInvalidInput) {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "Invalid request")
			return
		}
		h.deps.Logger.Warn().Err(err).Str("account_id", accountID).Msg("promo claim create failed")
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "promos_unavailable", "Could not create promo claim")
		return
	}
	writeJSON(w, http.StatusCreated, claim)
}

func (h *PromosInternalHandler) active(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	accountID, ok := parseAccountIDHeader(w, r)
	if !ok {
		return
	}
	claims, err := h.deps.Store.ListActiveCryptoPromoClaims(r.Context(), accountID, h.deps.Now().UTC())
	if err != nil {
		if errors.Is(err, billing.ErrPlanInvalidInput) {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "Invalid request")
			return
		}
		h.deps.Logger.Warn().Err(err).Str("account_id", accountID).Msg("promo active list failed")
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "promos_unavailable", "Could not list active promo claims")
		return
	}
	pendingGrants, err := h.deps.Store.ListPendingStripePromoGrants(r.Context(), accountID)
	if err != nil {
		h.deps.Logger.Warn().Err(err).Str("account_id", accountID).Msg("promo pending grants list failed")
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "promos_unavailable", "Could not list pending promo grants")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"claims":         claims,
		"pending_grants": pendingGrants,
	})
}

func (h *PromosInternalHandler) cancelClaim(w http.ResponseWriter, r *http.Request, claimID string) {
	if r.Method != http.MethodDelete {
		w.Header().Set("Allow", http.MethodDelete)
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	accountID, ok := parseAccountIDHeader(w, r)
	if !ok {
		return
	}
	if err := h.deps.Store.CancelCryptoPromoClaim(r.Context(), accountID, claimID, h.deps.Now().UTC()); err != nil {
		if writePromoError(w, err) {
			return
		}
		if errors.Is(err, billing.ErrPlanInvalidInput) {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "Invalid request")
			return
		}
		h.deps.Logger.Warn().Err(err).Str("account_id", accountID).Str("claim_id", claimID).Msg("promo claim cancel failed")
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "promos_unavailable", "Could not cancel promo claim")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"cancelled": true, "claim_id": claimID})
}

// PromosAdminDeps injects dependencies for /admin/promos*.
type PromosAdminDeps struct {
	OperatorKey    string
	Store          *billing.Store
	CouponVerifier PromoCouponVerifier
	Logger         zerolog.Logger
	Now            func() time.Time
}

// PromosAdminHandler serves /admin/promos*.
type PromosAdminHandler struct {
	deps PromosAdminDeps
}

// NewPromosAdminHandler constructs the operator promo handler.
func NewPromosAdminHandler(deps PromosAdminDeps) *PromosAdminHandler {
	if deps.Now == nil {
		deps.Now = func() time.Time { return time.Now().UTC() }
	}
	return &PromosAdminHandler{deps: deps}
}

func (h *PromosAdminHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.TrimSpace(h.deps.OperatorKey) == "" || !auth.OperatorOnlyBearerMatches(r.Header, h.deps.OperatorKey) {
		writeError(w, http.StatusUnauthorized, "authentication_error", "unauthorized", "operator bearer token required")
		return
	}
	if h.deps.Store == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "promos_unavailable", "Promos service unavailable")
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, AdminPromosPath)
	if rest == r.URL.Path || (rest != "" && rest[0] != '/') {
		writeError(w, http.StatusNotFound, "invalid_request_error", "not_found", "Not found")
		return
	}
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) == 1 && parts[0] == "" {
		parts = nil
	}
	switch {
	case len(parts) == 0 && r.Method == http.MethodGet:
		h.list(w, r)
	case len(parts) == 0 && r.Method == http.MethodPost:
		h.create(w, r)
	case len(parts) == 1 && parts[0] == "report" && r.Method == http.MethodGet:
		h.report(w, r)
	case len(parts) == 2 && parts[1] == "disable" && r.Method == http.MethodPost:
		h.setActive(w, r, parts[0], false)
	case len(parts) == 2 && parts[1] == "enable" && r.Method == http.MethodPost:
		h.setActive(w, r, parts[0], true)
	case len(parts) <= 2:
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
	default:
		writeError(w, http.StatusNotFound, "invalid_request_error", "not_found", "Not found")
	}
}

func (h *PromosAdminHandler) list(w http.ResponseWriter, r *http.Request) {
	codes, err := h.deps.Store.ListPromoCodes(r.Context())
	if err != nil {
		h.deps.Logger.Warn().Err(err).Msg("admin promos list failed")
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "promos_unavailable", "Could not list promo codes")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"promo_codes": codes})
}

func (h *PromosAdminHandler) report(w http.ResponseWriter, r *http.Request) {
	rows, err := h.deps.Store.GetPromoCodeReport(r.Context(), h.deps.Now())
	if err != nil {
		h.deps.Logger.Warn().Err(err).Msg("admin promos report failed")
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "promos_unavailable", "Could not load promo report")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"report": rows})
}

func (h *PromosAdminHandler) create(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Code                     string `json:"code"`
		Kind                     string `json:"kind"`
		AppliesTo                string `json:"applies_to,omitempty"`
		AllowedRails             string `json:"allowed_rails,omitempty"`
		DiscountBps              int64  `json:"discount_bps,omitempty"`
		DiscountCents            int64  `json:"discount_cents,omitempty"`
		BonusBps                 int64  `json:"bonus_bps,omitempty"`
		BonusCredits             int64  `json:"bonus_credits,omitempty"`
		MinDepositCredits        int64  `json:"min_deposit_credits,omitempty"`
		MaxBonusCredits          int64  `json:"max_bonus_credits,omitempty"`
		MaxRedemptionsTotal      *int64 `json:"max_redemptions_total,omitempty"`
		MaxRedemptionsPerAccount *int64 `json:"max_redemptions_per_account,omitempty"`
		StartsAtUTC              string `json:"starts_at_utc,omitempty"`
		ExpiresAtUTC             string `json:"expires_at_utc,omitempty"`
		FirstPurchaseOnly        bool   `json:"first_purchase_only,omitempty"`
		StripeCouponID           string `json:"stripe_coupon_id,omitempty"`
		PartnerCode              string `json:"partner_code,omitempty"`
		BlockPartnerSelfRedeem   *bool  `json:"block_partner_self_redeem,omitempty"`
		Active                   *bool  `json:"active,omitempty"`
	}
	if !decodeUnlimitedBody(w, r, &req) {
		return
	}
	in := billing.CreatePromoCodeInput{
		Code:                     req.Code,
		Kind:                     req.Kind,
		AppliesTo:                req.AppliesTo,
		AllowedRails:             req.AllowedRails,
		DiscountBps:              req.DiscountBps,
		DiscountCents:            req.DiscountCents,
		BonusBps:                 req.BonusBps,
		BonusCredits:             req.BonusCredits,
		MinDepositCredits:        req.MinDepositCredits,
		MaxBonusCredits:          req.MaxBonusCredits,
		MaxRedemptionsTotal:      req.MaxRedemptionsTotal,
		MaxRedemptionsPerAccount: req.MaxRedemptionsPerAccount,
		StartsAtUTC:              req.StartsAtUTC,
		ExpiresAtUTC:             req.ExpiresAtUTC,
		FirstPurchaseOnly:        req.FirstPurchaseOnly,
		StripeCouponID:           req.StripeCouponID,
		PartnerCode:              req.PartnerCode,
		BlockPartnerSelfRedeem:   req.BlockPartnerSelfRedeem,
		Active:                   req.Active,
	}
	validated, err := billing.ValidateCreatePromoCodeInput(in)
	if err != nil {
		if writePromoError(w, err) {
			return
		}
		if errors.Is(err, billing.ErrPlanInvalidInput) {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "Invalid promo code fields")
			return
		}
		h.deps.Logger.Warn().Err(err).Msg("admin promo validation failed")
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "Invalid promo code fields")
		return
	}
	if validated.Kind == billing.PromoKindStripePercentOff || validated.Kind == billing.PromoKindStripeAmountOff {
		if h.deps.CouponVerifier == nil {
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "promos_unavailable", "Stripe coupon verifier unavailable")
			return
		}
		if err := h.deps.CouponVerifier.VerifyUnlimitedPromoCoupon(r.Context(), validated); err != nil {
			if writePromoError(w, err) {
				return
			}
			h.deps.Logger.Warn().Err(err).Str("code", validated.Code).Msg("admin promo coupon verification failed")
			writeError(w, http.StatusBadGateway, "api_error", "stripe_upstream_error", "Could not verify Stripe coupon")
			return
		}
	}
	created, err := h.deps.Store.CreatePromoCode(r.Context(), in, h.deps.Now())
	if err != nil {
		if writePromoError(w, err) {
			return
		}
		if errors.Is(err, billing.ErrPlanInvalidInput) {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "Invalid promo code fields")
			return
		}
		h.deps.Logger.Warn().Err(err).Msg("admin promo create failed")
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "promos_unavailable", "Could not create promo code")
		return
	}
	writeJSON(w, http.StatusCreated, created)
}

func (h *PromosAdminHandler) setActive(w http.ResponseWriter, r *http.Request, code string, active bool) {
	updated, err := h.deps.Store.SetPromoCodeActive(r.Context(), code, active, h.deps.Now())
	if err != nil {
		if writePromoError(w, err) {
			return
		}
		h.deps.Logger.Warn().Err(err).Str("code", code).Msg("admin promo toggle failed")
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "promos_unavailable", "Could not update promo code")
		return
	}
	writeJSON(w, http.StatusOK, updated)
}
