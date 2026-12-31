package prepaid

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/webhook"
)

// KeyBudgetStore is the SPEC-052-R006 per-key safety controls store. The
// gateway has already checked that the key belongs to the account it names.
type KeyBudgetStore interface {
	KeyBudgetsAt(ctx context.Context, accountID string, now time.Time) ([]billing.KeyBudget, error)
	UpdateKeyBudget(ctx context.Context, accountID, keyID string, u billing.KeyBudgetUpdate, newSecret func() (string, error), now time.Time) (billing.KeyBudget, string, error)
	NormalizeKeyAllowedModels(models []string) ([]string, error)
}

// KeyBudgetSingleStore provides O(1) single-key lookup, cursor pagination, and
// atomic budget top-ups for reseller provisioning.
type KeyBudgetSingleStore interface {
	GetKeyBudgetAt(ctx context.Context, accountID, keyID string, now time.Time) (billing.KeyBudget, bool, error)
	KeyBudgetsPageAt(ctx context.Context, accountID, cursor string, limit int, now time.Time) ([]billing.KeyBudget, string, error)
	TopUpKeyBudget(ctx context.Context, accountID, keyID string, delta int64, now time.Time) (billing.KeyBudget, error)
}

type keyBudgetBatchStore interface {
	GetKeyBudgetsBatchAt(ctx context.Context, accountID string, keyIDs []string, now time.Time) ([]billing.KeyBudget, error)
}

type keyBudgetIdempotentTopUpStore interface {
	TopUpKeyBudgetIdempotent(ctx context.Context, accountID, keyID, idempotencyKey string, delta int64, now time.Time) (billing.KeyBudget, bool, error)
}

// ResellerAccountStore exposes the operator-managed reseller allowlist.
type ResellerAccountStore interface {
	GetResellerAccount(ctx context.Context, accountID string) (billing.ResellerAccount, bool, error)
}

const keyBudgetBodyLimit = 8 << 10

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
	q := r.URL.Query()
	rawLimit := q.Get("limit")
	rawCursor := q.Get("cursor")
	if rawLimit != "" || rawCursor != "" {
		single, hasSingle := s.store.(KeyBudgetSingleStore)
		if !hasSingle {
			writeError(w, http.StatusServiceUnavailable, "server_error", "key_budgets_unavailable", "Key budgets pagination unavailable")
			return
		}
		limit := 50
		if rawLimit != "" {
			parsed, err := strconv.Atoi(rawLimit)
			if err != nil || parsed <= 0 || parsed > 200 {
				writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_limit", "limit must be an integer between 1 and 200")
				return
			}
			limit = parsed
		}
		budgets, nextCursor, err := single.KeyBudgetsPageAt(r.Context(), accountID, rawCursor, limit, s.now().UTC())
		if err != nil {
			s.cfg.Logger.Warn().Err(err).Msg("key budgets page unavailable")
			writeError(w, http.StatusServiceUnavailable, "server_error", "key_budgets_unavailable", "Key budgets are unavailable; retry shortly")
			return
		}
		out := map[string]any{"data": budgets}
		if nextCursor != "" {
			out["next_cursor"] = nextCursor
		}
		writeJSON(w, http.StatusOK, out)
		return
	}
	budgets, err := store.KeyBudgetsAt(r.Context(), accountID, s.now().UTC())
	if err != nil {
		s.cfg.Logger.Warn().Err(err).Msg("key budgets unavailable")
		writeError(w, http.StatusServiceUnavailable, "server_error", "key_budgets_unavailable", "Key budgets are unavailable; retry shortly")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": budgets})
}

func (s *Service) getKeyBudget(w http.ResponseWriter, r *http.Request, accountID, keyID string) {
	single, ok := s.store.(KeyBudgetSingleStore)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "server_error", "key_budgets_unavailable", "Key budgets are unavailable")
		return
	}
	if !billing.ValidKeyID(keyID) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_key_id", "Invalid key id")
		return
	}
	b, found, err := single.GetKeyBudgetAt(r.Context(), accountID, keyID, s.now().UTC())
	if err != nil {
		s.cfg.Logger.Warn().Err(err).Msg("key budget lookup failed")
		writeError(w, http.StatusServiceUnavailable, "server_error", "key_budgets_unavailable", "Key budgets are unavailable; retry shortly")
		return
	}
	if !found {
		writeError(w, http.StatusNotFound, "invalid_request_error", "key_budget_not_found", "Key budget not found")
		return
	}
	writeJSON(w, http.StatusOK, keyBudgetResponse(b, ""))
}

