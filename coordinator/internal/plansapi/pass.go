package plansapi

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/auth"
	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/prepaid"
	"github.com/rs/zerolog"
)

// AdminPassRevokePath revokes a Malibu Pass subscription on the operator surface.
const AdminPassRevokePath = "/admin/plans/pass/revoke"

// AdminPassPacePath updates or clears abuse_pace_tier on the operator surface.
const AdminPassPacePath = "/admin/plans/pass/pace"

// PassInviteCodeHeader carries a Pass invite code out of URL query logs.
const PassInviteCodeHeader = "X-Malibu-Invite-Code"

// PassCard manages Malibu Pass subscriptions and operator revocation in Stripe
// (implemented by prepaid.Service).
type PassCard interface {
	CreatePassCheckout(ctx context.Context, req prepaid.PassCheckoutRequest) (prepaid.UnlimitedCheckoutResult, error)
	CancelPass(ctx context.Context, accountID string) error
	SetPassCancelAtPeriodEnd(ctx context.Context, subID string, cancel bool) error
	RevokePassAtStripe(ctx context.Context, in billing.PassRevokeInput) (billing.PassRevokeResult, bool, bool, error)
}

const (
	passDefaultSuccessURL = unlimitedRedirectOrigin + "/console/balance/?plan=pass&checkout=success"
	passDefaultCancelURL  = unlimitedRedirectOrigin + "/console/balance/?plan=pass&checkout=cancel"

	passInviteCheckWindow    = 10 * time.Minute
	passInviteCheckMaxPerKey = 5
	passInviteCheckMaxKeys   = 2048
)

var passInviteCheckLimiter struct {
	mu      sync.Mutex
	buckets map[string][]time.Time
}

