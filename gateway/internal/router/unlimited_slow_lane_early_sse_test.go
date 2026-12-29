package router

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
)

type earlySSEHarness struct {
	h      http.Handler
	srv    *Server
	dbPath string
	key    string

	mu               sync.Mutex
	paced            int
	paceMs           int64
	admits           int
	revokedAfterPace bool
	upstreamFail     bool
}

func newEarlySSEHarness(t *testing.T) *earlySSEHarness {
	t.Helper()
	e := &earlySSEHarness{}
	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
		case routedBillingAdmitPath:
			var req routedBillingAdmitRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			unl := req.Model == unlimitedTestModel
			bound := int64(1000)
			if unl {
				bound = 0
			}
			e.mu.Lock()
			pace := unl && e.paced > 0
			if pace {
				e.paced--
			}
			if unl {
				e.admits++
			}
			paceMs := e.paceMs
			revoked := unl && !pace && e.revokedAfterPace
			e.mu.Unlock()
			if pace {
				writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": map[string]any{
					"type": "rate_limit_exceeded", "code": "plan_slow_lane_paced", "message": "paced", "retry_after_ms": paceMs,
				}})
				return
			}
			if revoked {
				writeJSON(w, http.StatusPaymentRequired, map[string]any{"error": map[string]any{
					"type": "insufficient_balance", "code": "insufficient_balance", "message": "plan expired or revoked",
				}})
				return
			}
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
				HoldID: "hold-" + req.RequestID, AccountID: req.AccountID, RequestID: req.RequestID,
				Model: req.Model, Funding: "prepaid", Day: req.Day, BoundCredits: bound, UnlimitedApplied: unl,
				UnlimitedAgents: 1, UnlimitedLane: unlimitedLaneFor(unl), UnlimitedDailyResetMs: unlimitedResetFor(unl),
			})
		case routedBillingClosePath:
			writeJSON(w, http.StatusOK, map[string]any{"settled": true, "charged_credits": 0})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(coordSrv.Close)

	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model  string `json:"model"`
			Stream bool   `json:"stream"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		e.mu.Lock()
		fail := e.upstreamFail
		e.mu.Unlock()
		if fail {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		if body.Stream {
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"created\":1700000000,\"model\":\""+body.Model+"\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hello\"},\"finish_reason\":null}]}\n\n")
			_, _ = io.WriteString(w, "data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"created\":1700000000,\"model\":\""+body.Model+"\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":2,\"total_tokens\":12}}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"c1","object":"chat.completion","model":"`+body.Model+`","usage":{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12},"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	}))
	t.Cleanup(upstreamSrv.Close)

	models := []config.RouterBackendModelConfig{
		{ID: unlimitedTestModel, UpstreamID: unlimitedTestModel, ContextWindow: 128000, MaxOutputTokens: 4096, BaseURL: upstreamSrv.URL, APIKey: "sk-up"},
		{ID: paygTestModel, UpstreamID: paygTestModel, ContextWindow: 200000, MaxOutputTokens: 4096, BaseURL: upstreamSrv.URL, APIKey: "sk-up"},
	}
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Coordinator.BuyerURL = coordSrv.URL
		c.Coordinator.OperatorURL = coordSrv.URL
		c.Coordinator.ServiceToken = "svc-tok"
		c.Settlement.JournalRecoveryGraceSeconds = 10
		c.Quotas.AccountConcurrency = 8
		c.RouterBackend = config.RouterBackendConfig{
			Enabled: true, BaseURL: upstreamSrv.URL, APIKey: "sk-up", TimeoutSeconds: 10,
			MaxConcurrency: 16, PerModelConcurrency: 8, CacheKeySecret: "unlimited-cache-secret",
			BreakerFailureThreshold: 10, BreakerCooldownSeconds: 30, Models: models,
		}
	}, func(s *Server) { e.srv = s })
	e.h = h
	e.dbPath = cfg.Storage.DBPath
	e.key = createAccountAndKey(t, store, cfg, "acct_early_sse")
	return e
}

func (e *earlySSEHarness) doStream(ctx context.Context, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)).WithContext(ctx)
	req.Header.Set("Authorization", "Bearer "+e.key)
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	return rec
}

var earlySSEStreamEndpoints = []struct {
	name            string
	path            string
	body            func(model string) string
	firstEventToken string
	doneToken       string
	errorToken      string
}{
	{
		name: "chat_completions",
		path: "/v1/chat/completions",
		body: func(model string) string {
			return `{"model":"` + model + `","stream":true,"max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`
		},
		firstEventToken: `"chat.completion.chunk"`,
		doneToken:       "data: [DONE]",
		errorToken:      `"error":{`,
	},
	{
		name: "messages",
		path: "/v1/messages",
		body: func(model string) string {
			return `{"model":"` + model + `","stream":true,"max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`
		},
		firstEventToken: "event: message_start",
		doneToken:       "event: message_stop",
		errorToken:      "event: error",
	},
	{
		name: "responses",
		path: "/v1/responses",
		body: func(model string) string {
			return `{"model":"` + model + `","stream":true,"max_output_tokens":64,"input":"hi"}`
		},
		firstEventToken: "event: response.created",
		doneToken:       "event: response.completed",
		errorToken:      "event: response.failed",
	},
}

