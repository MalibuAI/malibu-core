package plansapi

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/auth"
	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/prepaid"
)

// PassNonstopNoticesPath mounts the read-only internal query the gateway uses
// to email customers whose Pass was slowed because of nonstop use.
const PassNonstopNoticesPath = "/internal/plans/pass-nonstop-notices"

// AdminPassNonstopExemptionPath keeps the nonstop rule off one account until a
// given time.
const AdminPassNonstopExemptionPath = "/admin/plans/pass/nonstop-exemption"

// Non-renewals that the nonstop rule decided after a warning, and their undo.
const (
	AdminPassNonstopNonRenewalsPath = "/admin/plans/pass/nonstop-non-renewals"
	AdminPassNonstopUndoPath        = "/admin/plans/pass/nonstop-non-renewals/undo"
)

// NewPassNonstopNoticesHandler serves /internal/plans/pass-nonstop-notices
// behind internal gateway bearer auth. GET returns ids, the tier and times only.
// POST {"id"} reports that the email of one notice was sent.
func NewPassNonstopNoticesHandler(deps UnlimitedNudgeDeps) http.Handler {
	if deps.Now == nil {
		deps.Now = func() time.Time { return time.Now().UTC() }
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if deps.GatewayServiceToken == "" || auth.GatewayInternalBearerMatches(r.Header, deps.GatewayServiceToken) == auth.BearerKindNone {
			writeError(w, http.StatusUnauthorized, "authentication_error", "unauthorized", "Unauthorized")
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodPost {
			w.Header().Set("Allow", "GET, POST")
			writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
			return
		}
		if deps.Store == nil {
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "plans_unavailable", "Plans service unavailable")
			return
		}
		if r.Method == http.MethodPost {
			servePassNonstopSent(w, r, deps)
			return
		}
		q := r.URL.Query()
		limit, okLimit := parseIntQueryParam(q.Get("limit"), defaultNudgeLimit)
		afterID, okAfter := parseInt64QueryParam(q.Get("after_id"), 0)
		if !okLimit || limit < 1 || limit > maxNudgeLimit || !okAfter || afterID < 0 {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_query", "limit must be 1-500 and after_id non-negative")
			return
		}
		notices, err := deps.Store.ListPassNonstopNotices(r.Context(), afterID, limit, deps.Now().UTC())
		if err != nil {
			deps.Logger.Warn().Err(err).Msg("pass nonstop notices query failed")
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "plans_unavailable", "Could not query Pass notices")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"object": "list", "notices": notices})
	})
}

func servePassNonstopSent(w http.ResponseWriter, r *http.Request, deps UnlimitedNudgeDeps) {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	var req struct {
		ID int64 `json:"id"`
	}
	if err := decodeJSON(r.Body, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid JSON body")
		return
	}
	err := deps.Store.RecordPassNonstopWarning(r.Context(), req.ID, deps.Now().UTC())
	switch {
	case errors.Is(err, billing.ErrPlanInvalidInput):
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "id must name a slowdown by the nonstop rule")
	case err != nil:
		deps.Logger.Warn().Err(err).Int64("id", req.ID).Msg("pass nonstop warning not recorded")
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "plans_unavailable", "Could not record the sent email")
	default:
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	}
}

