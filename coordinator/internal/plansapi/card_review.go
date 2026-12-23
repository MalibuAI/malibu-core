package plansapi

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/auth"
	"github.com/augstar/macprovider-coordinator/internal/billing"
)

// Operator-only card review routes on the provider surface (SPEC-005 §7.9,
// SPEC-052-R008), next to the account freeze routes:
//
//	GET  /admin/accounts/card-review               accounts on a payment hold
//	GET  /admin/accounts/card-review?account_id=X  one account in full
//	POST /admin/accounts/card-review/credits       {"account_id", "action": "release"|"void", "provider_credits", "hold_version", "limit_provider_credits"?, "confirm", "reason"}
//	POST /admin/accounts/card-review/card          {"account_id", "card_fingerprint", "dispute_ids", "confirm", "reason"}
//
// Both POST routes need an Idempotency-Key header. provider_credits,
// hold_version and dispute_ids repeat what the operator read; a decision on
// anything else is refused.
const (
	AdminCardReviewPath        = "/admin/accounts/card-review"
	AdminCardReviewCreditsPath = "/admin/accounts/card-review/credits"
	AdminCardReviewCardPath    = "/admin/accounts/card-review/card"
)

// CardReviewHandler serves the card review routes.
type CardReviewHandler struct {
	deps AdminDeps
}

// NewCardReviewHandler constructs the card review handler.
func NewCardReviewHandler(deps AdminDeps) *CardReviewHandler {
	if deps.Now == nil {
		deps.Now = func() time.Time { return time.Now().UTC() }
	}
	return &CardReviewHandler{deps: deps}
}

type cardReviewRequest struct {
	AccountID       string `json:"account_id"`
	Action          string `json:"action"`
	ProviderCredits *int64 `json:"provider_credits"`
	HoldVersion     *int64 `json:"hold_version"`
	// LimitProviderCredits makes the decision a partial one: it covers
	// held credits up to this sum, a release from the oldest and a void from
	// the newest.
	LimitProviderCredits *int64   `json:"limit_provider_credits"`
	CardFingerprint      string   `json:"card_fingerprint"`
	DisputeIDs           []string `json:"dispute_ids"`
	Confirm              bool     `json:"confirm"`
	Reason               string   `json:"reason"`
}

func (h *CardReviewHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.TrimSpace(h.deps.OperatorKey) == "" || !auth.OperatorOnlyBearerMatches(r.Header, h.deps.OperatorKey) {
		writeError(w, http.StatusUnauthorized, "authentication_error", "unauthorized", "operator bearer token required")
		return
	}
	method := http.MethodPost
	switch r.URL.Path {
	case AdminCardReviewPath:
		method = http.MethodGet
	case AdminCardReviewCreditsPath, AdminCardReviewCardPath:
	default:
		writeError(w, http.StatusNotFound, "invalid_request_error", "not_found", "Not found")
		return
	}
	if r.Method != method {
		w.Header().Set("Allow", method)
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if h.deps.Store == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "card_review_unavailable", "Card review unavailable")
		return
	}
	if method == http.MethodGet {
		h.get(w, r)
		return
	}
	h.decide(w, r)
}

