package router

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/augstar/macprovider-ehbp"
	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/outbound"
)

func TestShouldEmitServerTimingSuppressesPrivacyEHBPAndRelayBlind(t *testing.T) {
	if shouldEmitServerTiming(nil) {
		t.Fatal("nil request must not emit Server-Timing")
	}
	plain := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	if !shouldEmitServerTiming(plain) {
		t.Fatal("plain request should emit Server-Timing")
	}
	stdMode := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	stdMode.Header.Set(privacyModeHeader, "standard")
	if !shouldEmitServerTiming(stdMode) {
		t.Fatal("standard privacy mode should emit Server-Timing")
	}
	privMode := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	privMode.Header.Set(privacyModeHeader, "relay_blind")
	if shouldEmitServerTiming(privMode) {
		t.Fatal("non-standard privacy mode request must not emit Server-Timing")
	}
	privClass := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	privClass.Header.Set(privacyClassHeader, privacyClassV1)
	if shouldEmitServerTiming(privClass) {
		t.Fatal("privacy-class request must not emit Server-Timing")
	}
	sealed := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	sealed.Header.Set(ehbp.EncapsulatedKeyHeader, "abc")
	if shouldEmitServerTiming(sealed) {
		t.Fatal("EHBP request must not emit Server-Timing")
	}
	blind := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	blind = blind.WithContext(context.WithValue(blind.Context(), relayBlindContextKey{}, &relayBlindExecution{}))
	if shouldEmitServerTiming(blind) {
		t.Fatal("relay-blind request must not emit Server-Timing")
	}
}

func TestOutboundTransportEnforcesHTTP2AndPoolCaps(t *testing.T) {
	tr := outbound.NewTransport()
	if !tr.ForceAttemptHTTP2 {
		t.Fatalf("ForceAttemptHTTP2=%v, want true", tr.ForceAttemptHTTP2)
	}
	if tr.MaxIdleConnsPerHost != 512 {
		t.Fatalf("MaxIdleConnsPerHost=%d, want 512", tr.MaxIdleConnsPerHost)
	}
	if tr.MaxIdleConns != 1024 {
		t.Fatalf("MaxIdleConns=%d, want 1024", tr.MaxIdleConns)
	}
}