func TestUnlimitedEarlySSEBoundsAndWaiterCap(t *testing.T) {
	if unlimitedMaxPaceWaitersPerAccount != 4 {
		t.Fatalf("unlimitedMaxPaceWaitersPerAccount = %d, want 4", unlimitedMaxPaceWaitersPerAccount)
	}
	if unlimitedPaceStreamMaxWait < 480*time.Second || unlimitedPaceStreamMaxWait > 600*time.Second {
		t.Fatalf("unlimitedPaceStreamMaxWait = %s, want within [480s, 600s]", unlimitedPaceStreamMaxWait)
	}
	if unlimitedPaceMaxWait != 210*time.Second {
		t.Fatalf("non-streaming unlimitedPaceMaxWait = %s, want 210s", unlimitedPaceMaxWait)
	}
	s := &Server{}
	if got := s.paceHoldBudgetFor(false); got != 210*time.Second {
		t.Fatalf("paceHoldBudgetFor(false) = %s, want 210s", got)
	}
	if got := s.paceHoldBudgetFor(true); got != unlimitedPaceStreamMaxWait {
		t.Fatalf("paceHoldBudgetFor(true) = %s, want %s", got, unlimitedPaceStreamMaxWait)
	}
}

// Parity across /v1/chat/completions, /v1/messages, and /v1/responses:
//   - Early HTTP 200 OK + text/event-stream + Cache-Control: no-store +
//     X-Malibu-Priority: slow + raw `: keepalive\n\n` comments before the first
//     protocol event.
//   - On /v1/messages, NEVER emits `event: ping` before `message_start`.
func TestUnlimitedEarlySSEKeepaliveParityAllSurfaces(t *testing.T) {
	oldStreamMax := unlimitedPaceStreamMaxWait
	oldThreshold := unlimitedEarlySSEThreshold
	oldTrigger := unlimitedEarlySSERetryTrigger
	oldInterval := unlimitedEarlySSEKeepaliveInterval
	oldMargin := unlimitedPaceWakeMargin
	unlimitedPaceStreamMaxWait = 2 * time.Second
	unlimitedEarlySSEThreshold = 25 * time.Millisecond
	unlimitedEarlySSERetryTrigger = 500 * time.Millisecond
	unlimitedEarlySSEKeepaliveInterval = 20 * time.Millisecond
	unlimitedPaceWakeMargin = 5 * time.Millisecond
	t.Cleanup(func() {
		unlimitedPaceStreamMaxWait = oldStreamMax
		unlimitedEarlySSEThreshold = oldThreshold
		unlimitedEarlySSERetryTrigger = oldTrigger
		unlimitedEarlySSEKeepaliveInterval = oldInterval
		unlimitedPaceWakeMargin = oldMargin
	})

	for _, ep := range earlySSEStreamEndpoints {
		t.Run(ep.name, func(t *testing.T) {
			e := newEarlySSEHarness(t)
			e.mu.Lock()
			e.paced, e.paceMs = 1, 90 // exceeds 25ms threshold -> early SSE activates, emits keepalives, then admits
			e.mu.Unlock()

			rec := e.doStream(context.Background(), ep.path, ep.body(unlimitedTestModel), nil)
			if rec.Code != http.StatusOK {
				t.Fatalf("%s: status=%d, want 200; body=%s", ep.name, rec.Code, rec.Body.String())
			}
			if !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/event-stream") {
				t.Fatalf("%s: Content-Type=%q, want text/event-stream", ep.name, rec.Header().Get("Content-Type"))
			}
			if !strings.Contains(rec.Header().Get("Cache-Control"), "no-store") {
				t.Fatalf("%s: Cache-Control=%q, want no-store", ep.name, rec.Header().Get("Cache-Control"))
			}
			if rec.Header().Get(unlimitedPriorityHeader) != unlimitedLaneSlow {
				t.Fatalf("%s: %s=%q, want slow", ep.name, unlimitedPriorityHeader, rec.Header().Get(unlimitedPriorityHeader))
			}

			body := rec.Body.String()
			kaIdx := strings.Index(body, ": keepalive\n\n")
			firstIdx := strings.Index(body, ep.firstEventToken)
			if kaIdx < 0 {
				t.Fatalf("%s: missing raw `: keepalive\\n\\n` comment in body:\n%s", ep.name, body)
			}
			if firstIdx < 0 || kaIdx > firstIdx {
				t.Fatalf("%s: `: keepalive` (idx=%d) must precede %q (idx=%d):\n%s", ep.name, kaIdx, ep.firstEventToken, firstIdx, body)
			}
			if !strings.Contains(body, ep.doneToken) {
				t.Fatalf("%s: missing terminal token %q:\n%s", ep.name, ep.doneToken, body)
			}
			if ep.name == "messages" {
				pingIdx := strings.Index(body, "event: ping")
				if pingIdx >= 0 && pingIdx < firstIdx {
					t.Fatalf("messages: must NEVER emit event: ping (idx=%d) before message_start (idx=%d):\n%s", pingIdx, firstIdx, body)
				}
			}
		})
	}
}

