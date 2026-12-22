package affiliateapi

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/augstar/macprovider-coordinator/internal/billing"
)

func (h *Handler) programEnabled(w http.ResponseWriter) bool {
	if !h.deps.PartnersEnabled {
		writeError(w, http.StatusNotFound, "invalid_request_error", "not_found", "Not found")
		return false
	}
	return true
}

func (h *Handler) programFail(w http.ResponseWriter, err error, op string) {
	switch {
	case errors.Is(err, billing.ErrPartnerNotFound):
		writeError(w, http.StatusNotFound, "invalid_request_error", "program_not_enrolled", "This account is not enrolled in the program")
	case errors.Is(err, billing.ErrPartnerInvalid):
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "Invalid query parameters")
	default:
		h.deps.Logger.Warn().Err(err).Str("op", op).Msg("program read failed")
		writeError(w, http.StatusServiceUnavailable, "server_error", "program_unavailable", "Program stats temporarily unavailable")
	}
}

func (h *Handler) handleProgramMe(w http.ResponseWriter, r *http.Request, accountID string) {
	if !h.programEnabled(w) {
		return
	}
	out, err := h.deps.Store.PartnerProgramMeFor(r.Context(), accountID, h.deps.PartnersPayableAfterDays)
	if err != nil {
		h.programFail(w, err, "program_me")
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) handleProgramSummary(w http.ResponseWriter, r *http.Request, accountID string) {
	if !h.programEnabled(w) {
		return
	}
	out, err := h.deps.Store.PartnerProgramSummaryFor(r.Context(), accountID, h.deps.PartnersPayableAfterDays, h.deps.Now())
	if err != nil {
		h.programFail(w, err, "program_summary")
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) handleProgramStatements(w http.ResponseWriter, r *http.Request, accountID string) {
	if !h.programEnabled(w) {
		return
	}
	month := r.URL.Query().Get("month")
	out, err := h.deps.Store.PartnerProgramStatementsFor(r.Context(), accountID, h.deps.PartnersPayableAfterDays, month, h.deps.Now())
	if err != nil {
		h.programFail(w, err, "program_statements")
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) handleProgramTimeseries(w http.ResponseWriter, r *http.Request, accountID string) {
	if !h.programEnabled(w) {
		return
	}
	q := r.URL.Query()
	days := 0
	if rawDays := strings.TrimSpace(q.Get("days")); rawDays != "" {
		n, err := strconv.Atoi(rawDays)
		if err != nil || n < 1 || n > 365 {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "days must be an integer between 1 and 365")
			return
		}
		days = n
	}
	out, err := h.deps.Store.PartnerProgramTimeseriesFor(r.Context(), accountID, q.Get("granularity"), days, h.deps.Now())
	if err != nil {
		h.programFail(w, err, "program_timeseries")
		return
	}
	writeJSON(w, http.StatusOK, out)
}