func allowPassInviteCheck(accountID string, now time.Time) bool {
	passInviteCheckLimiter.mu.Lock()
	defer passInviteCheckLimiter.mu.Unlock()
	if passInviteCheckLimiter.buckets == nil {
		passInviteCheckLimiter.buckets = make(map[string][]time.Time)
	}
	cutoff := now.Add(-passInviteCheckWindow)
	if _, exists := passInviteCheckLimiter.buckets[accountID]; !exists && len(passInviteCheckLimiter.buckets) >= passInviteCheckMaxKeys {
		for k, ts := range passInviteCheckLimiter.buckets {
			kept := ts[:0]
			for _, t := range ts {
				if t.After(cutoff) {
					kept = append(kept, t)
				}
			}
			if len(kept) == 0 {
				delete(passInviteCheckLimiter.buckets, k)
			} else {
				passInviteCheckLimiter.buckets[k] = kept
			}
		}
		if len(passInviteCheckLimiter.buckets) >= passInviteCheckMaxKeys {
			var oldestKey string
			var oldestTime time.Time
			for k, ts := range passInviteCheckLimiter.buckets {
				var latest time.Time
				if len(ts) > 0 {
					latest = ts[len(ts)-1]
				}
				if oldestKey == "" || latest.Before(oldestTime) {
					oldestKey = k
					oldestTime = latest
				}
			}
			if oldestKey != "" {
				delete(passInviteCheckLimiter.buckets, oldestKey)
			}
		}
	}
	ts := passInviteCheckLimiter.buckets[accountID]
	kept := ts[:0]
	for _, t := range ts {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	if len(kept) >= passInviteCheckMaxPerKey {
		passInviteCheckLimiter.buckets[accountID] = kept
		return false
	}
	passInviteCheckLimiter.buckets[accountID] = append(kept, now)
	return true
}

func (h *Handler) servePass(w http.ResponseWriter, r *http.Request, route string) {
	accountID, ok := parseAccountIDHeader(w, r)
	if !ok {
		return
	}
	switch route {
	case "status":
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
			return
		}
		st, err := h.deps.Store.GetPassStatus(r.Context(), accountID, h.deps.Now())
		if err != nil {
			h.deps.Logger.Warn().Err(err).Str("account_id", accountID).Msg("pass status lookup failed")
			writeError(w, http.StatusServiceUnavailable, "server_error", "plans_unavailable", "Could not load Pass status")
			return
		}
		writeJSON(w, http.StatusOK, st)
	case "reputation":
		if r.Method != http.MethodGet && r.Method != http.MethodPost {
			w.Header().Set("Allow", "GET, POST")
			writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
			return
		}
		stats, err := h.deps.Store.GetPassReputationStats(r.Context(), accountID)
		if err != nil {
			h.deps.Logger.Warn().Err(err).Str("account_id", accountID).Msg("pass reputation lookup failed")
			writeError(w, http.StatusServiceUnavailable, "server_error", "plans_unavailable", "Could not load reputation stats")
			return
		}
		cfg := h.deps.Store.PassPlanConfig().ReputationGate
		inviteCode := strings.TrimSpace(r.Header.Get(PassInviteCodeHeader))
		if inviteCode == "" {
			inviteCode = strings.TrimSpace(r.URL.Query().Get("invite_code"))
		}
		if inviteCode == "" && r.Method == http.MethodPost {
			var rr struct {
				InviteCode string `json:"invite_code"`
			}
			if !decodeUnlimitedBody(w, r, &rr) {
				return
			}
			inviteCode = strings.TrimSpace(rr.InviteCode)
		}
		inviteValid := false
		if inviteCode != "" && cfg.InviteCodesEnabled {
			if !allowPassInviteCheck(accountID, h.deps.Now()) {
				w.Header().Set("Retry-After", "60")
				writeError(w, http.StatusTooManyRequests, "rate_limit_error", "rate_limited", "Too many invite code checks; try again later")
				return
			}
			var invErr error
			inviteValid, invErr = h.deps.Store.PassInviteCodeValid(r.Context(), billing.HashPassInviteCode(inviteCode), h.deps.Now())
			if invErr != nil {
				h.deps.Logger.Warn().Err(invErr).Str("account_id", accountID).Msg("pass invite lookup failed")
				writeError(w, http.StatusServiceUnavailable, "server_error", "plans_unavailable", "Could not validate invite code")
				return
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"settled_payg_credits":     stats.SettledPAYGCredits,
			"first_activity_ms":        stats.FirstActivityMs,
			"min_github_age_days":      cfg.MinGitHubAgeDays,
			"min_settled_payg_credits": cfg.MinSettledPAYGCredits,
			"min_account_age_days":     cfg.MinAccountAgeDays,
			"invite_codes_enabled":     cfg.InviteCodesEnabled,
			"invite_valid":             inviteValid,
		})
	case "pace":
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
			return
		}
		h.handlePassInternalPace(w, r, accountID)
	case "checkout":
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
			return
		}
		h.handlePassCheckout(w, r, accountID)
	case "payg-fallback":
		if r.Method != http.MethodPost && r.Method != http.MethodPut {
			w.Header().Set("Allow", "POST, PUT")
			writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
			return
		}
		h.handlePassPaygFallback(w, r, accountID)
	case "cancel":
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
			return
		}
		h.handlePassCancel(w, r, accountID)
	case "waitlist":
		if r.Method == http.MethodGet {
			h.handlePassWaitlistStatus(w, r, accountID)
			return
		}
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "GET, POST")
			writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
			return
		}
		h.handlePassWaitlist(w, r, accountID)
	default:
		writeError(w, http.StatusNotFound, "invalid_request_error", "not_found", "Not found")
	}
}

func (h *Handler) passCardUnavailable(w http.ResponseWriter) bool {
	if h.deps.PassCard == nil {
		writeError(w, http.StatusServiceUnavailable, "server_error", "pass_checkout_unavailable", "Pass card subscriptions are not available")
		return true
	}
	return false
}

