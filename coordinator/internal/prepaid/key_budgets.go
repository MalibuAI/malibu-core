package prepaid

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
)

// KeyBudgetStore is the SPEC-052-R006 per-key budget store. The gateway has
// already checked that the key belongs to the account it names.
type KeyBudgetStore interface {
	KeyBudgets(ctx context.Context, accountID string) ([]billing.KeyBudget, error)
	SetKeyBudget(ctx context.Context, accountID, keyID string, budget *int64, resetSpent bool, now time.Time) (billing.KeyBudget, error)
	InheritKeyBudget(ctx context.Context, accountID, fromKey, toKey string, now time.Time) (billing.KeyBudget, error)
	ResetKeySpend(ctx context.Context, accountID, keyID string, now time.Time) (billing.KeyBudget, error)
}

const keyBudgetBodyLimit = 1 << 10

func (s *Service) keyBudgetStore(w http.ResponseWriter) (KeyBudgetStore, bool) {
	store, ok := s.store.(KeyBudgetStore)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "server_error", "key_budgets_unavailable", "Key budgets are unavailable")
	}
	return store, ok
}

func (s *Service) listKeyBudgets(w http.ResponseWriter, r *http.Request, accountID string) {
	store, ok := s.keyBudgetStore(w)
	if !ok {
		return
	}
	budgets, err := store.KeyBudgets(r.Context(), accountID)
	if err != nil {
		s.cfg.Logger.Warn().Err(err).Msg("key budgets unavailable")
		writeError(w, http.StatusServiceUnavailable, "server_error", "key_budgets_unavailable", "Key budgets are unavailable; retry shortly")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": budgets})
}

// putKeyBudget sets or clears one key's budget. Body:
// {"budget_credits": <int >= 0 | null>, "reset_spent": <bool>}. Without
// budget_credits the body must be {"reset_spent": true}, which resets the
// spend and keeps the budget; otherwise a missing field is refused so a typo
// cannot clear a budget.
func (s *Service) putKeyBudget(w http.ResponseWriter, r *http.Request, accountID, keyID string) {
	store, ok := s.keyBudgetStore(w)
	if !ok {
		return
	}
	if !billing.ValidKeyID(keyID) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_key_id", "Invalid key id")
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, keyBudgetBodyLimit+1))
	if err != nil || len(raw) > keyBudgetBodyLimit {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Invalid request body")
		return
	}
	var req struct {
		BudgetCredits json.RawMessage `json:"budget_credits"`
		ResetSpent    bool            `json:"reset_spent"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || dec.More() || (len(req.BudgetCredits) == 0 && !req.ResetSpent) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Body must be {\"budget_credits\": integer or null, \"reset_spent\": bool}")
		return
	}
	if len(req.BudgetCredits) == 0 {
		b, err := store.ResetKeySpend(r.Context(), accountID, keyID, s.now().UTC())
		if err != nil {
			s.cfg.Logger.Warn().Err(err).Msg("key budget reset failed")
			writeError(w, http.StatusServiceUnavailable, "server_error", "key_budgets_unavailable", "Key budgets are unavailable; retry shortly")
			return
		}
		writeJSON(w, http.StatusOK, b)
		return
	}
	var budget *int64
	if string(req.BudgetCredits) != "null" {
		var v int64
		if err := json.Unmarshal(req.BudgetCredits, &v); err != nil || v < 0 {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_budget", "budget_credits must be a non-negative integer or null")
			return
		}
		budget = &v
	}
	b, err := store.SetKeyBudget(r.Context(), accountID, keyID, budget, req.ResetSpent, s.now().UTC())
	switch {
	case errors.Is(err, billing.ErrPrepaidInvalid):
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_budget", "budget_credits must be a non-negative integer or null")
	case err != nil:
		s.cfg.Logger.Warn().Err(err).Msg("key budget update failed")
		writeError(w, http.StatusServiceUnavailable, "server_error", "key_budgets_unavailable", "Key budgets are unavailable; retry shortly")
	default:
		writeJSON(w, http.StatusOK, b)
	}
}

// inheritKeyBudget moves a rotated key's budget and spend to its
// replacement. Body: {"from_key_id": "<old key id>"}.
func (s *Service) inheritKeyBudget(w http.ResponseWriter, r *http.Request, accountID, toKey string) {
	store, ok := s.keyBudgetStore(w)
	if !ok {
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, keyBudgetBodyLimit+1))
	if err != nil || len(raw) > keyBudgetBodyLimit {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Invalid request body")
		return
	}
	var req struct {
		FromKeyID string `json:"from_key_id"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || dec.More() {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Body must be {\"from_key_id\": string}")
		return
	}
	if !billing.ValidKeyID(toKey) || !billing.ValidKeyID(req.FromKeyID) || toKey == req.FromKeyID {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_key_id", "Invalid key id")
		return
	}
	b, err := store.InheritKeyBudget(r.Context(), accountID, req.FromKeyID, toKey, s.now().UTC())
	if err != nil {
		s.cfg.Logger.Warn().Err(err).Msg("key budget inherit failed")
		writeError(w, http.StatusServiceUnavailable, "server_error", "key_budgets_unavailable", "Key budgets are unavailable; retry shortly")
		return
	}
	writeJSON(w, http.StatusOK, b)
}

var _ KeyBudgetStore = (*billing.Store)(nil)