func TestParseRelayTimingHeader(t *testing.T) {
	cases := []struct {
		name   string
		values []string
		want   relayTiming
	}{
		{
			name:   "valid",
			values: []string{"relay=4,upstream=128"},
			want:   relayTiming{upstreamMS: 128, hasUpstream: true},
		},
		{
			name:   "ignores_unknown_and_vendor_fields",
			values: []string{"vendor=secret,relay=7,upstream=45,seller=hidden"},
			want:   relayTiming{upstreamMS: 45, hasUpstream: true},
		},
		{
			name:   "multi_header_and_first_valid_wins",
			values: []string{"relay=2", "upstream=42", "upstream=999999"},
			want:   relayTiming{upstreamMS: 42, hasUpstream: true},
		},
		{
			name:   "ignores_negative_and_malformed",
			values: []string{"relay=-5,upstream=abc"},
			want:   relayTiming{},
		},
		{
			name:   "clamps_huge",
			values: []string{"upstream=5000000"},
			want:   relayTiming{upstreamMS: maxServerTimingMS, hasUpstream: true},
		},
		{
			name:   "respects_token_cap",
			values: []string{"a=1,b=2,c=3,d=4,e=5,f=6,g=7,h=8,upstream=99"},
			want:   relayTiming{},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := http.Header{}
			for _, v := range tc.values {
				h.Add(relayTimingHeader, v)
			}
			got := parseRelayTimingHeader(h)
			if got != tc.want {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestSetRoutedAndFleetServerTiming(t *testing.T) {
	// Streaming: header arrived in 150ms (relay measured upstream=120ms), first content token at 2000ms.
	// hop must stay 30ms (header overhead only); upstream absorbs the 1850ms pre-token thinking/prefill.
	h := http.Header{}
	respH := http.Header{}
	respH.Set(relayTimingHeader, "relay=3,upstream=120,vendor=spoof")
	setRoutedServerTiming(h, respH, 15, 150, 2000, 2015, true)
	if got := h.Get("Server-Timing"); got != "admit;dur=15, hop;dur=30, upstream;dur=1970, total;dur=2015" {
		t.Fatalf("streaming routed Server-Timing=%q", got)
	}

	// Relay-reported upstream > gateway header arrival clamps hop to 0.
	h2 := http.Header{}
	respH2 := http.Header{}
	respH2.Set(relayTimingHeader, "upstream=999")
	setRoutedServerTiming(h2, respH2, 10, 100, 180, 190, true)
	if got := h2.Get("Server-Timing"); got != "admit;dur=10, hop;dur=0, upstream;dur=180, total;dur=190" {
		t.Fatalf("clamped routed Server-Timing=%q", got)
	}

	// Missing header duration (e.g., hedged winner) skips hop split instead of inventing one.
	h3 := http.Header{}
	setRoutedServerTiming(h3, respH, 10, 0, 100, 110, false)
	if got := h3.Get("Server-Timing"); got != "admit;dur=10, upstream;dur=100, total;dur=110" {
		t.Fatalf("no-header-dur routed Server-Timing=%q", got)
	}

	// Missing relay header skips hop split.
	h4 := http.Header{}
	setRoutedServerTiming(h4, http.Header{}, 10, 50, 100, 110, true)
	if got := h4.Get("Server-Timing"); got != "admit;dur=10, upstream;dur=100, total;dur=110" {
		t.Fatalf("fallback routed Server-Timing=%q", got)
	}

	// Fleet: admit (pre-coordinator) and upstream (coordinator + provider incl. queue wait) are disjoint;
	// coordAdmissionMS is never double-counted or allowed to overflow int64.
	base := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	ft := &gatewayPhaseTiming{
		startedAt:             base,
		coordinatorStartAt:    base.Add(20 * time.Millisecond),
		coordinatorResponseAt: base.Add(150 * time.Millisecond),
		coordAdmissionMS:      math.MaxInt64,
	}
	h5 := http.Header{}
	setFleetServerTiming(h5, ft, base.Add(160*time.Millisecond))
	if got := h5.Get("Server-Timing"); got != "admit;dur=20, upstream;dur=130, total;dur=160" {
		t.Fatalf("fleet Server-Timing=%q", got)
	}

	// nil or zero startedAt is a no-op.
	h6 := http.Header{}
	setFleetServerTiming(h6, nil, base)
	setFleetServerTiming(h6, &gatewayPhaseTiming{}, base)
	if got := h6.Get("Server-Timing"); got != "" {
		t.Fatalf("expected empty Server-Timing for nil/zero timing, got %q", got)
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

func TestClearSpilloverHeadersRemovesConcurrencyHeaders(t *testing.T) {
	h := http.Header{}
	h.Set("X-RateLimit-Limit", "100")
	h.Set("X-RateLimit-Remaining", "50")
	h.Set("X-RateLimit-Reset", "123")
	h.Set("X-RateLimit-Limit-Requests", "4")
	h.Set("X-RateLimit-Remaining-Requests", "3")
	h.Set("X-RateLimit-Reset-Requests", "456")
	clearSpilloverHeaders(h)
	for _, k := range []string{
		"X-RateLimit-Limit", "X-RateLimit-Remaining", "X-RateLimit-Reset",
		"X-RateLimit-Limit-Requests", "X-RateLimit-Remaining-Requests", "X-RateLimit-Reset-Requests",
	} {
		if got := h.Get(k); got != "" {
			t.Fatalf("expected %s cleared, got %q", k, got)
		}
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
	streamRelease := make(chan struct{})
	streamStarted := make(chan struct{})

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
		if strings.Contains(body.String(), `"hold_for_429"`) {
			select {
			case <-streamStarted:
			default:
				close(streamStarted)
			}
			<-streamRelease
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

	var unlimitedMode sync.Map
	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/routed-billing/admit":
			_, isUnl := unlimitedMode.Load("on")
			resp := routedBillingAdmitResponse{
				HoldID: "rh_obs_" + strconv.FormatInt(time.Now().UnixNano(), 10), AccountID: "acct-obs", RequestID: "r-obs",
				Model: "deepseek/deepseek-v4.1-flash-uncensored", NormalizedModel: "deepseek/deepseek-v4.1-flash-uncensored",
				Funding: "prepaid", Day: "2026-12-20", BoundCredits: 300,
				PromptRatePerMtok: 100, PromptCacheHitRatePerMtok: 25,
			}
			if isUnl {
				resp.UnlimitedApplied = true
				resp.UnlimitedAgents = 1
			}
			writeJSON(w, http.StatusOK, resp)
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
	mu.Lock()
	gotAE := sawStreamAcceptEncoding
	mu.Unlock()
	if gotAE != "identity" {
		t.Fatalf("stream upstream Accept-Encoding=%q, want identity", gotAE)
	}

	// Unlimited 200 emits Unlimited concurrency slot headers (1 agent = 5 slots -> remaining 4).
	unlimitedMode.Store("on", true)
	reqU := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(`{"model":"deepseek/deepseek-v4.1-flash-uncensored","messages":[{"role":"user","content":"hi"}],"stream":false}`))
	reqU.Header.Set("Authorization", "Bearer "+key)
	reqU.Header.Set("Content-Type", "application/json")
	recU := httptest.NewRecorder()
	h.ServeHTTP(recU, reqU)
	if recU.Code != http.StatusOK {
		t.Fatalf("unlimited status=%d body=%s", recU.Code, recU.Body.String())
	}
	if got := recU.Header().Get("X-RateLimit-Limit-Requests"); got != strconv.Itoa(unlimitedSlotsPerSeat) {
		t.Fatalf("unlimited limit=%q want %d", got, unlimitedSlotsPerSeat)
	}
	if got := recU.Header().Get("X-RateLimit-Remaining-Requests"); got != strconv.Itoa(unlimitedSlotsPerSeat-1) {
		t.Fatalf("unlimited remaining=%q want %d", got, unlimitedSlotsPerSeat-1)
	}
	unlimitedMode.Delete("on")

	// Initial account_concurrency_exceeded 429 emits Limit, Remaining=0, Reset-Requests, and Retry-After.
	// Note: test harness defaults AccountConcurrency via policy; use a fresh routerBackendManager check below
	// and hold all active slots via a blocked request.
	h429, store429, _, cfg429 := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		testRouterBackendConfig(coordSrv.URL, upstreamSrv.URL)(c)
		c.Quotas.AccountConcurrency = 1
		c.Quotas.FreeAccountConcurrency = 1
	})
	key429 := createAccountAndKey(t, store429, cfg429, "acct-obs")
	done := make(chan struct{})
	go func() {
		defer close(done)
		rHold := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(`{"model":"deepseek/deepseek-v4.1-flash-uncensored","messages":[{"role":"user","content":"hold_for_429"}],"stream":false}`))
		rHold.Header.Set("Authorization", "Bearer "+key429)
		rHold.Header.Set("Content-Type", "application/json")
		h429.ServeHTTP(httptest.NewRecorder(), rHold)
	}()
	select {
	case <-streamStarted:
	case <-time.After(3 * time.Second):
		close(streamRelease)
		t.Fatal("timed out waiting for holding request")
	}
	rReject := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(`{"model":"deepseek/deepseek-v4.1-flash-uncensored","messages":[{"role":"user","content":"hi"}],"stream":false}`))
	rReject.Header.Set("Authorization", "Bearer "+key429)
	rReject.Header.Set("Content-Type", "application/json")
	recReject := httptest.NewRecorder()
	h429.ServeHTTP(recReject, rReject)
	close(streamRelease)
	<-done
	if recReject.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429, got %d body=%s", recReject.Code, recReject.Body.String())
	}
	if recReject.Header().Get("X-RateLimit-Remaining-Requests") != "0" {
		t.Fatalf("429 remaining=%q want 0", recReject.Header().Get("X-RateLimit-Remaining-Requests"))
	}
	if recReject.Header().Get("Retry-After") == "" || recReject.Header().Get("X-RateLimit-Reset-Requests") == "" {
		t.Fatalf("429 missing backoff headers: Retry-After=%q Reset=%q", recReject.Header().Get("Retry-After"), recReject.Header().Get("X-RateLimit-Reset-Requests"))
	}
}