func (h *Handler) writePassError(w http.ResponseWriter, accountID, op string, err error) {
	if writePlanRefusal(w, err) {
		return
	}
	var paused *billing.CardPaymentsPausedError
	switch {
	case errors.As(err, &paused):
		writeError(w, http.StatusForbidden, "permission_error", billing.CardPaymentsPausedCode, paused.Message())
	case errors.Is(err, billing.ErrPassInvalidTier), errors.Is(err, billing.ErrPlanInvalidInput):
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "Invalid Pass request")
	case errors.Is(err, billing.ErrPassSalesClosed):
		writeError(w, http.StatusServiceUnavailable, "server_error", "pass_sales_closed", "Malibu Pass sales are closed")
	case errors.Is(err, billing.ErrPassWaitlistDisabled):
		writeError(w, http.StatusServiceUnavailable, "server_error", "pass_waitlist_closed", "Malibu Pass waitlist is closed")
	case errors.Is(err, billing.ErrPassRevocationDisabled):
		writeError(w, http.StatusServiceUnavailable, "server_error", "pass_revocation_disabled", "Pass revocation must be enabled before checkout")
	case errors.Is(err, billing.ErrPassSoldOut):
		writeError(w, http.StatusConflict, "invalid_request_error", "pass_sold_out", "This Pass tier is currently sold out")
	case errors.Is(err, billing.ErrPassAlreadyActive):
		writeError(w, http.StatusConflict, "invalid_request_error", "pass_already_active", "A Pass subscription is already active")
	case errors.Is(err, billing.ErrPassInviteInvalid):
		writeError(w, http.StatusForbidden, "permission_error", "pass_invite_invalid", "Invite code is invalid, expired, or already used")
	case errors.Is(err, billing.ErrPassNotFound), errors.Is(err, prepaid.ErrPassNoSubscription):
		writeError(w, http.StatusNotFound, "invalid_request_error", "pass_not_found", "No active Pass subscription")
	case errors.Is(err, billing.ErrStripeCardsDisabled):
		writeError(w, http.StatusForbidden, "permission_error", "card_payments_disabled", "Card payments are not available for this account")
	case errors.Is(err, billing.ErrStripeAccountFrozen):
		writeError(w, http.StatusForbidden, "permission_error", "stripe_account_frozen", "Card payments are suspended while this account is under payment review")
	case errors.Is(err, prepaid.ErrPassCheckoutRateLimited):
		writeError(w, http.StatusTooManyRequests, "rate_limit_error", "pass_checkout_rate_limited", "Too many Pass checkout attempts; try again later")
	case errors.Is(err, prepaid.ErrPassCardUnavailable):
		writeError(w, http.StatusServiceUnavailable, "server_error", "pass_checkout_unavailable", "Pass card subscriptions are not available")
	case errors.Is(err, prepaid.ErrStripeUpstream):
		h.deps.Logger.Warn().Err(err).Str("account_id", accountID).Str("op", op).Msg("pass stripe call failed")
		writeError(w, http.StatusBadGateway, "api_error", "stripe_upstream_error", "Could not reach the card processor")
	default:
		h.deps.Logger.Warn().Err(err).Str("account_id", accountID).Str("op", op).Msg("pass request failed")
		writeError(w, http.StatusServiceUnavailable, "server_error", "plans_unavailable", "Could not complete Pass request")
	}
}

func (h *Handler) handlePassCheckout(w http.ResponseWriter, r *http.Request, accountID string) {
	var req struct {
		Tier       string `json:"tier"`
		InviteCode string `json:"invite_code,omitempty"`
		SuccessURL string `json:"success_url,omitempty"`
		CancelURL  string `json:"cancel_url,omitempty"`
	}
	if !decodeUnlimitedBody(w, r, &req) {
		return
	}
	tier := strings.ToLower(strings.TrimSpace(req.Tier))
	if !billing.IsValidPassTier(tier) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_tier", "tier must be pass or pass_plus")
		return
	}
	success, cancel := strings.TrimSpace(req.SuccessURL), strings.TrimSpace(req.CancelURL)
	if success == "" {
		success = passDefaultSuccessURL
	}
	if cancel == "" {
		cancel = passDefaultCancelURL
	}
	if !validUnlimitedRedirectURL(success) || !validUnlimitedRedirectURL(cancel) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_redirect_url", "success_url and cancel_url must be "+unlimitedRedirectOrigin+" URLs")
		return
	}
	if h.passCardUnavailable(w) {
		return
	}
	res, err := h.deps.PassCard.CreatePassCheckout(r.Context(), prepaid.PassCheckoutRequest{
		AccountID:      accountID,
		Tier:           tier,
		ClientIP:       buyerClientIPFromHeader(r),
		BuyerEmail:     prepaid.BuyerEmailFromHeader(r),
		InviteCodeHash: billing.HashPassInviteCode(req.InviteCode),
		IdempotencyKey: strings.TrimSpace(r.Header.Get("Idempotency-Key")),
		SuccessURL:     success,
		CancelURL:      cancel,
	})
	if err != nil {
		h.writePassError(w, accountID, "checkout", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"checkout_url": res.URL,
		"session_id":   res.SessionID,
		"tier":         tier,
	})
}

