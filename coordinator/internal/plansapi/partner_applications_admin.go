package plansapi

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/augstar/macprovider-coordinator/internal/billing"
)

type partnerApplicationApproveRequest struct {
	Code                string `json:"code"`
	UnlimitedShareBps   *int   `json:"unlimited_share_bps"`
	AttributionTermDays *int   `json:"attribution_term_days"`
	DecidedBy           string `json:"decided_by"`
	Note                string `json:"note"`
}

type partnerApplicationRejectRequest struct {
	DecidedBy string `json:"decided_by"`
	Note      string `json:"note"`
}

// serveApplications routes AdminPartnersPath/applications/*; rest is the path
// after "applications".
func (h *PartnersAdminHandler) serveApplications(w http.ResponseWriter, r *http.Request, rest []string) {
	method := ""
	switch {
	case len(rest) == 0:
		method = http.MethodGet
	case len(rest) == 2 && (rest[1] == "approve" || rest[1] == "reject"):
		method = http.MethodPost
	default:
		writeError(w, http.StatusNotFound, "invalid_request_error", "not_found", "Not found")
		return
	}
	if r.Method != method {
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if len(rest) == 0 {
		h.listApplications(w, r)
		return
	}
	h.decideApplication(w, r, rest[0], rest[1])
}

func (h *PartnersAdminHandler) listApplications(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	before := int64(0)
	if raw := q.Get("before"); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n <= 0 {
			h.fail(w, billing.ErrPartnerApplicationInvalid, "applications")
			return
		}
		before = n
	}
	apps, err := h.deps.Store.ListPartnerApplications(r.Context(), q.Get("status"), before)
	if err != nil {
		h.fail(w, err, "applications")
		return
	}
	next := int64(0)
	if len(apps) == billing.PartnerApplicationPageSize {
		next = apps[len(apps)-1].ID
	}
	writeJSON(w, http.StatusOK, map[string]any{"applications": apps, "next_before": next})
}

func writeInvalidApproval(w http.ResponseWriter) {
	writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_partner",
		"Approval needs the agreed code (3-32 of [a-z0-9_-], not a generated or reserved one), share (1-5000 bps) and term (1-1095 days)")
}

func (h *PartnersAdminHandler) decideApplication(w http.ResponseWriter, r *http.Request, rawID, action string) {
	id, err := strconv.ParseInt(rawID, 10, 64)
	if err != nil || id <= 0 {
		h.fail(w, billing.ErrPartnerApplicationNotFound, action)
		return
	}
	var app billing.PartnerApplication
	if action == "approve" {
		var req partnerApplicationApproveRequest
		if !h.decode(w, r, &req) {
			return
		}
		if req.UnlimitedShareBps == nil || req.AttributionTermDays == nil {
			writeInvalidApproval(w)
			return
		}
		app, err = h.deps.Store.ApprovePartnerApplication(r.Context(), id, billing.PartnerApproval{
			Code: req.Code, ShareBps: *req.UnlimitedShareBps, TermDays: *req.AttributionTermDays,
			DecidedBy: req.DecidedBy, Note: req.Note,
		}, h.deps.Now())
	} else {
		var req partnerApplicationRejectRequest
		if !h.decode(w, r, &req) {
			return
		}
		app, err = h.deps.Store.RejectPartnerApplication(r.Context(), id, req.DecidedBy, req.Note, h.deps.Now())
	}
	if errors.Is(err, billing.ErrPartnerInvalid) {
		writeInvalidApproval(w)
		return
	}
	if err != nil {
		h.fail(w, err, action)
		return
	}
	h.deps.Logger.Info().Int64("application", app.ID).Str("account_id", app.AccountID).Str("status", app.Status).
		Str("partner", app.PartnerCode).Int("share_bps", app.ShareBps).Msg("partner application decided by operator")
	writeJSON(w, http.StatusOK, app)
}
