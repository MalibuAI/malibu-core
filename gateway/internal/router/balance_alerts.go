package router

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
)

// SPEC-052-R007 low-balance alerts, gateway side. The coordinator stores the
// alert and delivers the webhook; the gateway authenticates the API key,
// refuses changes and test sends from a key-budget-locked key (an agent must
// not redirect or probe the owner's alerts), and relays the coordinator's
// answer as fixed codes, never its raw error text.

const balanceAlertBodyLimit = 4 << 10

// balanceAlertFields are the only fields relayed from a coordinator 200, per
// route; anything else the coordinator may add stays internal.
var balanceAlertFields = map[string][]string{
	"balance-alerts":      {"threshold_credits", "threshold_usdc", "enabled", "webhook_url", "secret_set", "signing_secret", "last_result", "last_sent_at", "last_attempt_at"},
	"balance-alerts/test": {"delivered", "status", "result"},
}

// maskedWebhookURL replaces a saved webhook URL for a key-budget-locked key:
// any part of a webhook URL, host included, may carry a capability token. It
// is not a valid webhook_url, so it can never be saved back by mistake.
const maskedWebhookURL = "https://…"

func writeBalanceAlertsUnavailable(w http.ResponseWriter) {
	writeError(w, http.StatusServiceUnavailable, "service_unavailable", "balance_alerts_unavailable", "Balance alerts are unavailable; retry shortly")
}

// handleBalanceAlerts serves GET and PUT /v1/balance/alerts and
// POST /v1/balance/alerts/test.
func (s *Server) handleBalanceAlerts(w http.ResponseWriter, r *http.Request, test bool) {
	method, route := r.Method, "balance-alerts"
	switch {
	case test && method == http.MethodPost:
		route = "balance-alerts/test"
	case !test && (method == http.MethodGet || method == http.MethodPut):
	default:
		if test {
			w.Header().Set("Allow", http.MethodPost)
		} else {
			w.Header().Set("Allow", "GET, PUT")
		}
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	validation, ok := s.requireBearer(w, r)
	if !ok {
		return
	}
	var body []byte
	if method == http.MethodPut {
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, balanceAlertBodyLimit))
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large", "Request body too large")
			return
		}
		if err != nil || !json.Valid(raw) {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Request body must be JSON")
			return
		}
		body = raw
	}
	// Fail closed: a request that cannot tell whether its key is locked is
	// refused, so an owner never receives a masked URL it could save back.
	locked, err := s.callerKeyLocked(r, validation.AccountID, validation.KeyID)
	if err != nil {
		writeBalanceAlertsUnavailable(w)
		return
	}
	if locked && method != http.MethodGet {
		writeKeyBudgetLocked(w)
		return
	}
	status, payload, err := s.callKeyBudgets(r.Context(), method, route, validation.AccountID, requestID(r), body)
	if err != nil {
		writeBalanceAlertsUnavailable(w)
		return
	}
	setNoStoreHeaders(w.Header())
	switch code := coordinatorErrorCode(payload); {
	case status == http.StatusOK:
		var in map[string]any
		if json.Unmarshal(payload, &in) != nil {
			writeBalanceAlertsUnavailable(w)
			return
		}
		out := map[string]any{}
		for _, k := range balanceAlertFields[route] {
			if v, ok := in[k]; ok {
				out[k] = v
			}
		}
		if locked {
			if v, ok := out["webhook_url"].(string); ok && v != "" {
				out["webhook_url"], out["webhook_url_masked"] = maskedWebhookURL, true
			}
		}
		writeJSON(w, http.StatusOK, out)
	case status == http.StatusBadRequest && code == "invalid_webhook_url":
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_webhook_url", "webhook_url must be https:// on port 443 with a public host name, no credentials and no fragment")
	case status == http.StatusBadRequest && code == "invalid_threshold":
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_threshold", "threshold_credits must be 0 to 10^15, and positive with a webhook_url to enable the alert")
	case status == http.StatusBadRequest && code == "invalid_request_body":
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", `Body must be {"threshold_credits": integer, "webhook_url": string or null, "enabled": bool, "rotate_secret": bool (optional)}`)
	case status == http.StatusConflict && code == "webhook_not_configured":
		writeError(w, http.StatusConflict, "invalid_request_error", "webhook_not_configured", "Save a webhook_url before sending a test alert")
	case status == http.StatusTooManyRequests && code == "alert_test_rate_limited":
		w.Header().Set("Retry-After", strconv.Itoa(60))
		writeError(w, http.StatusTooManyRequests, "rate_limit_error", "alert_test_rate_limited", "One test alert a minute; retry shortly")
	default:
		writeBalanceAlertsUnavailable(w)
	}
}

// callerKeyLocked reports whether the calling key is key-budget locked
// (SPEC-052-R006). It fails closed when budgets may exist but the coordinator
// cannot say.
func (s *Server) callerKeyLocked(r *http.Request, accountID, keyID string) (bool, error) {
	b, err := s.keyBudgetFor(r.Context(), accountID, keyID, requestID(r))
	if errors.Is(err, errKeyBudgetNotFound) || errors.Is(err, errKeyBudgetsUnconfigured) || errors.Is(err, errKeyBudgetsAbsent) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if b.IsResellerChild {
		return true, nil
	}
	if !b.hasSafetyControl() {
		return false, nil
	}
	keys, err := s.store.ListAPIKeys(r.Context(), accountID)
	if err != nil {
		return false, err
	}
	return keyBudgetLocked(accountID, keys, map[string]coordinatorKeyBudget{keyID: b}, keyID), nil
}