func (s *Service) batchKeyBudgets(w http.ResponseWriter, r *http.Request, accountID string) {
	bs, ok := s.store.(keyBudgetBatchStore)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "server_error", "key_budgets_unavailable", "Key budgets batch lookup unavailable")
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 64<<10+1))
	if err != nil || len(raw) > 64<<10 {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Invalid request body")
		return
	}
	var req struct {
		KeyIDs []string `json:"key_ids"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || dec.More() || len(req.KeyIDs) == 0 || len(req.KeyIDs) > 200 {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "key_ids must contain 1 to 200 valid key IDs")
		return
	}
	seen := make(map[string]struct{}, len(req.KeyIDs))
	deduped := make([]string, 0, len(req.KeyIDs))
	for _, id := range req.KeyIDs {
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		deduped = append(deduped, id)
	}
	budgets, err := bs.GetKeyBudgetsBatchAt(r.Context(), accountID, deduped, s.now().UTC())
	if errors.Is(err, billing.ErrPrepaidInvalid) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_key_id", "Invalid key id")
		return
	}
	if err != nil {
		s.cfg.Logger.Warn().Err(err).Msg("key budgets batch unavailable")
		writeError(w, http.StatusServiceUnavailable, "server_error", "key_budgets_unavailable", "Key budgets are unavailable; retry shortly")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": budgets})
}

// topUpKeyBudget atomically raises a reseller child key's per-key spend cap
// (prepaid_key_budgets.budget_credits). budget_credits is strictly a safety
// ceiling, not a funding balance: every admission still enforces the account's
// prepaid_crypto_headroom / USDCAvailable() balance. This endpoint is behind
// internal service authentication on /internal/prepaid/*.
func (s *Service) topUpKeyBudget(w http.ResponseWriter, r *http.Request, accountID, keyID string) {
	single, ok := s.store.(KeyBudgetSingleStore)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "server_error", "key_budgets_unavailable", "Key budgets are unavailable")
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
		DeltaCredits   int64  `json:"delta_credits"`
		IdempotencyKey string `json:"idempotency_key,omitempty"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || dec.More() || req.DeltaCredits <= 0 || req.DeltaCredits > billing.MaxKeyBudgetCredits {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_delta", "delta_credits must be a positive integer up to 1000000000000000")
		return
	}
	var b billing.KeyBudget
	var replayed bool
	if idemStore, ok := s.store.(keyBudgetIdempotentTopUpStore); ok {
		b, replayed, err = idemStore.TopUpKeyBudgetIdempotent(r.Context(), accountID, keyID, req.IdempotencyKey, req.DeltaCredits, s.now().UTC())
	} else {
		b, err = single.TopUpKeyBudget(r.Context(), accountID, keyID, req.DeltaCredits, s.now().UTC())
	}
	switch {
	case errors.Is(err, billing.ErrPrepaidInvalid):
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_delta", "delta_credits must be a positive integer up to 1000000000000000")
	case errors.Is(err, billing.ErrChildKeyForbidden):
		writeError(w, http.StatusForbidden, "permission_error", "not_reseller_child_key", "Top-up is only allowed for reseller child keys")
	case errors.Is(err, billing.ErrKeyBudgetIdempotencyConflict):
		writeError(w, http.StatusConflict, "invalid_request_error", "idempotency_conflict", "Idempotency-Key was already used with a different delta_credits")
	case errors.Is(err, billing.ErrKeyBudgetTopUpInterval):
		writeError(w, http.StatusConflict, "invalid_request_error", "topup_interval_unsupported", "Atomic top-up is only allowed when budget_interval is none")
	case errors.Is(err, billing.ErrKeyBudgetTopUpRequiresCap):
		writeError(w, http.StatusConflict, "invalid_request_error", "topup_requires_cap", "Atomic top-up requires an explicit non-null budget_credits")
	case errors.Is(err, billing.ErrKeyBudgetOverflow):
		writeError(w, http.StatusBadRequest, "invalid_request_error", "budget_overflow", "Top-up would exceed maximum key budget")
	case err != nil:
		s.cfg.Logger.Warn().Err(err).Msg("key budget topup failed")
		writeError(w, http.StatusServiceUnavailable, "server_error", "key_budgets_unavailable", "Key budgets are unavailable; retry shortly")
	default:
		resp := keyBudgetResponse(b, "")
		if req.IdempotencyKey != "" {
			resp["replayed"] = replayed
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func (s *Service) getResellerStatus(w http.ResponseWriter, r *http.Request, accountID string) {
	rs, ok := s.store.(ResellerAccountStore)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "server_error", "reseller_unavailable", "Reseller status unavailable")
		return
	}
	rec, found, err := rs.GetResellerAccount(r.Context(), accountID)
	if err != nil {
		s.cfg.Logger.Warn().Err(err).Msg("reseller status lookup failed")
		writeError(w, http.StatusServiceUnavailable, "server_error", "reseller_unavailable", "Reseller status unavailable")
		return
	}
	if !found {
		writeJSON(w, http.StatusOK, map[string]any{"approved": false, "account_id": accountID})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"approved":                  rec.Status == billing.ResellerStatusActive,
		"account_id":                rec.AccountID,
		"status":                    rec.Status,
		"max_active_child_keys":     rec.MaxActiveChildKeys,
		"default_rpm_limit":         rec.DefaultRPM,
		"default_concurrency_limit": rec.DefaultConcurrency,
		"cards_blocked":             rec.CardsBlocked,
		"crypto_headroom_credits":   rec.CryptoHeadroomCredits,
	})
}

