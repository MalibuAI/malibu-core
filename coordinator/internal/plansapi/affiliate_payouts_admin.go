package plansapi

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/auth"
	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/rs/zerolog"
)

// AdminAffiliatePayoutsPath is the operator-only API for the monthly affiliate
// payouts that staff send by hand (SPEC-053-R008). It never moves money.
//
//	GET  /admin/affiliate/payouts              accounts to pay, prepared and closed payouts
//	POST /admin/affiliate/payouts              {"account_id", "by"} set a payout aside
//	POST /admin/affiliate/payouts/{id}/paid    {"tx_hash", "from_address", "by"}
//	GET  /admin/affiliate/payouts/gifts?account_id=X  buyer gifts of an account; used_credits of a gift is what to take off the refund of its purchase
//	POST /admin/affiliate/payouts/{id}/cancel  {"by", "note"} only if nothing was sent
const AdminAffiliatePayoutsPath = "/admin/affiliate/payouts"

// AffiliatePayoutsAdminDeps injects coordinator dependencies.
type AffiliatePayoutsAdminDeps struct {
	OperatorKey string
	Store       *billing.Store
	Verifier    billing.BaseTransferVerifier
	Logger      zerolog.Logger
	Now         func() time.Time
}

// AffiliatePayoutsAdminHandler serves AdminAffiliatePayoutsPath.
type AffiliatePayoutsAdminHandler struct {
	deps AffiliatePayoutsAdminDeps
}

// NewAffiliatePayoutsAdminHandler constructs the affiliate payout handler.
func NewAffiliatePayoutsAdminHandler(deps AffiliatePayoutsAdminDeps) *AffiliatePayoutsAdminHandler {
	if deps.Now == nil {
		deps.Now = func() time.Time { return time.Now().UTC() }
	}
	return &AffiliatePayoutsAdminHandler{deps: deps}
}

type affiliatePayoutRequest struct {
	AccountID   string `json:"account_id"`
	TxHash      string `json:"tx_hash"`
	FromAddress string `json:"from_address"`
	By          string `json:"by"`
	Note        string `json:"note"`
}

func (h *AffiliatePayoutsAdminHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.TrimSpace(h.deps.OperatorKey) == "" || !auth.OperatorOnlyBearerMatches(r.Header, h.deps.OperatorKey) {
		writeError(w, http.StatusUnauthorized, "authentication_error", "unauthorized", "operator bearer token required")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	rest := strings.TrimPrefix(r.URL.Path, AdminAffiliatePayoutsPath)
	if rest == "" && r.Method == http.MethodGet {
		out, err := h.deps.Store.ListAffiliatePayouts(r.Context(), h.deps.Now())
		h.respond(w, out, "", err)
		return
	}
	if rest == "/gifts" && r.Method == http.MethodGet {
		out, err := h.deps.Store.BuyerGiftsFor(r.Context(), r.URL.Query().Get("account_id"), h.deps.Now())
		if errors.Is(err, billing.ErrPrepaidInvalid) {
			err = billing.ErrAffiliatePayoutInvalid
		}
		h.respond(w, out, "", err)
		return
	}
	id, action, nested := strings.Cut(strings.TrimPrefix(rest, "/"), "/")
	if rest != "" && (!nested || id == "" || (action != "paid" && action != "cancel")) {
		writeError(w, http.StatusNotFound, "invalid_request_error", "not_found", "Not found")
		return
	}
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	var req affiliatePayoutRequest
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	if err := decodeJSON(r.Body, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid JSON body")
		return
	}
	var out billing.AffiliatePayout
	var err error
	switch action {
	case "paid":
		out, err = h.deps.Store.MarkAffiliatePayoutPaid(r.Context(), id, req.TxHash, req.FromAddress, req.By, h.deps.Verifier, h.deps.Now())
	case "cancel":
		out, err = h.deps.Store.CancelAffiliatePayout(r.Context(), id, req.By, req.Note, h.deps.Now())
	default:
		out, err = h.deps.Store.PrepareAffiliatePayout(r.Context(), req.AccountID, req.By, h.deps.Now())
	}
	h.respond(w, out, out.ID, err)
}

func (h *AffiliatePayoutsAdminHandler) respond(w http.ResponseWriter, out any, id string, err error) {
	switch {
	case err == nil:
		if id != "" {
			h.deps.Logger.Info().Str("payout_id", id).Msg("affiliate payout changed by operator")
		}
		writeJSON(w, http.StatusOK, out)
	case errors.Is(err, billing.ErrAffiliatePayoutInvalid):
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_payout", "Give account_id and by to prepare; tx_hash, from_address and by to mark paid; by and note to cancel")
	case errors.Is(err, billing.ErrAffiliateDisabled):
		writeError(w, http.StatusConflict, "invalid_request_error", "payouts_not_open", "Affiliate payouts have not started")
	case errors.Is(err, billing.ErrAffiliatePayoutNotFound):
		writeError(w, http.StatusNotFound, "invalid_request_error", "payout_not_found", "Payout not found")
	case errors.Is(err, billing.ErrAffiliatePayoutNotDue):
		writeError(w, http.StatusConflict, "invalid_request_error", "not_due", "That account is not due a payout; the list gives the reason")
	case errors.Is(err, billing.ErrAffiliatePayoutClosed):
		writeError(w, http.StatusConflict, "invalid_request_error", "payout_closed", "That payout is already paid or cancelled")
	case errors.Is(err, billing.ErrAffiliatePayoutTxUsed):
		writeError(w, http.StatusConflict, "invalid_request_error", "transfer_already_used", "That transfer already paid another payout")
	case errors.Is(err, billing.ErrAffiliatePayoutTxMismatch):
		writeError(w, http.StatusConflict, "invalid_request_error", "transfer_mismatch", "That transfer did not send the exact amount from that address to the affiliate's wallet")
	case errors.Is(err, billing.ErrAffiliatePayoutUnavailable):
		h.deps.Logger.Warn().Err(err).Msg("affiliate payout transfer not checked")
		writeError(w, http.StatusServiceUnavailable, "server_error", "transfer_not_checked", "The transfer could not be checked yet. Nothing was recorded; try again in a minute")
	default:
		h.deps.Logger.Warn().Err(err).Msg("affiliate payout request failed")
		writeError(w, http.StatusServiceUnavailable, "server_error", "payouts_failed", "Payout request failed")
	}
}
