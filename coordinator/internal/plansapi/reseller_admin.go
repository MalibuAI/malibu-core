package plansapi

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/auth"
	"github.com/augstar/macprovider-coordinator/internal/billing"
)

// Operator-only reseller provisioning allowlist routes on the provider surface:
//
//	GET  /admin/reseller/accounts
//	POST /admin/reseller/accounts
//	POST /admin/reseller/accounts/{account_id}/suspend
//	POST /admin/reseller/accounts/{account_id}/resume
const AdminResellerAccountsPath = "/admin/reseller/accounts"

// ResellerAdminHandler serves operator-only reseller account allowlist routes.
type ResellerAdminHandler struct {
	deps AdminDeps
}

// NewResellerAdminHandler constructs a ResellerAdminHandler.
func NewResellerAdminHandler(deps AdminDeps) *ResellerAdminHandler {
	if deps.Now == nil {
		deps.Now = func() time.Time { return time.Now().UTC() }
	}
	return &ResellerAdminHandler{deps: deps}
}

type upsertResellerAccountRequest struct {
	AccountID          string `json:"account_id"`
	Status             string `json:"status,omitempty"`
	MaxActiveChildKeys int    `json:"max_active_child_keys,omitempty"`
	DefaultRPM         int    `json:"default_rpm_limit,omitempty"`
	DefaultConcurrency int    `json:"default_concurrency_limit,omitempty"`
	Note               string `json:"note,omitempty"`
}

type resellerStatusRequest struct {
	Note string `json:"note,omitempty"`
}

func (h *ResellerAdminHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.TrimSpace(h.deps.OperatorKey) == "" || !auth.OperatorOnlyBearerMatches(r.Header, h.deps.OperatorKey) {
		writeError(w, http.StatusUnauthorized, "authentication_error", "unauthorized", "operator bearer token required")
		return
	}
	if h.deps.Store == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "reseller_unavailable", "Reseller admin unavailable")
		return
	}
	path := r.URL.Path
	switch {
	case path == AdminResellerAccountsPath && r.Method == http.MethodGet:
		h.list(w, r)
	case path == AdminResellerAccountsPath && r.Method == http.MethodPost:
		h.upsert(w, r)
	case strings.HasPrefix(path, AdminResellerAccountsPath+"/") && r.Method == http.MethodPost:
		rest := strings.TrimPrefix(path, AdminResellerAccountsPath+"/")
		parts := strings.Split(rest, "/")
		if len(parts) != 2 || !accountIDPattern.MatchString(parts[0]) {
			writeError(w, http.StatusNotFound, "invalid_request_error", "not_found", "Not found")
			return
		}
		switch parts[1] {
		case "suspend":
			h.setStatus(w, r, parts[0], billing.ResellerStatusSuspended)
		case "resume":
			h.setStatus(w, r, parts[0], billing.ResellerStatusActive)
		default:
			writeError(w, http.StatusNotFound, "invalid_request_error", "not_found", "Not found")
		}
	default:
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
	}
}

func (h *ResellerAdminHandler) list(w http.ResponseWriter, r *http.Request) {
	accounts, truncated, err := h.deps.Store.ListResellerAccounts(r.Context())
	if err != nil {
		h.deps.Logger.Warn().Err(err).Msg("list reseller accounts failed")
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "reseller_unavailable", "Could not list reseller accounts")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": accounts, "truncated": truncated})
}

func (h *ResellerAdminHandler) upsert(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	var req upsertResellerAccountRequest
	if err := decodeJSON(r.Body, &req); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large", "Request body too large")
			return
		}
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid JSON body")
		return
	}
	if !accountIDPattern.MatchString(req.AccountID) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_account", "Invalid account")
		return
	}
	rec, err := h.deps.Store.UpsertResellerAccount(r.Context(), billing.ResellerAccountInput{
		AccountID:          req.AccountID,
		Status:             req.Status,
		MaxActiveChildKeys: req.MaxActiveChildKeys,
		DefaultRPM:         req.DefaultRPM,
		DefaultConcurrency: req.DefaultConcurrency,
		Note:               req.Note,
	}, h.deps.Now())
	if errors.Is(err, billing.ErrPrepaidInvalid) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "Invalid reseller account configuration")
		return
	}
	if err != nil {
		h.deps.Logger.Warn().Err(err).Str("account_id", req.AccountID).Msg("upsert reseller account failed")
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "reseller_unavailable", "Could not save reseller account")
		return
	}
	h.deps.Logger.Info().Str("account_id", rec.AccountID).Str("status", rec.Status).Bool("cards_blocked", rec.CardsBlocked).Msg("operator updated reseller account")
	writeJSON(w, http.StatusOK, rec)
}

func (h *ResellerAdminHandler) setStatus(w http.ResponseWriter, r *http.Request, accountID, status string) {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	var req resellerStatusRequest
	if r.Body != nil && r.ContentLength != 0 {
		if err := decodeJSON(r.Body, &req); err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				writeError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large", "Request body too large")
				return
			}
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid JSON body")
			return
		}
	}
	rec, err := h.deps.Store.SetResellerAccountStatus(r.Context(), accountID, status, req.Note, h.deps.Now())
	if errors.Is(err, billing.ErrResellerNotFound) {
		writeError(w, http.StatusNotFound, "invalid_request_error", "reseller_not_found", "Reseller account not found")
		return
	}
	if errors.Is(err, billing.ErrPrepaidInvalid) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_note", "Invalid note")
		return
	}
	if err != nil {
		h.deps.Logger.Warn().Err(err).Str("account_id", accountID).Msg("update reseller status failed")
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "reseller_unavailable", "Could not update reseller account")
		return
	}
	h.deps.Logger.Warn().Str("account_id", accountID).Str("status", status).Msg("operator changed reseller account status")
	writeJSON(w, http.StatusOK, rec)
}
