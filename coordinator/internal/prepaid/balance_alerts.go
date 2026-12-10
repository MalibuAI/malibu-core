package prepaid

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/webhook"
)

// SPEC-052-R007 low-balance alerts. The gateway has already authenticated the
// account; the coordinator stores the configuration, sweeps enabled alerts,
// and delivers a signed webhook once per crossing below the threshold.

// BalanceAlertStore is the alert surface of billing.Store.
type BalanceAlertStore interface {
	BalanceAlertFor(ctx context.Context, accountID string) (billing.BalanceAlert, error)
	SetBalanceAlert(ctx context.Context, accountID string, thresholdCredits int64, webhookURL string, enabled, rotate bool, newSecret func() (string, error), now time.Time) (billing.BalanceAlert, string, error)
	EnabledBalanceAlerts(ctx context.Context, limit int) ([]billing.BalanceAlert, error)
	ClaimBalanceAlert(ctx context.Context, a billing.BalanceAlert, now time.Time) (bool, time.Time, error)
	RecordBalanceAlertDelivery(ctx context.Context, accountID string, version int64, claimedAt time.Time, delivered bool, result string) error
	RearmBalanceAlert(ctx context.Context, accountID string) error
	TouchBalanceAlertCheck(ctx context.Context, accountID string, now time.Time) error
	ClaimBalanceAlertTest(ctx context.Context, accountID string, minInterval time.Duration, now time.Time) (bool, error)
}

const (
	balanceAlertBodyLimit = 4 << 10
	// MaxBalanceAlertThresholdCredits matches the key-budget cap: 1e9 USDC.
	MaxBalanceAlertThresholdCredits = 1_000_000_000_000_000

	balanceAlertSweepInterval = time.Minute
	balanceAlertSweepBatch    = 200
	balanceAlertSweepBudget   = 45 * time.Second
	// balanceAlertWorkers is enough that a full batch whose receivers all
	// stall for the whole delivery timeout still finishes inside the
	// budget (ceil(200/32) x 5s = 35s < 45s), so slow receivers cannot
	// delay other accounts' checks past the next sweep.
	balanceAlertWorkers = 32
	// balanceAlertCooldown spaces deliveries for one account, so a balance
	// that hovers at the threshold does not alert on every small top-up.
	balanceAlertCooldown     = time.Hour
	balanceAlertTestInterval = time.Minute
	balanceAlertMaxBackoff   = time.Hour

	EventBalanceLow  = "balance.low"
	EventBalanceTest = "balance.test"
)

func (s *Service) balanceAlertStore(w http.ResponseWriter) (BalanceAlertStore, bool) {
	store, ok := s.store.(BalanceAlertStore)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "server_error", "balance_alerts_unavailable", "Balance alerts are unavailable")
	}
	return store, ok
}

func (s *Service) webhookClient() *webhook.Client {
	s.alertClientOnce.Do(func() {
		if s.alertClient == nil {
			s.alertClient = webhook.NewClient(webhook.Options{})
		}
	})
	return s.alertClient
}

func balanceAlertView(a billing.BalanceAlert) map[string]any {
	out := map[string]any{
		"threshold_credits": a.ThresholdCredits,
		"threshold_usdc":    formatUSDC(a.ThresholdCredits),
		"enabled":           a.Enabled,
		"webhook_url":       nil,
		"secret_set":        a.SigningSecret != "",
		"last_result":       a.LastResult,
		"last_sent_at":      nil,
		"last_attempt_at":   nil,
	}
	if a.WebhookURL != "" {
		out["webhook_url"] = a.WebhookURL
	}
	if !a.LastSent.IsZero() {
		out["last_sent_at"] = a.LastSent.Format(time.RFC3339)
	}
	if !a.LastAttempt.IsZero() {
		out["last_attempt_at"] = a.LastAttempt.Format(time.RFC3339)
	}
	return out
}

func (s *Service) getBalanceAlert(w http.ResponseWriter, r *http.Request, accountID string) {
	store, ok := s.balanceAlertStore(w)
	if !ok {
		return
	}
	a, err := store.BalanceAlertFor(r.Context(), accountID)
	if err != nil {
		s.cfg.Logger.Warn().Err(err).Msg("balance alert unavailable")
		writeError(w, http.StatusServiceUnavailable, "server_error", "balance_alerts_unavailable", "Balance alerts are unavailable; retry shortly")
		return
	}
	writeJSON(w, http.StatusOK, balanceAlertView(a))
}

