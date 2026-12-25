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
	"github.com/augstar/macprovider-coordinator/internal/webhook"
)

// KeyBudgetStore is the SPEC-052-R006 per-key safety controls store. The
// gateway has already checked that the key belongs to the account it names.
type KeyBudgetStore interface {
	KeyBudgetsAt(ctx context.Context, accountID string, now time.Time) ([]billing.KeyBudget, error)
	UpdateKeyBudget(ctx context.Context, accountID, keyID string, u billing.KeyBudgetUpdate, newSecret func() (string, error), now time.Time) (billing.KeyBudget, string, error)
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
	budgets, err := store.KeyBudgetsAt(r.Context(), accountID, s.now().UTC())
	if err != nil {
		s.cfg.Logger.Warn().Err(err).Msg("key budgets unavailable")
		writeError(w, http.StatusServiceUnavailable, "server_error", "key_budgets_unavailable", "Key budgets are unavailable; retry shortly")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": budgets})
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
		req.RotateSpendAlertSecret
	if !hasAction {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "At least one key safety control field is required")
		return
	}

	u := billing.KeyBudgetUpdate{
		ResetSpent:             req.ResetSpent,
		RotateSpendAlertSecret: req.RotateSpendAlertSecret,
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
			var (
				norm []string
				err  error
			)
			if normalizer, ok := s.store.(interface {
				NormalizeKeyAllowedModels([]string) ([]string, error)
			}); ok {
				norm, err = normalizer.NormalizeKeyAllowedModels(models)
			} else {
				norm, err = billing.NormalizeAllowedModels(models)
			}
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