func keyBudgetResponse(b billing.KeyBudget, newSecret string) map[string]any {
	defaultTrustTier := b.DefaultTrustTier
	if defaultTrustTier == "" {
		defaultTrustTier = billing.DefaultTrustTierStandard
	}
	out := map[string]any{
		"key_id":                     b.KeyID,
		"budget_credits":             b.BudgetCredits,
		"spent_credits":              b.SpentCredits,
		"budget_interval":            b.BudgetInterval,
		"budget_period_start":        nil,
		"allowed_models":             b.AllowedModels,
		"default_trust_tier":         defaultTrustTier,
		"spend_alert_webhook_url":    nil,
		"spend_alert_thresholds_pct": b.SpendAlertThresholdsPct,
		"spend_alert_secret_set":     b.SpendAlertSecretSet,
	}
	if b.BudgetPeriodStart != "" {
		out["budget_period_start"] = b.BudgetPeriodStart
	}
	if b.SpendAlertWebhookURL != "" {
		out["spend_alert_webhook_url"] = b.SpendAlertWebhookURL
	}
	if newSecret != "" {
		out["spend_alert_signing_secret"] = newSecret
	}
	if b.IsResellerChild {
		out["is_reseller_child"] = true
	}
	return out
}

// putKeyBudget updates one key's safety controls: budget_credits, reset_spent,
// budget_interval, allowed_models, spend_alert_webhook_url,
// spend_alert_thresholds_pct, and rotate_spend_alert_secret. At least one
// actionable field must be present so an empty body or typo cannot silently
// clear existing controls.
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
		BudgetCredits           json.RawMessage `json:"budget_credits"`
		ResetSpent              bool            `json:"reset_spent"`
		BudgetInterval          json.RawMessage `json:"budget_interval"`
		AllowedModels           json.RawMessage `json:"allowed_models"`
		DefaultTrustTier        json.RawMessage `json:"default_trust_tier"`
		SpendAlertWebhookURL    json.RawMessage `json:"spend_alert_webhook_url"`
		SpendAlertThresholdsPct json.RawMessage `json:"spend_alert_thresholds_pct"`
		RotateSpendAlertSecret  bool            `json:"rotate_spend_alert_secret"`
		IsResellerChild         *bool           `json:"is_reseller_child"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || dec.More() {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Invalid key safety controls request body")
		return
	}
	hasAction := len(req.BudgetCredits) > 0 || req.ResetSpent ||
		len(req.BudgetInterval) > 0 || len(req.AllowedModels) > 0 ||
		len(req.DefaultTrustTier) > 0 ||
		len(req.SpendAlertWebhookURL) > 0 || len(req.SpendAlertThresholdsPct) > 0 ||
		req.RotateSpendAlertSecret || (req.IsResellerChild != nil && *req.IsResellerChild)
	if !hasAction {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "At least one key safety control field is required")
		return
	}

	u := billing.KeyBudgetUpdate{
		ResetSpent:             req.ResetSpent,
		RotateSpendAlertSecret: req.RotateSpendAlertSecret,
	}
	if req.IsResellerChild != nil && *req.IsResellerChild {
		rs, ok := s.store.(ResellerAccountStore)
		if !ok {
			writeError(w, http.StatusServiceUnavailable, "server_error", "reseller_unavailable", "Reseller status unavailable")
			return
		}
		rec, found, rerr := rs.GetResellerAccount(r.Context(), accountID)
		if rerr != nil {
			s.cfg.Logger.Warn().Err(rerr).Msg("reseller allowlist lookup failed")
			writeError(w, http.StatusServiceUnavailable, "server_error", "reseller_unavailable", "Reseller status unavailable")
			return
		}
		if !found || rec.Status != billing.ResellerStatusActive {
			writeError(w, http.StatusForbidden, "permission_error", "reseller_not_approved", "Account is not an approved active reseller")
			return
		}
		u.SetIsResellerChild = true
		u.IsResellerChild = true
	}

	if len(req.BudgetCredits) > 0 {
		u.SetBudgetCredits = true
		if string(req.BudgetCredits) != "null" {
			var v int64
			if err := json.Unmarshal(req.BudgetCredits, &v); err != nil || v < 0 {
				writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_budget", "budget_credits must be a non-negative integer or null")
				return
			}
			u.BudgetCredits = &v
		}
	}

	if len(req.BudgetInterval) > 0 {
		u.SetBudgetInterval = true
		if string(req.BudgetInterval) == "null" {
			u.BudgetInterval = billing.BudgetIntervalNone
		} else {
			var interval string
			if err := json.Unmarshal(req.BudgetInterval, &interval); err != nil || !billing.ValidBudgetInterval(interval) {
				writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_budget_interval", "budget_interval must be one of none, daily, weekly, monthly")
				return
			}
			u.BudgetInterval = interval
		}
	}

	if len(req.AllowedModels) > 0 {
		u.SetAllowedModels = true
		if string(req.AllowedModels) != "null" {
			var models []string
			if err := json.Unmarshal(req.AllowedModels, &models); err != nil {
				writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_allowed_models", "allowed_models must be an array of up to 50 model IDs or null")
				return
			}
			norm, err := store.NormalizeKeyAllowedModels(models)
			if err != nil {
				writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_allowed_models", "allowed_models must contain at most 50 non-empty model IDs")
				return
			}
			u.AllowedModels = norm
		}
	}

	if len(req.DefaultTrustTier) > 0 {
		u.SetDefaultTrustTier = true
		if string(req.DefaultTrustTier) == "null" {
			u.DefaultTrustTier = billing.DefaultTrustTierStandard
		} else {
			var tier string
			if err := json.Unmarshal(req.DefaultTrustTier, &tier); err != nil {
				writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_default_trust_tier", "default_trust_tier must be one of standard, zdr, relay-blind, tee, or null")
				return
			}
			norm, err := billing.NormalizeDefaultTrustTier(tier)
			if err != nil {
				writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_default_trust_tier", "default_trust_tier must be one of standard, zdr, relay-blind, tee, or null")
				return
			}
			u.DefaultTrustTier = norm
		}
	}

	if len(req.SpendAlertWebhookURL) > 0 {
		u.SetSpendAlertWebhookURL = true
		if string(req.SpendAlertWebhookURL) != "null" {
			var hookURL string
			if err := json.Unmarshal(req.SpendAlertWebhookURL, &hookURL); err != nil {
				writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_webhook_url", "spend_alert_webhook_url must be https:// on port 443 with a public host name, no credentials and no fragment")
				return
			}
			if hookURL != "" {
				if err := webhook.ValidateURL(hookURL); err != nil {
					writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_webhook_url", "spend_alert_webhook_url must be https:// on port 443 with a public host name, no credentials and no fragment")
					return
				}
			}
			u.SpendAlertWebhookURL = hookURL
		}
	}

	if len(req.SpendAlertThresholdsPct) > 0 {
		u.SetSpendAlertThresholds = true
		if string(req.SpendAlertThresholdsPct) != "null" {
			var thresholds []int
			if err := json.Unmarshal(req.SpendAlertThresholdsPct, &thresholds); err != nil {
				writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_spend_alert", "spend_alert_thresholds_pct must be an array of integers from 1 to 100")
				return
			}
			norm, err := billing.NormalizeSpendAlertThresholds(thresholds)
			if err != nil {
				writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_spend_alert", "spend_alert_thresholds_pct must contain at most 10 integers from 1 to 100")
				return
			}
			u.SpendAlertThresholdsPct = norm
		}
	}

	b, newSecret, err := store.UpdateKeyBudget(r.Context(), accountID, keyID, u, webhook.NewSecret, s.now().UTC())
	switch {
	case errors.Is(err, billing.ErrPrepaidInvalid):
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_budget", "budget_credits must be a non-negative integer or null")
	case errors.Is(err, billing.ErrKeyAllowedModelsInvalid):
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_allowed_models", "allowed_models must contain at most 50 non-empty model IDs")
	case errors.Is(err, billing.ErrKeyDefaultTrustTierInvalid):
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_default_trust_tier", "default_trust_tier must be one of standard, zdr, relay-blind, tee, or null")
	case errors.Is(err, billing.ErrKeyBudgetIntervalInvalid):
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_budget_interval", "budget_interval must be one of none, daily, weekly, monthly")
	case errors.Is(err, billing.ErrKeyBudgetTopUpInterval):
		writeError(w, http.StatusConflict, "invalid_request_error", "topup_interval_unsupported", "Reseller child keys must use budget_interval none")
	case errors.Is(err, billing.ErrKeySpendAlertInvalid):
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_spend_alert", "Invalid spend alert configuration")
	case err != nil:
		s.cfg.Logger.Warn().Err(err).Msg("key budget update failed")
		writeError(w, http.StatusServiceUnavailable, "server_error", "key_budgets_unavailable", "Key budgets are unavailable; retry shortly")
	default:
		writeJSON(w, http.StatusOK, keyBudgetResponse(b, newSecret))
	}
}

var _ KeyBudgetStore = (*billing.Store)(nil)
