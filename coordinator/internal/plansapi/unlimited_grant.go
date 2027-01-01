package plansapi

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/auth"
	"github.com/augstar/macprovider-coordinator/internal/billing"
)

// AdminUnlimitedGrantPath gives an account one free 30-day, one-seat
// Unlimited period (SPEC-005 I.16). It is an operator-only route on the
// provider surface, like AdminUnlimitedRevokePath.
//
//	POST /admin/plans/unlimited/grant {"account_id", "note", "idempotency_key"}
const AdminUnlimitedGrantPath = "/admin/plans/unlimited/grant"

// UnlimitedGrantHandler serves AdminUnlimitedGrantPath.
type UnlimitedGrantHandler struct {
	deps AdminDeps
}

// NewUnlimitedGrantHandler constructs the operator grant handler.
func NewUnlimitedGrantHandler(deps AdminDeps) *UnlimitedGrantHandler {
	if deps.Now == nil {
		deps.Now = func() time.Time { return time.Now().UTC() }
	}
	return &UnlimitedGrantHandler{deps: deps}
}

type unlimitedGrantRequest struct {
	AccountID      string `json:"account_id"`
	Note           string `json:"note"`
	IdempotencyKey string `json:"idempotency_key"`
}

func (h *UnlimitedGrantHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.TrimSpace(h.deps.OperatorKey) == "" || !auth.OperatorOnlyBearerMatches(r.Header, h.deps.OperatorKey) {
		writeError(w, http.StatusUnauthorized, "authentication_error", "unauthorized", "operator bearer token required")
		return
	}
	if r.URL.Path != AdminUnlimitedGrantPath {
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
	var req unlimitedGrantRequest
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
	res, err := h.deps.Store.GrantUnlimited(r.Context(), billing.GrantUnlimitedInput{
		AccountID: req.AccountID, Note: req.Note, IdempotencyKey: req.IdempotencyKey,
	}, h.deps.Now())
	if writeGrantRefusal(w, err) {
		return
	}
	if err != nil {
		switch {
		case errors.Is(err, billing.ErrPlanInvalidInput):
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "note (1 to 500 characters without control characters) and idempotency_key (1 to 122 bytes) are required")
		case errors.Is(err, billing.ErrUnlimitedRevocationDisabled):
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "revocation_disabled", "Unlimited plan revocation is disabled (unlimited_plan.revocation_enabled), so a grant could not be undone")
		case errors.Is(err, billing.ErrUnlimitedGrantUnknownAccount):
			writeError(w, http.StatusNotFound, "invalid_request_error", "account_not_found", "No active account or sign-in record is found for this account. Check the ID; if it is right and not closed, have the owner sign in and open Billing or Affiliates in the console first")
		case errors.Is(err, billing.ErrUnlimitedGrantPlanLive):
			writeError(w, http.StatusConflict, "invalid_request_error", "plan_already_active", "This account already has a live Unlimited plan or card subscription")
		case errors.Is(err, billing.ErrUnlimitedGrantBlocked):
			writeError(w, http.StatusConflict, "invalid_request_error", "account_blocked", "This account is frozen, has an open Stripe dispute or owes a clawback")
		case errors.Is(err, billing.ErrUnlimitedSoldOut):
			writeError(w, http.StatusConflict, "invalid_request_error", "plan_sold_out", "The Unlimited subscriber cap is reached")
		case errors.Is(err, billing.ErrPlanIdempotencyConflict):
			writeError(w, http.StatusConflict, "invalid_request_error", "plan_idempotency_conflict", "idempotency_key was already used on this account, by another grant or by a purchase. Use a new key")
		default:
			h.deps.Logger.Warn().Err(err).Str("account_id", req.AccountID).Msg("unlimited plan grant failed")
			writeError(w, http.StatusServiceUnavailable, "server_error", "plans_grant_failed", "Could not grant plan")
		}
		return
	}
	h.deps.Logger.Info().Str("account_id", res.AccountID).Int64("charge_id", res.ChargeID).
		Str("period_end_utc", res.PeriodEndUTC).Bool("replayed", res.Replayed).
		Msg("unlimited plan granted by operator")
	writeJSON(w, http.StatusOK, res)
}