func (h *Handler) handlePassPaygFallback(w http.ResponseWriter, r *http.Request, accountID string) {
	var req struct {
		Enabled *bool `json:"enabled"`
	}
	if !decodeUnlimitedBody(w, r, &req) {
		return
	}
	if req.Enabled == nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "enabled is required")
		return
	}
	st, err := h.deps.Store.SetPassPaygFallback(r.Context(), accountID, *req.Enabled, h.deps.Now())
	if err != nil {
		h.writePassError(w, accountID, "payg_fallback", err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (h *Handler) handlePassInternalPace(w http.ResponseWriter, r *http.Request, accountID string) {
	if !h.deps.Store.PassPlanConfig().AbusePacing.Enabled {
		writeJSON(w, http.StatusOK, map[string]any{"account_id": accountID, "enabled": false, "applied": false})
		return
	}
	var req struct {
		Tier string `json:"tier"`
	}
	if !decodeUnlimitedBody(w, r, &req) {
		return
	}
	tier := strings.ToLower(strings.TrimSpace(req.Tier))
	if tier != billing.PassAbusePaceSoft && tier != billing.PassAbusePaceDeep {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "tier must be soft or deep")
		return
	}
	subID, toDeep, err := h.deps.Store.EscalatePassAbusePaceTier(r.Context(), accountID, tier, h.deps.Now())
	if err != nil {
		h.writePassError(w, accountID, "pace", err)
		return
	}
	eff, nonRenew := tier, toDeep
	if sub, ok, lErr := h.deps.Store.GetPassSubscriptionByID(r.Context(), subID); lErr == nil && ok {
		eff = sub.AbusePaceTier
		if eff == billing.PassAbusePaceDeep && !sub.CancelAtPeriodEnd {
			nonRenew = true
		}
	}
	applied := triggerPassNonRenewBestEffort(r.Context(), h.deps.Store, h.deps.PassCard, h.deps.Logger, accountID, subID, nonRenew, h.deps.Now())
	writeJSON(w, http.StatusOK, map[string]any{"account_id": accountID, "subscription_id": subID, "tier": eff, "transitioned_to_deep": toDeep, "non_renew_applied": applied})
}

// passNonRenewNote is the lock note of an automatic Pass non-renewal.
const passNonRenewNote = "automatic: deep usage pacing"

// triggerPassNonRenewBestEffort turns off the renewal of a Pass that reached
// the deep pacing tier. The lock makes the gateway email the customer; it is
// written atomically first only while the Pass is live, belongs to accountID,
// is not already set to cancel at period end, and has no active operator lock.
// A Stripe failure is finished by the coordinator's retry, every 10 minutes, or
// earlier by the next trigger or subscription event.
func triggerPassNonRenewBestEffort(ctx context.Context, store *billing.Store, card PassCard, logger zerolog.Logger, accountID, subID string, should bool, now time.Time) bool {
	if !should || subID == "" || card == nil || store == nil {
		return false
	}
	if ap := store.PassPlanConfig().AbusePacing; !ap.Enabled || !ap.AutoNonRenewOnDeep {
		return false
	}
	shouldStop, err := store.LockPassAutomaticNonRenewal(ctx, accountID, subID, passNonRenewNote, now)
	if err != nil {
		logger.Warn().Err(err).Str("account_id", accountID).Str("subscription_id", subID).Msg("pass non_renew lock failed")
		return false
	}
	if !shouldStop {
		return false
	}
	if err := card.SetPassCancelAtPeriodEnd(ctx, subID, true); err != nil {
		logger.Warn().Err(err).Str("account_id", accountID).Str("subscription_id", subID).Msg("pass non_renew on deep failed")
		return false
	}
	return true
}

func (h *Handler) handlePassCancel(w http.ResponseWriter, r *http.Request, accountID string) {
	var req struct{}
	if !decodeUnlimitedBody(w, r, &req) || h.passCardUnavailable(w) {
		return
	}
	if err := h.deps.PassCard.CancelPass(r.Context(), accountID); err != nil {
		h.writePassError(w, accountID, "cancel", err)
		return
	}
	st, err := h.deps.Store.GetPassStatus(r.Context(), accountID, h.deps.Now())
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "server_error", "plans_unavailable", "Could not load Pass status")
		return
	}
	writeJSON(w, http.StatusOK, st)
}