// Fast waits (< threshold and RetryAfter <= trigger) preserve native HTTP
// error status codes (no premature HTTP 200).
func TestUnlimitedEarlySSEPreservesFastWaitHTTPErrors(t *testing.T) {
	oldStreamMax := unlimitedPaceStreamMaxWait
	oldThreshold := unlimitedEarlySSEThreshold
	oldTrigger := unlimitedEarlySSERetryTrigger
	oldMargin := unlimitedPaceWakeMargin
	unlimitedPaceStreamMaxWait = 2 * time.Second
	unlimitedEarlySSEThreshold = 500 * time.Millisecond
	unlimitedEarlySSERetryTrigger = 500 * time.Millisecond
	unlimitedPaceWakeMargin = 5 * time.Millisecond
	t.Cleanup(func() {
		unlimitedPaceStreamMaxWait = oldStreamMax
		unlimitedEarlySSEThreshold = oldThreshold
		unlimitedEarlySSERetryTrigger = oldTrigger
		unlimitedPaceWakeMargin = oldMargin
	})

	for _, ep := range earlySSEStreamEndpoints {
		t.Run(ep.name, func(t *testing.T) {
			e := newEarlySSEHarness(t)
			e.mu.Lock()
			e.paced, e.paceMs, e.revokedAfterPace = 1, 20, true // fast wait -> 402 before threshold
			e.mu.Unlock()

			rec := e.doStream(context.Background(), ep.path, ep.body(unlimitedTestModel), nil)
			if rec.Code != http.StatusPaymentRequired {
				t.Fatalf("%s: fast-wait failure must preserve HTTP 402, got %d body=%s", ep.name, rec.Code, rec.Body.String())
			}
			if strings.Contains(rec.Body.String(), ": keepalive") {
				t.Fatalf("%s: fast-wait failure must not emit early keepalive: %s", ep.name, rec.Body.String())
			}
		})
	}
}

