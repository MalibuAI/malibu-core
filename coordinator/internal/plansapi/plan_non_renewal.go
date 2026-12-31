package plansapi

import (
	"net/http"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/auth"
	"github.com/augstar/macprovider-coordinator/internal/billing"
)

// PlanNonRenewalNoticesPath mounts the read-only internal query the gateway
// uses to email customers whose plan is not renewed.
const PlanNonRenewalNoticesPath = "/internal/plans/non-renewal-notices"

// NewPlanNonRenewalNoticesHandler serves GET /internal/plans/non-renewal-notices
// behind internal gateway bearer auth. It returns ids, plan names and times
// only, never the operator's note.
func NewPlanNonRenewalNoticesHandler(deps UnlimitedNudgeDeps) http.Handler {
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
		notices, err := deps.Store.ListPlanNonRenewalNotices(r.Context(), afterID, limit, deps.Now().UTC())
		if err != nil {
			deps.Logger.Warn().Err(err).Msg("plan non-renewal notices query failed")
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "plans_unavailable", "Could not query non-renewal notices")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"object": "list", "notices": notices})
	})
}

// writePlanRefusal answers a plan that the account may not have, and reports
// whether err was such a refusal.
func writePlanRefusal(w http.ResponseWriter, err error) bool {
	code, msg, refused := billing.PlanRefusal(err)
	if refused {
		writeError(w, http.StatusForbidden, "permission_error", code, msg)
	}
	return refused
}

// writeGrantRefusal is writePlanRefusal for the free periods that an operator or
// support gives. It answers 409 like the other refusals of those routes, which
// the gateway passes on to support staff.
func writeGrantRefusal(w http.ResponseWriter, err error) bool {
	code, _, refused := billing.PlanRefusal(err)
	if refused {
		msg := "Malibu does not renew the Unlimited plan for this account, so no free period can be given until the lock is released"
		if code == billing.SubscriptionsUnavailableCode {
			msg = "Subscriptions are switched off for this account, so no free period can be given until the ban is lifted"
		}
		writeError(w, http.StatusConflict, "invalid_request_error", code, msg)
	}
	return refused
}
