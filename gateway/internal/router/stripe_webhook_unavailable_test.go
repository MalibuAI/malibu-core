package router

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
)

// An invoice.created the coordinator cannot take is acknowledged, so Stripe
// never holds back renewal finalization during a coordinator outage; every
// other event still gets 503 so Stripe retries it.
func TestStripeWebhookCoordinatorUnavailable(t *testing.T) {
	var mode atomic.Value // "503", "down" or "stall"
	mode.Store("503")
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		jsonHeader := http.Header{"Content-Type": []string{"application/json"}}
		if r.URL.Path == "/internal/prepaid/stripe/webhook" {
			switch mode.Load() {
			case "down":
				return nil, errors.New("connection refused")
			case "400":
				return responseWithBody(http.StatusBadRequest, jsonHeader, `{"error":{"code":"invalid_signature"}}`), nil
			case "stall":
				<-r.Context().Done()
				return nil, r.Context().Err()
			}
			return responseWithBody(http.StatusServiceUnavailable, jsonHeader, `{"error":{"code":"stripe_unavailable"}}`), nil
		}
		return responseWithBody(http.StatusOK, jsonHeader, `{}`), nil
	})}
	h, _, _, _ := newRetryHarness(t, client, func(cfg *config.Config) { cfg.Retry503.Enabled = false })
	sig := "t=" + strconv.FormatInt(fixedNow().Unix(), 10) + ",v1=abc"
	postSig := func(body, sig string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/webhooks/stripe", strings.NewReader(body))
		req.Header.Set("Stripe-Signature", sig)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	post := func(body string) *httptest.ResponseRecorder { return postSig(body, sig) }
	old := stripeInvoiceCreatedTimeout
	stripeInvoiceCreatedTimeout = 50 * time.Millisecond
	t.Cleanup(func() { stripeInvoiceCreatedTimeout = old })
	mode.Store("stall")
	if rec := post(`{"id":"evt_c","type":"invoice.created"}`); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"deferred":true`) {
		t.Fatalf("stalled coordinator: invoice.created = %d %s", rec.Code, rec.Body)
	}
	// A signature the coordinator rejects stays a 400, invoice.created too.
	mode.Store("400")
	if rec := post(`{"id":"evt_c","type":"invoice.created"}`); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid_signature") {
		t.Fatalf("coordinator 400: invoice.created = %d %s", rec.Code, rec.Body)
	}
	for _, m := range []string{"503", "down"} {
		mode.Store(m)
		if rec := post(`{"id":"evt_c","type":"invoice.created","data":{"object":{"id":"in_1"}}}`); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"deferred":true`) {
			t.Fatalf("%s: invoice.created = %d %s", m, rec.Code, rec.Body)
		}
		for _, typ := range []string{"invoice.paid", "invoice.payment_failed", "charge.refunded", ""} {
			if rec := post(`{"id":"evt_x","type":"` + typ + `"}`); rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("%s: %q = %d %s", m, typ, rec.Code, rec.Body)
			}
		}
		if rec := post(`not json`); rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s: malformed = %d", m, rec.Code)
		}
		// A stale or malformed signature header is not acknowledged.
		stale := "t=" + strconv.FormatInt(fixedNow().Add(-time.Hour).Unix(), 10) + ",v1=abc"
		for _, bad := range []string{stale, "t=abc,v1=x", "v1=abc", "t=" + strconv.FormatInt(fixedNow().Unix(), 10)} {
			if rec := postSig(`{"id":"evt_c","type":"invoice.created"}`, bad); rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("%s: sig %q = %d", m, bad, rec.Code)
			}
		}
	}
}