// Post-200 failure emits valid per-surface SSE error frames and records
// accurate failure telemetry (never 200 ok).
func TestUnlimitedEarlySSEPost200ErrorFramingAndTelemetry(t *testing.T) {
	oldStreamMax := unlimitedPaceStreamMaxWait
	oldThreshold := unlimitedEarlySSEThreshold
	oldTrigger := unlimitedEarlySSERetryTrigger
	oldInterval := unlimitedEarlySSEKeepaliveInterval
	oldMargin := unlimitedPaceWakeMargin
	unlimitedPaceStreamMaxWait = 120 * time.Millisecond
	unlimitedEarlySSEThreshold = 20 * time.Millisecond
	unlimitedEarlySSERetryTrigger = 50 * time.Millisecond
	unlimitedEarlySSEKeepaliveInterval = 25 * time.Millisecond
	unlimitedPaceWakeMargin = 5 * time.Millisecond
	t.Cleanup(func() {
		unlimitedPaceStreamMaxWait = oldStreamMax
		unlimitedEarlySSEThreshold = oldThreshold
		unlimitedEarlySSERetryTrigger = oldTrigger
		unlimitedEarlySSEKeepaliveInterval = oldInterval
		unlimitedPaceWakeMargin = oldMargin
	})

	for _, ep := range earlySSEStreamEndpoints {
		t.Run(ep.name, func(t *testing.T) {
			e := newEarlySSEHarness(t)
			e.mu.Lock()
			e.paced, e.paceMs = 100, 80 // exceeds 50ms trigger -> early 200, then hold expires at 120ms -> post-200 SSE error
			e.mu.Unlock()

			rec := e.doStream(context.Background(), ep.path, ep.body(unlimitedTestModel), nil)
			if rec.Code != http.StatusOK {
				t.Fatalf("%s: expected early HTTP 200 before post-200 SSE error, got %d body=%s", ep.name, rec.Code, rec.Body.String())
			}
			body := rec.Body.String()
			if !strings.Contains(body, ": keepalive\n\n") {
				t.Fatalf("%s: missing early keepalive before error:\n%s", ep.name, body)
			}
			if !strings.Contains(body, ep.errorToken) || !strings.Contains(body, "plan_slow_lane_paced") {
				t.Fatalf("%s: missing valid SSE error frame (%s + plan_slow_lane_paced):\n%s", ep.name, ep.errorToken, body)
			}
			if !strings.Contains(body, `"retry_after_ms":1000`) || !strings.Contains(body, `"next_admit_at":"`) {
				t.Fatalf("%s: inline plan_slow_lane_paced SSE error missing retry_after_ms/next_admit_at:\n%s", ep.name, body)
			}
			if !strings.Contains(body, "retry after retry_after_ms (see next_admit_at for the full wait)") || !strings.Contains(body, "https://malibu.tech/console/unlimited") || strings.Contains(body, "pace_reason") {
				t.Fatalf("%s: inline plan_slow_lane_paced SSE error copy invalid or leaked pace_reason:\n%s", ep.name, body)
			}
			if ep.name == "messages" && strings.Contains(body, "event: ping") {
				t.Fatalf("messages: must never emit event: ping before message_start:\n%s", body)
			}

			// Verify demand_events recorded the failure accurately (never 200 ok).
			ev := readDemandEvent(t, e.dbPath, "acct_early_sse")
			if ev.TerminalResult != "failure" || ev.FailureReason != "tenant_concurrency_limited" {
				t.Fatalf("%s: demand_events got terminal_result=%q failure_reason=%q, want failure / tenant_concurrency_limited", ep.name, ev.TerminalResult, ev.FailureReason)
			}
		})
	}
}

