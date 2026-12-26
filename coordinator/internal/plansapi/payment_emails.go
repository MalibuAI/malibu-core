package plansapi

import (
	"net/http"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/auth"
	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/rs/zerolog"
)

// RecentPaymentEventsPath mounts the read-only internal query used by the
// gateway to send transactional payment confirmation emails.
const RecentPaymentEventsPath = "/internal/billing/recent-payment-events"

const (
	defaultRecentPaymentMaxAgeMinutes = 60
	minRecentPaymentMaxAgeMinutes     = 5
	maxRecentPaymentMaxAgeMinutes     = 1440
	defaultRecentPaymentLimit         = 100
	maxRecentPaymentLimit             = 500
)

// RecentPaymentEventsDeps injects dependencies for the recent payment events endpoint.
type RecentPaymentEventsDeps struct {
	GatewayServiceToken string
	Store               *billing.Store
	Logger              zerolog.Logger
	Now                 func() time.Time
}

// NewRecentPaymentEventsHandler serves GET /internal/billing/recent-payment-events
// behind internal gateway bearer auth. It returns IDs, amounts, rails,
// timestamps, and short receipt references only (no PII).
func NewRecentPaymentEventsHandler(deps RecentPaymentEventsDeps) http.Handler {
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
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "billing_unavailable", "Billing service unavailable")
			return
		}

		q := r.URL.Query()
		maxAgeMin, ok := parseIntQueryParam(q.Get("max_age_minutes"), defaultRecentPaymentMaxAgeMinutes)
		if !ok || maxAgeMin < minRecentPaymentMaxAgeMinutes || maxAgeMin > maxRecentPaymentMaxAgeMinutes {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_max_age_minutes", "max_age_minutes must be an integer between 5 and 1440")
			return
		}
		limit, ok := parseIntQueryParam(q.Get("limit"), defaultRecentPaymentLimit)
		if !ok || limit < 1 || limit > maxRecentPaymentLimit {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_limit", "limit must be an integer between 1 and 500")
			return
		}

		var cursor billing.PaymentEventCursor
		rawAfterTS := strings.TrimSpace(q.Get("after_ts"))
		rawAfterID := strings.TrimSpace(q.Get("after_event_id"))
		if (rawAfterTS == "") != (rawAfterID == "") {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_cursor", "after_ts and after_event_id must be provided together")
			return
		}
		if rawAfterTS != "" {
			parsed, err := time.Parse(time.RFC3339Nano, rawAfterTS)
			if err != nil {
				writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_after_ts", "after_ts must be RFC3339 or RFC3339Nano")
				return
			}
			if len(rawAfterID) > 512 {
				writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_after_event_id", "after_event_id is too long")
				return
			}
			cursor = billing.PaymentEventCursor{
				AfterTS:      parsed.UTC(),
				AfterEventID: rawAfterID,
			}
		}

		events, err := deps.Store.ListRecentPaymentEvents(
			r.Context(),
			time.Duration(maxAgeMin)*time.Minute,
			limit,
			cursor,
			deps.Now().UTC(),
		)
		if err != nil {
			deps.Logger.Warn().Err(err).Msg("payment emails: recent payment events query failed")
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "billing_unavailable", "Could not query recent payment events")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"object": "list",
			"events": events,
		})
	})
}