// PassAdminHandler serves AdminPassRevokePath on the operator surface.
type PassAdminHandler struct {
	deps AdminDeps
}

// NewPassAdminHandler constructs the Pass operator revocation handler.
func NewPassAdminHandler(deps AdminDeps) *PassAdminHandler {
	return &PassAdminHandler{deps: deps}
}

type adminPassRevokeRequest struct {
	AccountID      string `json:"account_id"`
	SubscriptionID string `json:"subscription_id,omitempty"`
	Reason         string `json:"reason"`
	RefundCents    int64  `json:"refund_cents,omitempty"`
	BanCard        bool   `json:"ban_card,omitempty"`
	IdempotencyKey string `json:"idempotency_key,omitempty"`
}

type adminPassPaceRequest struct {
	AccountID string `json:"account_id"`
	Tier      string `json:"tier"`
	Note      string `json:"note,omitempty"` // kept in the pace history
}

func (h *PassAdminHandler) now() time.Time {
	if h.deps.Now != nil {
		return h.deps.Now()
	}
	return time.Now().UTC()
}

func (h *PassAdminHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.TrimSpace(h.deps.OperatorKey) == "" || !auth.OperatorOnlyBearerMatches(r.Header, h.deps.OperatorKey) {
		writeError(w, http.StatusUnauthorized, "authentication_error", "unauthorized", "operator bearer token required")
		return
	}
	switch r.URL.Path {
	case AdminPassRevokePath:
		h.serveRevoke(w, r)
	case AdminPassPacePath:
		h.servePace(w, r)
	case AdminPassNonstopExemptionPath:
		h.serveNonstopExemption(w, r)
	case AdminPassNonstopNonRenewalsPath:
		h.serveNonstopNonRenewals(w, r)
	case AdminPassNonstopUndoPath:
		h.serveNonstopUndo(w, r)
	default:
		writeError(w, http.StatusNotFound, "invalid_request_error", "not_found", "Not found")
	}
}

