package plansapi

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/auth"
	"github.com/augstar/macprovider-coordinator/internal/billing"
)

// AdminCreditGrantPath adds free, non-withdrawable bonus credit to one account
// (SPEC-005 §2.1h). It is an operator-only route on the provider surface, like
// AdminUnlimitedGrantPath.
//
//	POST /admin/accounts/credits/grant {"account_id", "amount_usd", "note", "idempotency_key"}
const AdminCreditGrantPath = "/admin/accounts/credits/grant"

// CreditGrantHandler serves AdminCreditGrantPath.
type CreditGrantHandler struct {
	deps AdminDeps
}

// NewCreditGrantHandler constructs the operator credit grant handler.
func NewCreditGrantHandler(deps AdminDeps) *CreditGrantHandler {
	if deps.Now == nil {
		deps.Now = func() time.Time { return time.Now().UTC() }
	}
	return &CreditGrantHandler{deps: deps}
}

type creditGrantRequest struct {
	AccountID      string `json:"account_id"`
	AmountUSD      int64  `json:"amount_usd"`
	Note           string `json:"note"`
	IdempotencyKey string `json:"idempotency_key"`
}

func (h *CreditGrantHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.TrimSpace(h.deps.OperatorKey) == "" || !auth.OperatorOnlyBearerMatches(r.Header, h.deps.OperatorKey) {
		writeError(w, http.StatusUnauthorized, "authentication_error", "unauthorized", "operator bearer token required")
		return
	}
	if r.URL.Path != AdminCreditGrantPath {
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
	res, err := h.deps.Store.GrantCredits(r.Context(), billing.GrantCreditsInput{
		AccountID: req.AccountID, AmountUSD: req.AmountUSD, Note: req.Note, IdempotencyKey: req.IdempotencyKey,
	}, h.deps.Now())
	if err != nil {
		switch {
		case errors.Is(err, billing.ErrCreditGrantInvalid):
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "amount_usd (whole dollars, 1 to 100), note (1 to 500 characters without control characters) and idempotency_key (1 to 128 bytes) are required")
		case errors.Is(err, billing.ErrCreditGrantUnknownAccount):
			writeError(w, http.StatusNotFound, "invalid_request_error", "account_not_found", "No active account or sign-in record is found for this account. Check the ID; if it is right and not closed, have the owner sign in and open Billing or Affiliates in the console first")
		case errors.Is(err, billing.ErrCreditGrantBlocked):
			writeError(w, http.StatusConflict, "invalid_request_error", "account_blocked", "This account is frozen, has an open Stripe dispute or owes a clawback")
		case errors.Is(err, billing.ErrCreditGrantKeyConflict):
			writeError(w, http.StatusConflict, "invalid_request_error", "idempotency_conflict", "idempotency_key was already used on this account with another amount or note. Use a new key")
		default:
			h.deps.Logger.Warn().Err(err).Str("account_id", req.AccountID).Msg("operator credit grant failed")
			writeError(w, http.StatusServiceUnavailable, "server_error", "credit_grant_failed", "Could not grant credit")
		}
		return
	}
	h.deps.Logger.Info().Str("account_id", res.AccountID).Int64("grant_id", res.GrantID).
		Int64("amount_credits", res.AmountCredits).Bool("replayed", res.Replayed).
		Msg("bonus credit granted by operator")
	writeJSON(w, http.StatusOK, res)
}
