package plansapi

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/auth"
	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/rs/zerolog"
)

const (
	// InternalSupportCreditGrantPath accepts gateway-forwarded capped support credit grants.
	InternalSupportCreditGrantPath = "/internal/plans/support-grants/credit"
	// InternalSupportUnlimitedGrantPath accepts gateway-forwarded capped support Unlimited grants.
	InternalSupportUnlimitedGrantPath = "/internal/plans/support-grants/unlimited"
)

// SupportGrantsStore is the billing.Store surface for scoped support grants.
type SupportGrantsStore interface {
	GrantSupportCredits(ctx context.Context, in billing.GrantCreditsInput, now time.Time) (billing.GrantCreditsResult, error)
	GrantSupportUnlimited(ctx context.Context, in billing.GrantUnlimitedInput, now time.Time) (billing.GrantUnlimitedResult, error)
}

// SupportGrantsDeps configures SupportGrantsHandler.
type SupportGrantsDeps struct {
	GatewayServiceToken string
	Store               SupportGrantsStore
	Logger              zerolog.Logger
	Now                 func() time.Time
}

// SupportGrantsHandler serves internal gateway-only support grant routes.
type SupportGrantsHandler struct {
	deps SupportGrantsDeps
}

// NewSupportGrantsHandler constructs a SupportGrantsHandler.
func NewSupportGrantsHandler(deps SupportGrantsDeps) *SupportGrantsHandler {
	if deps.Now == nil {
		deps.Now = func() time.Time { return time.Now().UTC() }
	}
	return &SupportGrantsHandler{deps: deps}
}

func (h *SupportGrantsHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h.deps.GatewayServiceToken == "" || auth.GatewayInternalBearerMatches(r.Header, h.deps.GatewayServiceToken) == auth.BearerKindNone {
		writeError(w, http.StatusUnauthorized, "authentication_error", "unauthorized", "Unauthorized")
		return
	}
	if r.URL.Path != InternalSupportCreditGrantPath && r.URL.Path != InternalSupportUnlimitedGrantPath {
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
	if r.URL.Path == InternalSupportCreditGrantPath {
		h.handleCredit(w, r)
		return
	}
	h.handleUnlimited(w, r)
}

func (h *SupportGrantsHandler) handleCredit(w http.ResponseWriter, r *http.Request) {
	var req creditGrantRequest
	if err := decodeJSON(r.Body, &req); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large", "Request body too large")
			return
		}
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid JSON body. amount_usd is a whole number of dollars")
		return
	}
	if !accountIDPattern.MatchString(req.AccountID) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_account", "Invalid account")
		return
	}
	res, err := h.deps.Store.GrantSupportCredits(r.Context(), billing.GrantCreditsInput{
		AccountID: req.AccountID, AmountUSD: req.AmountUSD, Note: req.Note, IdempotencyKey: req.IdempotencyKey,
	}, h.deps.Now())
	if err != nil {
		switch {
		case errors.Is(err, billing.ErrCreditGrantInvalid):
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "amount_usd (whole dollars, 1 to 25), note (1 to 500 characters without control characters) and idempotency_key (1 to 128 bytes) are required")
		case errors.Is(err, billing.ErrSupportGrantDailyLimitExceeded):
			writeError(w, http.StatusTooManyRequests, "rate_limit_error", "daily_limit_exceeded", "Daily support credit grant limit reached")
		case errors.Is(err, billing.ErrCreditGrantUnknownAccount):
			writeError(w, http.StatusNotFound, "invalid_request_error", "account_not_found", "No active account or sign-in record is found for this account. Check the ID; if it is right and not closed, have the owner sign in and open Billing or Affiliates in the console first")
		case errors.Is(err, billing.ErrCreditGrantBlocked):
			writeError(w, http.StatusConflict, "invalid_request_error", "account_blocked", "This account is frozen, has an open Stripe dispute or owes a clawback")
		case errors.Is(err, billing.ErrCreditGrantKeyConflict):
			writeError(w, http.StatusConflict, "invalid_request_error", "idempotency_conflict", "idempotency_key was already used on this account with another amount or note. Use a new key")
		default:
			h.deps.Logger.Warn().Err(err).Str("account_id", req.AccountID).Msg("support credit grant failed")
			writeError(w, http.StatusServiceUnavailable, "server_error", "credit_grant_failed", "Could not grant credit")
		}
		return
	}
	h.deps.Logger.Info().Str("account_id", res.AccountID).Int64("grant_id", res.GrantID).
		Int64("amount_credits", res.AmountCredits).Bool("replayed", res.Replayed).
		Msg("bonus credit granted via support grant route")
	writeJSON(w, http.StatusOK, res)
}

func (h *SupportGrantsHandler) handleUnlimited(w http.ResponseWriter, r *http.Request) {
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
	res, err := h.deps.Store.GrantSupportUnlimited(r.Context(), billing.GrantUnlimitedInput{
		AccountID: req.AccountID, Note: req.Note, IdempotencyKey: req.IdempotencyKey,
	}, h.deps.Now())
	if writeGrantRefusal(w, err) {
		return
	}
	if err != nil {
		switch {
		case errors.Is(err, billing.ErrPlanInvalidInput):
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "note (1 to 500 characters without control characters) and idempotency_key (1 to 119 bytes) are required")
		case errors.Is(err, billing.ErrSupportGrantDailyLimitExceeded):
			writeError(w, http.StatusTooManyRequests, "rate_limit_error", "daily_limit_exceeded", "Daily support Unlimited grant limit reached")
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
			h.deps.Logger.Warn().Err(err).Str("account_id", req.AccountID).Msg("support unlimited grant failed")
			writeError(w, http.StatusServiceUnavailable, "server_error", "plans_grant_failed", "Could not grant plan")
		}
		return
	}
	h.deps.Logger.Info().Str("account_id", res.AccountID).Int64("charge_id", res.ChargeID).
		Str("period_end_utc", res.PeriodEndUTC).Bool("replayed", res.Replayed).
		Msg("unlimited plan granted via support grant route")
	writeJSON(w, http.StatusOK, res)
}
