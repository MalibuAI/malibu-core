package plansapi

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/mail"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/prepaid"
)

// UnlimitedCard opens and manages Unlimited card subscriptions in Stripe
// (implemented by prepaid.Service).
type UnlimitedCard interface {
	CreateUnlimitedCheckout(ctx context.Context, req prepaid.UnlimitedCheckoutRequest) (prepaid.UnlimitedCheckoutResult, error)
	CancelUnlimited(ctx context.Context, accountID string) error
	ResumeUnlimited(ctx context.Context, accountID string) error
	ChangeUnlimitedSeats(ctx context.Context, accountID string, seats int) (string, error)
	CreateUnlimitedPortal(ctx context.Context, accountID, returnURL string) (string, error)
}

const (
	unlimitedRedirectOrigin    = "https://malibu.tech"
	unlimitedDefaultSuccessURL = unlimitedRedirectOrigin + "/console/balance/?plan=unlimited&checkout=success"
	unlimitedDefaultCancelURL  = unlimitedRedirectOrigin + "/console/balance/?plan=unlimited&checkout=cancel"
	unlimitedDefaultReturnURL  = unlimitedRedirectOrigin + "/console/balance/?plan=unlimited"
	unlimitedRedirectMaxLen    = 512
)

var (
	unlimitedSrcPattern      = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,48}$`)
	unlimitedReferralPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
)

// validUnlimitedRedirectURL accepts only https://malibu.tech URLs: no other
// host, port, userinfo or fragment, and an absolute path.
func validUnlimitedRedirectURL(raw string) bool {
	if raw == "" || len(raw) > unlimitedRedirectMaxLen || strings.ContainsAny(raw, "\\\r\n\t ") {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host != "malibu.tech" || u.User != nil || u.Opaque != "" || u.Fragment != "" || u.RawFragment != "" {
		return false
	}
	return strings.HasPrefix(u.EscapedPath(), "/") && !strings.HasPrefix(u.EscapedPath(), "//")
}

const buyerEmailMaxLen = 254

// buyerEmailFromHeader returns the single, well-formed buyer email the
// gateway sent, or "" when there is none or it is malformed. A bad value
// never blocks checkout: the Customer is then created without an email.
func buyerEmailFromHeader(r *http.Request) string {
	vals := r.Header.Values(BuyerEmailHeader)
	if len(vals) != 1 {
		return ""
	}
	email := vals[0]
	if email == "" || len(email) > buyerEmailMaxLen || email != strings.TrimSpace(email) || strings.Count(email, "@") != 1 {
		return ""
	}
	for _, c := range email {
		if c <= ' ' || c == 0x7f || c == '<' || c == '>' || c == ',' || c == '"' {
			return ""
		}
	}
	addr, err := mail.ParseAddress(email)
	if err != nil || addr.Address != email {
		return ""
	}
	return email
}

func (h *Handler) serveUnlimited(w http.ResponseWriter, r *http.Request, route string) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	accountID, ok := parseAccountIDHeader(w, r)
	if !ok {
		return
	}
	switch route {
	case "checkout":
		h.handleUnlimitedCheckout(w, r, accountID)
	case "cancel":
		h.handleUnlimitedRenewal(w, r, accountID, "cancel")
	case "resume":
		h.handleUnlimitedRenewal(w, r, accountID, "resume")
	case "seats":
		h.handleUnlimitedSeats(w, r, accountID)
	case "portal":
		h.handleUnlimitedPortal(w, r, accountID)
	case "activate":
		h.handleUnlimitedActivate(w, r, accountID)
	default:
		writeError(w, http.StatusNotFound, "invalid_request_error", "not_found", "Not found")
	}
}

// decodeUnlimitedBody decodes an optional JSON object body (empty allowed)
// and writes the error response itself.
func decodeUnlimitedBody(w http.ResponseWriter, r *http.Request, dst any) bool {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBodyBytes))
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large", "Request body too large")
			return false
		}
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid JSON body")
		return false
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return true
	}
	if err := decodeJSON(bytes.NewReader(raw), dst); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid JSON body")
		return false
	}
	return true
}

func (h *Handler) cardUnavailable(w http.ResponseWriter) bool {
	if h.deps.Card == nil {
		writeError(w, http.StatusServiceUnavailable, "server_error", "plan_checkout_unavailable", "Card subscriptions are not available")
		return true
	}
	return false
}

func (h *Handler) writeCardError(w http.ResponseWriter, accountID, op string, err error) {
	if writePromoError(w, err) {
		return
	}
	var paused *billing.CardPaymentsPausedError
	switch {
	case errors.As(err, &paused):
		writeError(w, http.StatusForbidden, "permission_error", billing.CardPaymentsPausedCode, paused.Message())
	case errors.Is(err, billing.ErrPlanInvalidInput):
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "Invalid request")
	case errors.Is(err, billing.ErrPlanIdempotencyConflict):
		writeError(w, http.StatusConflict, "invalid_request_error", "idempotency_conflict", "Idempotency key was already used with different request parameters")
	case errors.Is(err, billing.ErrUnlimitedSalesClosed):
		writeError(w, http.StatusServiceUnavailable, "server_error", "plan_sales_closed", "Unlimited plan sales are paused")
	case errors.Is(err, billing.ErrUnlimitedModeUnavailable):
		writeError(w, http.StatusConflict, "invalid_request_error", "mode_unavailable", "This Unlimited plan billing option is not available")
	case errors.Is(err, billing.ErrUnlimitedTrialUsed):
		writeError(w, http.StatusConflict, "invalid_request_error", "trial_already_used", "The Unlimited plan trial has already been used")
	case errors.Is(err, billing.ErrUnlimitedStripeSubscriptionActive), errors.Is(err, billing.ErrUnlimitedBalancePeriodActive):
		writeError(w, http.StatusConflict, "invalid_request_error", "plan_already_active", "The Unlimited plan is already active")
	case errors.Is(err, billing.ErrUnlimitedSoldOut):
		writeError(w, http.StatusConflict, "invalid_request_error", "plan_sold_out", "The Unlimited plan is at capacity; try again later")
	case errors.Is(err, billing.ErrStripeCardsDisabled):
		writeError(w, http.StatusForbidden, "permission_error", "card_payments_disabled", "Card payments are not available for this account")
	case errors.Is(err, billing.ErrStripeAccountFrozen):
		writeError(w, http.StatusForbidden, "permission_error", "stripe_account_frozen", "Card payments are suspended while this account is under payment review")
	case errors.Is(err, billing.ErrUnlimitedSeatsInTrial):
		writeError(w, http.StatusConflict, "invalid_request_error", "seats_unavailable_in_trial", "Seats can change once the trial has ended")
	case errors.Is(err, prepaid.ErrUnlimitedNoSubscription):
		writeError(w, http.StatusNotFound, "invalid_request_error", "plan_not_found", "No active Unlimited card subscription")
	case errors.Is(err, prepaid.ErrUnlimitedNotResumable):
		writeError(w, http.StatusConflict, "invalid_request_error", "plan_not_resumable", "Renewal cannot be turned back on for this subscription")
	case errors.Is(err, prepaid.ErrUnlimitedNoCustomer):
		writeError(w, http.StatusNotFound, "invalid_request_error", "billing_portal_unavailable", "No card billing account yet")
	case errors.Is(err, prepaid.ErrUnlimitedCardUnavailable), errors.Is(err, billing.ErrUnlimitedCardRevocationOff):
		writeError(w, http.StatusServiceUnavailable, "server_error", "plan_checkout_unavailable", "Card subscriptions are not available")
	case errors.Is(err, prepaid.ErrStripeUpstream):
		h.deps.Logger.Warn().Err(err).Str("account_id", accountID).Str("op", op).Msg("unlimited card stripe call failed")
		writeError(w, http.StatusBadGateway, "api_error", "stripe_upstream_error", "Could not reach the card processor")
	default:
		h.deps.Logger.Warn().Err(err).Str("account_id", accountID).Str("op", op).Msg("unlimited card request failed")
		writeError(w, http.StatusServiceUnavailable, "server_error", "plans_unavailable", "Could not complete the request")
	}
}

type unlimitedAdAttributionInput struct {
	UTMSource        string `json:"utm_source,omitempty"`
	UTMMedium        string `json:"utm_medium,omitempty"`
	UTMCampaign      string `json:"utm_campaign,omitempty"`
	UTMContent       string `json:"utm_content,omitempty"`
	UTMTerm          string `json:"utm_term,omitempty"`
	GCLID            string `json:"gclid,omitempty"`
	WBRAID           string `json:"wbraid,omitempty"`
	GBRAID           string `json:"gbraid,omitempty"`
	FBCLID           string `json:"fbclid,omitempty"`
	RdtCID           string `json:"rdt_cid,omitempty"`
	TwCLID           string `json:"twclid,omitempty"`
	FBP              string `json:"fbp,omitempty"`
	UnderscoreFBP    string `json:"_fbp,omitempty"`
	FBC              string `json:"fbc,omitempty"`
	UnderscoreFBC    string `json:"_fbc,omitempty"`
	LandingPath      string `json:"landing_path,omitempty"`
	ClickedAtMs      int64  `json:"clicked_at_ms,omitempty"`
	MarketingConsent *bool  `json:"marketing_consent,omitempty"`
}

func buyerClientIPFromHeader(r *http.Request) string {
	vals := r.Header.Values(BuyerClientIPHeader)
	if len(vals) != 1 {
		return ""
	}
	return strings.TrimSpace(vals[0])
}

func (a *unlimitedAdAttributionInput) toBilling(userAgent, clientIP string) *billing.AdCheckoutAttribution {
	if a == nil {
		return nil
	}
	fbp := a.FBP
	if strings.TrimSpace(fbp) == "" {
		fbp = a.UnderscoreFBP
	}
	fbc := a.FBC
	if strings.TrimSpace(fbc) == "" {
		fbc = a.UnderscoreFBC
	}
	consentExplicit := a.MarketingConsent != nil
	consent := false
	if consentExplicit {
		consent = *a.MarketingConsent
	}
	rec := billing.SanitizeAdAttribution(billing.AdCheckoutAttribution{
		UTMSource:        a.UTMSource,
		UTMMedium:        a.UTMMedium,
		UTMCampaign:      a.UTMCampaign,
		UTMContent:       a.UTMContent,
		UTMTerm:          a.UTMTerm,
		GCLID:            a.GCLID,
		WBRAID:           a.WBRAID,
		GBRAID:           a.GBRAID,
		FBCLID:           a.FBCLID,
		RdtCID:           a.RdtCID,
		TwCLID:           a.TwCLID,
		FBP:              fbp,
		FBC:              fbc,
		LandingPath:      a.LandingPath,
		ClickedAtMs:      a.ClickedAtMs,
		MarketingConsent: consent,
		ConsentExplicit:  consentExplicit,
		UserAgent:        userAgent,
		ClientIP:         clientIP,
	})
	return &rec
}

func (h *Handler) handleUnlimitedCheckout(w http.ResponseWriter, r *http.Request, accountID string) {
	var req struct {
		Mode         string                       `json:"mode"`
		Seats        *int                         `json:"seats,omitempty"`
		Src          string                       `json:"src,omitempty"`
		ReferralCode string                       `json:"referral_code,omitempty"`
		PromoCode    string                       `json:"promo_code,omitempty"`
		SuccessURL   string                       `json:"success_url,omitempty"`
		CancelURL    string                       `json:"cancel_url,omitempty"`
		Attribution  *unlimitedAdAttributionInput `json:"attribution,omitempty"`
	}
	if !decodeUnlimitedBody(w, r, &req) {
		return
	}
	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	if mode != billing.UnlimitedModeTrial && mode != billing.UnlimitedModeMonthly && mode != billing.UnlimitedModeAnnual {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_mode", "mode must be trial, monthly or annual")
		return
	}
	seats := 1
	if req.Seats != nil {
		seats = *req.Seats
	}
	if seats < 1 || seats > billing.UnlimitedMaxAgents || (mode == billing.UnlimitedModeTrial && seats != 1) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_seats", fmt.Sprintf("seats must be between 1 and %d (1 for the trial)", billing.UnlimitedMaxAgents))
		return
	}
	src, ref := strings.TrimSpace(req.Src), strings.TrimSpace(req.ReferralCode)
	if (src != "" && !unlimitedSrcPattern.MatchString(src)) || (ref != "" && !unlimitedReferralPattern.MatchString(ref)) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_attribution", "src or referral_code has invalid characters")
		return
	}
	promoCode := billing.NormalizePromoCode(req.PromoCode)
	if promoCode != "" && mode == billing.UnlimitedModeTrial {
		writePromoError(w, billing.ErrPromoTrialUnsupported)
		return
	}
	if promoCode != "" && !billing.PromoCodePattern.MatchString(promoCode) {
		writePromoError(w, billing.ErrPromoInvalid)
		return
	}
	success, cancel := strings.TrimSpace(req.SuccessURL), strings.TrimSpace(req.CancelURL)
	if success == "" {
		success = unlimitedDefaultSuccessURL
	}
	if cancel == "" {
		cancel = unlimitedDefaultCancelURL
	}
	if !validUnlimitedRedirectURL(success) || !validUnlimitedRedirectURL(cancel) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_redirect_url", "success_url and cancel_url must be "+unlimitedRedirectOrigin+" URLs")
		return
	}
	if h.cardUnavailable(w) {
		return
	}
	res, err := h.deps.Card.CreateUnlimitedCheckout(r.Context(), prepaid.UnlimitedCheckoutRequest{
		AccountID: accountID, Mode: mode, Seats: seats, Src: src, ReferralCode: ref,
		PromoCode: promoCode, IdempotencyKey: strings.TrimSpace(r.Header.Get("Idempotency-Key")),
		SuccessURL: success, CancelURL: cancel,
		BuyerEmail:  buyerEmailFromHeader(r),
		Attribution: req.Attribution.toBilling(r.UserAgent(), buyerClientIPFromHeader(r)),
	})
	if err != nil {
		h.writeCardError(w, accountID, "checkout", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"checkout_url": res.URL,
		"session_id":   res.SessionID,
		"mode":         mode,
		"seats":        seats,
	})
}

func (h *Handler) writeSummary(w http.ResponseWriter, accountID string, now time.Time, r *http.Request) (billing.PlanAccountSummary, bool) {
	summary, err := h.deps.Store.GetPlanAccountSummary(r.Context(), accountID, now)
	if err != nil {
		h.deps.Logger.Warn().Err(err).Str("account_id", accountID).Msg("plans summary lookup failed")
		writeError(w, http.StatusServiceUnavailable, "server_error", "plans_unavailable", "Could not load plan summary")
		return billing.PlanAccountSummary{}, false
	}
	return summary, true
}

// handleUnlimitedRenewal turns renewal off (cancel) or back on (resume).
func (h *Handler) handleUnlimitedRenewal(w http.ResponseWriter, r *http.Request, accountID, op string) {
	var req struct{}
	if !decodeUnlimitedBody(w, r, &req) || h.cardUnavailable(w) {
		return
	}
	change := h.deps.Card.CancelUnlimited
	if op == "resume" {
		change = h.deps.Card.ResumeUnlimited
	}
	if err := change(r.Context(), accountID); err != nil {
		h.writeCardError(w, accountID, op, err)
		return
	}
	if summary, ok := h.writeSummary(w, accountID, h.deps.Now(), r); ok {
		writeJSON(w, http.StatusOK, summary)
	}
}

func (h *Handler) handleUnlimitedSeats(w http.ResponseWriter, r *http.Request, accountID string) {
	var req struct {
		Seats int `json:"seats"`
	}
	if !decodeUnlimitedBody(w, r, &req) {
		return
	}
	if req.Seats < 1 || req.Seats > billing.UnlimitedMaxAgents {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_seats", fmt.Sprintf("seats must be between 1 and %d", billing.UnlimitedMaxAgents))
		return
	}
	if h.cardUnavailable(w) {
		return
	}
	status, err := h.deps.Card.ChangeUnlimitedSeats(r.Context(), accountID, req.Seats)
	if err != nil {
		h.writeCardError(w, accountID, "seats", err)
		return
	}
	if summary, ok := h.writeSummary(w, accountID, h.deps.Now(), r); ok {
		writeJSON(w, http.StatusOK, map[string]any{"seats_status": status, "plans": summary})
	}
}

func (h *Handler) handleUnlimitedPortal(w http.ResponseWriter, r *http.Request, accountID string) {
	var req struct {
		ReturnURL string `json:"return_url,omitempty"`
	}
	if !decodeUnlimitedBody(w, r, &req) {
		return
	}
	ret := strings.TrimSpace(req.ReturnURL)
	if ret == "" {
		ret = unlimitedDefaultReturnURL
	}
	if !validUnlimitedRedirectURL(ret) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_redirect_url", "return_url must be an "+unlimitedRedirectOrigin+" URL")
		return
	}
	if h.cardUnavailable(w) {
		return
	}
	u, err := h.deps.Card.CreateUnlimitedPortal(r.Context(), accountID, ret)
	if err != nil {
		h.writeCardError(w, accountID, "portal", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"portal_url": u})
}

// handleUnlimitedActivate buys one 30-day period from balance (card top-ups,
// Base USDC or Tron USDT), the same as POST subscribe with tier unlimited.
func (h *Handler) handleUnlimitedActivate(w http.ResponseWriter, r *http.Request, accountID string) {
	var req struct {
		Seats *int `json:"seats,omitempty"`
	}
	if !decodeUnlimitedBody(w, r, &req) {
		return
	}
	agents := 0
	if req.Seats != nil {
		agents = *req.Seats
		if agents < 1 || agents > billing.UnlimitedMaxAgents {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_seats", fmt.Sprintf("seats must be between 1 and %d", billing.UnlimitedMaxAgents))
			return
		}
	}
	h.handleSubscribeUnlimited(w, r, accountID, agents, false, strings.TrimSpace(r.Header.Get("Idempotency-Key")), h.deps.Now())
}
