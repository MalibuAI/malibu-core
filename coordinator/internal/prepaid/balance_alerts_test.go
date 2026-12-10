package prepaid

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/requestlog"
	"github.com/augstar/macprovider-coordinator/internal/webhook"
	"github.com/rs/zerolog"
)

type alertEvent struct {
	ID               string `json:"id"`
	Type             string `json:"type"`
	AccountID        string `json:"account_id"`
	AvailableCredits int64  `json:"available_credits"`
	ThresholdCredits int64  `json:"threshold_credits"`
	signature        string
	body             []byte
}

type alertHarness struct {
	service *Service
	store   *billing.Store
	db      *sql.DB
	now     time.Time
	mu      sync.Mutex
	events  []alertEvent
	status  int
}

func newAlertHarness(t *testing.T) *alertHarness {
	t.Helper()
	requests, err := requestlog.OpenStore(filepath.Join(t.TempDir(), "alerts.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = requests.Close() })
	store, err := billing.NewStore(requests.DB())
	if err != nil {
		t.Fatal(err)
	}
	h := &alertHarness{store: store, db: requests.DB(), now: time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC), status: http.StatusNoContent}
	receiver := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var ev alertEvent
		_ = json.Unmarshal(body, &ev)
		ev.signature, ev.body = r.Header.Get(webhook.SignatureHeader), body
		h.mu.Lock()
		h.events = append(h.events, ev)
		status := h.status
		h.mu.Unlock()
		w.WriteHeader(status)
	}))
	t.Cleanup(receiver.Close)
	target := receiver.Listener.Addr().String()
	var d net.Dialer
	h.service = New(Config{GatewayServiceToken: testToken, Logger: zerolog.Nop()}, store)
	h.service.now = func() time.Time { return h.now }
	h.service.alertClient = webhook.NewClient(webhook.Options{
		TLSConfig: receiver.Client().Transport.(*http.Transport).TLSClientConfig,
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return d.DialContext(ctx, network, target)
		},
	})
	return h
}

func (h *alertHarness) call(method, route, account, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, Prefix+route, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+testToken)
	req.Header.Set(AccountIDHeader, account)
	rec := httptest.NewRecorder()
	h.service.ServeHTTP(rec, req)
	return rec
}

func (h *alertHarness) setPaid(t *testing.T, account string, credits int64) {
	t.Helper()
	if _, err := h.db.Exec(`INSERT INTO prepaid_balances (account_id, paid_credits) VALUES (?, ?)
ON CONFLICT(account_id) DO UPDATE SET paid_credits = excluded.paid_credits`, account, credits); err != nil {
		t.Fatal(err)
	}
}

func (h *alertHarness) sweep() {
	h.service.sweepBalanceAlerts(context.Background(), h.store)
}

func (h *alertHarness) take() []alertEvent {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := h.events
	h.events = nil
	return out
}

func checkSignature(t *testing.T, secret string, ev alertEvent) {
	t.Helper()
	parts := strings.SplitN(ev.signature, ",", 2)
	if len(parts) != 2 || !strings.HasPrefix(parts[0], "t=") {
		t.Fatalf("signature %q", ev.signature)
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(strings.TrimPrefix(parts[0], "t=") + "." + string(ev.body)))
	if parts[1] != "v1="+hex.EncodeToString(mac.Sum(nil)) {
		t.Fatalf("signature %q does not verify", ev.signature)
	}
}

