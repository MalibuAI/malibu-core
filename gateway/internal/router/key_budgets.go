package router

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"hash/fnv"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/augstar/macprovider-gateway/internal/storage"
)

// SPEC-052-R006 per-key spending budgets, gateway side. The coordinator holds
// budgets and enforces them at admission; the gateway passes the calling key
// with each admission (setAllowanceRequestHeaders, routed admit key_id), lists
// and changes budgets only for keys of the calling account, and refuses to
// rotate a key that has a budget.

const (
	keyBudgetExceededMessage = "This API key has reached its spending budget; raise or reset it in the console"
	keyBudgetBodyLimit       = 1 << 10
	// keyBudgetListLimit bounds the coordinator's budget list. A row is about
	// 100 bytes and the coordinator keeps one for every key that ever spent.
	keyBudgetListLimit = 4 << 20
	// maxKeyBudgetCredits caps a budget at 1e9 USDC (credits are 1e-6 USDC),
	// well inside the integers a JavaScript console reads exactly.
	maxKeyBudgetCredits = 1_000_000_000_000_000
	// keyBudgetCallTimeout bounds each coordinator call, some of which run
	// under the account's key-management lock.
	keyBudgetCallTimeout = 10 * time.Second
)

type coordinatorKeyBudget struct {
	KeyID         string `json:"key_id"`
	BudgetCredits *int64 `json:"budget_credits"`
	SpentCredits  int64  `json:"spent_credits"`
}

// keyManagementLocks serialize, per account, each budget change, rotation and
// revocation of another key from its lock check to its write, so a key cannot
// pass a check that a concurrent change is about to make false. SPEC-006 runs
// one gateway instance, so a process lock covers every writer.
var keyManagementLocks = func() (locks [64]chan struct{}) {
	for i := range locks {
		locks[i] = make(chan struct{}, 1)
	}
	return locks
}()

// lockKeyManagement takes the account's lock, giving up when the request ends.
func lockKeyManagement(ctx context.Context, accountID string) (func(), bool) {
	h := fnv.New32a()
	_, _ = h.Write([]byte(accountID))
	lock := keyManagementLocks[h.Sum32()%uint32(len(keyManagementLocks))]
	select {
	case lock <- struct{}{}:
		return func() { <-lock }, true
	case <-ctx.Done():
		return nil, false
	}
}

var (
	errKeyBudgetsUnconfigured = errors.New("key budgets: coordinator not configured")
	// errKeyBudgetsAbsent: the coordinator has no key-budget route (an older
	// version, or no prepaid store), so no key can have a budget there.
	errKeyBudgetsAbsent = errors.New("key budgets: coordinator has no key-budget route")
)