// Client disconnect during early SSE keepalive hold records client_disconnect
// in demand_telemetry (never 200 ok) and cleans up slots without leaks.
func TestUnlimitedEarlySSEDisconnectRecordsClientDisconnectTelemetry(t *testing.T) {
	oldStreamMax := unlimitedPaceStreamMaxWait
	oldThreshold := unlimitedEarlySSEThreshold
	oldTrigger := unlimitedEarlySSERetryTrigger
	oldInterval := unlimitedEarlySSEKeepaliveInterval
	unlimitedPaceStreamMaxWait = 5 * time.Second
	unlimitedEarlySSEThreshold = 20 * time.Millisecond
	unlimitedEarlySSERetryTrigger = 50 * time.Millisecond
	unlimitedEarlySSEKeepaliveInterval = 20 * time.Millisecond
	t.Cleanup(func() {
		unlimitedPaceStreamMaxWait = oldStreamMax
		unlimitedEarlySSEThreshold = oldThreshold
		unlimitedEarlySSERetryTrigger = oldTrigger
		unlimitedEarlySSEKeepaliveInterval = oldInterval
	})

	for _, ep := range earlySSEStreamEndpoints {
		t.Run(ep.name, func(t *testing.T) {
			e := newEarlySSEHarness(t)
			e.mu.Lock()
			e.paced, e.paceMs = 100, 5_000
			e.mu.Unlock()

			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				done <- e.doStream(ctx, ep.path, ep.body(unlimitedTestModel), nil)
			}()
			time.Sleep(60 * time.Millisecond)
			cancel()

			select {
			case rec := <-done:
				if !strings.Contains(rec.Body.String(), ": keepalive\n\n") {
					t.Fatalf("%s: expected early keepalive before disconnect, got %q", ep.name, rec.Body.String())
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("%s: early SSE request did not exit on disconnect", ep.name)
			}

			ev := readDemandEvent(t, e.dbPath, "acct_early_sse")
			if ev.TerminalResult != "cancellation" || ev.FailureReason != "buyer_cancelled" {
				t.Fatalf("%s: demand_events got terminal_result=%q failure_reason=%q, want cancellation/buyer_cancelled", ep.name, ev.TerminalResult, ev.FailureReason)
			}
		})
	}
}

// Exclusions: stream: false, X-Wait-For-Slot: false, and non-final models
// fallback legs NEVER enter early SSE keepalive hold.
func TestUnlimitedEarlySSEExclusions(t *testing.T) {
	oldMax := unlimitedPaceMaxWait
	oldStreamMax := unlimitedPaceStreamMaxWait
	oldThreshold := unlimitedEarlySSEThreshold
	oldTrigger := unlimitedEarlySSERetryTrigger
	unlimitedPaceMaxWait = 80 * time.Millisecond
	unlimitedPaceStreamMaxWait = 5 * time.Second
	unlimitedEarlySSEThreshold = 10 * time.Millisecond
	unlimitedEarlySSERetryTrigger = 20 * time.Millisecond
	t.Cleanup(func() {
		unlimitedPaceMaxWait = oldMax
		unlimitedPaceStreamMaxWait = oldStreamMax
		unlimitedEarlySSEThreshold = oldThreshold
		unlimitedEarlySSERetryTrigger = oldTrigger
	})

	t.Run("non_streaming_excluded", func(t *testing.T) {
		e := newEarlySSEHarness(t)
		e.mu.Lock()
		e.paced, e.paceMs = 10, 5_000
		e.mu.Unlock()
		rec := e.doStream(context.Background(), "/v1/chat/completions",
			`{"model":"`+unlimitedTestModel+`","stream":false,"max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`, nil)
		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("stream:false got %d, want 429; body=%s", rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), ": keepalive") {
			t.Fatalf("stream:false must never emit keepalive: %s", rec.Body.String())
		}
	})

	t.Run("wait_for_slot_false_excluded", func(t *testing.T) {
		e := newEarlySSEHarness(t)
		e.mu.Lock()
		e.paced, e.paceMs = 10, 5_000
		e.mu.Unlock()
		rec := e.doStream(context.Background(), "/v1/chat/completions",
			`{"model":"`+unlimitedTestModel+`","stream":true,"max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`,
			map[string]string{waitForSlotHeader: "false"})
		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("X-Wait-For-Slot:false got %d, want 429; body=%s", rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), ": keepalive") {
			t.Fatalf("X-Wait-For-Slot:false must never emit keepalive: %s", rec.Body.String())
		}
	})

	t.Run("non_final_models_fallback_excluded", func(t *testing.T) {
		e := newEarlySSEHarness(t)
		e.mu.Lock()
		e.paced, e.paceMs = 10, 5_000
		e.mu.Unlock()
		start := time.Now()
		rec := e.doStream(context.Background(), "/v1/chat/completions",
			`{"models":["`+unlimitedTestModel+`","`+paygTestModel+`"],"stream":true,"max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`, nil)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), paygTestModel) {
			t.Fatalf("non-final models fallback must switch to %s immediately: code=%d body=%s", paygTestModel, rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), ": keepalive") {
			t.Fatalf("non-final models fallback must never emit early keepalive: %s", rec.Body.String())
		}
		if time.Since(start) >= 500*time.Millisecond {
			t.Fatalf("non-final models fallback waited too long: %s", time.Since(start))
		}
	})
}

