package router

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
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
	wantMsg := "Insufficient balance. " + malibuPlansOffer + "."
	if got.Status != http.StatusPaymentRequired || got.Type != "insufficient_balance" || got.Code != "insufficient_balance" || got.Message != wantMsg || got.RawStatus != http.StatusForbidden || got.RawCode != "routed_model_billing_unsupported" || !got.Unclampable {
		t.Fatalf("got %+v, want status=402 type=insufficient_balance code=insufficient_balance rawStatus=403 rawCode=routed_model_billing_unsupported unclampable=true message=%q", got, wantMsg)
	}
}

func TestAdmitClampSkippedWhenUnclampableOrLegacyUnsupported(t *testing.T) {
	cases := []struct {
		name      string
		status    int
		errObj    map[string]any
		wantCalls int64
	}{
		{
			name:   "direct 402 unclampable skips clamp retry",
			status: http.StatusPaymentRequired,
			errObj: map[string]any{
				"type": "insufficient_balance", "code": "insufficient_balance",
				"message": "Insufficient prepaid balance", "unclampable": true,
			},
			wantCalls: 1,
		},
		{
			name:   "legacy 403 unsupported skips clamp retry",
			status: http.StatusForbidden,
			errObj: map[string]any{
				"type": "permission_error", "code": "routed_model_billing_unsupported",
				"message": "Account billing mode is unsupported on routed models",
			},
			wantCalls: 1,
		},
		{
			name:   "direct 402 clampable still retries once",
			status: http.StatusPaymentRequired,
			errObj: map[string]any{
				"type": "insufficient_balance", "code": "insufficient_balance",
				"message": "Insufficient prepaid balance",
			},
			wantCalls: 2,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int64
			coord := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				writeJSON(w, tc.status, map[string]any{"error": tc.errObj})
			}))
			defer coord.Close()
			cfg := config.Default()
			cfg.Coordinator.BuyerURL = coord.URL
			cfg.Coordinator.OperatorURL = coord.URL
			cfg.Coordinator.ServiceToken = "service-token"
			s := &Server{cfg: cfg}
			_, err := s.admitRoutedBillingWithBalanceClamp(context.Background(), routedBillingAdmitRequest{
				AccountID:            "acct-test",
				RequestID:            "req-1",
				Model:                "deepseek-v4.1-flash-1214-uncensored-tee",
				Funding:              "auto",
				MaxPromptTokensBound: 100,
				MaxOutputTokensBound: 1024,
			})
			if err == nil || err.Status != http.StatusPaymentRequired || err.Code != "insufficient_balance" {
				t.Fatalf("expected 402 insufficient_balance, got %+v", err)
			}
			if gotCalls := calls.Load(); gotCalls != tc.wantCalls {
				t.Fatalf("coordinator admit calls = %d, want %d", gotCalls, tc.wantCalls)
			}
		})
	}
}