func (h *CardReviewHandler) decide(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	var req cardReviewRequest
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
	in := billing.CardReviewInput{
		AccountID:       req.AccountID,
		CardFingerprint: req.CardFingerprint,
		Reason:          req.Reason,
		Actor:           "operator_key",
		IdempotencyKey:  r.Header.Get("Idempotency-Key"),
	}
	var out billing.CardReviewDecision
	var err error
	if r.URL.Path == AdminCardReviewCreditsPath {
		in.Action = map[string]string{"release": billing.CardCreditsRelease, "void": billing.CardCreditsVoid}[req.Action]
		if in.Action == "" || req.ProviderCredits == nil || req.HoldVersion == nil || !req.Confirm {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "missing_field", "action (release or void), provider_credits, hold_version and confirm are required")
			return
		}
		in.ProviderCredits, in.HoldVersion, in.LimitCredits = *req.ProviderCredits, *req.HoldVersion, req.LimitProviderCredits
		out, err = h.deps.Store.DecideCardFunding(r.Context(), in, h.deps.Now())
	} else {
		if req.CardFingerprint == "" || len(req.DisputeIDs) == 0 || !req.Confirm {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "missing_field", "card_fingerprint, dispute_ids and confirm are required")
			return
		}
		in.DisputeIDs = req.DisputeIDs
		out, err = h.deps.Store.ReleaseDisputedCard(r.Context(), in, h.deps.Now())
	}
	switch {
	case err == nil:
	case errors.Is(err, billing.ErrPrepaidInvalid):
		writeError(w, http.StatusBadRequest, "invalid_request_error", "missing_field", "reason (1 to 500 characters without control characters), an Idempotency-Key header (up to 256) and a positive limit_provider_credits, if any, are required")
		return
	case errors.Is(err, billing.ErrPlanIdempotencyConflict):
		writeError(w, http.StatusConflict, "invalid_request_error", "idempotency_key_reused", "Idempotency-Key belongs to a different request")
		return
	case errors.Is(err, billing.ErrCardReviewNothingHeld):
		writeError(w, http.StatusConflict, "invalid_request_error", "nothing_held", "The account has no held credits this action covers")
		return
	case errors.Is(err, billing.ErrCardReviewDisputeOpen):
		writeError(w, http.StatusConflict, "invalid_request_error", "dispute_open", "A dispute of the account is still open")
		return
	case errors.Is(err, billing.ErrCardReviewAmountChanged):
		writeError(w, http.StatusConflict, "invalid_request_error", "amount_changed", "provider_credits is not the held amount; read it again")
		return
	case errors.Is(err, billing.ErrCardReviewHoldChanged):
		writeError(w, http.StatusConflict, "invalid_request_error", "hold_changed", "The hold is not the one that was read; read it again")
		return
	case errors.Is(err, billing.ErrCardReviewLimitTooSmall):
		writeError(w, http.StatusConflict, "invalid_request_error", "limit_too_small", "limit_provider_credits is below the first credit it would cover")
		return
	case errors.Is(err, billing.ErrCardReviewCardNotBlocked):
		writeError(w, http.StatusConflict, "invalid_request_error", "card_not_blocked", "The card does not block the account")
		return
	default:
		h.unavailable(w, err, req.AccountID)
		return
	}
	h.deps.Logger.Warn().Str("account_id", out.AccountID).Str("action", out.Action).Int64("decision_id", out.ID).
		Int64("credit_count", out.CreditCount).Int64("provider_credits", out.ProviderCredits).Msg("operator card review decision")
	writeJSON(w, http.StatusOK, out)
}

func (h *CardReviewHandler) get(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if !q.Has("account_id") {
		list, err := h.deps.Store.HeldCardAccounts(r.Context())
		if err != nil {
			h.unavailable(w, err, "")
			return
		}
		payouts, err := h.deps.Store.HeldPayouts(r.Context(), "")
		if err != nil {
			h.unavailable(w, err, "")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"accounts": list, "held_payouts": payouts})
		return
	}
	accountID := q.Get("account_id")
	if !accountIDPattern.MatchString(accountID) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_account", "Invalid account")
		return
	}
	a, err := h.deps.Store.CardReviewAccountFor(r.Context(), accountID)
	if err != nil {
		h.unavailable(w, err, accountID)
		return
	}
	writeJSON(w, http.StatusOK, a)
}

func (h *CardReviewHandler) unavailable(w http.ResponseWriter, err error, accountID string) {
	h.deps.Logger.Warn().Err(err).Str("account_id", accountID).Msg("card review request failed")
	writeError(w, http.StatusServiceUnavailable, "server_error", "card_review_failed", "Could not read or record the card review")
}
