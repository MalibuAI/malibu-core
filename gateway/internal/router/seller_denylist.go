package router

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/augstar/macprovider-gateway/internal/sellermarket"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

// sellerMaxDenyImport bounds one operator deny-list import.
const sellerMaxDenyImport = 100

// handleAdminSellerDenylist is GET /admin/seller/denylist (list) and POST
// (import known leaked keys: {"api_keys": [...]}, at most 100; keys are
// fingerprinted and dropped, and offers holding them stop, with no freeze).
func (s *Server) handleAdminSellerDenylist(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		sm, ok := s.adminSellerMarket(w, r, http.MethodGet)
		if !ok {
			return
		}
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		list, err := sm.Store.ListDenied(r.Context(), limit)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "server_error", "seller_denylist_failed", "Could not list the deny list")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"entries": list})
		return
	}
	sm, ok := s.adminSellerMarket(w, r, http.MethodPost)
	if !ok {
		return
	}
	var req struct {
		APIKeys []string `json:"api_keys"`
	}
	if !decodeSellerJSON(w, r, &req, false) {
		return
	}
	if len(req.APIKeys) == 0 || len(req.APIKeys) > sellerMaxDenyImport {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_denylist_import", "Send 1 to 100 api_keys")
		return
	}
	fps := make([]string, 0, len(req.APIKeys))
	for i, k := range req.APIKeys {
		if sellermarket.ValidateKeyFormat(k) != nil {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_denylist_import", "api_keys["+strconv.Itoa(i)+"] is not a provider API key")
			return
		}
		fps = append(fps, sm.Vault.KeyFingerprint(k))
		req.APIKeys[i] = ""
	}
	stopped, err := sm.Store.ImportDenied(r.Context(), fps, s.now().UTC())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "seller_denylist_failed", "Could not import the deny list")
		return
	}
	s.auditSellerDenylist(r, "seller_denylist_imported", map[string]any{"key_fingerprints": fps, "sellers_stopped": stopped})
	// Reload detached from the operator's request so a client disconnect
	// cannot leave this colour routing the stopped offers until the next
	// periodic reload.
	rctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 30*time.Second)
	reloaded := true
	if err := sm.Book.Reload(rctx); err != nil {
		reloaded = false
		slog.Warn("seller order book reload after deny-list import failed; the periodic reload drops the stopped offers", "error", err)
	}
	cancel()
	writeJSON(w, http.StatusOK, map[string]any{"imported": len(fps), "key_fingerprints": fps, "sellers_stopped": stopped, "book_reloaded": reloaded})
}

// handleAdminSellerDenylistRemove is POST /admin/seller/denylist/remove
// {"key_fingerprint", "reason"}: lifts an erroneous or cleared entry. The
// R009 report history (added with the report route) is kept apart from it.
func (s *Server) handleAdminSellerDenylistRemove(w http.ResponseWriter, r *http.Request) {
	sm, ok := s.adminSellerMarket(w, r, http.MethodPost)
	if !ok {
		return
	}
	var req struct {
		KeyFingerprint string `json:"key_fingerprint"`
		Reason         string `json:"reason"`
	}
	if !decodeSellerJSON(w, r, &req, false) {
		return
	}
	err := sm.Store.RemoveDenied(r.Context(), strings.TrimSpace(req.KeyFingerprint), req.Reason, s.now().UTC())
	switch {
	case errors.Is(err, sellermarket.ErrDenyEntryNotFound):
		writeError(w, http.StatusNotFound, "invalid_request_error", "denylist_entry_not_found", "No active deny-list entry for that fingerprint")
	case errors.Is(err, sellermarket.ErrInvalidOffer):
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_denylist_remove", "A reason (at most 500 bytes) is required")
	case err != nil:
		writeError(w, http.StatusInternalServerError, "server_error", "seller_denylist_failed", "Could not update the deny list")
	default:
		s.auditSellerDenylist(r, "seller_denylist_removed", map[string]any{"key_fingerprint": strings.TrimSpace(req.KeyFingerprint), "reason": strings.TrimSpace(req.Reason)})
		writeJSON(w, http.StatusOK, map[string]any{"removed": true})
	}
}

func (s *Server) adminSellerMarket(w http.ResponseWriter, r *http.Request, method string) (*SellerMarket, bool) {
	if r.Method != method {
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return nil, false
	}
	// Seller analytics is a read route; the deny list and reports need the
	// operator key (adminScopeForRequest).
	if !s.adminAuthorized(w, r, adminScopeForRequest(r)) {
		return nil, false
	}
	sm := s.sellerMarket.Load()
	if sm == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "seller_marketplace_unavailable", "Seller marketplace is not enabled")
		return nil, false
	}
	return sm, true
}

// auditSellerDenylist records an operator deny-list change (fingerprints and
// reasons only, never a key).
func (s *Server) auditSellerDenylist(r *http.Request, eventType string, payload map[string]any) {
	raw, _ := json.Marshal(payload)
	// Detached: the change is already committed when this runs.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 10*time.Second)
	defer cancel()
	if err := s.store.InsertAuditEvent(ctx, storage.AuditEvent{
		EventID: mustID("audit"), RequestID: requestID(r), Actor: "operator", Type: eventType,
		Payload: string(raw), CreatedAt: s.now(),
	}); err != nil {
		slog.Warn("seller deny-list audit event not recorded", "type", eventType, "error", err)
	}
}

// sellerDenied answers 403 credential_reported when apiKey is deny-listed,
// without saying which source listed it (SPEC-056 R008).
func sellerDenied(w http.ResponseWriter, r *http.Request, sm *SellerMarket, apiKey string) bool {
	denied, err := sm.Store.IsDenied(r.Context(), sm.Vault.KeyFingerprint(apiKey))
	switch {
	case err != nil:
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "seller_denylist_unavailable", "Could not check the key, try again")
		return true
	case denied:
		writeCredentialReported(w)
		return true
	}
	return false
}

func writeCredentialReported(w http.ResponseWriter) {
	writeError(w, http.StatusForbidden, "permission_error", "credential_reported", "This key was reported and can't be listed. Create a new key with your provider.")
}
