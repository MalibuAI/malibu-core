package plansapi

import (
	"errors"
	"net/http"

	"github.com/augstar/macprovider-coordinator/internal/billing"
)

// serveUnlimitedBusyBehavior serves GET and PUT
// /internal/plans/unlimited/busy-behavior: the account's
// Unlimited Plan busy behavior. PUT takes exactly
// {"busy_behavior": "wait"|"fail_fast"|"payg_overflow", "slow_lane_overflow": bool}
// (slow_lane_overflow optional, false by default, true only with
// payg_overflow) and answers the saved setting.
func (h *Handler) serveUnlimitedBusyBehavior(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodPut {
		w.Header().Set("Allow", "GET, PUT")
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	accountID, ok := parseAccountIDHeader(w, r)
	if !ok {
		return
	}
	if r.Method == http.MethodGet {
		settings, err := h.deps.Store.UnlimitedBusySettingsFor(r.Context(), accountID)
		if err != nil {
			h.deps.Logger.Warn().Err(err).Str("account_id", accountID).Msg("unlimited busy behavior lookup failed")
			writeError(w, http.StatusServiceUnavailable, "server_error", "plans_unavailable", "Could not load the busy behavior")
			return
		}
		writeJSON(w, http.StatusOK, busyBehaviorBody(settings))
		return
	}
	var req struct {
		BusyBehavior     *string `json:"busy_behavior"`
		SlowLaneOverflow *bool   `json:"slow_lane_overflow,omitempty"`
	}
	if !decodeUnlimitedBody(w, r, &req) {
		return
	}
	if req.BusyBehavior == nil || !billing.ValidUnlimitedBusyBehavior(*req.BusyBehavior) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_busy_behavior", `busy_behavior must be "wait", "fail_fast" or "payg_overflow"`)
		return
	}
	slow := req.SlowLaneOverflow != nil && *req.SlowLaneOverflow
	if slow && *req.BusyBehavior != billing.UnlimitedBusyPaygOverflow {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_busy_behavior", `slow_lane_overflow can be true only with busy_behavior "payg_overflow"`)
		return
	}
	settings, err := h.deps.Store.SetUnlimitedBusySettings(r.Context(), accountID, *req.BusyBehavior, slow, h.deps.Now())
	if err != nil {
		if errors.Is(err, billing.ErrUnlimitedBusySettingsInvalid) {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_busy_behavior", "Invalid busy behavior")
			return
		}
		h.deps.Logger.Warn().Err(err).Str("account_id", accountID).Msg("unlimited busy behavior save failed")
		writeError(w, http.StatusServiceUnavailable, "server_error", "plans_unavailable", "Could not save the busy behavior")
		return
	}
	h.deps.Logger.Info().Str("account_id", accountID).Str("busy_behavior", settings.BusyBehavior).Bool("slow_lane_overflow", settings.SlowLaneOverflow).Msg("unlimited busy behavior saved")
	writeJSON(w, http.StatusOK, busyBehaviorBody(settings))
}

func busyBehaviorBody(s billing.UnlimitedBusySettings) map[string]any {
	body := map[string]any{
		"busy_behavior":      s.BusyBehavior,
		"slow_lane_overflow": s.SlowLaneOverflow,
	}
	if s.UpdatedAt != "" {
		body["updated_at"] = s.UpdatedAt
	}
	return body
}
