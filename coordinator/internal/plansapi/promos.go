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

// PromosInternalDeps injects dependencies for /internal/promos/*.
type PromosInternalDeps struct {
	GatewayServiceToken string
	Store               *billing.Store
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
	if route != "validate" {
		writeError(w, http.StatusNotFound, "invalid_request_error", "not_found", "Not found")
		return
	}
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
		Code      string `json:"code"`
		AppliesTo string `json:"applies_to,omitempty"`
		Mode      string `json:"mode"`
		Seats     *int   `json:"seats,omitempty"`
	}
	if !decodeUnlimitedBody(w, r, &req) {
		return
	}
	appliesTo := strings.ToLower(strings.TrimSpace(req.AppliesTo))
	if appliesTo == "" {
		appliesTo = billing.PromoAppliesToUnlimited
	}
	if appliesTo != billing.PromoAppliesToUnlimited {
		writePromoError(w, billing.ErrPromoIneligible)
		return
	}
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
		MaxRedemptionsTotal      *int64 `json:"max_redemptions_total,omitempty"`
		MaxRedemptionsPerAccount *int64 `json:"max_redemptions_per_account,omitempty"`
		StartsAtUTC              string `json:"starts_at_utc,omitempty"`
		ExpiresAtUTC             string `json:"expires_at_utc,omitempty"`
		FirstPurchaseOnly        bool   `json:"first_purchase_only,omitempty"`
		StripeCouponID           string `json:"stripe_coupon_id"`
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