func TestUnlimitedEarlySSEErrorTimingAllSurfacesAndOmissionOnNonPaced(t *testing.T) {
	now := time.Date(2026, 12, 25, 15, 0, 0, 250_000_000, time.UTC)
	wait := 90_500 * time.Millisecond
	want := computeUnlimitedPacedTiming(wait, now)
	if want.retryAfterMs != 90_500 || want.nextAdmitAt != "2026-12-25T15:01:31Z" {
		t.Fatalf("unexpected canonical timing: %+v", want)
	}

	makeSurface := func(surface string) (*httptest.ResponseRecorder, *earlySSEHold) {
		rec := httptest.NewRecorder()
		switch surface {
		case "chat_completions":
			return rec, newEarlySSEHold(context.Background(), rec)
		case "messages":
			a := newAnthropicMessagesAdapter(rec, "req-msg", func() time.Time { return now })
			a.stream = true
			return rec, newEarlySSEHold(context.Background(), a)
		case "responses":
			a := newResponsesAdapter(rec, "req-resp", func() time.Time { return now })
			a.stream = true
			return rec, newEarlySSEHold(context.Background(), a)
		default:
			t.Fatalf("unknown surface %s", surface)
			return nil, nil
		}
	}

	for _, surface := range []string{"chat_completions", "messages", "responses"} {
		t.Run(surface+"_paced", func(t *testing.T) {
			rec, hold := makeSurface(surface)
			hold.commit()
			hold.writePacedError(http.StatusTooManyRequests, "rate_limit_exceeded", "plan_slow_lane_paced", unlimitedPacedSSEMessageFor(false), wait, now)
			body := rec.Body.String()
			if !strings.Contains(body, `"retry_after_ms":90500`) {
				t.Fatalf("%s: missing retry_after_ms:90500 in %s", surface, body)
			}
			if !strings.Contains(body, `"next_admit_at":"2026-12-25T15:01:31Z"`) {
				t.Fatalf("%s: missing next_admit_at in %s", surface, body)
			}
			if !strings.Contains(body, "https://malibu.tech/console/unlimited") {
				t.Fatalf("%s: missing PAYG overflow URL in %s", surface, body)
			}
			if strings.Contains(body, "pace_reason") {
				t.Fatalf("%s: leaked pace_reason in %s", surface, body)
			}
			if strings.Contains(body, "Retry-After") || strings.Contains(body, "X-Malibu-Next-Admit-At") {
				t.Fatalf("%s: inline SSE copy must reference retry_after_ms/next_admit_at, not HTTP headers: %s", surface, body)
			}
		})

		t.Run(surface+"_paced_overflow_declined", func(t *testing.T) {
			rec, hold := makeSurface(surface)
			hold.commit()
			hold.writePacedError(http.StatusTooManyRequests, "rate_limit_exceeded", "plan_slow_lane_paced", unlimitedPacedSSEMessageFor(true), wait, now)
			body := rec.Body.String()
			if !strings.Contains(body, `"retry_after_ms":90500`) || !strings.Contains(body, `"next_admit_at":"2026-12-25T15:01:31Z"`) {
				t.Fatalf("%s: missing timing fields in %s", surface, body)
			}
			if !strings.Contains(body, "https://malibu.tech/console/balance") || !strings.Contains(body, "PAYG credit balance could not cover overflow") {
				t.Fatalf("%s: missing overflow-declined guidance in %s", surface, body)
			}
			if strings.Contains(body, "Retry-After") || strings.Contains(body, "X-Malibu-Next-Admit-At") || strings.Contains(body, "pace_reason") {
				t.Fatalf("%s: inline SSE overflow-declined copy invalid: %s", surface, body)
			}
		})

		t.Run(surface+"_non_paced_omits_fields", func(t *testing.T) {
			rec, hold := makeSurface(surface)
			hold.commit()
			hold.writePacedError(http.StatusServiceUnavailable, "server_error", "routed_backend_unavailable", "Service temporarily unavailable.", wait, now)
			body := rec.Body.String()
			if strings.Contains(body, "retry_after_ms") || strings.Contains(body, "next_admit_at") || strings.Contains(body, "pace_reason") {
				t.Fatalf("%s: non-paced SSE error must omit retry_after_ms/next_admit_at/pace_reason: %s", surface, body)
			}
		})
	}
}

