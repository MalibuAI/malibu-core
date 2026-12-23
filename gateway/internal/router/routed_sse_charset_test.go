package router

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/config"
)

func TestCopyEHBPBuyerResponseHeadersSSECharset(t *testing.T) {
	t.Run("upstream event stream", func(t *testing.T) {
		src := make(http.Header)
		src.Set("Content-Type", "text/event-stream")
		dst := make(http.Header)
		copyEHBPBuyerResponseHeaders(dst, src, "proxy", false)
		if got := dst.Get("Content-Type"); got != "text/event-stream; charset=utf-8" {
			t.Fatalf("Content-Type = %q, want %q", got, "text/event-stream; charset=utf-8")
		}
		if got := dst.Get("X-Accel-Buffering"); got != "no" {
			t.Fatalf("X-Accel-Buffering = %q, want %q", got, "no")
		}
	})

	t.Run("stream hint fallback", func(t *testing.T) {
		src := make(http.Header)
		dst := make(http.Header)
		copyEHBPBuyerResponseHeaders(dst, src, "proxy", true)
		if got := dst.Get("Content-Type"); got != "text/event-stream; charset=utf-8" {
			t.Fatalf("Content-Type = %q, want %q", got, "text/event-stream; charset=utf-8")
		}
		if got := dst.Get("X-Accel-Buffering"); got != "no" {
			t.Fatalf("X-Accel-Buffering = %q, want %q", got, "no")
		}
	})
}

func TestRoutedBillingUnsupportedMessage(t *testing.T) {
	coord := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusForbidden, map[string]any{
			"error": map[string]any{
				"type":    "permission_error",
				"code":    "routed_model_billing_unsupported",
				"message": "Account billing mode is unsupported on routed models",
			},
		})
	}))
	defer coord.Close()

	cfg := config.Default()
	cfg.Coordinator.BuyerURL = coord.URL
	cfg.Coordinator.OperatorURL = coord.URL
	cfg.Coordinator.ServiceToken = "service-token"
	s := &Server{cfg: cfg}

	got := s.callRoutedBillingJSON(context.Background(), routedBillingAdmitPath, map[string]any{}, nil)
	if got == nil {
		t.Fatal("expected routedBillingHTTPError, got nil")
	}
	wantMsg := "This account's current billing mode does not cover this request (this model may require a Pay-As-You-Go credit balance rather than the Unlimited Plan)"
	if got.Status != http.StatusForbidden || got.Type != "permission_error" || got.Code != "routed_model_billing_unsupported" || got.Message != wantMsg || got.RawStatus != http.StatusForbidden || got.RawCode != "routed_model_billing_unsupported" {
		t.Fatalf("got %+v, want status=403 type=permission_error code=routed_model_billing_unsupported rawStatus=403 rawCode=routed_model_billing_unsupported message=%q", got, wantMsg)
	}
}