func (h *PassAdminHandler) servePace(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if h.deps.Store == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "pass_pace_unavailable", "Pass pacing service unavailable")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	var req adminPassPaceRequest
	if err := decodeJSON(r.Body, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid JSON body")
		return
	}
	tier := strings.ToLower(strings.TrimSpace(req.Tier))
	if !accountIDPattern.MatchString(req.AccountID) || (tier != billing.PassAbusePaceNone && tier != billing.PassAbusePaceSoft && tier != billing.PassAbusePaceDeep) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "account_id and tier (none, soft, deep) are required")
		return
	}
	subID, toDeep, err := h.deps.Store.SetPassAbusePaceTier(r.Context(), req.AccountID, tier, req.Note, h.now())
	if err != nil {
		if errors.Is(err, billing.ErrPassNotFound) {
			writeError(w, http.StatusNotFound, "invalid_request_error", "pass_not_found", "No active Pass subscription")
		} else if errors.Is(err, billing.ErrPlanInvalidInput) {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "Invalid Pass pace request")
		} else {
			h.deps.Logger.Warn().Err(err).Str("account_id", req.AccountID).Msg("pass pace update failed")
			writeError(w, http.StatusServiceUnavailable, "server_error", "pass_pace_failed", "Could not update Pass pace tier")
		}
		return
	}
	applied := triggerPassNonRenewBestEffort(r.Context(), h.deps.Store, h.deps.PassCard, h.deps.Logger, req.AccountID, subID, toDeep || tier == billing.PassAbusePaceDeep, h.now())
	h.deps.Logger.Info().Str("account_id", req.AccountID).Str("subscription_id", subID).Str("tier", tier).Bool("non_renew_applied", applied).Msg("pass abuse_pace_tier updated by operator")
	writeJSON(w, http.StatusOK, map[string]any{"account_id": req.AccountID, "subscription_id": subID, "tier": tier, "transitioned_to_deep": toDeep, "non_renew_applied": applied})
}

func (h *PassAdminHandler) serveRevoke(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if h.deps.Store == nil || h.deps.PassCard == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "pass_revoke_unavailable", "Pass revocation service unavailable")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	var req adminPassRevokeRequest
	if err := decodeJSON(r.Body, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid JSON body")
		return
	}
	if !accountIDPattern.MatchString(req.AccountID) || strings.TrimSpace(req.Reason) == "" || req.RefundCents < 0 {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "account_id and reason are required and refund_cents must be >= 0")
		return
	}
	res, stripeCanceled, refunded, err := h.deps.PassCard.RevokePassAtStripe(r.Context(), billing.PassRevokeInput{
		AccountID:      req.AccountID,
		SubscriptionID: req.SubscriptionID,
		Reason:         req.Reason,
		Actor:          billing.UnlimitedRevokeActorOperator,
		RefundCents:    req.RefundCents,
		BanCard:        req.BanCard,
		IdempotencyKey: req.IdempotencyKey,
	})
	if err != nil {
		switch {
		case errors.Is(err, billing.ErrPassRevocationDisabled):
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "pass_revocation_disabled", "Pass revocation is disabled")
		case errors.Is(err, billing.ErrPassNotFound):
			writeError(w, http.StatusNotFound, "invalid_request_error", "pass_not_found", "No active Pass subscription to revoke")
		case errors.Is(err, billing.ErrPlanInvalidInput):
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "Invalid Pass revoke request")
		case errors.Is(err, prepaid.ErrStripeUpstream):
			h.deps.Logger.Error().Err(err).Str("account_id", req.AccountID).Msg("pass revoke stripe call failed")
			writeError(w, http.StatusBadGateway, "api_error", "stripe_upstream_error", "Revoked in ledger, but Stripe cancel/refund failed; retry idempotently")
		default:
			h.deps.Logger.Warn().Err(err).Str("account_id", req.AccountID).Msg("pass revoke failed")
			writeError(w, http.StatusServiceUnavailable, "server_error", "pass_revoke_failed", "Could not revoke Pass subscription")
		}
		return
	}
	log := h.deps.Logger
	if log.GetLevel() == zerolog.NoLevel {
		log = zerolog.Nop()
	}
	log.Info().Str("account_id", res.AccountID).Str("subscription_id", res.SubscriptionID).
		Bool("stripe_canceled", stripeCanceled).Bool("refunded", refunded).Bool("banned_card", res.BannedCard).
		Msg("pass subscription revoked by operator")
	writeJSON(w, http.StatusOK, map[string]any{
		"account_id":      res.AccountID,
		"subscription_id": res.SubscriptionID,
		"tier":            res.Tier,
		"status":          res.Status,
		"banned_card":     res.BannedCard,
		"refund_cents":    res.RefundCents,
		"already_revoked": res.AlreadyRevoked,
		"stripe_canceled": stripeCanceled,
		"refunded":        refunded,
	})
}
