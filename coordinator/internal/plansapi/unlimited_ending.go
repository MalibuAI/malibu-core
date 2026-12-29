package plansapi

import (
	"net/http"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/auth"
	"github.com/augstar/macprovider-coordinator/internal/billing"
)

// UnlimitedEndingPeriodsPath mounts the read-only internal query the gateway
// uses to remind buyers whose Unlimited period does not renew by itself.
const UnlimitedEndingPeriodsPath = "/internal/plans/unlimited/ending-periods"

const (
	defaultEndingWithinMinutes = 3 * 24 * 60
	maxEndingWithinMinutes     = int(billing.PlanRenewalWindow / time.Minute)
)

// NewUnlimitedEndingHandler serves GET /internal/plans/unlimited/ending-periods
// behind internal gateway bearer auth. It returns ids, times and prices only.
func NewUnlimitedEndingHandler(deps UnlimitedNudgeDeps) http.Handler {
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
		within, okWithin := parseIntQueryParam(q.Get("within_minutes"), defaultEndingWithinMinutes)
		limit, okLimit := parseIntQueryParam(q.Get("limit"), defaultNudgeLimit)
		afterID, okAfter := parseInt64QueryParam(q.Get("after_id"), 0)
		if !okWithin || within < 1 || within > maxEndingWithinMinutes || !okLimit || limit < 1 || limit > maxNudgeLimit || !okAfter || afterID < 0 {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_query", "within_minutes must be 1-10080, limit 1-500 and after_id non-negative")
			return
		}
		periods, err := deps.Store.ListUnlimitedEndingPeriods(r.Context(), time.Duration(within)*time.Minute, afterID, limit, deps.Now().UTC())
		if err != nil {
			deps.Logger.Warn().Err(err).Msg("unlimited ending periods query failed")
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "plans_unavailable", "Could not query ending periods")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"object": "list", "periods": periods})
	})
}
