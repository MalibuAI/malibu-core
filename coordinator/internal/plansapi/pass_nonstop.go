package plansapi

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/auth"
	"github.com/augstar/macprovider-coordinator/internal/billing"
)

// PassNonstopNoticesPath mounts the read-only internal query the gateway uses
// to email customers whose Pass was slowed because of nonstop use.
const PassNonstopNoticesPath = "/internal/plans/pass-nonstop-notices"

// AdminPassNonstopExemptionPath keeps the nonstop rule off one account until a
// given time.
const AdminPassNonstopExemptionPath = "/admin/plans/pass/nonstop-exemption"

// NewPassNonstopNoticesHandler serves GET /internal/plans/pass-nonstop-notices
// behind internal gateway bearer auth. It returns ids, the tier and times only.
func NewPassNonstopNoticesHandler(deps UnlimitedNudgeDeps) http.Handler {
	if deps.Now == nil {
		deps.Now = func() time.Time { return time.Now().UTC() }
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if deps.GatewayServiceToken == "" || auth.GatewayInternalBearerMatches(r.Header, deps.GatewayServiceToken) == auth.BearerKindNone {
			writeError(w, http.StatusUnauthorized, "authentication_error", "unauthorized", "Unauthorized")
			return
		}
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
			return
		}
		if deps.Store == nil {
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "plans_unavailable", "Plans service unavailable")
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
