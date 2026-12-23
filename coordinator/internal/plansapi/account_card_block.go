package plansapi

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/auth"
	"github.com/augstar/macprovider-coordinator/internal/billing"
)

// Operator-only card block routes on the provider surface (SPEC-005 §2.1g).
// A blocked account can only top up with crypto:
//
//	GET  /admin/accounts/card-block               active blocks of all accounts
//	GET  /admin/accounts/card-block?account_id=X  one account's state and history
//	POST /admin/accounts/card-block               {"account_id", "note"}
//	POST /admin/accounts/card-unblock             {"account_id", "note"}
const (
	AdminAccountCardBlockPath   = "/admin/accounts/card-block"
	AdminAccountCardUnblockPath = "/admin/accounts/card-unblock"
)

// AccountCardBlockHandler serves the card block routes.
type AccountCardBlockHandler struct {
	deps AdminDeps
}

// NewAccountCardBlockHandler constructs the card block handler.
func NewAccountCardBlockHandler(deps AdminDeps) *AccountCardBlockHandler {
	if deps.Now == nil {
		deps.Now = func() time.Time { return time.Now().UTC() }
	}
	return &AccountCardBlockHandler{deps: deps}
}

type accountCardBlockRequest struct {
	AccountID string `json:"account_id"`
	Note      string `json:"note"`
}

func (h *AccountCardBlockHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.TrimSpace(h.deps.OperatorKey) == "" || !auth.OperatorOnlyBearerMatches(r.Header, h.deps.OperatorKey) {
		writeError(w, http.StatusUnauthorized, "authentication_error", "unauthorized", "operator bearer token required")
		return
	}
	block := r.URL.Path == AdminAccountCardBlockPath
	if !block && r.URL.Path != AdminAccountCardUnblockPath {
		writeError(w, http.StatusNotFound, "invalid_request_error", "not_found", "Not found")
		return
	}
	if r.Method != http.MethodPost && (!block || r.Method != http.MethodGet) {
		allow := http.MethodPost
		if block {
			allow = "GET, POST"
		}
		w.Header().Set("Allow", allow)
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if h.deps.Store == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "card_block_unavailable", "Card block unavailable")
		return
	}
	if r.Method == http.MethodGet {
		h.get(w, r)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	var req accountCardBlockRequest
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
	change := h.deps.Store.UnblockAccountCards
	if block {
		change = h.deps.Store.BlockAccountCards
	}
	changed, err := change(r.Context(), req.AccountID, req.Note, h.deps.Now())
	if errors.Is(err, billing.ErrPrepaidInvalid) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_note", "note is required: 1 to 500 characters without control characters")
		return
	}
	if err != nil {
		h.unavailable(w, err, req.AccountID)
		return
	}
	h.deps.Logger.Warn().Str("account_id", req.AccountID).Bool("block", block).Bool("changed", changed).Msg("operator account card block request")
	st, err := h.deps.Store.AccountCardBlockStatusFor(r.Context(), req.AccountID)
	if err != nil {
		h.unavailable(w, err, req.AccountID)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Changed bool `json:"changed"`
		billing.AccountCardBlockStatus
	}{changed, st})
}

func (h *AccountCardBlockHandler) get(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if !q.Has("account_id") {
		list, err := h.deps.Store.ActiveAccountCardBlocks(r.Context())
		if err != nil {
			h.unavailable(w, err, "")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"blocks": list})
		return
	}
	accountID := q.Get("account_id")
	if !accountIDPattern.MatchString(accountID) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_account", "Invalid account")
		return
	}
	st, err := h.deps.Store.AccountCardBlockStatusFor(r.Context(), accountID)
	if err != nil {
		h.unavailable(w, err, accountID)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (h *AccountCardBlockHandler) unavailable(w http.ResponseWriter, err error, accountID string) {
	h.deps.Logger.Warn().Err(err).Str("account_id", accountID).Msg("account card block request failed")
	writeError(w, http.StatusServiceUnavailable, "server_error", "card_block_failed", "Could not read or change the card block")
}
