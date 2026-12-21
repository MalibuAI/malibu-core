package plansapi

import (
	"net/http"
	"strconv"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/auth"
	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/rs/zerolog"
)

// UnlimitedZeroUsageTrialsPath mounts the read-only internal query used by the
// gateway to find zero-usage Unlimited Plan trials inside the nudge window.
const UnlimitedZeroUsageTrialsPath = "/internal/plans/unlimited/zero-usage-trials"

const (
	defaultNudgeMinAgeMinutes = 120
	defaultNudgeMaxAgeMinutes = 1080
	defaultNudgeLimit         = 100
	minNudgeMinAgeMinutes     = 5
	maxNudgeMaxAgeMinutes     = 2880
	maxNudgeLimit             = 500
)

// UnlimitedNudgeDeps injects dependencies for the zero-usage trials endpoint.
type UnlimitedNudgeDeps struct {
	GatewayServiceToken string
	Store               *billing.Store
	Logger              zerolog.Logger
	Now                 func() time.Time
}

// NewUnlimitedNudgeHandler serves GET /internal/plans/unlimited/zero-usage-trials
// behind internal gateway bearer auth. It returns account/subscription ids and
// timestamps only (no PII).
func NewUnlimitedNudgeHandler(deps UnlimitedNudgeDeps) http.Handler {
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
		minAgeMin, ok := parseIntQueryParam(q.Get("min_age_minutes"), defaultNudgeMinAgeMinutes)
		if !ok || minAgeMin < minNudgeMinAgeMinutes || minAgeMin >= maxNudgeMaxAgeMinutes {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_min_age_minutes", "min_age_minutes must be an integer between 5 and 2879")
			return
		}
		maxAgeMin, ok := parseIntQueryParam(q.Get("max_age_minutes"), defaultNudgeMaxAgeMinutes)
		if !ok || maxAgeMin <= minAgeMin || maxAgeMin > maxNudgeMaxAgeMinutes {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_max_age_minutes", "max_age_minutes must exceed min_age_minutes and be at most 2880")
			return
		}
		limit, ok := parseIntQueryParam(q.Get("limit"), defaultNudgeLimit)
		if !ok || limit < 1 || limit > maxNudgeLimit {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_limit", "limit must be an integer between 1 and 500")
			return
		}
		afterID, ok := parseInt64QueryParam(q.Get("after_id"), 0)
		if !ok || afterID < 0 {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_after_id", "after_id must be a non-negative integer")
			return
		}

		trials, err := deps.Store.ListZeroUsageUnlimitedTrials(
			r.Context(),
			time.Duration(minAgeMin)*time.Minute,
			time.Duration(maxAgeMin)*time.Minute,
			afterID,
			limit,
			deps.Now().UTC(),
		)
		if err != nil {
			deps.Logger.Warn().Err(err).Msg("unlimited nudge: zero-usage trial query failed")
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "plans_unavailable", "Could not query zero-usage trials")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"object": "list",
			"trials": trials,
		})
	})
}

func parseIntQueryParam(raw string, def int) (int, bool) {
	if raw == "" {
		return def, true
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return 0, false
	}
	return v, true
}

func parseInt64QueryParam(raw string, def int64) (int64, bool) {
	if raw == "" {
		return def, true
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}