// SPEC-052-R007: configuration is validated and account-scoped, the signing
// secret is shown once, and test sends are signed and rate limited.
func TestBalanceAlertConfiguration(t *testing.T) {
	h := newAlertHarness(t)
	for _, bad := range []string{
		`{}`, `not json`,
		`{"threshold_credits":5000000,"webhook_url":"http://example.com/hook","enabled":true}`,
		`{"threshold_credits":5000000,"webhook_url":"https://127.0.0.1/hook","enabled":true}`,
		`{"threshold_credits":5000000,"webhook_url":"https://169.254.169.254/latest","enabled":true}`,
		`{"threshold_credits":5000000,"webhook_url":"https://example.com:8443/hook","enabled":true}`,
		`{"threshold_credits":5000000,"webhook_url":null,"enabled":true}`,
		`{"threshold_credits":0,"webhook_url":"https://example.com/hook","enabled":true}`,
		`{"threshold_credits":-1,"webhook_url":null,"enabled":false}`,
		`{"threshold_credits":1000000000000000001,"webhook_url":null,"enabled":false}`,
		`{"threshold_credits":5000000,"webhook_url":"https://example.com/hook","enabled":true,"extra":1}`,
	} {
		if rec := h.call(http.MethodPut, "balance-alerts", "acct", bad); rec.Code != http.StatusBadRequest {
			t.Fatalf("body %s: %d %s", bad, rec.Code, rec.Body)
		}
	}
	if rec := h.call(http.MethodPost, "balance-alerts/test", "acct", ""); rec.Code != http.StatusConflict {
		t.Fatalf("test without a webhook: %d %s", rec.Code, rec.Body)
	}
	rec := h.call(http.MethodPut, "balance-alerts", "acct", `{"threshold_credits":5000000,"webhook_url":"https://example.com/hook","enabled":true}`)
	var saved struct {
		Secret string `json:"signing_secret"`
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &saved) != nil || !strings.HasPrefix(saved.Secret, "whsec_") {
		t.Fatalf("save: %d %s", rec.Code, rec.Body)
	}
	if rec := h.call(http.MethodPut, "balance-alerts", "acct", `{"threshold_credits":6000000,"webhook_url":"https://example.com/hook","enabled":true}`); strings.Contains(rec.Body.String(), "signing_secret") {
		t.Fatalf("secret shown again: %s", rec.Body)
	}
	if rec := h.call(http.MethodGet, "balance-alerts", "acct", ""); rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "whsec_") ||
		!strings.Contains(rec.Body.String(), `"secret_set":true`) || !strings.Contains(rec.Body.String(), `"threshold_credits":6000000`) {
		t.Fatalf("get: %d %s", rec.Code, rec.Body)
	}
	if rec := h.call(http.MethodGet, "balance-alerts", "acct_other", ""); !strings.Contains(rec.Body.String(), `"webhook_url":null`) || !strings.Contains(rec.Body.String(), `"enabled":false`) {
		t.Fatalf("another account sees the alert: %s", rec.Body)
	}

	h.setPaid(t, "acct", 9_000_000)
	if rec := h.call(http.MethodPost, "balance-alerts/test", "acct", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"delivered":true`) {
		t.Fatalf("test send: %d %s", rec.Code, rec.Body)
	}
	events := h.take()
	if len(events) != 1 || events[0].Type != EventBalanceTest || events[0].AccountID != "acct" || events[0].AvailableCredits != 9_000_000 {
		t.Fatalf("test events %+v", events)
	}
	checkSignature(t, saved.Secret, events[0])
	if rec := h.call(http.MethodPost, "balance-alerts/test", "acct", ""); rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("second test within a minute: %d %s", rec.Code, rec.Body)
	}
	h.now = h.now.Add(time.Minute)
	if rec := h.call(http.MethodPost, "balance-alerts/test", "acct", ""); rec.Code != http.StatusOK {
		t.Fatalf("test after a minute: %d %s", rec.Code, rec.Body)
	}
	h.take()

	rec = h.call(http.MethodPut, "balance-alerts", "acct", `{"threshold_credits":6000000,"webhook_url":"https://example.com/hook","enabled":true,"rotate_secret":true}`)
	var rotated struct {
		Secret string `json:"signing_secret"`
	}
	if json.Unmarshal(rec.Body.Bytes(), &rotated) != nil || rotated.Secret == "" || rotated.Secret == saved.Secret {
		t.Fatalf("rotate: %s", rec.Body)
	}
}

// SPEC-052-R007: one alert per crossing below the threshold, re-armed when the
// balance recovers, spaced by the cooldown, retried with backoff under one id.
func TestBalanceAlertSweep(t *testing.T) {
	h := newAlertHarness(t)
	rec := h.call(http.MethodPut, "balance-alerts", "acct", `{"threshold_credits":5000000,"webhook_url":"https://example.com/hook","enabled":true}`)
	var saved struct {
		Secret string `json:"signing_secret"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &saved)
	h.setPaid(t, "acct", 10_000_000)
	h.sweep()
	if got := h.take(); len(got) != 0 {
		t.Fatalf("alert above the threshold: %+v", got)
	}
	h.setPaid(t, "acct", 1_000_000)
	h.sweep()
	got := h.take()
	if len(got) != 1 || got[0].Type != EventBalanceLow || got[0].AvailableCredits != 1_000_000 || got[0].ThresholdCredits != 5_000_000 {
		t.Fatalf("crossing: %+v", got)
	}
	checkSignature(t, saved.Secret, got[0])
	first := got[0].ID
	h.now = h.now.Add(2 * time.Hour)
	h.sweep()
	if got := h.take(); len(got) != 0 {
		t.Fatalf("alerted twice for one crossing: %+v", got)
	}

	// Recover, then cross again inside the cooldown: no alert until it ends.
	h.setPaid(t, "acct", 10_000_000)
	h.sweep()
	h.now = h.now.Add(-90 * time.Minute) // last sent 30 minutes ago
	h.setPaid(t, "acct", 2_000_000)
	h.sweep()
	if got := h.take(); len(got) != 0 {
		t.Fatalf("alert inside the cooldown: %+v", got)
	}
	h.now = h.now.Add(31 * time.Minute)
	h.sweep()
	got = h.take()
	if len(got) != 1 || got[0].ID == first {
		t.Fatalf("second crossing: %+v", got)
	}

	// A failing receiver is retried with backoff under the same id, up to
	// the attempt limit.
	h.setPaid(t, "acct", 10_000_000)
	h.sweep()
	h.now = h.now.Add(2 * time.Hour)
	h.setPaid(t, "acct", 0)
	h.mu.Lock()
	h.status = http.StatusInternalServerError
	h.mu.Unlock()
	h.sweep()
	failed := h.take()
	if len(failed) != 1 {
		t.Fatalf("first failing attempt: %+v", failed)
	}
	h.sweep()
	if got := h.take(); len(got) != 0 {
		t.Fatalf("retried inside the backoff: %+v", got)
	}
	attempts := 1
	for range 10 {
		h.now = h.now.Add(2 * time.Hour)
		h.sweep()
		for _, ev := range h.take() {
			if ev.ID != failed[0].ID {
				t.Fatalf("retry id %s, first %s", ev.ID, failed[0].ID)
			}
			attempts++
		}
	}
	if attempts != billing.MaxBalanceAlertAttempts {
		t.Fatalf("attempts %d, want %d", attempts, billing.MaxBalanceAlertAttempts)
	}
	a, _ := h.store.BalanceAlertFor(context.Background(), "acct")
	if a.LastResult != "http_500" || a.Armed {
		t.Fatalf("state after giving up: %+v", a)
	}

	// Disabled alerts are not swept.
	h.call(http.MethodPut, "balance-alerts", "acct", `{"threshold_credits":5000000,"webhook_url":"https://example.com/hook","enabled":false}`)
	h.mu.Lock()
	h.status = http.StatusNoContent
	h.mu.Unlock()
	h.now = h.now.Add(2 * time.Hour)
	h.sweep()
	if got := h.take(); len(got) != 0 {
		t.Fatalf("disabled alert sent: %+v", got)
	}
}