// putBalanceAlert replaces the configuration. Body:
// {"threshold_credits": int, "webhook_url": string|null, "enabled": bool,
// "rotate_secret": bool (optional)}. Enabling needs a webhook and a positive
// threshold. A signing secret is made when a webhook is first set or on
// rotate_secret, and returned once, in this answer only.
func (s *Service) putBalanceAlert(w http.ResponseWriter, r *http.Request, accountID string) {
	store, ok := s.balanceAlertStore(w)
	if !ok {
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, balanceAlertBodyLimit))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Invalid request body")
		return
	}
	var req struct {
		ThresholdCredits *int64          `json:"threshold_credits"`
		WebhookURL       json.RawMessage `json:"webhook_url"`
		Enabled          *bool           `json:"enabled"`
		RotateSecret     bool            `json:"rotate_secret"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || dec.More() || req.ThresholdCredits == nil || req.Enabled == nil || len(req.WebhookURL) == 0 {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", `Body must be {"threshold_credits": integer, "webhook_url": string or null, "enabled": bool}`)
		return
	}
	if *req.ThresholdCredits < 0 || *req.ThresholdCredits > MaxBalanceAlertThresholdCredits {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_threshold", "threshold_credits must be an integer from 0 to 10^15")
		return
	}
	var hookURL string
	if string(req.WebhookURL) != "null" {
		if json.Unmarshal(req.WebhookURL, &hookURL) != nil || webhook.ValidateURL(hookURL) != nil {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_webhook_url", "webhook_url must be https:// on port 443 with a public host name, no credentials and no fragment")
			return
		}
	}
	if *req.Enabled && (hookURL == "" || *req.ThresholdCredits == 0) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_threshold", "An enabled alert needs a webhook_url and a positive threshold_credits")
		return
	}
	a, newSecret, err := store.SetBalanceAlert(r.Context(), accountID, *req.ThresholdCredits, hookURL, *req.Enabled, req.RotateSecret, webhook.NewSecret, s.now().UTC())
	if err != nil {
		s.cfg.Logger.Warn().Err(err).Msg("balance alert not saved")
		writeError(w, http.StatusServiceUnavailable, "server_error", "balance_alerts_unavailable", "Balance alerts are unavailable; retry shortly")
		return
	}
	out := balanceAlertView(a)
	if newSecret != "" {
		out["signing_secret"] = newSecret
	}
	writeJSON(w, http.StatusOK, out)
}

// testBalanceAlert sends one balance.test event to the saved webhook, at most
// once a minute, and reports only whether it was accepted and its status.
func (s *Service) testBalanceAlert(w http.ResponseWriter, r *http.Request, accountID string) {
	store, ok := s.balanceAlertStore(w)
	if !ok {
		return
	}
	a, err := store.BalanceAlertFor(r.Context(), accountID)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "server_error", "balance_alerts_unavailable", "Balance alerts are unavailable; retry shortly")
		return
	}
	if a.WebhookURL == "" || a.SigningSecret == "" {
		writeError(w, http.StatusConflict, "invalid_request_error", "webhook_not_configured", "Save a webhook_url before sending a test alert")
		return
	}
	bal, err := s.store.PrepaidBalanceFor(r.Context(), accountID)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "server_error", "balance_alerts_unavailable", "Balance alerts are unavailable; retry shortly")
		return
	}
	now := s.now().UTC()
	claimed, err := store.ClaimBalanceAlertTest(r.Context(), accountID, balanceAlertTestInterval, now)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "server_error", "balance_alerts_unavailable", "Balance alerts are unavailable; retry shortly")
		return
	}
	if !claimed {
		w.Header().Set("Retry-After", strconv.Itoa(int(balanceAlertTestInterval.Seconds())))
		writeError(w, http.StatusTooManyRequests, "rate_limit_error", "alert_test_rate_limited", "One test alert a minute; retry shortly")
		return
	}
	res := s.deliverBalanceAlert(r.Context(), a, EventBalanceTest, deliveryID(accountID, EventBalanceTest, now), bal.Available(), now, now)
	writeJSON(w, http.StatusOK, map[string]any{"delivered": res.Delivered, "status": res.Status, "result": res.String()})
}

func deliveryID(accountID, event string, at time.Time) string {
	sum := sha256.Sum256([]byte(accountID + "|" + event + "|" + strconv.FormatInt(at.UnixNano(), 10)))
	return "evt_" + hex.EncodeToString(sum[:12])
}

// deliverBalanceAlert posts one event. created_at is when the event arose
// (the crossing, for balance.low), so it is the same on every retry; the
// signature timestamp is the attempt time.
func (s *Service) deliverBalanceAlert(ctx context.Context, a billing.BalanceAlert, event, id string, available int64, createdAt, now time.Time) webhook.Result {
	body, _ := json.Marshal(map[string]any{
		"id":                id,
		"type":              event,
		"created_at":        createdAt.UTC().Format(time.RFC3339),
		"account_id":        a.AccountID,
		"available_credits": available,
		"available_usdc":    formatUSDC(available),
		"threshold_credits": a.ThresholdCredits,
		"threshold_usdc":    formatUSDC(a.ThresholdCredits),
	})
	return s.webhookClient().Post(ctx, a.WebhookURL, a.SigningSecret, event, id, body, now)
}

// runBalanceAlerts sweeps enabled alerts until ctx ends.
func (s *Service) runBalanceAlerts(ctx context.Context, store BalanceAlertStore) {
	t := time.NewTicker(balanceAlertSweepInterval)
	defer t.Stop()
	for {
		s.sweepBalanceAlerts(ctx, store)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func balanceAlertBackoff(failures int) time.Duration {
	d := time.Minute
	for i := 1; i < failures && d < balanceAlertMaxBackoff; i++ {
		d *= 4
	}
	return min(d, balanceAlertMaxBackoff)
}

// sweepBalanceAlerts re-arms alerts whose balance recovered and delivers the
// ones that are armed, below threshold and out of cooldown or backoff.
func (s *Service) sweepBalanceAlerts(ctx context.Context, store BalanceAlertStore) {
	ctx, cancel := context.WithTimeout(ctx, balanceAlertSweepBudget)
	defer cancel()
	alerts, err := store.EnabledBalanceAlerts(ctx, balanceAlertSweepBatch)
	if err != nil {
		if ctx.Err() == nil {
			s.cfg.Logger.Warn().Err(err).Msg("balance alert sweep failed; retrying")
		}
		return
	}
	jobs := make(chan billing.BalanceAlert)
	var wg sync.WaitGroup
	for range balanceAlertWorkers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for a := range jobs {
				s.checkBalanceAlert(ctx, store, a)
			}
		}()
	}
	for _, a := range alerts {
		select {
		case jobs <- a:
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			break
		}
	}
	close(jobs)
	wg.Wait()
}

func (s *Service) checkBalanceAlert(ctx context.Context, store BalanceAlertStore, a billing.BalanceAlert) {
	if err := store.TouchBalanceAlertCheck(ctx, a.AccountID, s.now().UTC()); err != nil {
		return
	}
	bal, err := s.store.PrepaidBalanceFor(ctx, a.AccountID)
	if err != nil {
		if ctx.Err() == nil {
			s.cfg.Logger.Warn().Err(err).Msg("balance alert balance read failed")
		}
		return
	}
	available := bal.Available()
	if available >= a.ThresholdCredits {
		if !a.Armed || a.Failures > 0 {
			if err := store.RearmBalanceAlert(ctx, a.AccountID); err != nil && ctx.Err() == nil {
				s.cfg.Logger.Warn().Err(err).Msg("balance alert re-arm failed")
			}
		}
		return
	}
	now := s.now().UTC()
	if !a.Armed {
		return
	}
	if a.Failures > 0 && now.Sub(a.LastAttempt) < balanceAlertBackoff(a.Failures) {
		return
	}
	if a.Failures == 0 && !a.LastSent.IsZero() && now.Sub(a.LastSent) < balanceAlertCooldown {
		return
	}
	won, crossing, err := store.ClaimBalanceAlert(ctx, a, now)
	if err != nil || !won {
		return
	}
	// A claimed delivery runs on its own clock (the client bounds it), not
	// the sweep budget, so the budget running out never costs an attempt.
	deliverCtx := context.WithoutCancel(ctx)
	res := s.deliverBalanceAlert(deliverCtx, a, EventBalanceLow, deliveryID(a.AccountID, EventBalanceLow, crossing), available, crossing, now)
	recordCtx, cancel := context.WithTimeout(deliverCtx, 5*time.Second)
	defer cancel()
	if err := store.RecordBalanceAlertDelivery(recordCtx, a.AccountID, a.ConfigVersion, now, res.Delivered, res.String()); err != nil {
		s.cfg.Logger.Warn().Err(err).Msg("balance alert outcome not stored")
	}
	if !res.Delivered {
		s.cfg.Logger.Info().Str("account_id", a.AccountID).Str("result", res.String()).Msg("balance alert not delivered")
	}
}
