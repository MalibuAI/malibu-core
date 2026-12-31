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

// AdminUnlimitedRevokePath ends an account's Unlimited Plan early. It is an
// operator-only route on the provider surface, like /admin/ledger/*.
const AdminUnlimitedRevokePath = "/admin/plans/unlimited/revoke"

// AdminDeps injects coordinator dependencies into the operator plans handler.
type AdminDeps struct {
	OperatorKey string
	Store       *billing.Store
	// UnlimitedCanceler cancels live Stripe subscriptions on operator Unlimited revocation.
	UnlimitedCanceler UnlimitedSubscriptionCanceler
	// PassCard handles Pass operator revocations (cancel, optional refund, optional card ban).
	PassCard PassCard
	// RenewalLocker records that a plan is not renewed and turns renewal off in Stripe.
	RenewalLocker PlanRenewalLocker
	Logger        zerolog.Logger
	Now           func() time.Time
}

// UnlimitedSubscriptionCanceler cancels exact Unlimited Stripe subscription IDs
// after operator ledger revocation so accounts are never rebilled next cycle.
type UnlimitedSubscriptionCanceler interface {
	CancelUnlimitedSubscriptionsAtStripe(ctx context.Context, accountID string, subIDs []string) (int, error)
}

// AdminHandler serves AdminUnlimitedRevokePath.
type AdminHandler struct {
	deps AdminDeps
}

// NewAdminHandler constructs the operator plans handler.
func NewAdminHandler(deps AdminDeps) *AdminHandler {
	if deps.Now == nil {
		deps.Now = func() time.Time { return time.Now().UTC() }
	}
	return &AdminHandler{deps: deps}
}

type adminRevokeRequest struct {
	AccountID      string `json:"account_id"`
	Reason         string `json:"reason"`
	RestoreCredits bool   `json:"restore_credits"`
	IdempotencyKey string `json:"idempotency_key"`
}

func (h *AdminHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.TrimSpace(h.deps.OperatorKey) == "" || !auth.OperatorOnlyBearerMatches(r.Header, h.deps.OperatorKey) {
		writeError(w, http.StatusUnauthorized, "authentication_error", "unauthorized", "operator bearer token required")
		return
	}
	if r.URL.Path != AdminUnlimitedRevokePath {
		writeError(w, http.StatusNotFound, "invalid_request_error", "not_found", "Not found")
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if h.deps.Store == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "plans_unavailable", "Plans service unavailable")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	var req adminRevokeRequest
	if err := decodeJSON(r.Body, &req); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large", "Request body too large")
			return
		}
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid JSON body")
		return
	}
	if !accountIDPattern.MatchString(req.AccountID) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_account", "Invalid account")
		return
	}
	if !billing.IsOperatorUnlimitedRevokeReason(req.Reason) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_reason",
			"reason must be one of operator_refund, operator_convert_payg, operator_abuse, operator_other")
		return
	}
	res, err := h.deps.Store.RevokeUnlimited(r.Context(), billing.RevokeUnlimitedInput{
		AccountID:      req.AccountID,
		Reason:         req.Reason,
		RestoreCredits: req.RestoreCredits,
		IdempotencyKey: req.IdempotencyKey,
	}, h.deps.Now())
	if err != nil {
		switch {
		case errors.Is(err, billing.ErrPlanInvalidInput):
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "Invalid revoke request")
		case errors.Is(err, billing.ErrUnlimitedRevocationDisabled):
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "revocation_disabled", "Unlimited plan revocation is disabled (unlimited_plan.revocation_enabled)")
		case errors.Is(err, billing.ErrUnlimitedNotActive):
			writeError(w, http.StatusNotFound, "invalid_request_error", "plan_not_found", "No active Unlimited plan period to revoke")
		case errors.Is(err, billing.ErrUnlimitedRestoreBlocked):
			writeError(w, http.StatusConflict, "invalid_request_error", "restore_blocked", "Cannot restore credits while the account is frozen, has an open Stripe dispute or owes a clawback")
		case errors.Is(err, billing.ErrUnlimitedUseStripeRefund):
			writeError(w, http.StatusConflict, "invalid_request_error", "use_stripe_refund", "This account paid by card: refund the payment in Stripe (any refund of a one-time Unlimited payment ends the period it bought; a top-up refund ends the plan only when it exceeds unspent balance, otherwise revoke afterwards with restore_credits: true), or use reason operator_abuse")
		case errors.Is(err, billing.ErrUnlimitedRevokeOrder):
			writeError(w, http.StatusConflict, "invalid_request_error", "revoke_order", "Revoke the latest Unlimited period first")
		case errors.Is(err, billing.ErrPlanIdempotencyConflict):
			writeError(w, http.StatusConflict, "invalid_request_error", "plan_idempotency_conflict", "idempotency_key was already used with a different reason or restore choice")
		default:
			h.deps.Logger.Warn().Err(err).Str("account_id", req.AccountID).Msg("unlimited plan revoke failed")
			writeError(w, http.StatusServiceUnavailable, "server_error", "plans_revoke_failed", "Could not revoke plan")
		}
		return
	}
	stripeCanceled := false
	if len(res.RevokedSubscriptionIDs) > 0 {
		if h.deps.UnlimitedCanceler == nil {
			h.deps.Logger.Error().Str("account_id", req.AccountID).Strs("subscription_ids", res.RevokedSubscriptionIDs).Msg("unlimited plan revoked in ledger but stripe canceler is unavailable")
			writeError(w, http.StatusBadGateway, "api_error", "stripe_cancel_failed", "Revoked in ledger, but Stripe cancel is unavailable; cancel subscription in Stripe immediately to prevent rebilling")
			return
		}
		canceledCount, sErr := h.deps.UnlimitedCanceler.CancelUnlimitedSubscriptionsAtStripe(r.Context(), req.AccountID, res.RevokedSubscriptionIDs)
		if sErr != nil {
			h.deps.Logger.Error().Err(sErr).Str("account_id", req.AccountID).Strs("subscription_ids", res.RevokedSubscriptionIDs).Msg("unlimited plan revoked in ledger but stripe cancel failed")
			writeError(w, http.StatusBadGateway, "api_error", "stripe_cancel_failed", "Revoked in ledger, but cancelling the Stripe subscription failed; retry or cancel in Stripe immediately to prevent rebilling")
			return
		}
		stripeCanceled = canceledCount > 0
	}
	h.deps.Logger.Info().Str("account_id", res.AccountID).Str("reason", req.Reason).
		Int64("revoked_count", res.RevokedCount).Int64("restored_credits", res.RestoredCredits).
		Bool("stripe_canceled", stripeCanceled).
		Msg("unlimited plan revoked by operator")
	writeJSON(w, http.StatusOK, struct {
		billing.RevokeUnlimitedResult
		StripeCanceled bool `json:"stripe_canceled"`
	}{
		RevokeUnlimitedResult: res,
		StripeCanceled:        stripeCanceled,
	})
}
