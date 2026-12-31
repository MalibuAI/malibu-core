package main

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func (rig *gateRig) setRaw(f func(w http.ResponseWriter, r *http.Request)) {
	rig.raw.Store(&f)
}

// A gated request that fails the cheap request checks is refused before the
// classifier is asked anything.
func TestGatedCheapRefusalsSkipClassifier(t *testing.T) {
	rig := newGateRig(t, []string{finishChunk(`{"prompt_tokens":1,"completion_tokens":1}`)})
	res := rig.sendWith(t, reqBody, map[string]string{headerExpectedModel: "other-model"})
	if res.status != http.StatusBadRequest || res.code != "ehbp_model_mismatch" {
		t.Fatalf("model mismatch: %d %q", res.status, res.code)
	}
	res = rig.sendWith(t, reqBody, map[string]string{headerMaxOutputTokens: "zero"})
	if res.status != http.StatusBadRequest || res.code != "invalid_max_output_tokens" {
		t.Fatalf("bad output cap: %d %q", res.status, res.code)
	}
	up, _ := url.Parse(rig.upstreamURL)
	rig.router.routeState.Store(&teeRouteState{upstreamBase: up, allowedModels: map[string]struct{}{"other-model": {}}})
	res = rig.send(t, reqBody)
	if res.status != http.StatusBadRequest || res.code != "model_not_allowed" {
		t.Fatalf("model not allowed: %d %q", res.status, res.code)
	}
	if n := rig.guard.count(); n != 0 {
		t.Fatalf("classifier called %d times for requests refused by cheap checks", n)
	}
	if rig.upstreamCalls.Load() != 0 {
		t.Fatal("refused request reached upstream")
	}
}

// Bodies that are not JSON objects are refused 400 with no classifier call.
func TestGatedNonObjectBodyRefused(t *testing.T) {
	rig := newGateRig(t, []string{finishChunk(`{"prompt_tokens":1,"completion_tokens":1}`)})
	for _, body := range []string{`null`, `[]`, `"x"`, `{"model":`, `42`} {
		res := rig.send(t, body)
		if res.status != http.StatusBadRequest {
			t.Errorf("%s: status %d code %q; want 400", body, res.status, res.code)
		}
	}
	if n := rig.guard.count(); n != 0 {
		t.Fatalf("classifier called %d times for non-object bodies", n)
	}
}

// An upstream stream that fails before sending anything sets no usage
// trailers and reports a stream error.
func TestGatedEmptyFailedStreamReportsStreamError(t *testing.T) {
	rig := newGateRig(t, nil)
	rig.setRaw(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
	})
	res := rig.send(t, reqBody)
	if res.status != http.StatusOK || res.done {
		t.Fatalf("status %d done %v", res.status, res.done)
	}
	for _, h := range []string{headerUsagePromptTokens, headerUsageCompletionTok, headerUsageCachedPrompt} {
		if v := res.trailer.Get(h); v != "" {
			t.Errorf("trailer %s = %q after an empty failed stream", h, v)
		}
	}
	if got := res.trailer.Get(headerGatedOutcome); got != gatedOutcomeStreamError {
		t.Errorf("outcome trailer %q", got)
	}
	if got := res.trailer.Get(headerGatedReleased); got != "0" {
		t.Errorf("released trailer %q", got)
	}
}

func TestGatedOutcomeTrailers(t *testing.T) {
	cases := []struct {
		name     string
		chunks   []string
		noDone   bool
		failGate bool
		outcome  string
		released string
	}{
		{"ok", []string{chunk("content", "Carrots and beans.", `{"prompt_tokens":3,"completion_tokens":2}`), finishChunk(`{"prompt_tokens":3,"completion_tokens":2}`)}, false, false, gatedOutcomeOK, "1"},
		{"cut", []string{chunk("content", "BLOCKME"+strings.Repeat(" y", 300), ""), finishChunk(`{"prompt_tokens":3,"completion_tokens":9}`)}, false, false, gatedOutcomeCut, "0"},
		{"unavailable", []string{chunk("content", "first part", `{"prompt_tokens":3,"completion_tokens":2}`), finishChunk(`{"prompt_tokens":3,"completion_tokens":2}`)}, false, true, gatedOutcomeUnavailable, "0"},
		{"stream error after text", []string{chunk("content", strings.Repeat("plain words ", 60), `{"prompt_tokens":10,"completion_tokens":20}`), chunk("content", "more", "")}, true, false, gatedOutcomeStreamError, "1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rig := newGateRig(t, tc.chunks)
			rig.noDone.Store(tc.noDone)
			if tc.failGate {
				go func() {
					for rig.guard.count() < 1 {
						time.Sleep(time.Millisecond)
					}
					rig.guard.fail.Store(true)
				}()
			}
			res := rig.send(t, reqBody)
			if got := res.trailer.Get(headerGatedOutcome); got != tc.outcome {
				t.Errorf("outcome %q; want %q", got, tc.outcome)
			}
			if got := res.trailer.Get(headerGatedReleased); got != tc.released {
				t.Errorf("released %q; want %q", got, tc.released)
			}
		})
	}
}