func TestUnlimitedBudgetExhaustedWithEarlySSEEmitsValidErrorFrame(t *testing.T) {
	oldStreamMax := unlimitedPaceStreamMaxWait
	oldThreshold := unlimitedEarlySSEThreshold
	oldTrigger := unlimitedEarlySSERetryTrigger
	oldInterval := unlimitedEarlySSEKeepaliveInterval
	oldMargin := unlimitedPaceWakeMargin
	unlimitedPaceStreamMaxWait = 2 * time.Second
	unlimitedEarlySSEThreshold = 15 * time.Millisecond
	unlimitedEarlySSERetryTrigger = 50 * time.Millisecond
	unlimitedEarlySSEKeepaliveInterval = 20 * time.Millisecond
	unlimitedPaceWakeMargin = 5 * time.Millisecond
	t.Cleanup(func() {
		unlimitedPaceStreamMaxWait = oldStreamMax
		unlimitedEarlySSEThreshold = oldThreshold
		unlimitedEarlySSERetryTrigger = oldTrigger
		unlimitedEarlySSEKeepaliveInterval = oldInterval
		unlimitedPaceWakeMargin = oldMargin
	})

	e := newEarlySSEHarness(t)
	t0 := time.Date(2026, 12, 25, 19, 0, 0, 0, time.UTC)
	var admittedAt int
	e.mu.Lock()
	e.paced, e.paceMs = 1, 80 // activates early SSE keepalive, then admits on 2nd attempt
	e.mu.Unlock()
	var afterAdmit int
	e.srv.now = func() time.Time {
		e.mu.Lock()
		admitted := e.admits >= 2
		e.mu.Unlock()
		if admitted {
			afterAdmit++
			if admittedAt == 0 {
				admittedAt = afterAdmit
			}
			if afterAdmit >= admittedAt+1 {
				return t0.Add(21 * time.Minute)
			}
		}
		return t0
	}

	rec := e.doStream(context.Background(), "/v1/chat/completions", `{"model":"`+unlimitedTestModel+`","stream":true,"max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("committed early SSE must keep HTTP 200, got %d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, ": keepalive\n\n") || !strings.Contains(body, `"code":"upstream_timeout"`) || !strings.Contains(body, "data: [DONE]") {
		t.Fatalf("expected valid SSE upstream_timeout frame after keepalive, got:\n%s", body)
	}
	if strings.Contains(body, "retry_after_ms") || strings.Contains(body, "next_admit_at") {
		t.Fatalf("non-paced upstream_timeout SSE error must omit retry_after_ms/next_admit_at:\n%s", body)
	}
}
