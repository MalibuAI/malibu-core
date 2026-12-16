package prepaid

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/webhook"
)

func TestKeySpendAlertEndToEndDeliveryAndDeduplication(t *testing.T) {
	h := newHarness(t)
	now := time.Date(2026, 4, 17, 12, 0, 0, 0, time.UTC)
	h.service.now = func() time.Time { return now }

	var mu sync.Mutex
	type delivery struct {
		event string
		sig   string
		xsig  string
		xts   string
		body  []byte
	}
	var deliveries []delivery
	var statusCode atomic.Int32
	statusCode.Store(http.StatusOK)

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		deliveries = append(deliveries, delivery{
			event: r.Header.Get(webhook.EventHeader),
			sig:   r.Header.Get(webhook.SignatureHeader),
			xsig:  r.Header.Get(webhook.XSignatureHeader),
			xts:   r.Header.Get(webhook.XTimestampHeader),
			body:  b,
		})
		mu.Unlock()
		w.WriteHeader(int(statusCode.Load()))
	}))
	defer srv.Close()

	h.service.alertClient = webhook.NewClient(webhook.Options{
		AllowAddr: func(netip.Addr) bool { return true },
		TLSConfig: srv.Client().Transport.(*http.Transport).TLSClientConfig,
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
		},
	})

	// Configure key budget + daily interval + allowed_models + spend alert webhook.
	rec := h.putBudget("acct_wh", "key_1", `{
		"budget_credits": 1000,
		"budget_interval": "daily",
		"allowed_models": ["malibu/deepseek-v4-flash"],
		"spend_alert_webhook_url": "https://hooks.example.com/spend",
		"spend_alert_thresholds_pct": [80, 100]
	}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("putBudget: %d %s", rec.Code, rec.Body)
	}
	var putResp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &putResp); err != nil {
		t.Fatalf("unmarshal putResp: %v", err)
	}
	secret, _ := putResp["spend_alert_signing_secret"].(string)
	if !strings.HasPrefix(secret, "whsec_") {
		t.Fatalf("expected one-time whsec_ signing secret, got %q", secret)
	}
	// GET key-budgets must NEVER return the signing secret.
	getRec := h.call(http.MethodGet, "key-budgets", "acct_wh", "")
	if getRec.Code != http.StatusOK || strings.Contains(getRec.Body.String(), secret) {
		t.Fatalf("GET must not leak secret: %d %s", getRec.Code, getRec.Body)
	}

	// Fund account and spend 800/1000 (80%).
	bstore := h.service.store.(*billing.Store)
	if _, err := bstore.BeginPrepaidPayment(context.Background(), billing.PrepaidPayment{
		AccountID:     "acct_wh",
		Payer:         "0x1111111111111111111111111111111111111111",
		PayTo:         "0x2222222222222222222222222222222222222222",
		Nonce:         "0x0000000000000000000000000000000000000000000000000000000000000001",
		AmountCredits: 5000,
		ValidBefore:   now.Add(time.Hour).Unix(),
	}, now); err != nil {
		t.Fatalf("begin payment: %v", err)
	}
	if err := bstore.CreditPrepaidPayment(context.Background(), "0x1111111111111111111111111111111111111111", "0x0000000000000000000000000000000000000000000000000000000000000001", "0xtx1", now); err != nil {
		t.Fatalf("credit payment: %v", err)
	}
	dec, err := bstore.AdmitPrepaidForKey(context.Background(), "acct_wh", "req-80", "deepseek/deepseek-v4-flash", "key_1", 800, true, now)
	if err != nil || !dec.Held {
		t.Fatalf("admit 80%%: %+v %v", dec, err)
	}

	// Run one sweep -> delivers 80% alert once.
	h.service.sweepKeySpendAlerts(context.Background(), bstore)
	// Second sweep -> no duplicate delivery!
	h.service.sweepKeySpendAlerts(context.Background(), bstore)

	mu.Lock()
	defer mu.Unlock()
	if len(deliveries) != 1 {
		t.Fatalf("expected exactly 1 delivery, got %d", len(deliveries))
	}
	d := deliveries[0]
	if d.event != EventKeyBudgetThreshold {
		t.Fatalf("event = %q, want %q", d.event, EventKeyBudgetThreshold)
	}
	if !webhook.VerifySignature(secret, d.xsig, d.body, now, 5*time.Minute) {
		t.Fatalf("X-Malibu-Signature verification failed: %q", d.xsig)
	}
	if strings.Contains(string(d.body), secret) {
		t.Fatal("webhook payload must never contain signing secret")
	}
	if !strings.Contains(string(d.body), `"threshold_pct":80`) || !strings.Contains(string(d.body), `"budget_interval":"daily"`) {
		t.Fatalf("unexpected payload: %s", string(d.body))
	}
}

func TestKeyBudgetDefaultTrustTierHTTP(t *testing.T) {
	h := newHarness(t)
	now := time.Date(2026, 4, 17, 12, 0, 0, 0, time.UTC)
	h.service.now = func() time.Time { return now }

	if rec := h.putBudget("acct_tt", "key_tt", `{"default_trust_tier":"bogus"}`); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"invalid_default_trust_tier"`) {
		t.Fatalf("invalid tier: %d %s", rec.Code, rec.Body)
	}
	if rec := h.putBudget("acct_tt", "key_tt", `{"default_trust_tier":"zdr"}`); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"default_trust_tier":"zdr"`) {
		t.Fatalf("put zdr: %d %s", rec.Code, rec.Body)
	}
	if rec := h.call(http.MethodGet, "key-budgets", "acct_tt", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"default_trust_tier":"zdr"`) {
		t.Fatalf("get zdr: %d %s", rec.Code, rec.Body)
	}
	if rec := h.putBudget("acct_tt", "key_tt", `{"default_trust_tier":null}`); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"default_trust_tier":"standard"`) {
		t.Fatalf("put null: %d %s", rec.Code, rec.Body)
	}
}