// Many data lines with no blank line between them cannot grow one SSE
// event past the line cap.
func TestGatedSSEEventDataIsCapped(t *testing.T) {
	rig := newGateRig(t, nil)
	var completed atomic.Bool
	rig.setRaw(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		line := []byte("data: " + strings.Repeat("x", 1000) + "\n")
		for sent := 0; sent < 4*maxSSELineBytes; sent += len(line) {
			if _, err := w.Write(line); err != nil {
				return
			}
		}
		w.(http.Flusher).Flush()
		completed.Store(true)
	})
	res := rig.send(t, reqBody)
	if res.done {
		t.Fatal("clean end after an oversized event")
	}
	if got := res.trailer.Get(headerGatedOutcome); got != gatedOutcomeStreamError {
		t.Errorf("outcome trailer %q", got)
	}
	if completed.Load() {
		t.Fatal("tee-router read the whole oversized event")
	}
}

// A malformed upstream chunk ends the stream as an upstream error, not as
// a safety check outage, and its bytes are not billed.
func TestGatedMalformedChunkIsStreamError(t *testing.T) {
	for _, bad := range []string{
		`{"id":"c1","choices":[{"index":0,"delta":{"content":["x"]}}]}`,
		`{"id":"c1","choices":[{"index":0,"delta":{"content":"a","content":"b"}}]}`,
		`{not json`,
	} {
		rig := newGateRig(t, []string{
			chunk("content", "hello", `{"prompt_tokens":3,"completion_tokens":1}`),
			bad,
			finishChunk(`{"prompt_tokens":3,"completion_tokens":9}`),
		})
		res := rig.send(t, reqBody)
		_, a, _, code := released(res.events)
		if code != "" || a != "" || res.done {
			t.Errorf("%s: code %q answer %q done %v", bad, code, a, res.done)
		}
		if got := res.trailer.Get(headerGatedOutcome); got != gatedOutcomeStreamError {
			t.Errorf("%s: outcome %q", bad, got)
		}
		if got := res.trailer.Get(headerUsageCompletionTok); got != "1" {
			t.Errorf("%s: completion trailer %q; want 1", bad, got)
		}
	}
}

// Running usage per chunk is asked for only from the attested upstream or a
// loopback engine known to be vLLM compatible.
func TestGatedContinuousUsageDecision(t *testing.T) {
	for _, tc := range []struct {
		attested bool
		mode     string
		loopback bool
		want     bool
	}{
		{true, enclaveCacheOff, false, true},
		{false, enclaveCacheVLLMSalt, true, true},
		{false, enclaveCacheOff, true, false},
		{false, enclaveCacheVLLMSalt, false, false},
		{false, enclaveCacheOff, false, false},
	} {
		if got := wantContinuousUsage(tc.attested, tc.mode, tc.loopback); got != tc.want {
			t.Errorf("attested=%v mode=%s loopback=%v: got %v, want %v", tc.attested, tc.mode, tc.loopback, got, tc.want)
		}
	}
}

func TestGatedRunningUsageShape(t *testing.T) {
	chunks := []string{chunk("content", "hi there", ""), finishChunk(`{"prompt_tokens":3,"completion_tokens":2}`)}
	for _, tc := range []struct {
		mode string
		want string
	}{
		{enclaveCacheOff, `"stream_options":{"include_usage":true}`},
		{enclaveCacheVLLMSalt, `"stream_options":{"include_usage":true,"continuous_usage_stats":true}`},
	} {
		rig := newGateRigWith(t, chunks, func(c *config) { c.EnclaveCache = tc.mode; c.StrictZDR = true })
		if res := rig.send(t, reqBody); res.status != http.StatusOK {
			t.Fatalf("%s: status %d %q", tc.mode, res.status, res.code)
		}
		body, _ := rig.upstreamBody.Load().(string)
		if !strings.Contains(body, tc.want) {
			t.Errorf("%s: upstream body %s; want %s", tc.mode, body, tc.want)
		}
	}
}

// A numeric Retry-After from an upstream error reaches the gated client.
func TestGatedUpstreamErrorKeepsRetryAfter(t *testing.T) {
	rig := newGateRig(t, nil)
	rig.setRaw(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprint(w, `{"error":"busy"}`)
	})
	res := rig.send(t, reqBody)
	if res.status != http.StatusTooManyRequests {
		t.Fatalf("status %d", res.status)
	}
	if got := res.header.Get("Retry-After"); got != "7" {
		t.Fatalf("Retry-After %q; want 7", got)
	}
}
