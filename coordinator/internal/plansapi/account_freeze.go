package plansapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/auth"
	"github.com/augstar/macprovider-coordinator/internal/billing"
)

// Operator-only account freeze routes on the provider surface (SPEC-005
// §2.1f), next to /admin/plans/*:
//
//	GET  /admin/accounts/freeze               active freezes of all accounts
//	GET  /admin/accounts/freeze?account_id=X  one account's state and history
//	POST /admin/accounts/freeze               {"account_id", "note"}
//	POST /admin/accounts/unfreeze             {"account_id", "note", "max_freeze_id"?}
const (
	AdminAccountFreezePath   = "/admin/accounts/freeze"
	AdminAccountUnfreezePath = "/admin/accounts/unfreeze"
)

// AccountFreezeHandler serves the account freeze routes.
type AccountFreezeHandler struct {
	deps AdminDeps
}

// NewAccountFreezeHandler constructs the account freeze handler.
func NewAccountFreezeHandler(deps AdminDeps) *AccountFreezeHandler {
	if deps.Now == nil {
		deps.Now = func() time.Time { return time.Now().UTC() }
	}
	return &AccountFreezeHandler{deps: deps}
}

type accountFreezeRequest struct {
	AccountID string `json:"account_id"`
	Note      string `json:"note"`
	// MaxFreezeID (unfreeze only, optional) keeps newer freezes active. Raw so
	// that an explicit null is refused instead of releasing everything.
	MaxFreezeID json.RawMessage `json:"max_freeze_id"`
}

func (h *AccountFreezeHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.TrimSpace(h.deps.OperatorKey) == "" || !auth.OperatorOnlyBearerMatches(r.Header, h.deps.OperatorKey) {
		writeError(w, http.StatusUnauthorized, "authentication_error", "unauthorized", "operator bearer token required")
		return
	}
	freeze := r.URL.Path == AdminAccountFreezePath
	if !freeze && r.URL.Path != AdminAccountUnfreezePath {
		writeError(w, http.StatusNotFound, "invalid_request_error", "not_found", "Not found")
		return
	}
	if r.Method != http.MethodPost && (!freeze || r.Method != http.MethodGet) {
		allow := http.MethodPost
		if freeze {
			allow = "GET, POST"
		}
		w.Header().Set("Allow", allow)
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if h.deps.Store == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "account_freeze_unavailable", "Account freeze unavailable")
		return
	}
	if r.Method == http.MethodGet {
		h.get(w, r)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	var req accountFreezeRequest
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
	var maxID int64
	if req.MaxFreezeID != nil {
		if err := json.Unmarshal(req.MaxFreezeID, &maxID); err != nil || freeze || maxID <= 0 {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_max_freeze_id", "max_freeze_id is a positive freeze id and applies to unfreeze only")
			return
		}
	}
	var changed bool
	var err error
	if freeze {
		changed, err = h.deps.Store.FreezeAccount(r.Context(), req.AccountID, req.Note, h.deps.Now())
	} else {
		var released int64
		released, err = h.deps.Store.UnfreezeAccount(r.Context(), req.AccountID, req.Note, maxID, h.deps.Now())
		changed = released > 0
	}
	if errors.Is(err, billing.ErrPrepaidInvalid) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_note", "note is required: 1 to 500 characters without control characters")
		return
	}
	if err != nil {
		h.unavailable(w, err, req.AccountID)
		return
	}
	h.deps.Logger.Warn().Str("account_id", req.AccountID).Bool("freeze", freeze).Bool("changed", changed).Msg("operator account freeze request")
	st, err := h.deps.Store.AccountFreezeStatusFor(r.Context(), req.AccountID)
	if err != nil {
		h.unavailable(w, err, req.AccountID)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Changed bool `json:"changed"`
		billing.AccountFreezeStatus
	}{changed, st})
}

func (h *AccountFreezeHandler) get(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if !q.Has("account_id") {
		list, err := h.deps.Store.ActiveAccountFreezes(r.Context())
		if err != nil {
			h.unavailable(w, err, "")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"freezes": list})
		return
	}
	accountID := q.Get("account_id")
	if !accountIDPattern.MatchString(accountID) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_account", "Invalid account")
		return
	}
	st, err := h.deps.Store.AccountFreezeStatusFor(r.Context(), accountID)
	if err != nil {
		h.unavailable(w, err, accountID)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (h *AccountFreezeHandler) unavailable(w http.ResponseWriter, err error, accountID string) {
	h.deps.Logger.Warn().Err(err).Str("account_id", accountID).Msg("account freeze request failed")
	writeError(w, http.StatusServiceUnavailable, "server_error", "account_freeze_failed", "Could not read or change the account freeze")
}