// callKeyBudgets calls the coordinator's internal key-budget route for the
// account and returns its status and body.
func (s *Server) callKeyBudgets(ctx context.Context, method, route, accountID, reqID string, body []byte) (int, []byte, error) {
	base := strings.TrimRight(s.coordinatorBuyerURL(), "/")
	if base == "" {
		return 0, nil, errKeyBudgetsUnconfigured
	}
	timeout := s.cfg.CoordinatorTimeout()
	if timeout <= 0 || timeout > keyBudgetCallTimeout {
		timeout = keyBudgetCallTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	upReq, err := newInternalUpstreamRequest(ctx, method, base+prepaidUpstreamPrefix+route, prepaidUpstreamPrefix, body)
	if err != nil {
		return 0, nil, err
	}
	upReq.Header.Set("Authorization", "Bearer "+s.cfg.Coordinator.UpstreamCoordinatorBearer())
	upReq.Header.Set(prepaidAccountHeader, accountID)
	upReq.Header.Set("X-Request-ID", reqID)
	if body != nil {
		upReq.Header.Set("Content-Type", "application/json")
	}
	resp, err := s.client.Do(upReq)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	payload, err := io.ReadAll(io.LimitReader(resp.Body, keyBudgetListLimit+1))
	if err != nil || len(payload) > keyBudgetListLimit {
		return 0, nil, errors.New("key budgets: unreadable coordinator answer")
	}
	return resp.StatusCode, payload, nil
}

// keyBudgetsFor returns the account's budgets by key id.
func (s *Server) keyBudgetsFor(ctx context.Context, accountID, reqID string) (map[string]coordinatorKeyBudget, error) {
	status, payload, err := s.callKeyBudgets(ctx, http.MethodGet, "key-budgets", accountID, reqID, nil)
	if err != nil {
		return nil, err
	}
	if status == http.StatusNotFound {
		return nil, errKeyBudgetsAbsent
	}
	if status != http.StatusOK {
		return nil, errors.New("key budgets: coordinator refused the list")
	}
	var out struct {
		Data []coordinatorKeyBudget `json:"data"`
	}
	if err := json.Unmarshal(payload, &out); err != nil {
		return nil, err
	}
	byKey := make(map[string]coordinatorKeyBudget, len(out.Data))
	for _, b := range out.Data {
		byKey[b.KeyID] = b
	}
	return byKey, nil
}

func writeKeyBudgetsUnavailable(w http.ResponseWriter) {
	writeError(w, http.StatusServiceUnavailable, "service_unavailable", "key_budgets_unavailable", "Key budgets are unavailable; retry shortly")
}

// handleKeys serves GET /v1/keys and PATCH /v1/keys/{key_id}.
func (s *Server) handleKeys(w http.ResponseWriter, r *http.Request) {
	keyID := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/v1/keys"), "/")
	switch {
	case keyID == "" && r.Method == http.MethodGet:
		s.listKeys(w, r)
	case keyID != "" && !strings.Contains(keyID, "/") && r.Method == http.MethodPatch:
		s.patchKey(w, r, keyID)
	case keyID == "":
		w.Header().Set("Allow", http.MethodGet)
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
	case strings.Contains(keyID, "/"):
		writeError(w, http.StatusNotFound, "invalid_request_error", "not_found", "Not found")
	default:
		w.Header().Set("Allow", http.MethodPatch)
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
	}
}

// listKeys gives the account's keys with their budget and spend. Without the
// coordinator the keys are listed with budgets_available false.
func (s *Server) listKeys(w http.ResponseWriter, r *http.Request) {
	validation, ok := s.requireBearer(w, r)
	if !ok {
		return
	}
	keys, err := s.store.ListAPIKeys(r.Context(), validation.AccountID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "api_keys_unavailable", "Could not list API keys")
		return
	}
	budgets, budgetErr := s.keyBudgetsFor(r.Context(), validation.AccountID, requestID(r))
	data := usageKeysJSON(keys)
	for _, key := range data {
		id, _ := key["key_id"].(string)
		key["key_prefix"] = key["prefix"]
		key["current"] = id == validation.KeyID
		if budgetErr == nil {
			b := budgets[id]
			key["budget_credits"] = b.BudgetCredits
			key["spent_credits"] = b.SpentCredits
		}
	}
	out := map[string]any{"object": "list", "data": data, "budgets_available": budgetErr == nil}
	if budgetErr == nil {
		// Whether the calling key may change budgets or revoke other keys,
		// so a console can disable those actions instead of meeting a 403.
		out["current_key_locked"] = keyBudgetLocked(validation.AccountID, keys, budgets, validation.KeyID)
	}
	setNoStoreHeaders(w.Header())
	writeJSON(w, http.StatusOK, out)
}

// patchKey sets, resets or clears an active key's budget. Body:
// {"budget_credits": integer >= 0 or null, "reset_spent": bool}, or
// {"reset_spent": true} to reset and keep the budget.
func (s *Server) patchKey(w http.ResponseWriter, r *http.Request, keyID string) {
	validation, ok := s.requireBearer(w, r)
	if !ok {
		return
	}
	if unescaped, err := url.PathUnescape(keyID); err != nil || unescaped != keyID {
		writeError(w, http.StatusNotFound, "invalid_request_error", "api_key_not_found", "API key not found")
		return
	}
	keys, err := s.store.ListAPIKeys(r.Context(), validation.AccountID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "api_keys_unavailable", "Could not list API keys")
		return
	}
	if !accountHasActiveKey(keys, keyID) {
		writeError(w, http.StatusNotFound, "invalid_request_error", "api_key_not_found", "API key not found")
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, keyBudgetBodyLimit))
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		writeError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large", "Request body too large")
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Could not read request body")
		return
	}
	if !validKeyBudgetBody(raw) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", `Body must be {"budget_credits": integer or null, "reset_spent": bool}`)
		return
	}
	unlock, locked := lockKeyManagement(r.Context(), validation.AccountID)
	if !locked {
		writeKeyBudgetsUnavailable(w)
		return
	}
	defer unlock()
	// Re-read the keys under the lock: a revoke may have landed since.
	keys, err = s.store.ListAPIKeys(r.Context(), validation.AccountID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "api_keys_unavailable", "Could not list API keys")
		return
	}
	if !accountHasActiveKey(keys, validation.KeyID) {
		writeError(w, http.StatusForbidden, "permission_error", "api_key_revoked", "API key revoked")
		return
	}
	if !accountHasActiveKey(keys, keyID) {
		writeError(w, http.StatusNotFound, "invalid_request_error", "api_key_not_found", "API key not found")
		return
	}
	budgets, err := s.keyBudgetsFor(r.Context(), validation.AccountID, requestID(r))
	if err != nil {
		writeKeyBudgetsUnavailable(w)
		return
	}
	if keyBudgetLocked(validation.AccountID, keys, budgets, validation.KeyID) {
		writeKeyBudgetLocked(w)
		return
	}
	status, payload, err := s.callKeyBudgets(r.Context(), http.MethodPut, "key-budgets/"+keyID, validation.AccountID, requestID(r), raw)
	switch {
	case err != nil || status >= 500 || status == http.StatusUnauthorized || status == http.StatusNotFound:
		writeKeyBudgetsUnavailable(w)
	case status == http.StatusBadRequest && coordinatorErrorCode(payload) == "invalid_budget":
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_budget", "budget_credits must be a non-negative integer or null")
	case status != http.StatusOK:
		writeKeyBudgetsUnavailable(w)
	default:
		var b coordinatorKeyBudget
		if json.Unmarshal(payload, &b) != nil || b.KeyID != keyID {
			writeKeyBudgetsUnavailable(w)
			return
		}
		setNoStoreHeaders(w.Header())
		writeJSON(w, http.StatusOK, map[string]any{"key_id": b.KeyID, "budget_credits": b.BudgetCredits, "spent_credits": b.SpentCredits})
	}
}