// serveNonstopNonRenewals lists the newest cases; with account_id only those of
// one account, with its use by hour, to check what a customer replies.
func (h *PassAdminHandler) serveNonstopNonRenewals(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if h.deps.Store == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "pass_non_renewals_unavailable", "Pass non-renewals are unavailable")
		return
	}
	accountID := ""
	if q := r.URL.Query(); q.Has("account_id") {
		if accountID = q.Get("account_id"); !accountIDPattern.MatchString(accountID) {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_account", "Invalid account")
			return
		}
	}
	cases, err := h.deps.Store.PassNonstopNonRenewals(r.Context(), accountID)
	out := map[string]any{"mode": h.deps.Store.PassNonRenewalMode(), "cases": cases}
	if err == nil && accountID != "" {
		out["use"], err = h.deps.Store.PassUseByHour(r.Context(), accountID, h.now())
	}
	if err != nil {
		h.deps.Logger.Warn().Err(err).Str("account_id", accountID).Msg("pass non-renewals query failed")
		writeError(w, http.StatusServiceUnavailable, "server_error", "pass_non_renewals_failed", "Could not read the Pass non-renewals")
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// serveNonstopUndo lifts a non-renewal by the nonstop rule.
func (h *PassAdminHandler) serveNonstopUndo(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if h.deps.Store == nil || h.deps.RenewalLocker == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "pass_undo_unavailable", "The undo is unavailable")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	var req struct {
		AccountID      string `json:"account_id"`
		ExemptUntilUTC string `json:"exempt_until_utc"`
		Note           string `json:"note"`
	}
	if err := decodeJSON(r.Body, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid JSON body")
		return
	}
	const invalid = "account_id, note and exempt_until_utc (RFC 3339, in the future, at most 366 days ahead) are required"
	until, err := time.Parse(time.RFC3339, strings.TrimSpace(req.ExemptUntilUTC))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", invalid)
		return
	}
	changed, err := h.deps.RenewalLocker.UndoPassNonstopNonRenewal(r.Context(), req.AccountID, until, req.Note)
	h.deps.Logger.Warn().Err(err).Str("account_id", req.AccountID).Bool("changed", changed).Msg("pass nonstop non-renewal undo")
	renewal := ""
	switch {
	case err == nil:
	case errors.Is(err, billing.ErrPlanInvalidInput):
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", invalid)
		return
	case errors.Is(err, billing.ErrPassNonRenewalNotFound):
		writeError(w, http.StatusNotFound, "invalid_request_error", "non_renewal_not_found", "The nonstop rule stopped no renewal of this account")
		return
	case errors.Is(err, billing.ErrAllSubscriptionsRefused):
		writeError(w, http.StatusConflict, "invalid_request_error", "all_subscriptions_refused", `All subscriptions are refused for this account. Nothing was changed. Clear plan "all" first`)
		return
	case errors.Is(err, billing.ErrPlanNotRenewed), errors.Is(err, billing.ErrSubscriptionsUnavailable):
		writeError(w, http.StatusConflict, "invalid_request_error", "pass_refused", "Another refusal covers the Pass of this account, by staff or by a match. Lift that one first")
		return
	case errors.Is(err, billing.ErrPassDeepPace):
		writeError(w, http.StatusConflict, "invalid_request_error", "pass_deep_pace", "This Pass is at the deep pace, which stops its renewal too. Nothing was changed. Clear the pace first")
		return
	case errors.Is(err, prepaid.ErrPassNotResumable):
		renewal = "The undo is saved, but this Pass will not renew: it has ended, or the account cannot be charged. The customer has to buy a new one"
	case errors.Is(err, prepaid.ErrStripeUpstream), errors.Is(err, prepaid.ErrPassCardUnavailable):
		writeError(w, http.StatusBadGateway, "api_error", "stripe_upstream_error", "The undo is saved, but renewal is not turned back on in Stripe yet. Send the same request again, which is safe")
		return
	default:
		writeError(w, http.StatusServiceUnavailable, "server_error", "pass_undo_failed", "Could not finish the undo; check the account's state before you repeat it")
		return
	}
	cases, err := h.deps.Store.PassNonstopNonRenewals(r.Context(), req.AccountID)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "server_error", "pass_undo_failed", "The undo is saved, but the account's state could not be read")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"changed": changed, "warning": renewal, "cases": cases})
}

type adminPassExemptionRequest struct {
	AccountID string `json:"account_id"`
	UntilUTC  string `json:"until_utc"`
	Note      string `json:"note"`
}

func (h *PassAdminHandler) serveNonstopExemption(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if h.deps.Store == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "pass_exemption_unavailable", "Pass exemption service unavailable")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	var req adminPassExemptionRequest
	if err := decodeJSON(r.Body, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid JSON body")
		return
	}
	const invalid = "account_id, note and until_utc (RFC 3339, at most 366 days ahead) are required"
	until, err := time.Parse(time.RFC3339, strings.TrimSpace(req.UntilUTC))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", invalid)
		return
	}
	now := h.now()
	pace, err := h.deps.Store.SetPassNonstopExemption(r.Context(), req.AccountID, until, req.Note, now)
	switch {
	case errors.Is(err, billing.ErrPlanInvalidInput):
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", invalid)
		return
	case err != nil:
		h.deps.Logger.Warn().Err(err).Str("account_id", req.AccountID).Msg("pass nonstop exemption failed")
		writeError(w, http.StatusServiceUnavailable, "server_error", "pass_exemption_failed", "Could not record the exemption")
		return
	}
	h.deps.Logger.Info().Str("account_id", req.AccountID).Time("until", until.UTC()).Msg("pass nonstop exemption set by operator")
	writeJSON(w, http.StatusOK, map[string]any{
		"account_id": strings.TrimSpace(req.AccountID), "exempt": until.After(now), "until_utc": until.UTC().Format(time.RFC3339), "pace": pace,
	})
}
