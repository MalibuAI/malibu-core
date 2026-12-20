package router

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/outbound"
)

func TestOutboundTransportEnforcesHTTP2AndPoolCaps(t *testing.T) {
	tr := outbound.NewTransport()
	if !tr.ForceAttemptHTTP2 {
		t.Fatalf("ForceAttemptHTTP2=%v, want true", tr.ForceAttemptHTTP2)
	}
	if tr.MaxIdleConnsPerHost != 64 {
		t.Fatalf("MaxIdleConnsPerHost=%d, want 64", tr.MaxIdleConnsPerHost)
	}
	if tr.MaxIdleConns != 256 {
		t.Fatalf("MaxIdleConns=%d, want 256", tr.MaxIdleConns)
	}
}

func TestParseRelayTimingHeader(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want relayTiming
	}{
		{
			name: "valid",
			raw:  "relay=4,upstream=128",
			want: relayTiming{relayMS: 4, upstreamMS: 128, hasRelay: true, hasUpstream: true},
		},
		{
			name: "ignores_unknown_and_vendor_fields",
			raw:  "vendor=secret,relay=7,upstream=45,seller=hidden",
			want: relayTiming{relayMS: 7, upstreamMS: 45, hasRelay: true, hasUpstream: true},
		},
		{
			name: "ignores_negative_and_malformed",
			raw:  "relay=-5,upstream=abc",
			want: relayTiming{},
		},
		{
			name: "clamps_huge",
			raw:  "relay=9999999,upstream=5000000",
			want: relayTiming{relayMS: maxServerTimingMS, upstreamMS: maxServerTimingMS, hasRelay: true, hasUpstream: true},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := http.Header{}
			h.Set(relayTimingHeader, tc.raw)
			got := parseRelayTimingHeader(h)
			if got != tc.want {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestSetRoutedAndFleetServerTiming(t *testing.T) {
	h := http.Header{}
	respH := http.Header{}
	respH.Set(relayTimingHeader, "relay=3,upstream=120,vendor=spoof")
	setRoutedServerTiming(h, respH, 15, 200, 215)
	if got := h.Get("Server-Timing"); got != "admit;dur=15, hop;dur=80, upstream;dur=120, total;dur=215" {
		t.Fatalf("routed Server-Timing=%q", got)
	}

	h2 := http.Header{}
	respH2 := http.Header{}
	respH2.Set(relayTimingHeader, "upstream=999")
	setRoutedServerTiming(h2, respH2, 10, 100, 110)
	if got := h2.Get("Server-Timing"); got != "admit;dur=10, hop;dur=0, upstream;dur=100, total;dur=110" {
		t.Fatalf("clamped routed Server-Timing=%q", got)
	}

	h3 := http.Header{}
	setRoutedServerTiming(h3, http.Header{}, 10, 100, 110)
	if got := h3.Get("Server-Timing"); got != "admit;dur=10, upstream;dur=100, total;dur=110" {
		t.Fatalf("fallback routed Server-Timing=%q", got)
	}

	base := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	ft := &gatewayPhaseTiming{
		startedAt:             base,
		coordinatorStartAt:    base.Add(20 * time.Millisecond),
		coordinatorResponseAt: base.Add(150 * time.Millisecond),
		coordAdmissionMS:      5,
	}
	h4 := http.Header{}
	setFleetServerTiming(h4, ft, base.Add(160*time.Millisecond))
	if got := h4.Get("Server-Timing"); got != "admit;dur=25, upstream;dur=130, total;dur=160" {
		t.Fatalf("fleet Server-Timing=%q", got)
	}
}

func TestCopyCleanHeadersDropsUpstreamServerTimingAndRelayTiming(t *testing.T) {
	dst := http.Header{}
	src := http.Header{}
	src.Set("Server-Timing", "upstream;desc=secret")
	src.Set(relayTimingHeader, "relay=1,upstream=2")
	src.Set("Content-Type", "application/json")
	copyCleanHeaders(dst, src)
	if got := dst.Get("Server-Timing"); got != "" {
		t.Fatalf("expected Server-Timing stripped, got %q", got)
	}
	if got := dst.Get(relayTimingHeader); got != "" {
		t.Fatalf("expected %s stripped, got %q", relayTimingHeader, got)
	}
	if got := dst.Get("Content-Type"); got != "application/json" {
		t.Fatalf("Content-Type=%q, want application/json", got)
	}
}

func TestNewRoutedChatRequestSetsIdentityEncodingForStreams(t *testing.T) {
	target := routedUpstreamTarget{baseURL: "http://127.0.0.1:9999", apiKey: "k"}
	streamReq, err := newRoutedChatRequest(context.Background(), target, []byte(`{}`), true, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := streamReq.Header.Get("Accept-Encoding"); got != "identity" {
		t.Fatalf("stream Accept-Encoding=%q, want identity", got)
	}
	nonStreamReq, err := newRoutedChatRequest(context.Background(), target, []byte(`{}`), false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := nonStreamReq.Header.Get("Accept-Encoding"); got != "" {
		t.Fatalf("non-stream Accept-Encoding=%q, want empty", got)
	}
}

func TestUnlimitedSlotsAcquireWithRemaining(t *testing.T) {
	var u unlimitedSlots
	rel1, rem1, ok1 := u.acquireWithRemaining(context.Background(), "acct-1", 2, false, 0)
	if !ok1 || rem1 != 1 {
		t.Fatalf("first acquire ok=%v rem=%d, want true,1", ok1, rem1)
	}
	rel2, rem2, ok2 := u.acquireWithRemaining(context.Background(), "acct-1", 2, false, 0)
	if !ok2 || rem2 != 0 {
		t.Fatalf("second acquire ok=%v rem=%d, want true,0", ok2, rem2)
	}
	_, rem3, ok3 := u.acquireWithRemaining(context.Background(), "acct-1", 2, false, 0)
	if ok3 || rem3 != 0 {
		t.Fatalf("third acquire ok=%v rem=%d, want false,0", ok3, rem3)
	}
	rel1()
	rel2()
}

func TestRoutedServerTimingAndRateLimitHeadersEndToEnd(t *testing.T) {
	var mu sync.Mutex
	var sawStreamAcceptEncoding string

	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body strings.Builder
		buf := make([]byte, 4096)
		for {
			n, err := r.Body.Read(buf)
			if n > 0 {
				body.Write(buf[:n])
			}
			if err != nil {
				break
			}
		}
		if strings.Contains(body.String(), `"stream":true`) {
			mu.Lock()
			sawStreamAcceptEncoding = r.Header.Get("Accept-Encoding")
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set(relayTimingHeader, "relay=2,upstream=5,vendor=hidden")
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprint(w, "data: {\"id\":\"u1\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hello\"}}]}\n\n")
			_, _ = fmt.Fprint(w, "data: {\"id\":\"u1\",\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":2}}\n\n")
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set(relayTimingHeader, "relay=1,upstream=3,vendor=hidden")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, `{"id":"u2","object":"chat.completion","model":"deepseek/deepseek-v4.1-flash-uncensored","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":3}}`)
	}))
	defer upstreamSrv.Close()

	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/routed-billing/admit":
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
				HoldID: "rh_obs_1", AccountID: "acct-obs", RequestID: "r-obs",
				Model: "deepseek/deepseek-v4.1-flash-uncensored", NormalizedModel: "deepseek/deepseek-v4.1-flash-uncensored",
				Funding: "prepaid", Day: "2026-12-20", BoundCredits: 300,
				PromptRatePerMtok: 100, PromptCacheHitRatePerMtok: 25,
			})
		case "/internal/routed-billing/close":
			writeJSON(w, http.StatusOK, map[string]any{"gross_credits": 10})
		default:
			writeJSON(w, http.StatusOK, map[string]any{})
		}
	}))
	defer coordSrv.Close()

	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, testRouterBackendConfig(coordSrv.URL, upstreamSrv.URL))
	key := createAccountAndKey(t, store, cfg, "acct-obs")
	wantTimingRe := regexp.MustCompile(`^admit;dur=\d+, hop;dur=\d+, upstream;dur=\d+, total;dur=\d+$`)

	// Non-streaming routed request.
	req1 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(`{"model":"deepseek/deepseek-v4.1-flash-uncensored","messages":[{"role":"user","content":"hi"}],"stream":false}`))
	req1.Header.Set("Authorization", "Bearer "+key)
	req1.Header.Set("Content-Type", "application/json")
	rec1 := httptest.NewRecorder()
	h.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusOK {
		t.Fatalf("non-stream status=%d body=%s", rec1.Code, rec1.Body.String())
	}
	st1 := rec1.Header().Get("Server-Timing")
	if !wantTimingRe.MatchString(st1) {
		t.Fatalf("non-stream Server-Timing=%q", st1)
	}
	if rec1.Header().Get(relayTimingHeader) != "" {
		t.Fatalf("non-stream leaked %s=%q", relayTimingHeader, rec1.Header().Get(relayTimingHeader))
	}
	limit1, err := strconv.Atoi(rec1.Header().Get("X-RateLimit-Limit-Requests"))
	if err != nil || limit1 <= 0 {
		t.Fatalf("non-stream X-RateLimit-Limit-Requests=%q", rec1.Header().Get("X-RateLimit-Limit-Requests"))
	}
	rem1, err := strconv.Atoi(rec1.Header().Get("X-RateLimit-Remaining-Requests"))
	if err != nil || rem1 != limit1-1 {
		t.Fatalf("non-stream X-RateLimit-Remaining-Requests=%q want %d", rec1.Header().Get("X-RateLimit-Remaining-Requests"), limit1-1)
	}

	// Streaming routed request.
	req2 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(`{"model":"deepseek/deepseek-v4.1-flash-uncensored","messages":[{"role":"user","content":"hi"}],"stream":true}`))
	req2.Header.Set("Authorization", "Bearer "+key)
	req2.Header.Set("Content-Type", "application/json")
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("stream status=%d body=%s", rec2.Code, rec2.Body.String())
	}
	st2 := rec2.Header().Get("Server-Timing")
	if !wantTimingRe.MatchString(st2) {
		t.Fatalf("stream Server-Timing=%q", st2)
	}
	if rec2.Header().Get(relayTimingHeader) != "" {
		t.Fatalf("stream leaked %s=%q", relayTimingHeader, rec2.Header().Get(relayTimingHeader))
	}
	if rec2.Header().Get("X-RateLimit-Limit-Requests") == "" || rec2.Header().Get("X-RateLimit-Remaining-Requests") == "" {
		t.Fatalf("stream missing concurrency headers: limit=%q rem=%q", rec2.Header().Get("X-RateLimit-Limit-Requests"), rec2.Header().Get("X-RateLimit-Remaining-Requests"))
	}
	mu.Lock()
	gotAE := sawStreamAcceptEncoding
	mu.Unlock()
	if gotAE != "identity" {
		t.Fatalf("stream upstream Accept-Encoding=%q, want identity", gotAE)
	}
}