// validKeyBudgetBody accepts exactly the documented body shapes, so the
// gateway never forwards anything the coordinator was not built for.
func validKeyBudgetBody(raw []byte) bool {
	var req struct {
		BudgetCredits json.RawMessage `json:"budget_credits"`
		ResetSpent    *bool           `json:"reset_spent"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || dec.More() {
		return false
	}
	if len(req.BudgetCredits) == 0 {
		return req.ResetSpent != nil && *req.ResetSpent
	}
	if string(req.BudgetCredits) == "null" {
		return true
	}
	var v int64
	return json.Unmarshal(req.BudgetCredits, &v) == nil && v >= 0 && v <= maxKeyBudgetCredits
}

func coordinatorErrorCode(payload []byte) string {
	var env struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(payload, &env)
	return env.Error.Code
}

func accountHasActiveKey(keys []storage.APIKeySummary, keyID string) bool {
	for _, k := range keys {
		if k.KeyID == keyID {
			return k.Status == "active"
		}
	}
	return false
}

// keyRotationBlocked reports whether the key has a budget, which a rotation
// would drop (SPEC-052-R006). It fails closed when budgets may exist but the
// coordinator cannot say.
func (s *Server) keyRotationBlocked(ctx context.Context, accountID, keyID, reqID string) (bool, error) {
	budgets, err := s.keyBudgetsFor(ctx, accountID, reqID)
	if errors.Is(err, errKeyBudgetsUnconfigured) || errors.Is(err, errKeyBudgetsAbsent) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return budgets[keyID].BudgetCredits != nil, nil
}

// keyBudgetLocked reports whether the calling key may not manage keys: it has
// a budget, so a budgeted key handed to an agent cannot lift its own limit or
// change or revoke another key. An account with a sign-in recovers by signing
// in for a new key without a budget. A key-only account (prepaid or instant
// signup: no sign-in, one key) has nothing else, so its only key manages its
// own budget and its balance is never stranded; the budget there is a brake on
// whoever holds that key, not a limit on it.
func keyBudgetLocked(accountID string, keys []storage.APIKeySummary, budgets map[string]coordinatorKeyBudget, callerKeyID string) bool {
	if budgets[callerKeyID].BudgetCredits == nil {
		return false
	}
	if !isPrepaidAccount(accountID) && !isInstantSignupAccount(accountID) {
		return true
	}
	for _, k := range keys {
		if k.KeyID != callerKeyID && k.Status == "active" {
			return true
		}
	}
	return false
}

func writeKeyBudgetLocked(w http.ResponseWriter) {
	writeError(w, http.StatusForbidden, "permission_error", "key_budget_locked", "A key with a spending budget cannot change budgets or other keys; use a key without a budget, or sign in for one")
}

// keyRevokeLocked reports whether the calling key may not revoke another key
// (see keyBudgetLocked): revoking the account's unbudgeted keys would let a
// budgeted key unlock itself. A key may always revoke itself. Fails closed
// when budgets may exist but the coordinator cannot say.
func (s *Server) keyRevokeLocked(ctx context.Context, accountID, callerKeyID, reqID string) (bool, error) {
	budgets, err := s.keyBudgetsFor(ctx, accountID, reqID)
	if errors.Is(err, errKeyBudgetsUnconfigured) || errors.Is(err, errKeyBudgetsAbsent) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if budgets[callerKeyID].BudgetCredits == nil {
		return false, nil
	}
	keys, err := s.store.ListAPIKeys(ctx, accountID)
	if err != nil {
		return false, err
	}
	return keyBudgetLocked(accountID, keys, budgets, callerKeyID), nil
}
