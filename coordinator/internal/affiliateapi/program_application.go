package affiliateapi

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/augstar/macprovider-coordinator/internal/billing"
)

// handleProgramApplications returns the account's own applications, and which
// terms version a new one must accept while applications are open.
func (h *Handler) handleProgramApplications(w http.ResponseWriter, r *http.Request, accountID string) {
	apps, err := h.deps.Store.PartnerApplicationsFor(r.Context(), accountID)
	if err != nil {
		h.programFail(w, err, "program_applications")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"open":          h.deps.PartnerApplicationTermsVersion != "",
		"terms_version": h.deps.PartnerApplicationTermsVersion,
		"applications":  apps,
	})
}

func (h *Handler) handleSubmitProgramApplication(w http.ResponseWriter, r *http.Request, accountID string) {
	if h.deps.PartnerApplicationTermsVersion == "" {
		writeError(w, http.StatusForbidden, "permission_error", "applications_closed", "Partner applications are not open")
		return
	}
	var form billing.PartnerApplicationForm
	if err := decodeSingleJSON(r.Body, &form); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid JSON body")
		return
	}
	if form.TermsVersion != h.deps.PartnerApplicationTermsVersion {
		writeError(w, http.StatusConflict, "invalid_request_error", "terms_not_accepted", "Accept the current partner terms to apply")
		return
	}
	app, err := h.deps.Store.SubmitPartnerApplication(r.Context(), accountID, form, h.deps.Now())
	switch {
	case err == nil:
	case errors.Is(err, billing.ErrPartnerApplicationInvalid):
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_application", "Check the application: a field is missing, too long, has unsupported characters or is not allowed for this path")
		return
	case errors.Is(err, billing.ErrPartnerApplicationExists):
		writeError(w, http.StatusConflict, "invalid_request_error", "application_exists", "This account already applied")
		return
	case errors.Is(err, billing.ErrPartnerExists):
		writeError(w, http.StatusConflict, "invalid_request_error", "already_partner", "This account is already a partner")
		return
	default:
		h.deps.Logger.Warn().Err(err).Msg("partner application submit failed")
		writeError(w, http.StatusServiceUnavailable, "server_error", "application_unavailable", "Could not save the application, try again")
		return
	}
	h.deps.Logger.Info().Str("account_id", accountID).Str("path", app.Path).Str("status", app.Status).Msg("partner application submitted")
	writeJSON(w, http.StatusOK, app)
}

// decodeSingleJSON decodes exactly one JSON object with known fields. The
// gateway, the only caller, already refuses a body over 16 KiB with 413.
func decodeSingleJSON(body io.Reader, dst any) error {
	dec := json.NewDecoder(io.LimitReader(body, 64<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return errors.New("trailing content after JSON body")
	}
	return nil
}
